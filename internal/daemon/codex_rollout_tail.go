package daemon

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── codex rollout 增量 tail：会话级 goroutine，一份读取同时喂对话投影与面板 ──────────────────────
//
// 生命周期与会话绑定：spawnPTYSession（vendor==codex）起、Close/进程退出/daemon 关停即止。
// 读取核心是 nativeTail（与 Claude 共用）：每 tick 一次 stat（文件没长零读 IO），有界读增量。
// 每一整行先喂对话投影（internal/convproj），再按需喂计划 / 子智能体 / 用量 / 选项等面板消费者。
//
// 回滚（Esc Esc 回到某条消息）：Codex 会另起一个文件 rollout-<时间>-<线程>_<新编号>.jsonl，首行
// session_meta 带 history_base，写明沿用旧文件到哪个 ordinal 为止。读取器把「旧文件取到该处 + 新文件」
// 当作一条链整体重放：旧文件被撤回的那几条消息因此不会出现在对话里。

// codexTailLimits 是读取器的上界（行长常量与 Claude 共用，见 native_tail.go）。
var codexTailLimits = nativeLimits{chunk: codexPanelChunk, timeout: codexPanelReadTimeout}

// codexRolloverEvery 是检查「有没有回滚出新文件」的节拍（单位是 tick）。
const codexRolloverEvery = 8

// codexMaxChain 是一条回滚链最多跟几个文件（防坏数据无限递归）。
const codexMaxChain = 8

// codexPanelTailer 是单个 codex 会话的 rollout 旁路读取器。字段仅 run goroutine 单线程触碰。
type codexPanelTailer struct {
	usageTail *usageTranscriptTail
	sup       *ProcSupervisor
	sess      *ptySession
	sessionID string
	workspace string
	spawnedAt time.Time
	origin    string
	stop      chan struct{}
	finalize  chan struct{}
	done      chan struct{}
	// sealed 指向会话的 panelSealed：置位后 emit 一律丢弃迟到的面板帧。
	sealed *atomic.Bool

	nativeUsageID string
	nativeTail             // path = 当前正在读的 rollout（空 = 未定位）
	root          string   // 回滚链的第一个文件（按 native ID 或进程唯一 origin 精确绑定的主线程 rollout）
	chain         []string // 当前读取的整条回滚链（最后一个是 path）
	claimed       []string
	ticks         int
	lastLocate    int                 // 上一次尝试定位是第几个 tick（0 = 还没试过，第一个 tick 就试）
	rejected      map[string]struct{} // 定位时读过、确定不是本进程的 rollout
	// panelFrom 之前的行只喂对话投影，不喂计划 / 用量 / 选项（它们只看尾窗）。
	panelFrom int64
	// catchingUp：正在补读挂上之前就已在文件里的历史，补完才推快照。
	catchingUp    bool
	replayHistory bool // Only pre-existing/restored rollouts suppress native turn reports.
	syncPaused    bool
	syncBranch    string
	syncPausedAt  time.Time
	syncLastAtMs  int64
	syncStreak    int
	writerHandles map[string]string

	state           *codexPanelState
	lastTodosSig    string
	childTails      map[string]*codexSubtaskTail
	childCursor     int
	childScanCursor int

	// 从 Codex 会话索引识别终端里的 /rename。
	title codexTitleWatch
}

// locateEvery 是尝试定位 rollout 的间隔（tick 数）：新会话头两分钟密集，之后降频。
func (t *codexPanelTailer) locateEvery() int {
	if !t.spawnedAt.IsZero() && time.Since(t.spawnedAt) < codexPanelLocateEarly {
		return codexPanelLocateEarlyEvery
	}
	return codexPanelLocateEvery
}

// claimRolloutPath 在 supervisor 级注册表登记「path 归本会话 tail」。native ID / origin 本应唯一；
// 若上游产出重复或损坏身份，第二个认领者 fail closed，绝不让两个会话共享一个 rollout。
func (t *codexPanelTailer) claimRolloutPath(p string) bool {
	got, _ := t.sup.panelClaims.LoadOrStore(p, t.sessionID)
	return got == t.sessionID
}

// releaseRolloutPath 注销登记（tail 退出 / 切换路径时）。只释放自己占的。
func (t *codexPanelTailer) releaseRolloutPath(p string) {
	if p == "" {
		return
	}
	if got, ok := t.sup.panelClaims.Load(p); ok && got == t.sessionID {
		t.sup.panelClaims.Delete(p)
	}
}

// startCodexPanels 为 codex 真 TUI 会话装配 rollout 旁路（spawnPTYSession 按 vendor 调）。幂等。
func (s *ptySession) startCodexPanels(spawnedAt time.Time, origin string) {
	s.panelMu.Lock()
	defer s.panelMu.Unlock()
	if s.panelStop != nil {
		return
	}
	s.panelStop = make(chan struct{})
	s.panelFinalize = make(chan struct{}, 1)
	s.panelDone = make(chan struct{})
	go s.newCodexPanelTailer(spawnedAt, origin).run()
}

// newCodexPanelTailer 装配会话的 tailer（调用方已持 panelMu 并建好 stop/finalize/done 通道）。
func (s *ptySession) newCodexPanelTailer(spawnedAt time.Time, origin string) *codexPanelTailer {
	return &codexPanelTailer{
		sup:       s.sup,
		sess:      s,
		sessionID: s.sessionID,
		workspace: s.workspace,
		spawnedAt: spawnedAt,
		origin:    origin,
		stop:      s.panelStop,
		finalize:  s.panelFinalize,
		done:      s.panelDone,
		sealed:    &s.panelSealed,
		state:     newCodexPanelState(),
	}
}

// codexPanelFinalizeLimit 是等面板 tailer 收尾的上限：到点封板、不再等。
const codexPanelFinalizeLimit = 2 * time.Second

// finalizeCodexPanels 请求 tailer 立即做最后一次有界追读、把遗留 active 收束为 interrupted，并等它
// 完全退出。名字沿用 codex，但通道是会话级共用的：claude 的任务清单 tail（claude_todo_tail.go）挂的
// 是同一组 panelStop/panelFinalize/panelDone，同样由这里收尾。Run 必须在 session.done 入队前调用；channel join 构成 emit 与后续 causal watermark 间的
// happens-before。非 Codex 会话通道为空，直接返回。
// 等待有上限：到点置 panelSealed、关 panelStop，此后迟到的面板帧被丢弃，收尾不再被它挡住。
func (s *ptySession) finalizeCodexPanels() {
	s.panelMu.Lock()
	finalize, done := s.panelFinalize, s.panelDone
	if finalize != nil {
		select {
		case finalize <- struct{}{}:
		default:
		}
	}
	s.panelMu.Unlock()
	if done == nil {
		return
	}
	timer := time.NewTimer(codexPanelFinalizeLimit)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.panelSealed.Store(true)
		s.panelMu.Lock()
		if s.panelDone == done {
			if s.panelStop != nil {
				close(s.panelStop)
			}
			s.panelStop, s.panelFinalize, s.panelDone = nil, nil, nil
		}
		s.panelMu.Unlock()
		if s.sup != nil && s.sup.log != nil {
			s.sup.log.Warn("等待面板 tailer 收尾超时，封板不再等",
				zap.String("session", s.sessionID), zap.Duration("limit", codexPanelFinalizeLimit))
		}
		return
	}

	s.panelMu.Lock()
	if s.panelDone == done {
		s.panelStop = nil
		s.panelFinalize = nil
		s.panelDone = nil
	}
	s.panelMu.Unlock()
}

// sessionArchiveID 读会话当前 archiveID（Codex 原生 thread ID，由 origin 精确绑定后补进 sessMeta）。
func (p *ProcSupervisor) sessionArchiveID(sessionID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m, ok := p.sessMeta[sessionID]; ok {
		return m.archiveID
	}
	return ""
}

// run 是 tail 主循环：未定位时按低频尝试定位；已定位则每 tick 追增量、变化即发帧。
// 退出条件：显式 stop / daemon 关停（ctx）/ Run 在 Wait 后发来的 finalize。waitDone 仍是异常路径兜底；
// 所有进程退出路径都先 final scan，再 close(done) 供 Run join，禁止 ticker 尾帧越过 session.done。
func (t *codexPanelTailer) run() {
	ticker := time.NewTicker(codexPanelTick)
	if t.done != nil {
		// Register done first so LIFO defers close it last: finalizeCodexPanels really joins the
		// whole goroutine, including claim release and ticker cleanup, before session.done proceeds.
		defer close(t.done)
	}
	defer t.releaseAllClaims()
	defer ticker.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-t.finalize:
			t.finalDrainAndEmit()
			return
		case <-t.sup.ctx.Done():
			return
		case <-ticker.C:
		}
		t.ticks++
		if t.ticks == 1 || t.ticks%codexRolloverEvery == 0 {
			t.checkActiveRollout()
		}
		if t.syncPaused {
			continue
		}
		if t.path == "" {
			// 定位比 stat 贵（目录枚举），降频；codex 起 TUI + 首 turn 才写盘，晚到属常态。
			if t.lastLocate == 0 || t.ticks-t.lastLocate >= t.locateEvery() {
				t.lastLocate = t.ticks
				t.locate()
			}
			if t.path == "" {
				if t.sess.waitDone.Load() {
					t.finalDrainAndEmit()
					return
				}
				continue
			}
		}
		t.resync()
		t.drainAndEmit()
		if t.ticks%codexRolloverEvery == 0 {
			t.checkRollover()
		}
		if t.ticks%codexIndexCheckEvery == 0 {
			t.checkThreadName()
		}
		if t.sess.waitDone.Load() {
			t.finalDrainAndEmit()
			return
		}
	}
}

// finalDrainAndEmit 是父进程 Wait 完成后的同步收尾。若常规 ticker 尚未来得及定位 rollout，此处立即
// 定位；然后追到当前 EOF（每轮仍受 drainAndEmit 的 chunk 上界保护，至多 codexPanelFinalMaxPasses 轮），
// 最后把没有厂商终态证据的 active 项收束为 interrupted。rollout 此刻已随父进程关闭，不会继续增长。
func (t *codexPanelTailer) finalDrainAndEmit() {
	if t.syncPaused {
		return
	}
	if t.path == "" {
		t.locate()
	}
	if t.path != "" {
		t.checkRollover()
	}
	for pass := 0; t.path != "" && pass < codexPanelFinalMaxPasses; pass++ {
		before := t.offset
		t.drainAndEmit()
		if t.offset == before {
			break
		}
	}

}

// locateByArchiveID uses the persisted native ID on reconnect and validates the rollout filename,
// session_meta ID, main-thread marker, and workspace as one fail-closed identity.
func (t *codexPanelTailer) locateByArchiveID() string {
	id := t.sup.sessionArchiveID(t.sessionID)
	if id == "" {
		return ""
	}
	return codexRolloutPathForNativeID(id, t.workspace)
}

// locate binds by exact native ID on reconnect, otherwise by the unique origin injected into this
// Codex process. There is deliberately no cwd+time ownership fallback.
func (t *codexPanelTailer) locate() {
	p := t.locateByArchiveID()
	if p == "" && t.sup.sessionArchiveID(t.sessionID) == "" {
		if t.rejected == nil {
			t.rejected = map[string]struct{}{}
		}
		p = codexRolloutPathForOriginSkipping(t.spawnedAt, t.workspace, t.origin, t.rejected)
	}
	if p == "" {
		return
	}
	chain := codexRolloutChain(p, t.workspace, true)
	if !t.claimChain(chain) {
		return
	}
	t.root = p
	t.follow(chain, false)
}

// claimChain 登记整条链都归本会话；任何一个已被别的会话占着就全部放弃（宁可不读，不共读）。
func (t *codexPanelTailer) claimChain(chain []string) bool {
	for _, p := range chain {
		if !t.claimRolloutPath(p) {
			return false
		}
		t.claimed = append(t.claimed, p)
	}
	return true
}

func (t *codexPanelTailer) releaseAllClaims() {
	for _, p := range t.claimed {
		t.releaseRolloutPath(p)
	}
	t.claimed = nil
}

// checkRollover 看这个会话有没有回滚出新文件；有就整体重放。
func (t *codexPanelTailer) checkRollover() {
	// An authenticated native identity can change within the same PTY (resume).
	// The original process origin is immutable in the restored thread's metadata;
	// keep the Kite session ID and replay the exact selected thread before tailing.
	if id := t.sup.sessionArchiveID(t.sessionID); id != "" && id != codexRolloutIDFromFilename(t.root) {
		path := t.locateByArchiveID()
		t.releaseAllClaims()
		chain := []string(nil)
		if path != "" {
			chain = codexRolloutChain(path, t.workspace, true)
		}
		if len(chain) == 0 || !t.claimChain(chain) {
			// Never keep the previous thread's history, or fall back to a nearby
			// rollout, when the new exact identity cannot be read/claimed.
			t.releaseAllClaims()
			t.root, t.nativeTail, t.nativeUsageID = "", nativeTail{}, ""
			t.state = newCodexPanelState()
			if t.sess != nil {
				t.sess.convRebuild()
				t.sess.convSource("")
				t.sess.convReplayDone()
				t.sess.convCatchUp(false)
			}
			return
		}
		t.root = path
		t.title = codexTitleWatch{}
		t.follow(chain, true)
		return
	}
	if t.root == "" {
		return
	}
	chain := codexRolloutChain(t.root, t.workspace, false)
	if len(chain) < 2 || chain[len(chain)-1] == t.path {
		return
	}
	if !t.claimChain(chain) {
		return
	}
	t.drainAndEmit() // 旧文件尾部的面板态先收齐，再切走
	t.follow(chain, true)
}

// follow 把读取点切到链的最后一个文件。前面的文件各读到下一个文件沿用的位置为止，只喂投影与计划面板；
// 最后一个文件从头（或尾窗）接着读。rebuild=true 表示这是运行中的回滚：投影整体重建（换纪元）。
func (t *codexPanelTailer) follow(chain []string, rebuild bool) {
	// Process-unique origin proves that the first rollout belongs to this new
	// spawn. Its first task may already be in the file when the tail attaches;
	// that task is live and must announce running even while UI catch-up is muted.
	fresh := false
	if !rebuild && len(chain) == 1 && t.origin != "" {
		if meta, ok := readCodexRolloutMeta(chain[0]); ok {
			fresh = meta.Originator == t.origin
		}
	}
	t.replayHistory = !fresh
	if t.sess != nil {
		if rebuild {
			t.sess.convRebuild()
		} else {
			t.sess.convCatchUp(true)
			if t.sess.convProj != nil {
				t.sess.convProj.Replaying(t.replayHistory)
			}
		}
	}
	t.catchingUp = true
	if rebuild || len(chain) > 1 {
		t.state = newCodexPanelState()
	}
	for i := 0; i+1 < len(chain); i++ {
		next, _ := readCodexRolloutMeta(chain[i+1])
		t.replayPrefix(chain[i], next.BaseEndOrdinal)
	}
	if rebuild && t.sess != nil {
		t.sess.convRebuildSettled()
	}
	last := chain[len(chain)-1]
	t.chain = chain
	t.nativeTail = nativeTail{path: last}
	t.panelFrom = 0
	if meta, ok := readCodexRolloutMeta(last); ok {
		t.nativeUsageID = meta.ID
	}
	if t.sess != nil {
		t.sess.convSource(last)
	}
	if size, ok := t.size(codexPanelReadTimeout); ok {
		if t.sess != nil {
			t.sess.convStream.open(t.sess.convProj, !fresh && size > 0, size)
		}
		if size > convBootstrapTail {
			t.offset, t.align = size-convBootstrapTail, true
		}
		if size > codexPanelBootstrapTail {
			t.panelFrom = size - codexPanelBootstrapTail
			if t.panelFrom < t.offset {
				t.panelFrom = t.offset
			}
		}
	}
}

// resync 接上 relay 给的续读点。补录从头开始时，Seed 已清掉 follow 时重放过的前缀：按链重放一次，再读最后一个文件。
func (t *codexPanelTailer) resync() {
	if !t.sess.applyConvResync(&t.nativeTail) {
		return
	}
	t.catchingUp = true
	if t.offset == 0 && len(t.chain) > 1 {
		replayCodexChain(t.sess, t.chain, func() bool { return t.sup != nil && t.sup.ctx.Err() != nil })
	}
}

// replayCodexChain 把回滚链沿用的各个旧文件依次重放进对话投影（不碰面板），再把来源切回最后一个文件。
// 调用方先 Seed（只一次），再调它：前缀不会被之后的 Seed 清掉。stop 为真或某个前缀读不出时中途放弃，返回 false。
func replayCodexChain(native *ptySession, paths []string, stop func() bool) bool {
	chain := &codexPanelTailer{sess: native, state: newCodexPanelState()}
	for i, path := range paths[:len(paths)-1] {
		if stop() {
			return false
		}
		meta, ok := readCodexRolloutMeta(paths[i+1])
		if !ok {
			return false
		}
		native.convSource(path)
		if !chain.replayPrefix(path, meta.BaseEndOrdinal) {
			native.convSource(paths[len(paths)-1])
			return false
		}
	}
	native.convSource(paths[len(paths)-1])
	return true
}

// codexRollbackOffset 找旧文件里回滚点（第一条 ordinal ≥ endOrdinal 的行）的起点；endOrdinal 为 0 或找不到时是文件大小。
// 与读取器同一套拆行，超长行照样能读出 ordinal。整条读不出的行没有 ordinal，它可能就是回滚点：
// 最后一条 ordinal < endOrdinal 的行之后第一处丢弃的起点也是回滚点的候选，结果不越过它。
func codexRollbackOffset(path string, endOrdinal int64) (int64, bool) {
	nt := nativeTail{path: path}
	size, ok := nt.size(codexPanelReadTimeout)
	if !ok || endOrdinal <= 0 {
		return size, ok
	}
	found, dropped := int64(-1), int64(-1)
	sink := nativeSink{
		line: func(l nativeLine) {
			if found >= 0 {
				return
			}
			switch ord, ok := rolloutOrdinal(l.Data); {
			case ok && ord >= endOrdinal:
				found = l.Start
			case ok:
				dropped = -1 // 这一行还在回滚点之前，它前面的丢弃不是回滚点
			}
		},
		drop: func(d nativeDrop) {
			if found < 0 && dropped < 0 {
				dropped = d.Start
			}
		},
	}
	for found < 0 && nt.offset < size {
		chunk, ok, rewound := nt.readChunk(codexTailLimits)
		if !ok || rewound || len(chunk) == 0 {
			return 0, false
		}
		nt.splitLines(chunk, sink)
	}
	if dropped >= 0 && (found < 0 || dropped < found) {
		return dropped, true
	}
	if found < 0 {
		return size, true
	}
	return found, true
}

// replayPrefix 读一个被回滚链沿用的旧文件：只取回滚点之前、ordinal < endOrdinal 的部分（0 = 取全部）。
// 读取窗口以回滚点为终点往前 convBootstrapTail，不以文件末尾为准：回滚点之后的内容本来就不重放。
// 找不到回滚点或读失败时返回 false，并把这份记录标为不完整；不退回从头整份重放。
func (t *codexPanelTailer) replayPrefix(path string, endOrdinal int64) bool {
	end, ok := codexRollbackOffset(path, endOrdinal)
	if !ok {
		t.prefixUnreadable(path)
		return false
	}
	nt := nativeTail{path: path}
	if end > convBootstrapTail {
		nt.offset, nt.align = end-convBootstrapTail, true
	}
	done := false
	for !done {
		chunk, ok, rewound := nt.readChunk(codexTailLimits)
		if !ok || rewound {
			t.prefixUnreadable(path)
			return false
		}
		if len(chunk) == 0 {
			break
		}
		nt.splitLines(chunk, nativeSink{line: func(l nativeLine) {
			if done {
				return
			}
			if l.Start >= end {
				done = true
				return
			}
			line := l.Data
			if endOrdinal > 0 {
				if ord, ok := rolloutOrdinal(line); ok && ord >= endOrdinal {
					done = true
					return
				}
			}
			if t.sess != nil {
				t.sess.queueConvLine(l)
			}
			t.state.applyLine(line)
		}, drop: func(d nativeDrop) {
			if done {
				return
			}
			t.sess.convDropped(d)
			done = d.Start >= end // 定位时被当作回滚点的那一行：记下后停
		}})
		if t.sess != nil {
			t.sess.flushConvLines(true) // 旧链是历史，一块投完，不暂缓
		}
	}
	return true
}

// prefixUnreadable 记下沿用的旧文件没能读全：这份记录的 End 不再报完整。
func (t *codexPanelTailer) prefixUnreadable(path string) {
	if t.sess != nil {
		t.sess.convStream.markIncomplete(path, "")
	}
}

// rolloutOrdinal 取一行记录的 ordinal（行首附近的顶层字段，不解析整行）。
func rolloutOrdinal(line []byte) (int64, bool) {
	head := line
	if len(head) > 256 {
		head = head[:256]
	}
	i := bytes.Index(head, []byte(`"ordinal"`))
	if i < 0 {
		return 0, false
	}
	rest := bytes.TrimLeft(head[i+len(`"ordinal"`):], ": ")
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	v, err := strconv.ParseInt(string(rest[:n]), 10, 64)
	return v, err == nil
}

// 回滚新建的文件：rollout-<时间>-<线程>_<新编号>.jsonl。
var codexForkRe = regexp.MustCompile(`^rollout-(\d{4}-\d\d-\d\dT\d\d-\d\d-\d\d)-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})_[0-9a-f-]{36}\.jsonl$`)

// codexRolloutChain 返回回滚链：[0] 是原文件，其后是同一线程回滚出的新文件（按创建时间先后）。
// wide=false 只看原文件所在日期目录和今天的目录（运行中检测够用，且便宜）；wide=true 扫整棵 sessions 树。
// 新文件必须是同一线程、同一工作目录，且 history_base 指回本线程，缺一个就不认。
func codexRolloutChain(original, workspace string, wide bool) []string {
	chain := []string{original}
	id := codexRolloutIDFromFilename(original)
	dir := codexSessionsDir()
	if id == "" || dir == "" {
		return chain
	}
	var cands []string
	if wide {
		cands, _ = fsCall(codexPanelReadTimeout, func() ([]string, error) {
			return filepath.Glob(filepath.Join(dir, "*", "*", "*", "rollout-*-"+id+"_*.jsonl"))
		})
	} else {
		now := timeNow()
		dirs := []string{filepath.Dir(original), filepath.Join(dir, now.Format("2006"), now.Format("01"), now.Format("02"))}
		if dirs[0] == dirs[1] {
			dirs = dirs[:1]
		}
		for _, d := range dirs {
			ents, err := fsCall(codexPanelReadTimeout, func() ([]os.DirEntry, error) { return os.ReadDir(d) })
			if err != nil {
				continue
			}
			for _, e := range ents {
				if m := codexForkRe.FindStringSubmatch(e.Name()); m != nil && m[2] == id {
					cands = append(cands, filepath.Join(d, e.Name()))
				}
			}
		}
	}
	sort.Strings(cands) // 文件名以 ISO 时间开头，字典序即先后
	origName := filepath.Base(original)
	for _, c := range cands {
		name := filepath.Base(c)
		m := codexForkRe.FindStringSubmatch(name)
		if m == nil || m[2] != id || name <= origName || len(chain) >= codexMaxChain {
			continue
		}
		meta, ok := readCodexRolloutMeta(c)
		if !ok || meta.ID != id || meta.BaseThreadID != id || meta.ParentThreadID != "" || !sameWorkspacePath(meta.Cwd, workspace) {
			continue
		}
		chain = append(chain, c)
	}
	return chain
}

// drainAndEmit 追读增量（每 tick 至多 codexPanelMaxChunks 段，没追完下 tick 续）并在面板态变化时发帧。
func (t *codexPanelTailer) drainAndEmit() {
	t.drainUsageLedger()
	if t.sess != nil {
		t.sess.flushConvLines(false) // 暂缓着的行每个 tick 重试一次
	}
	todoCh, subCh := false, false
	reachedEnd := false
	chunksRead := 0
	for i := 0; i < codexPanelMaxChunks; i++ {
		chunk, ok := t.readChunk()
		if !ok || len(chunk) == 0 {
			reachedEnd = ok
			break
		}
		chunksRead++
		tc, sc := t.feed(chunk)
		todoCh, subCh = todoCh || tc, subCh || sc
		if len(chunk) < codexPanelChunk {
			reachedEnd = true // 已读到当前文件尾
			break
		}
	}
	t.drainSubtasks(codexPanelMaxChunks - chunksRead)
	if reachedEnd && t.catchingUp {
		t.catchingUp = false
		if t.sess != nil {
			if t.replayHistory {
				t.sess.finishCodexReplay()
			}
			t.sess.convReplayDone()
			t.sess.convCatchUp(false)
		}
	}
	if todoCh || subCh {
		t.emit(todoCh, subCh)
	}
}

// readChunk 从 offset 读一段增量。文件被换掉（变短）则回卷重来，对话投影整体重建，面板状态清空。
func (t *codexPanelTailer) readChunk() ([]byte, bool) {
	chunk, ok, rewound := t.nativeTail.readChunk(codexTailLimits)
	if rewound {
		t.childTails = nil
		t.panelFrom = 0
		t.state = newCodexPanelState()
		t.catchingUp = true
		if t.sess != nil {
			t.sess.convRebuild()
			t.sess.convReplayDone()
		}
		return nil, true
	}
	return chunk, ok
}

// feed 把一段增量拆成整行，先喂对话投影，再喂面板消费者，返回两侧面板态是否变化。
func (t *codexPanelTailer) feed(chunk []byte) (todoChanged, subChanged bool) {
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
		if t.sess != nil {
			t.sess.observeCodexTurnEnd(line)
		}
		tc, sc := t.state.applyLine(line)
		t.observeOptionsLine(line)
		if t.sup != nil {
			if v, ok := codexNativeUsage(line, t.sessionID, t.nativeUsageID); ok {
				t.sup.emitNativeUsage(v)
			}
			// 上下文用量：每一轮的 token_count 都有，有变化才上报。
			if used, window, ok := codexTokenCount(line); ok {
				t.sup.reportContextUsage(t.sessionID, used, window)
			}
		}
		todoChanged, subChanged = todoChanged || tc, subChanged || sc
	}, drop: t.sess.convDropped})
	return todoChanged, subChanged
}

// emit 把面板态透出（同 TodoUpdate 全量替换语义）。两层去重分工：入参 flags=「本轮哪侧可能变了」
// （applyLine 粗判，省掉没动那侧的序列化），签名比对=「内容真变了才发」（挡重复同内容 update_plan 行）。
// 会话收尾等面板超时后已封板：置位之后一律丢弃，终态不会被迟到的面板帧复活。
func (t *codexPanelTailer) emit(todoChanged, _ bool) {
	if t.sealed != nil && t.sealed.Load() {
		return
	}
	if todoChanged && len(t.state.todos) > 0 {
		todos := t.state.todos
		if sig := panelSig(todos); sig != t.lastTodosSig {
			if f, e := wire.NewFrame(wire.TypeTodoUpdate, wire.TodoUpdate{SessionID: t.sessionID, Todos: todos}); e == nil {
				t.sup.emit(f)
				t.lastTodosSig = sig
			}
		}
	}

}

// panelSig 序列化签名（发帧去重比对用）。
func panelSig(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// checkThreadName 看 Codex 会话索引里本线程有没有新的用户起名（/rename）。第一次读到的只作基线不上报：
// 恢复 / daemon 重连时索引里的旧名字，relay 那边早已有（或已被用户在网页上改过），不能拿旧名覆盖。
func (t *codexPanelTailer) checkThreadName() {
	threadID := codexRolloutIDFromFilename(t.path)
	if threadID == "" {
		return
	}
	first := t.title.indexPath == ""
	name, changed := t.title.checkIndex(threadID)
	if changed && !first {
		t.sess.markCodexUserNamed()
		t.sess.emitCodexTitle(name, true)
	}
}

// observeCodexTurnEnd 只从 rollout 读自动复核失败的那两种模型信号；轮末结局（含模型错误）
// 由协议的 turn/completed 给出（codex_thread_state.go reportTurnEnd）。
func (s *ptySession) observeCodexTurnEnd(line []byte) {
	if s.sup == nil {
		return
	}
	var row struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type string `json:"type"`
			Item struct {
				Type, Status string
				Error        struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"item"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &row) != nil || row.Type != "event_msg" {
		return
	}
	if row.Payload.Type != "item_completed" || row.Payload.Item.Type != "McpToolCall" || row.Payload.Item.Status != "failed" {
		return
	}
	msg := row.Payload.Item.Error.Message
	signal := ""
	if strings.HasPrefix(msg, "Automatic approval review failed: Selected model is at capacity") {
		signal = wire.ModelSignalReviewCapacity
	}
	if strings.HasPrefix(msg, "The automatic permission approval review did not finish before its deadline") {
		signal = wire.ModelSignalReviewDeadline
	}
	if signal == "" {
		return
	}
	at := row.Timestamp
	if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
		return
	}
	if f, err := wire.NewFrame(wire.TypeSessionModelSignal, wire.SessionModelSignal{SessionID: s.sessionID, Vendor: "codex", Signal: signal, At: at}); err == nil {
		s.sup.emitTerminal(f)
	}
}
