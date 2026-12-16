package daemon

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── claude transcript 增量 tail：会话级 goroutine，喂 claudeTodoState、清单变化即发 todo.update ──
//
// 与 codex 面板 tail 同构（见 codex_rollout_tail.go）：每 tick 一次 stat（没长零读 IO）、有界读增量、
// 半截行跨 chunk 缓冲、超长行丢弃。只读，绝不写 transcript。
//
// 定位靠 kite 起进程时钉死的 --session-id（meta.archiveID）：transcript 落在
// ~/.claude/projects/<encode(cwd)>/<那个 id>.jsonl（locateClaudeTranscript 兼顾直拼与 glob 兜底）。

const (
	claudeTodoChunk         = 512 * 1024
	claudeTodoMaxChunks     = 4
	claudeTodoBootstrapTail = 2 * 1024 * 1024 // 任务清单 / 用量 / 选项只看尾部这么多字节
	claudeTodoMaxLine       = 1024 * 1024
	claudeTodoReadTimeout   = 2 * time.Second
	// claudeTodoLocateEvery —— 未定位时的重试节流（单位是 nativeTick）：transcript 首次落盘要等 claude 写第一条消息。
	claudeTodoLocateEvery = 24
)

var claudeTailLimits = nativeLimits{chunk: claudeTodoChunk, maxLine: claudeTodoMaxLine, timeout: claudeTodoReadTimeout}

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
	// panelFrom 之前的行只喂对话投影，不喂清单 / 用量 / 选项（它们只看尾窗）。
	panelFrom int64
	// catchingUp：正在补读挂上之前就已在文件里的历史，补完才推快照。
	catchingUp bool

	state   *claudeTodoState
	lastSig string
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

// run 是 tail 主循环：未定位时低频重试定位；已定位则每 tick 追增量、清单变化即发帧。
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
			t.drainAndEmit()
			return
		case <-hook:
			if t.path == "" && t.locate() {
				t.drainAndEmit()
			}
		case <-ticker.C:
			if t.path == "" {
				t.ticks++
				if t.ticks%claudeTodoLocateEvery != 1 {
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
			t.discard = true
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
			t.catchingUp = true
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
			t.sess.convCatchUp(false)
		}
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
	parent := t.sess.convStream.missingParent()
	if parent == "" {
		return
	}
	if t.convPrefix == 0 {
		t.sess.convStream.resolveParent(parent, nil, false)
		return
	}
	tail := nativeTail{path: t.path}
	var chain []convproj.ClaudeChainRecord
	for tail.offset < t.convPrefix {
		limits := claudeTailLimits
		limits.chunk = min(limits.chunk, t.convPrefix-tail.offset)
		chunk, ok, rewound := tail.readChunk(limits)
		if !ok || rewound || len(chunk) == 0 {
			return
		}
		tail.splitLines(chunk, convproj.MaxLineBytes, func(line []byte, _, end int64) {
			var record convproj.ClaudeChainRecord
			if json.Unmarshal(line, &record) == nil && record.UUID != "" && !record.Sidechain {
				record.End = end
				chain = append(chain, record)
			}
		}, nil)
	}
	source, found := t.sess.convProj.RememberClaudePrefix(parent, chain)
	t.sess.convStream.resolveParent(parent, source, found)
}

// readChunk 从 offset 读一段增量（有界 + fsCall 超时兜底）。文件被换掉（变短）则回卷重来，
// 对话投影整体重建，面板状态清空。
func (t *claudeTodoTailer) readChunk() ([]byte, bool) {
	chunk, ok, rewound := t.nativeTail.readChunk(claudeTailLimits)
	if rewound {
		t.childTails = nil
		t.modelProbed, t.modelProbes = nil, nil
		t.panelFrom = 0
		t.state = newClaudeTodoState()
		t.catchingUp = true
		if t.sess != nil {
			t.sess.convRebuild()
		}
		return nil, true
	}
	return chunk, ok
}

// feed 把一段增量拆行喂给解析器。半截行跨 chunk 缓冲；超长行进丢弃模式直到下个换行。
func (t *claudeTodoTailer) feed(chunk []byte) bool {
	changed := false
	defer func() {
		if t.sess != nil {
			t.sess.flushConvLines(false)
		}
	}()
	t.splitLines(chunk, claudeTodoMaxLine, func(line []byte, start, end int64) {
		if t.sess != nil {
			t.sess.queueConvLine(line, start, end)
		}
		if start < t.panelFrom {
			return
		}
		if t.sup != nil {
			if v, ok := claudeNativeUsage(line, t.sessionID, t.transcript, time.Time{}); ok {
				t.sup.emitNativeUsage(v)
			}
		}
		t.observeOptionsLine(line)
		changed = t.state.applyLine(line) || changed
	}, nil)
	return changed
}

// emit 在清单真变了时发一帧 todo.update（与 codex 面板同一 wire 契约，web 整张替换渲染）。
func (t *claudeTodoTailer) emit() {
	// 助手正文的末条同步给会话：claude 的完成钩子不带摘要，「一轮已完成」的正文取自这里。
	if t.sess != nil && t.state.lastAssistantText != "" {
		t.sess.lastAssistantText.Store(t.state.lastAssistantText)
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
