package daemon

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── claude transcript 增量 tail：会话级 goroutine，喂 claudeTodoState、清单变化即发 todo.update ──
//
// 与 codex 面板 tail 同构（见 codex_rollout_tail.go）：每 tick 一次 stat（没长零读 IO）、有界读增量、
// 半截行跨 chunk 缓冲、超长行瘦身（不丢行）。只读，绝不写 transcript。
//
// 定位靠 kite 起进程时钉死的 --session-id（meta.archiveID）：transcript 落在
// ~/.claude/projects/<encode(cwd)>/<那个 id>.jsonl（locateClaudeTranscript 兼顾直拼与 glob 兜底）。

const (
	claudeTodoChunk         = 512 * 1024
	claudeTodoMaxChunks     = 4
	claudeTodoBootstrapTail = 2 * 1024 * 1024 // 任务清单 / 用量 / 选项只看尾部这么多字节
	claudeTodoReadTimeout   = 2 * time.Second
	// claudeTodoLocateEvery —— 未定位时的重试节流（单位是 nativeTick）：transcript 首次落盘要等 claude 写第一条消息。
	claudeTodoLocateEvery = 24
	// 收到输入后的 claudeTodoLocateHot 个 tick 内改成每 claudeTodoLocateHotEvery 个 tick 找一次：第一句话的记录马上就要落盘。
	claudeTodoLocateHot      = 40
	claudeTodoLocateHotEvery = 4
)

var claudeTailLimits = nativeLimits{chunk: claudeTodoChunk, timeout: claudeTodoReadTimeout}

// claudeTodoTailer 是单个 claude 会话的 transcript 旁路读取器。字段仅 run goroutine 单线程触碰。
type claudeTodoTailer struct {
	convPrefix    int64
	childTails    map[string]*claudeSubtaskTail
	childCursor   int
	modelProbed   map[string]bool        // 已补读过（或不必补读）模型的子任务 agentId，只活在本进程
	modelProbes   map[string]*nativeTail // 结束后补读模型的在途句柄，补完即删
	probeCursor   int
	usageTail     *usageTranscriptTail
	sup           *ProcSupervisor
	sess          *ptySession
	optionCommand bool
	optionSwitch  *claudeModelSwitch
	spawnedAt     time.Time
	sessionID     string
	workspace     string
	transcript    string // claude 钉死的 session-id（= jsonl 文件名）
	stop          chan struct{}
	finalize      chan struct{}
	done          chan struct{}

	nativeTail
	ticks int
	// hotUntil：ticks 到这个值之前按 claudeTodoLocateHotEvery 找记录文件。
	hotUntil int
	// panelFrom 之前的行只喂对话投影，不喂清单 / 用量 / 选项（它们只看尾窗）。
	panelFrom int64
	// catchingUp：正在补读挂上之前就已在文件里的历史，补完才推快照。
	catchingUp bool
	// replaying：对话投影刚整体重建，正在把记录从头重喂；读到文件尾才结束，此后读到的才算现场发生的。
	replaying bool

	state   *claudeTodoState
	lastSig string
}

// startClaudePanels 装配 claude 会话启动后的旁路。
func (s *ptySession) startClaudePanels(transcriptID string, spawnedAt time.Time, promptViaArgv bool) {
	s.startClaudeTodoPanel(transcriptID, spawnedAt)
	if promptViaArgv {
		s.wakeClaudeTranscript() // 首句随启动参数送入，没有后续输入来叫醒
	}
}

// startClaudeTodoPanel 为 claude 真 TUI 会话装配任务清单旁路（spawnPTYSession 按 vendor 调）。幂等。
// 复用 ptySession 的面板通道（一个会话只属于一个 vendor），故 finalize/join 走与 codex 相同的路径。
func (s *ptySession) startClaudeTodoPanel(transcriptID string, spawnedAt time.Time) {
	if transcriptID == "" {
		return
	}
	s.panelMu.Lock()
	defer s.panelMu.Unlock()
	if s.panelStop != nil {
		return
	}
	s.panelStop = make(chan struct{})
	s.panelFinalize = make(chan struct{}, 1)
	s.panelDone = make(chan struct{})
	t := &claudeTodoTailer{
		sup:        s.sup,
		sess:       s,
		sessionID:  s.sessionID,
		workspace:  s.workspace,
		transcript: transcriptID,
		spawnedAt:  spawnedAt,
		stop:       s.panelStop,
		finalize:   s.panelFinalize,
		done:       s.panelDone,
		state:      newClaudeTodoState(),
	}
	go t.run()
}

// wakeClaudeTranscript 告诉还没找到记录文件的读取器「记录快出现了」。只发信号：调用方在输入路径上，不做文件读写。
func (s *ptySession) wakeClaudeTranscript() {
	if s.convSrcPath.Load() != nil {
		return
	}
	select {
	case s.claudeTranscriptWake <- struct{}{}:
	default:
	}
}

// run 是 tail 主循环：未定位时低频重试定位，收到叫醒后短时间内加密；已定位则每 tick 追增量、清单变化即发帧。
// 退出条件与 codex 面板一致：显式 stop / daemon 关停 / Run 在 Wait 后发来的 finalize（先做最后一次
// 追读再 close(done)，保证尾帧不会越过 session.done）。
func (t *claudeTodoTailer) run() {
	ticker := time.NewTicker(nativeTick)
	var hook <-chan struct{}
	if t.sess != nil {
		hook = t.sess.claudeTranscriptWake
	}
	defer func() {
		ticker.Stop()
		if t.done != nil {
			close(t.done)
		}
	}()
	for {
		select {
		case <-t.stop:
			return
		case <-t.sup.ctx.Done():
			return
		case <-t.finalize:
			t.drainFinal()
			return
		case <-hook:
			if t.path == "" {
				t.hotUntil = t.ticks + claudeTodoLocateHot
				if t.locate() {
					t.drainAndEmit()
				}
			}
		case <-ticker.C:
			if t.path == "" {
				t.ticks++
				hot := t.ticks <= t.hotUntil && t.ticks%claudeTodoLocateHotEvery == 0
				if !hot && t.ticks%claudeTodoLocateEvery != 1 {
					continue
				}
				if !t.locate() {
					continue
				}
			}
			t.drainAndEmit()
		}
	}
}

// claudeFinalReadLimit 是进程退出后最后一次追读的总时限，比等结论的 finalRecordsLimit 短。
const claudeFinalReadLimit = 10 * time.Second

// drainFinal 在进程退出后把记录读到文件尾。新对话的记录文件到第一句话才出现，进程可能在下一次定位之前就停了：先补找一次。
func (t *claudeTodoTailer) drainFinal() {
	if t.path == "" {
		t.locate()
	}
	for until := time.Now().Add(claudeFinalReadLimit); t.sup.ctx.Err() == nil && time.Now().Before(until); {
		before := t.offset
		t.drainAndEmit()
		if t.path == "" || t.offset == before {
			return
		}
	}
}

// Both a first-tool hook and the no-hook polling fallback use this locator.
// The run goroutine remains the sole owner of the path and reader cursor.
func (t *claudeTodoTailer) locate() bool {
	if path, err := locateClaudeTranscript(t.workspace, t.transcript); err == nil {
		t.attach(path)
	}
	return t.path != ""
}

// attach 挂到 transcript 并定读起点。对话投影要的历史比面板多：文件不大就从头读，很大（resume 挂上的
// 长会话）只读尾部 convBootstrapTail；清单 / 用量 / 选项照旧只看尾部 claudeTodoBootstrapTail。
func (t *claudeTodoTailer) attach(path string) {
	t.path = path
	t.catchingUp = true
	if t.sess != nil {
		t.sess.convSource(path)
		t.sess.convCatchUp(true)
	}
	if size, ok := t.size(claudeTodoReadTimeout); ok {
		if t.sess != nil {
			t.sess.convStream.open(t.sess.convProj, t.sess.resumed && size > 0, size)
		}
		if size > convBootstrapTail {
			t.offset = size - convBootstrapTail
			t.align = true
		}
		if size > claudeTodoBootstrapTail {
			t.panelFrom = size - claudeTodoBootstrapTail
		}
	}
}

func (t *claudeTodoTailer) drainAndEmit() {
	if t.sess != nil && t.path != "" {
		if t.sess.applyConvResync(&t.nativeTail) {
			t.convPrefix = t.offset
			t.childTails = nil
			t.modelProbed, t.modelProbes = nil, nil
			t.catchingUp, t.replaying = true, true
		}
	}
	t.drainUsageLedger()
	if t.sess != nil {
		t.sess.flushConvLines(false) // 暂缓着的行每个 tick 重试一次
	}
	changed := false
	reachedEnd := false
	chunksRead := 0
	for i := 0; i < claudeTodoMaxChunks; i++ {
		chunk, ok := t.readChunk()
		if !ok || len(chunk) == 0 {
			reachedEnd = ok
			break
		}
		changed = t.feed(chunk) || changed
		chunksRead++
		if len(chunk) < claudeTodoChunk {
			reachedEnd = true
			break
		}
	}
	if reachedEnd && t.catchingUp {
		t.catchingUp = false
		if t.sess != nil {
			t.sess.convCatchUp(false) // 先把暂缓着的历史行喂完，再结束重放
			if t.replaying {
				t.sess.convReplayDone()
			}
		}
		t.replaying = false
	}
	if t.sess != nil && reachedEnd {
		t.scanConvPrefix()
	}
	t.drainSubtasks(claudeTodoMaxChunks - chunksRead)
	if changed {
		t.emit()
		return
	}
	// 清单没变但助手正文可能刚更新：摘要同样要同步（完成通知取的就是它）。
	if t.sess != nil && t.state.lastAssistantText != "" {
		t.sess.lastAssistantText.Store(t.state.lastAssistantText)
	}
}

// scanConvPrefix resolves a parent from before the confirmed cursor without
// replaying records or publishing conversation entries.
func (t *claudeTodoTailer) scanConvPrefix() {
	resolveConvPrefixParent(t.sess, t.path, t.convPrefix)
}

// resolveConvPrefixParent 在已确认的读起点 prefix 之前找缺的父节点：往前至多 convBackfillTail 字节，用读取器同一套拆行扫描，
// 只记链、不重放条目。找到就发 HideFromSrc；读不到按「找不到父节点」放行并记日志，后续批次不会一直被挡。
func resolveConvPrefixParent(sess *ptySession, path string, prefix int64) {
	parent := sess.convStream.missingParent()
	if parent == "" {
		return
	}
	if prefix == 0 {
		sess.convStream.resolveParent(parent, nil, false)
		return
	}
	tail := nativeTail{path: path}
	if prefix > convBackfillTail {
		tail.offset, tail.align = prefix-convBackfillTail, true
	}
	var chain []convproj.ClaudeChainRecord
	sink := nativeSink{line: func(l nativeLine) {
		var record convproj.ClaudeChainRecord
		if json.Unmarshal(l.Data, &record) == nil && record.UUID != "" && !record.Sidechain {
			record.End = l.End
			chain = append(chain, record)
		}
	}, drop: sess.convDropped}
	for tail.offset < prefix {
		limits := claudeTailLimits
		limits.chunk = min(limits.chunk, prefix-tail.offset)
		chunk, ok, rewound := tail.readChunk(limits)
		if !ok || rewound || len(chunk) == 0 {
			if link := sess.convStream.link; link != nil && link.log != nil {
				link.log.Warn("对话原生记录前缀读不到，按缺少父节点处理", zap.String("session", sess.sessionID), zap.String("file", filepath.Base(path)))
			}
			sess.convStream.resolveParent(parent, nil, false)
			return
		}
		tail.splitLines(chunk, sink)
	}
	source, found := sess.convProj.RememberClaudePrefix(parent, chain)
	sess.convStream.resolveParent(parent, source, found)
}

// readChunk 从 offset 读一段增量（有界 + fsCall 超时兜底）。文件被换掉（变短）则回卷重来，
// 对话投影整体重建，面板状态清空，当场接着读新内容：只清空就返回会被当成已经读到文件尾，后面读到的历史就成了现场发生的。
func (t *claudeTodoTailer) readChunk() ([]byte, bool) {
	chunk, ok, rewound := t.nativeTail.readChunk(claudeTailLimits)
	if rewound {
		t.childTails = nil
		t.modelProbed, t.modelProbes = nil, nil
		t.panelFrom = 0
		t.state = newClaudeTodoState()
		t.catchingUp, t.replaying = true, true
		if t.sess != nil {
			t.sess.convRebuild()
		}
		chunk, ok, _ = t.nativeTail.readChunk(claudeTailLimits)
		return chunk, ok && len(chunk) > 0 // 新文件还是空的：多半正在写，下一次再读
	}
	return chunk, ok
}

// feed 把一段增量拆行喂给解析器。半截行跨 chunk 缓冲；超长行瘦身后照常交出，丢不下的行进对话诊断。
func (t *claudeTodoTailer) feed(chunk []byte) bool {
	changed := false
	defer func() {
		if t.sess != nil {
			t.sess.flushConvLines(false)
		}
	}()
	t.splitLines(chunk, nativeSink{line: func(l nativeLine) {
		if t.sess != nil {
			t.sess.queueConvLine(l)
		}
		if l.Start < t.panelFrom {
			return
		}
		line := l.Data
		// 用量只由 usageTranscriptTail 记（它有自己的游标与接入时刻），面板尾窗不再另报一份。
		t.observeOptionsLine(line)
		changed = t.state.applyLine(line) || changed
	}, drop: t.sess.convDropped})
	return changed
}

// emit 在清单真变了时发一帧 todo.update（与 codex 面板同一 wire 契约，web 整张替换渲染）。
func (t *claudeTodoTailer) emit() {
	// 助手正文的末条同步给会话：claude 的完成钩子不带摘要，「一轮已完成」的正文取自这里。
	if t.sess != nil && t.state.lastAssistantText != "" {
		t.sess.lastAssistantText.Store(t.state.lastAssistantText)
	}
	if t.sess != nil && t.sess.panelSealed.Load() {
		return // 收尾已经不再等：迟到的清单不能越过 session.done
	}
	todos := t.state.snapshot()
	// 空清单也要发——任务全部做完被清空后，web 只有收到空快照才会撤掉面板。但开场那次不发：
	// 会话还没产生过清单时发空帧纯属噪声。
	if len(todos) == 0 && t.lastSig == "" {
		return
	}
	sig := panelSig(todos)
	if sig == t.lastSig {
		return
	}
	if f, err := wire.NewFrame(wire.TypeTodoUpdate, wire.TodoUpdate{SessionID: t.sessionID, Todos: todos}); err == nil {
		t.sup.emit(f)
		t.lastSig = sig
	}
}

// sessionLastAssistantText 取某会话 transcript 旁路读到的末条助手正文（无 tail / 无正文 → 空串）。
// 完成通知在 vendor 钩子不给摘要时用它兜底；读走 atomic，不与 tail goroutine 争锁。
func (p *ProcSupervisor) sessionLastAssistantText(sessionID string) string {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	ps, ok := sess.(*ptySession)
	if !ok || ps == nil {
		return ""
	}
	text, _ := ps.lastAssistantText.Load().(string)
	return text
}

func (t *claudeTodoTailer) observeOptionsLine(line []byte) {
	if t.sup == nil || !t.optionCommand && !bytes.Contains(line, []byte("assistant")) && !bytes.Contains(line, []byte("command-name")) && !bytes.Contains(line, []byte("local-command-stdout")) {
		return
	}
	pending := t.optionCommand
	t.optionCommand = false
	var record nativeRunOptionsRecord
	// Bootstrap reads old panel history too; only this process's records are change events.
	if json.Unmarshal(line, &record) != nil || record.At.Before(t.spawnedAt) {
		return
	}
	if record.Type == "assistant" {
		if change := t.optionSwitch; change != nil {
			if wire.ConcreteModelValue(record.Message.Model) {
				t.optionSwitch = nil
				t.sup.changeSessionOptions(t.sessionID, record.Message.Model, change.effort, "user_switch", change.at)
			}
		} else {
			t.sup.observeInitialOptions(t.sessionID, record.Message.Model, "", record.At)
		}
		return
	}
	if record.Type != "user" {
		return
	}
	var text string
	if json.Unmarshal(record.Message.Content, &text) != nil {
		return
	}
	if strings.Contains(text, "<command-name>/model</command-name>") || strings.Contains(text, "<command-name>/effort</command-name>") {
		t.optionCommand = true
		t.optionSwitch = nil
		return
	}
	if !pending {
		return
	}
	const open, close = "<local-command-stdout>", "</local-command-stdout>"
	if !strings.HasPrefix(text, open) || !strings.HasSuffix(text, close) {
		return
	}
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, open), close))
	echoes := claudeSwitchEchoes([]string{body})
	if len(echoes) != 1 {
		return
	}
	echo := echoes[0]
	display, effort := echo.display, echo.effort
	if display == "" {
		t.sup.changeSessionOptions(t.sessionID, "", effort, "user_switch", record.At)
		return
	}
	if record.At.IsZero() {
		return
	}
	// 只有「系列 + 版本号」的展示名才映射成具体取值，当场上报；别名（`Opus`、`opus[1m]`）一律映射不出，
	// 退回旧规则——取之后第一条 assistant.message.model（claude 自己报的具体 ID，是事实，最多晚一轮更新）。
	if model, ok := claudeSwitchEchoModel(display); ok {
		t.sup.changeSessionOptionsClear(t.sessionID, model, effort, "user_switch", record.At, effort == "" && wire.ModelWithoutEffort("claude-code", model))
		return
	}
	t.optionSwitch = &claudeModelSwitch{effort: effort, at: record.At}
}
