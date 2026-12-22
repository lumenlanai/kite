package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// watch.go —— 云鸢托管观察（电脑端）。
//
// 成员把命令交给云鸢，在它自己的电脑上代跑，结束时叫醒它；relay 只落库和转发，从不执行。
// 本文件是平台无关的部分：准入、状态机、尾部缓冲、分步与检查点、暂停、进度、结局上报。
// 进程怎么起、怎么随 daemon 一起退出（垫片 / Job Object）在 watch_other.go 与 watch_windows.go。
//
// 锁：watchManager.mu 与 watchRun.mu 都是叶子锁——不做 IO、不调 beginRemoteWork、互不嵌套。

// 这些变量只给单测缩短时限用，生产路径恒为默认值。
var (
	watchDrainLimit    = time.Duration(wire.WatchDrainMaxSeconds) * time.Second
	watchPauseLimit    = time.Duration(wire.WatchPauseMaxSeconds) * time.Second
	watchProgressEvery = 5 * time.Second
	watchProgressGap   = time.Duration(wire.WatchProgressMinInterval) * time.Second
	watchResendEvery   = 30 * time.Second
	watchReapWait      = 10 * time.Second
	watchExecutable    = os.Executable
	watchReap          = watchReapStale
)

// watchFrameMaxBytes 与 relay 的 watchFrameMaxLen（internal/relay/watch_frames.go）同值：
// 终态帧编码后的载荷超过它会被 relay 整帧丢弃，所以 daemon 自己先按编码后体积裁剪尾部。
const watchFrameMaxBytes = 192 << 10

// watchSpawn 是起一个观察子进程所需的全部输入（平台实现各自翻译）。
type watchSpawn struct {
	argv    []string
	cmdLine string // 仅 Windows 的 cmd 用：整条命令行
	dir     string
	env     []string
	out     io.Writer // stdout 与 stderr 共用同一个写入者
}

// watchStripPrefixes / watchStripNames 是观察子进程环境里要剥掉的变量：会话级注入的凭据与云鸢自己的口子。
var (
	watchStripPrefixes = []string{"KITE_", "DEERLIGHT_", "LUMENLAN_"}
	watchStripNames    = []string{"OPENCODE_CONFIG_CONTENT", "MCP_TIMEOUT", "MCP_TOOL_TIMEOUT", "CODEX_INTERNAL_ORIGINATOR_OVERRIDE", "DEEPSEEK_API_KEY"}
	watchFixedEnvNames = []string{"CI", "TERM", "NO_COLOR", "KITE_WATCH_ID", "KITE_WATCH_PROGRESS_FILE"}
)

// watchChildEnv 由 daemon 自身环境按表剥离后再加固定项构造；不带入会话级的任何东西。
func watchChildEnv(base []string, goos, watchID, progressFile string) []string {
	fold := func(s string) string {
		if goos == "windows" {
			return strings.ToUpper(s)
		}
		return s
	}
	out := make([]string, 0, len(base)+5)
	for _, kv := range base {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 { // Windows 的 "=C:=C:\" 之类特殊项原样保留
			out = append(out, kv)
			continue
		}
		key := fold(kv[:idx])
		drop := slices.ContainsFunc(watchStripPrefixes, func(p string) bool { return strings.HasPrefix(key, p) }) ||
			slices.ContainsFunc(watchStripNames, func(n string) bool { return key == fold(n) }) ||
			slices.ContainsFunc(watchFixedEnvNames, func(n string) bool { return key == fold(n) })
		if !drop {
			out = append(out, kv)
		}
	}
	return append(out, "CI=1", "TERM=dumb", "NO_COLOR=1", "KITE_WATCH_ID="+watchID, "KITE_WATCH_PROGRESS_FILE="+progressFile)
}

// ── shell 解析 ──────────────────────────────────────────────

const watchPwshUTF8 = "[Console]::OutputEncoding=[Text.UTF8Encoding]::new(); "

// watchShellPlan 是一个 shell 解析出的执行形态。flavor ∈ posix / pwsh / cmd。
type watchShellPlan struct{ bin, flavor, flag string }

// watchResolveShell 解析 shell；找不到返回错误（回 shell_unavailable）。
func watchResolveShell(goos, shell string, lookPath func(string) (string, error), login func() string) (watchShellPlan, error) {
	shell = strings.TrimSpace(shell)
	find := func(name, flavor, flag string) (watchShellPlan, error) {
		bin, err := lookPath(name)
		if err != nil {
			return watchShellPlan{}, fmt.Errorf("shell %s is not available", name)
		}
		return watchShellPlan{bin: bin, flavor: flavor, flag: flag}, nil
	}
	switch shell {
	case "", "auto":
		if goos == "windows" {
			if p, err := find("pwsh", "pwsh", ""); err == nil {
				return p, nil
			}
			return find("powershell", "pwsh", "")
		}
		bin := login()
		base := strings.ToLower(filepath.Base(bin))
		flag := "-lc"
		if base == "sh" || base == "dash" || base == "csh" || base == "tcsh" {
			flag = "-c"
		}
		return watchShellPlan{bin: bin, flavor: "posix", flag: flag}, nil
	case "bash", "zsh":
		return find(shell, "posix", "-lc")
	case "sh":
		return find(shell, "posix", "-c")
	case "pwsh", "powershell":
		return find(shell, "pwsh", "")
	case "cmd":
		if goos != "windows" {
			return watchShellPlan{}, errors.New("cmd is only available on Windows")
		}
		return find("cmd", "cmd", "")
	}
	return watchShellPlan{}, fmt.Errorf("unknown shell %q", shell)
}

// watchShellArgv 拼出 argv 与（cmd 用的）整条命令行。command 与 file 二选一。
func watchShellArgv(p watchShellPlan, command, file string) (argv []string, cmdLine string) {
	switch p.flavor {
	case "pwsh":
		if file != "" {
			return []string{p.bin, "-NoProfile", "-NonInteractive", "-File", file}, ""
		}
		return []string{p.bin, "-NoProfile", "-NonInteractive", "-Command", watchPwshUTF8 + command}, ""
	case "cmd":
		if file != "" {
			return []string{p.bin, "/d", "/s", "/c", `"` + file + `"`}, `"` + p.bin + `" /d /s /c ""` + file + `""`
		}
		command = "chcp 65001>nul & " + command
		return []string{p.bin, "/d", "/s", "/c", command}, `"` + p.bin + `" /d /s /c "` + command + `"`
	}
	if file != "" {
		return []string{p.bin, file}, ""
	}
	return []string{p.bin, p.flag, command}, ""
}

// watchAvailableShells 是 hello 里上报的本机可用 shell 名单。
func watchAvailableShells(goos string, lookPath func(string) (string, error)) []string {
	out := []string{"auto"}
	names := []string{"bash", "sh", "zsh", "pwsh", "powershell"}
	if goos == "windows" {
		names = []string{"pwsh", "powershell", "cmd", "bash"}
	}
	for _, name := range names {
		if name == "cmd" {
			out = append(out, name)
		} else if _, err := lookPath(name); err == nil {
			out = append(out, name)
		}
	}
	return out
}

// ── 尾部缓冲与完整日志 ──────────────────────────────────────

// watchTail 是 stdout 与 stderr 共用的环形尾部缓冲：按字节写进同一个缓冲、保留末尾没有换行的那一行。
// Windows 先把 \r\n 转成 \n。可选地把原样输出写进 logPath，上限 64 MiB，超出追加一行截断标记。
type watchTail struct {
	mu           sync.Mutex
	buf          []byte
	total        int64
	crlf         bool
	pendingCR    bool
	log          *os.File
	logBytes     int64
	logTruncated bool
}

func (t *watchTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.log != nil && !t.logTruncated {
		room := wire.WatchLogMaxBytes - t.logBytes
		if int64(len(p)) <= room {
			_, _ = t.log.Write(p)
			t.logBytes += int64(len(p))
		} else {
			_, _ = t.log.Write(p[:room])
			_, _ = t.log.WriteString("\n[kite: output exceeded 64 MiB; logging stopped]\n")
			t.logBytes += room
			t.logTruncated = true
		}
	}
	data := p
	if t.crlf {
		data = t.normalize(p)
	}
	t.total += int64(len(data))
	t.buf = append(t.buf, data...)
	if len(t.buf) > 2*wire.WatchTailMaxBytes {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-wire.WatchTailMaxBytes:]...)
	}
	return len(p), nil
}

func (t *watchTail) normalize(p []byte) []byte {
	out := make([]byte, 0, len(p)+1)
	if t.pendingCR {
		t.pendingCR = false
		if len(p) == 0 || p[0] != '\n' {
			out = append(out, '\r')
		}
	}
	for i := 0; i < len(p); i++ {
		if p[i] != '\r' {
			out = append(out, p[i])
			continue
		}
		switch {
		case i+1 >= len(p):
			t.pendingCR = true
		case p[i+1] != '\n':
			out = append(out, '\r')
		}
	}
	return out
}

// last 取最后 max 字节（从完整的字符开始）；truncated 表示前面还有被丢掉的内容。
func (t *watchTail) last(max int) (text string, truncated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.buf
	if len(b) > max {
		b = b[len(b)-max:]
	}
	truncated = t.total > int64(len(b))
	if truncated {
		for len(b) > 0 && !utf8.RuneStart(b[0]) {
			b = b[1:]
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD"), truncated
}

func (t *watchTail) closeLog() (truncated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.log != nil {
		_ = t.log.Close()
		t.log = nil
	}
	return t.logTruncated
}

// ── 会话信息（准入时复核）──────────────────────────────────

// watchSession 取存活会话在 daemon 这一侧的运行号、启动目录、厂商与实际权限档。
func (p *ProcSupervisor) watchSession(sessionID string) (runID, workspace, vendor string, mode wire.PermissionMode, ok bool) {
	if p == nil {
		return "", "", "", "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	meta, found := p.sessMeta[sessionID]
	if !found {
		return "", "", "", "", false
	}
	return meta.lifecycleRunID, meta.workspace, meta.vendor, meta.permissionMode, true
}

// watchAllowedRoots：会话启动目录，以及同级的 <启动目录>-artifacts（存在才算）。
func watchAllowedRoots(workspace string) []string {
	root, err := canonicalWorkspacePath(workspace)
	if err != nil {
		return nil
	}
	roots := []string{root}
	if art, err := canonicalWorkspacePath(root + "-artifacts"); err == nil {
		roots = append(roots, art)
	}
	return roots
}

func watchWithinRoots(roots []string, path string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return canonicalPathContained(root, path) })
}

// ── 管理器 ───────────────────────────────────────────────────

type watchManager struct {
	l       *RelayLink
	journal *watchJournal
	// sendFn 是单测接缝：非 nil 时帧交给它，不看连接能力。
	sendFn func(wire.Frame) bool

	mu       sync.Mutex
	runs     map[string]*watchRun
	gateAt   time.Time
	loopOnce sync.Once
}

// watches 返回本链接的观察管理器（建链接时就由独立协程取一次：加载本机日志并收割上次 daemon 留下的残余进程，不等连上 relay）。
func (l *RelayLink) watches() *watchManager {
	if m := l.watchMgr.Load(); m != nil {
		return m
	}
	m := &watchManager{l: l, runs: map[string]*watchRun{}, journal: openWatchJournal(l.log)}
	if !l.watchMgr.CompareAndSwap(nil, m) {
		return l.watchMgr.Load()
	}
	if procs := m.journal.takeProcs(); len(procs) > 0 {
		go watchReap(procs, l.log) // 收割要碰系统进程表：放独立协程，分发协程不等它
	}
	return m
}

// watchShells 是 hello 里的 WatchShells。
func (l *RelayLink) watchShells() []string {
	return watchAvailableShells(runtime.GOOS, exec.LookPath)
}

func (m *watchManager) send(typ wire.Type, payload any) bool {
	f, err := wire.NewFrame(typ, payload)
	if err != nil {
		return false
	}
	if m.sendFn != nil {
		return m.sendFn(f)
	}
	if !m.l.watchListCap.Load() {
		return false
	}
	m.l.emit(f)
	return true
}

// watchStart 是 watch.start 的入口：准入（同步拒绝都回 failed + notExecuted）后起一个 goroutine 去跑。
func (m *watchManager) handleStart(st wire.WatchStart) {
	if !wire.ValidWatchID(st.WatchID) || st.RunID == "" || st.SessionID == "" {
		m.l.log.Warn("丢弃格式不对的 watch.start", zap.String("watchId", st.WatchID))
		return
	}
	m.mu.Lock()
	_, running := m.runs[st.WatchID]
	m.mu.Unlock()
	if running {
		return // 重复下发：已经在跑
	}
	if f, ok := m.journal.result(st.WatchID); ok {
		m.send(wire.TypeWatchState, f) // 结局还没被确认，原样再发
		return
	}
	run, rej := m.admit(st)
	if rej != "" {
		m.publish(wire.WatchStateFrame{WatchID: st.WatchID, RunID: st.RunID, Seq: 1, State: wire.WatchFailed, Reason: rej, NotExecuted: true, EndedAt: time.Now().UnixMilli()})
		return
	}
	go run.run()
}

// admit 做全部本机复核；返回非空 reason 表示确未执行。
func (m *watchManager) admit(st wire.WatchStart) (*watchRun, string) {
	l := m.l
	if time.Now().UnixMilli() > st.NotAfter {
		return nil, wire.WatchReasonStartExpired
	}
	if l.cfg == nil || !l.cfg.AllowShell || l.cfg.ContainerMode {
		return nil, wire.WatchReasonPermissionChanged
	}
	runID, workspace, vendor, mode, ok := l.sup.watchSession(st.SessionID)
	if !ok || runID == "" || runID != st.RunID {
		return nil, wire.WatchReasonRunChanged
	}
	row, _ := rowFor(wire.VendorOf(vendor))
	if wire.WatchBlockedByPermissionKind(agentPermissionModeInfo(wire.VendorOf(vendor), row, []string{string(mode)})[0].Kind) {
		return nil, wire.WatchReasonPermissionChanged
	}
	plan, reason := watchBuildPlan(st, workspace)
	if reason != "" {
		return nil, reason
	}
	plan.env = watchChildEnv(os.Environ(), runtime.GOOS, st.WatchID, plan.progressFile)

	m.mu.Lock()
	if len(m.runs) >= wire.WatchMaxPerMachine {
		m.mu.Unlock()
		return nil, wire.WatchReasonMachineWatchLimit
	}
	run := &watchRun{m: m, start: st, plan: plan, cancelCh: make(chan struct{}), resumeSig: make(chan struct{}, 1), changed: make(chan struct{}, 1), state: wire.WatchStarting}
	m.runs[st.WatchID] = run
	if !m.gateAt.IsZero() {
		run.drainAt = m.gateAt.Add(watchDrainLimit)
	}
	m.mu.Unlock()

	workID, workCtx := l.beginRemoteWork(wire.RemoteWorkShellSummary)
	if workID == "" {
		m.mu.Lock()
		delete(m.runs, st.WatchID)
		m.mu.Unlock()
		return nil, wire.WatchReasonDaemonRestarting
	}
	run.workID, run.ctx = workID, workCtx
	return run, ""
}

// watchPlan 是准入时解析好的执行计划。
type watchPlan struct {
	dir, logPath, progressFile string
	steps                      []watchStepPlan
	env                        []string
}

type watchStepPlan struct {
	label, onSuccess, onFailure string
	argv                        []string
	cmdLine                     string
	timeout                     time.Duration
}

func watchBuildPlan(st wire.WatchStart, workspace string) (watchPlan, string) {
	var plan watchPlan
	roots := watchAllowedRoots(workspace)
	dir := strings.TrimSpace(st.Workdir)
	if dir == "" {
		dir = workspace
	}
	if st.WorkspacePolicy == nil || len(roots) == 0 {
		return plan, wire.WatchReasonWorkdirOutside
	}
	canonical, err := canonicalWorkspaceWithinPolicy(dir, st.WorkspacePolicy)
	if err != nil || !watchWithinRoots(roots, canonical) {
		return plan, wire.WatchReasonWorkdirOutside
	}
	plan.dir = canonical
	if st.LogPath != "" {
		path, err := watchResolveLogPath(st.LogPath, canonical, roots)
		if err != nil {
			return plan, wire.WatchReasonWorkdirOutside
		}
		plan.logPath = path
	}
	specs := st.Steps
	if len(specs) == 0 {
		if strings.TrimSpace(st.Command) == "" || len(st.Command) > wire.WatchMaxCommandBytes {
			return plan, wire.WatchReasonSpawnFailed
		}
		specs = []wire.WatchStepSpec{{Label: "", Command: st.Command, OnSuccess: wire.WatchOnSuccessContinue, OnFailure: wire.WatchOnFailureStop}}
	} else if st.Command != "" || len(specs) > wire.WatchMaxSteps {
		return plan, wire.WatchReasonSpawnFailed
	}
	checkpoints := 0
	for _, spec := range specs {
		if (spec.Command == "") == (spec.File == "") || len(spec.Command) > wire.WatchMaxCommandBytes {
			return plan, wire.WatchReasonSpawnFailed
		}
		if spec.OnSuccess == wire.WatchOnSuccessNotify || spec.OnSuccess == wire.WatchOnSuccessPause {
			checkpoints++
		}
		shell := spec.Shell
		if shell == "" {
			shell = st.Shell
		}
		if !wire.ValidWatchShell(shell) && shell != "" {
			return plan, wire.WatchReasonShellUnavailable
		}
		sp, err := watchResolveShell(runtime.GOOS, shell, exec.LookPath, loginShellBin)
		if err != nil {
			return plan, wire.WatchReasonShellUnavailable
		}
		file := ""
		if spec.File != "" {
			file, err = watchResolveFile(spec.File, canonical, roots)
			if err != nil {
				return plan, wire.WatchReasonWorkdirOutside
			}
		}
		step := watchStepPlan{label: spec.Label, onSuccess: spec.OnSuccess, onFailure: spec.OnFailure, timeout: time.Duration(spec.TimeoutMs) * time.Millisecond}
		step.argv, step.cmdLine = watchShellArgv(sp, spec.Command, file)
		plan.steps = append(plan.steps, step)
	}
	if checkpoints > wire.WatchMaxCheckpoints {
		return plan, wire.WatchReasonSpawnFailed
	}
	plan.progressFile = filepath.Join(filepath.Dir(daemonConfPath()), "watches", st.WatchID, "progress")
	return plan, ""
}

func watchResolveFile(file, dir string, roots []string) (string, error) {
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(file))
	if err != nil || !watchWithinRoots(roots, real) {
		return "", errors.New("script file is outside the session directory")
	}
	return real, nil
}

// watchResolveLogPath：目录必须已存在且在会话目录内；目标存在时必须是普通文件（符号链接一律拒绝）。
func watchResolveLogPath(path, dir string, roots []string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	path = filepath.Clean(path)
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil || !watchWithinRoots(roots, parent) {
		return "", errors.New("log path is outside the session directory")
	}
	final := filepath.Join(parent, filepath.Base(path))
	if info, err := os.Lstat(final); err == nil && !info.Mode().IsRegular() {
		return "", errors.New("log path is not a regular file")
	}
	return final, nil
}

// gateClosed / gateOpened 跟随重启关门：关门后每条观察的截止时刻改为 min(原截止, 关门时刻 + 10 分钟)。
func (m *watchManager) gateClosed(at time.Time) {
	m.mu.Lock()
	m.gateAt = at
	runs := make([]*watchRun, 0, len(m.runs))
	for _, r := range m.runs {
		runs = append(runs, r)
	}
	m.mu.Unlock()
	for _, r := range runs {
		r.setDrain(at.Add(watchDrainLimit))
	}
}

func (m *watchManager) gateOpened() {
	m.mu.Lock()
	m.gateAt = time.Time{}
	runs := make([]*watchRun, 0, len(m.runs))
	for _, r := range m.runs {
		runs = append(runs, r)
	}
	m.mu.Unlock()
	for _, r := range runs {
		r.setDrain(time.Time{})
	}
}

func (m *watchManager) handleCancel(c wire.WatchCancel) {
	m.mu.Lock()
	r := m.runs[c.WatchID]
	m.mu.Unlock()
	if r != nil {
		r.cancel(c.Reason)
	}
}

func (m *watchManager) handleResume(c wire.WatchResume) {
	m.mu.Lock()
	r := m.runs[c.WatchID]
	m.mu.Unlock()
	if r != nil {
		r.resume(c.K)
	}
}

func (m *watchManager) handleAck(a wire.WatchAck) { m.journal.ack(a.WatchID, a.Seq) }

// publish 先把结局记进本机日志（没确认前一直重发）并同步落盘，再发出去。
// 落盘的那份先过 redact：本机日志里不留明文密钥；relay 收到后仍会自己再打码一遍。
func (m *watchManager) publish(f wire.WatchStateFrame) {
	saved := f
	saved.Tail = redact.String(f.Tail)
	saved.TailBytes = len(saved.Tail)
	m.journal.addResult(saved)
	m.journal.flush()
	m.send(wire.TypeWatchState, f)
	m.loopOnce.Do(func() { go m.resendLoop() })
}

func (m *watchManager) resendLoop() {
	tick := time.NewTicker(watchResendEvery)
	defer tick.Stop()
	var done <-chan struct{}
	if m.l.ctx != nil {
		done = m.l.ctx.Done()
	}
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			m.resendPending()
		}
	}
}

func (m *watchManager) resendPending() {
	for _, f := range m.journal.results() {
		m.send(wire.TypeWatchState, f)
	}
}

// onConnected：relay 在 hello.ack 里声明了 session.watchlist.v1 之后，先报快照（只带编号和状态），再补报没确认的结局。
func (m *watchManager) onConnected() {
	m.send(wire.TypeWatchSnapshot, m.snapshot())
	m.resendPending()
	for _, f := range m.pausedSteps() { // 停在检查点的观察：把最新一条暂停帧再报一次（每条观察至多一帧）
		m.send(wire.TypeWatchStep, f)
	}
	m.loopOnce.Do(func() { go m.resendLoop() })
}

func (m *watchManager) liveRuns() []*watchRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	runs := make([]*watchRun, 0, len(m.runs))
	for _, r := range m.runs {
		runs = append(runs, r)
	}
	return runs
}

func (m *watchManager) pausedSteps() []wire.WatchStepFrame {
	var out []wire.WatchStepFrame
	for _, r := range m.liveRuns() {
		r.mu.Lock()
		if r.pauseStep != nil {
			out = append(out, *r.pauseStep)
		}
		r.mu.Unlock()
	}
	return out
}

func (m *watchManager) snapshot() wire.WatchSnapshot {
	snap := wire.WatchSnapshot{BootID: m.l.bootID, Items: []wire.WatchSnapshotItem{}}
	m.mu.Lock()
	runs := make([]*watchRun, 0, len(m.runs))
	for _, r := range m.runs {
		runs = append(runs, r)
	}
	m.mu.Unlock()
	for _, r := range runs {
		state, seq := r.snapshotState()
		snap.Items = append(snap.Items, wire.WatchSnapshotItem{WatchID: r.start.WatchID, RunID: r.start.RunID, State: state, Seq: seq})
	}
	for _, f := range m.journal.results() {
		snap.Items = append(snap.Items, wire.WatchSnapshotItem{WatchID: f.WatchID, RunID: f.RunID, State: f.State, Seq: f.Seq})
	}
	return snap
}

// ── 一条观察 ─────────────────────────────────────────────────

type watchRun struct {
	m        *watchManager
	start    wire.WatchStart
	plan     watchPlan
	workID   string
	ctx      context.Context // 来自 beginRemoteWork：立即重启 / daemon 退出时被取消
	cancelCh chan struct{}

	resumeSig chan struct{}
	changed   chan struct{}

	mu           sync.Mutex
	state        wire.WatchState
	seq          int64
	cancelReason string
	resumedK     int
	pauseStep    *wire.WatchStepFrame // 当前停在检查点时的暂停帧；离开暂停态即清空
	drainAt      time.Time
	cancelOnce   sync.Once
}

func (r *watchRun) snapshotState() (wire.WatchState, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state, r.seq
}

func (r *watchRun) setState(s wire.WatchState) {
	r.mu.Lock()
	r.state = s
	if s != wire.WatchPaused {
		r.pauseStep = nil
	}
	r.mu.Unlock()
}

// pauseAt 进入暂停并记下这一条暂停帧，重连时据此补报。
func (r *watchRun) pauseAt(f *wire.WatchStepFrame) {
	r.mu.Lock()
	r.state, r.pauseStep = wire.WatchPaused, f
	r.mu.Unlock()
}

func (r *watchRun) nextSeq() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	return r.seq
}

func (r *watchRun) cancel(reason string) {
	switch reason {
	case wire.WatchReasonByMember, wire.WatchReasonByHost, wire.WatchReasonByUser, wire.WatchReasonSessionEnded:
	default:
		reason = wire.WatchReasonByMember
	}
	r.cancelOnce.Do(func() {
		r.mu.Lock()
		r.cancelReason = reason
		r.mu.Unlock()
		close(r.cancelCh)
	})
}

func (r *watchRun) resume(k int) {
	r.mu.Lock()
	r.resumedK = max(r.resumedK, k)
	r.mu.Unlock()
	select {
	case r.resumeSig <- struct{}{}:
	default:
	}
}

func (r *watchRun) setDrain(at time.Time) {
	r.mu.Lock()
	r.drainAt = at
	r.mu.Unlock()
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// limit 是此刻的截止时刻与它的来由：timeout（原截止）或 drain（重启排空上限）。
func (r *watchRun) limit() (time.Time, string) {
	deadline := time.UnixMilli(r.start.DeadlineAt)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.drainAt.IsZero() && r.drainAt.Before(deadline) {
		return r.drainAt, "drain"
	}
	return deadline, "timeout"
}

func (r *watchRun) run() {
	m := r.m
	defer func() {
		m.mu.Lock()
		delete(m.runs, r.start.WatchID)
		m.mu.Unlock()
		m.journal.clearProc(r.start.WatchID)
		_ = os.RemoveAll(filepath.Dir(r.plan.progressFile))
		m.l.endRemoteWork(r.workID)
	}()
	final := r.execute()
	final.Seq = r.nextSeq()
	final.EndedAt = time.Now().UnixMilli()
	m.publish(final)
}

// stepOutcome 是一步跑完（或被打断）的结果。
type stepOutcome struct {
	code     *int
	startErr error
	notRun   bool   // 放行之前就被停下 / 登记失败：用户命令一个字节都没执行
	stop     string // "" 正常退出；cancel / interrupt / drain / timeout（整体截止）/ steptimeout
}

func (r *watchRun) execute() wire.WatchStateFrame {
	st := r.start
	frame := wire.WatchStateFrame{WatchID: st.WatchID, RunID: st.RunID, StartedAt: time.Now().UnixMilli()}
	tail := &watchTail{crlf: runtime.GOOS == "windows"}
	if r.plan.logPath != "" {
		f, err := watchOpenLog(r.plan.logPath)
		if err != nil {
			frame.State, frame.Reason, frame.NotExecuted = wire.WatchFailed, wire.WatchReasonSpawnFailed, true
			return frame
		}
		tail.log = f
	}
	_ = os.MkdirAll(filepath.Dir(r.plan.progressFile), 0o700)
	if f, err := os.OpenFile(r.plan.progressFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err == nil {
		_ = f.Close()
	}
	progressCtx, stopProgress := context.WithCancel(context.Background())
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		r.reportProgress(progressCtx)
	}()
	defer func() {
		stopProgress()
		<-progressDone // 结局上报之前，进度协程一定已经退出
	}()

	r.setState(wire.WatchRunning)
	running := frame
	running.State, running.Seq = wire.WatchRunning, r.nextSeq()
	r.m.send(wire.TypeWatchState, running)

	finish := func(state wire.WatchState, reason string, code *int, results []wire.WatchStepResult) wire.WatchStateFrame {
		frame.State, frame.Reason, frame.ExitCode = state, reason, code
		if len(r.plan.steps) > 1 {
			frame.Steps = results
		}
		text, truncated := tail.last(wire.WatchTailMaxBytes)
		frame.Tail, frame.TailBytes, frame.TailTruncated = text, len(text), truncated
		frame.LogTruncated = tail.closeLog()
		watchFitFrame(&frame)
		return frame
	}
	var results []wire.WatchStepResult
	var failedCode *int
	failed := false
	n := len(r.plan.steps)
	for i, sp := range r.plan.steps {
		k := i + 1
		began := time.Now()
		out := r.runStep(sp, tail)
		if out.notRun && k == 1 {
			frame.NotExecuted = true
		}
		result := wire.WatchStepResult{K: k, DurationMs: time.Since(began).Milliseconds(), ExitCode: out.code}
		switch out.stop {
		case "cancel", "interrupt", "drain", "timeout":
			result.State = "stopped"
			results = append(results, result)
			switch out.stop {
			case "cancel":
				r.mu.Lock()
				reason := r.cancelReason
				r.mu.Unlock()
				return finish(wire.WatchCancelled, reason, nil, results)
			case "timeout":
				return finish(wire.WatchTimedOut, wire.WatchReasonTimeout, nil, results)
			}
			return finish(wire.WatchInterrupted, wire.WatchReasonDaemonRestarting, nil, results)
		}
		if out.startErr != nil {
			frame.NotExecuted = k == 1
			return finish(wire.WatchFailed, wire.WatchReasonSpawnFailed, nil, append(results, wire.WatchStepResult{K: k, State: "failed"}))
		}
		ok := out.stop == "" && out.code != nil && *out.code == 0
		result.State = "succeeded"
		if !ok {
			result.State = "failed"
		}
		results = append(results, result)
		if !ok {
			failed = true
			if out.code != nil {
				failedCode = out.code
			}
			if sp.onFailure != wire.WatchOnFailureContinue {
				return finish(wire.WatchFailed, wire.WatchReasonExitNonzero, failedCode, results)
			}
			continue
		}
		if k < n && (sp.onSuccess == wire.WatchOnSuccessNotify || sp.onSuccess == wire.WatchOnSuccessPause) {
			stepTail, _ := tail.last(wire.WatchStepTailMaxBytes)
			stepFrame := wire.WatchStepFrame{WatchID: st.WatchID, RunID: st.RunID, K: k, State: "succeeded", ExitCode: out.code, Action: sp.onSuccess, Tail: stepTail}
			if sp.onSuccess == wire.WatchOnSuccessPause {
				r.pauseAt(&stepFrame)
			}
			r.m.send(wire.TypeWatchStep, stepFrame)
			if sp.onSuccess == wire.WatchOnSuccessPause {
				stop := r.waitResume(k)
				r.setState(wire.WatchRunning)
				switch stop {
				case "cancel":
					r.mu.Lock()
					reason := r.cancelReason
					r.mu.Unlock()
					return finish(wire.WatchCancelled, reason, nil, results)
				case "pause_timeout":
					return finish(wire.WatchCancelled, wire.WatchReasonPauseTimeout, nil, results)
				case "interrupt", "drain":
					return finish(wire.WatchInterrupted, wire.WatchReasonDaemonRestarting, nil, results)
				}
			}
		}
	}
	if failed {
		return finish(wire.WatchFailed, wire.WatchReasonExitNonzero, failedCode, results)
	}
	zero := 0
	return finish(wire.WatchSucceeded, "", &zero, results)
}

// runStep 起一步并等它结束；到截止 / 被停止 / 重启时收割整棵进程再返回。
func (r *watchRun) runStep(sp watchStepPlan, out io.Writer) stepOutcome {
	if stop := r.stopNow(); stop != "" { // 起进程之前先复核取消与整体截止
		return stepOutcome{stop: stop, notRun: true}
	}
	proc, err := startWatchProcess(watchSpawn{argv: sp.argv, cmdLine: sp.cmdLine, dir: r.plan.dir, env: r.plan.env, out: out})
	if err != nil {
		return stepOutcome{startErr: err}
	}
	// 先登记、后放行：登记之前用户命令不会执行。
	if err := r.m.journal.recordProc(r.start.WatchID, proc.pid()); err != nil { // 登记不成就不放行：垫片收不到放行字节，用户命令不会执行
		proc.kill()
		_ = proc.wait()
		return stepOutcome{startErr: err, notRun: true}
	}
	if stop := r.stopNow(); stop != "" { // 放行之前再复核一次：登记期间到的取消 / 截止 / 重启立即生效
		proc.kill()
		_ = proc.wait()
		return stepOutcome{stop: stop, notRun: true}
	}
	if err := proc.release(); err != nil {
		proc.kill()
		_ = proc.wait()
		return stepOutcome{startErr: err}
	}
	done := make(chan error, 1)
	go func() { done <- proc.wait() }()
	var stepC <-chan time.Time
	if sp.timeout > 0 {
		t := time.NewTimer(sp.timeout)
		defer t.Stop()
		stepC = t.C
	}
	for {
		limit, kind := r.limit()
		t := time.NewTimer(time.Until(limit))
		stop := ""
		select {
		case err := <-done:
			t.Stop()
			return stepOutcome{code: watchExitCode(err)}
		case <-r.cancelCh:
			stop = "cancel"
		case <-r.ctx.Done():
			stop = "interrupt"
		case <-stepC:
			stop = "steptimeout"
		case <-t.C:
			if time.Now().Before(limit) {
				continue
			}
			stop = kind
		case <-r.changed:
			t.Stop()
			continue
		}
		t.Stop()
		proc.kill()
		select {
		case <-done:
		case <-time.After(watchReapWait):
		}
		return stepOutcome{stop: stop}
	}
}

// stopNow 复核此刻是否已经被取消 / 打断 / 到截止；返回停止的来由（与 runStep 的 stop 同一套），没有则为空。
func (r *watchRun) stopNow() string {
	select {
	case <-r.cancelCh:
		return "cancel"
	case <-r.ctx.Done():
		return "interrupt"
	default:
	}
	if limit, kind := r.limit(); !time.Now().Before(limit) {
		return kind
	}
	return ""
}

// waitResume 停在检查点等成员决定：最长 min(30 分钟, 剩余时长)。
func (r *watchRun) waitResume(k int) string {
	pause := time.NewTimer(watchPauseLimit)
	defer pause.Stop()
	for {
		limit, kind := r.limit()
		t := time.NewTimer(time.Until(limit))
		stop := ""
		select {
		case <-r.resumeSig:
			t.Stop()
			r.mu.Lock()
			resumed := r.resumedK >= k
			r.mu.Unlock()
			if resumed {
				return ""
			}
			continue
		case <-r.cancelCh:
			stop = "cancel"
		case <-r.ctx.Done():
			stop = "interrupt"
		case <-pause.C:
			stop = "pause_timeout"
		case <-t.C:
			if time.Now().Before(limit) {
				continue
			}
			stop = "pause_timeout"
			if kind == "drain" {
				stop = "drain"
			}
		case <-r.changed:
			t.Stop()
			continue
		}
		t.Stop()
		return stop
	}
}

// reportProgress 每 5 秒读进度文件的最后一行（≤200 字节），打码后上报；只用于显示，从不叫醒成员。
func (r *watchRun) reportProgress(ctx context.Context) {
	tick := time.NewTicker(watchProgressEvery)
	defer tick.Stop()
	var last string
	var lastAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		line := watchLastLine(r.plan.progressFile)
		if line == "" || line == last || time.Since(lastAt) < watchProgressGap {
			continue
		}
		if r.m.send(wire.TypeWatchProgress, wire.WatchProgressFrame{WatchID: r.start.WatchID, Line: line, At: time.Now().UnixMilli()}) {
			last, lastAt = line, time.Now()
		}
	}
}

func watchLastLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	off := max(int64(0), size-4096)
	buf := make([]byte, size-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(string(buf), "\r", ""), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		line = redact.String(line) // 先打码再截断：跨过 200 字节边界的密钥不会被截成认不出的半截而漏出
		if len(line) > wire.WatchProgressMaxBytes {
			line = line[:wire.WatchProgressMaxBytes]
			for !utf8.ValidString(line) && len(line) > 0 {
				line = line[:len(line)-1]
			}
		}
		return line
	}
	return ""
}

// watchFitFrame 保证终态帧编码后不超过 watchFrameMaxBytes：超出就从尾部的前端裁掉，保留末尾，并标 TailTruncated。
// 按编码后的体积算：JSON 里一个控制字节占 6 字节，64 KiB 的全零尾部编码后远超一帧。
func watchFitFrame(f *wire.WatchStateFrame) {
	const limit = watchFrameMaxBytes - 1024 // 留出裁剪之后才补上的序号、时刻等字段
	for f.Tail != "" {
		b, err := json.Marshal(f)
		if err != nil || len(b) <= limit {
			return
		}
		cut := min((len(b)-limit)/6+1, len(f.Tail)) // 每个尾部字节最多占 6 字节，至少再裁这么多
		rest := f.Tail[cut:]
		for rest != "" && !utf8.RuneStart(rest[0]) {
			rest = rest[1:]
		}
		f.Tail, f.TailBytes, f.TailTruncated = rest, len(rest), true
	}
}

// watchPrepareLog 在打开之后复核：必须是普通文件才清空（打开本身不带 O_TRUNC，符号链接 / 管道换位时不会清掉别人的文件）。
func watchPrepareLog(f *os.File) error {
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("log path is not a regular file")
	}
	if err == nil {
		err = f.Truncate(0)
	}
	if err != nil {
		_ = f.Close()
	}
	return err
}

// watchExitCode：正常退出给退出码；被信号杀或拿不到时缺省。
func watchExitCode(err error) *int {
	code := exitCodeOf(err)
	if err == nil || errors.Is(err, exec.ErrWaitDelay) { // 退出成功，只是后台子孙还攥着输出管道
		code = 0
	}
	if code < 0 {
		return nil
	}
	return &code
}

// dispatchWatch 处理 relay 下行的 watch.* 帧。准入要碰文件系统，放进 goroutine，读循环不等。
func (l *RelayLink) dispatchWatch(f wire.Frame) {
	m := l.watches()
	switch f.Type {
	case wire.TypeWatchStart:
		var st wire.WatchStart
		if f.Decode(&st) == nil {
			go m.handleStart(st)
		}
	case wire.TypeWatchCancel:
		var c wire.WatchCancel
		if f.Decode(&c) == nil {
			m.handleCancel(c)
		}
	case wire.TypeWatchResume:
		var c wire.WatchResume
		if f.Decode(&c) == nil {
			m.handleResume(c)
		}
	case wire.TypeWatchAck:
		var a wire.WatchAck
		if f.Decode(&a) == nil {
			m.handleAck(a)
		}
	}
}
