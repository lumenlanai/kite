package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestResumeKillDuringPreflight(t *testing.T) {
	t.Run("terminal", func(t *testing.T) {
		const sid = "s-preflight-kill"
		l := newResumeTestLink(t)
		if err := l.sup.state.upsertChecked(persistedSession{
			SessionID: sid, Workspace: l.cfg.Workspace, Agent: "codex", Vendor: "codex", ResumeKey: "fixture-native",
		}); err != nil {
			t.Fatal(err)
		}
		l.sup.state.markEnded(sid, true)
		entered := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		settled := make(chan struct{}, 2)
		previous := preflightPermissionModeFn
		preflightPermissionModeFn = func(ctx context.Context, _ AgentSpec, _ string, _ wire.PermissionMode, _ ...string) error {
			close(entered)
			select {
			case <-ctx.Done():
				close(canceled)
				return ctx.Err()
			case <-release:
				return errors.New("release failed regression case")
			}
		}
		l.sup.sessionSettled = func(id string) {
			if id == sid {
				settled <- struct{}{}
			}
		}
		t.Cleanup(func() { preflightPermissionModeFn = previous })
		dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: sid, RunID: "N"})
		defer func() {
			close(release)
			select {
			case <-settled:
			case <-time.After(time.Second):
				t.Error("resume cleanup did not settle")
			}
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("resume did not reach permission preflight")
		}
		dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: sid})
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("kill did not cancel the in-flight resume context")
		}
		requireDaemonResumeDone(t, l, "N", "resume_cancelled", true)
		requireOnlyResumeDone(t, l, "N")
	})
	t.Run("acp_handshake", func(t *testing.T) {
		testACPResumeDeniedOrCanceled(t, true)
	})
}

// ── 测试桩：会话 ──────────────────────────────────────────────────────────────

// fakeForceKillSession 实现 adapter.Session + forceKiller：记下是否被 ForceKill（同步组杀路径）。
type fakeForceKillSession struct {
	fakeSession
	forceKilled bool
}

func (s *fakeForceKillSession) ForceKill() error { s.forceKilled = true; return nil }

// fakeKillTermSession 是最小 termSession 桩（用于 stub newTermSession，不起真 PTY）：Run 阻塞在 park 上
// 避免收尾 goroutine 竞态清 map/state；ForceKill 记录被强杀（验 draining 拒新会话时同步强杀刚起的子进程）。
// 与 ws6_residual_test.go 的 fakeTermSession 区分命名（同包不可重声明）。
type fakeKillTermSession struct {
	id          string
	park        chan struct{}
	forceKilled bool
}

func (f *fakeKillTermSession) ID() string { return f.id }
func (f *fakeKillTermSession) Run() {
	if f.park != nil {
		<-f.park
	}
}
func (f *fakeKillTermSession) Prompt(wire.SessionPrompt) error                      { return nil }
func (f *fakeKillTermSession) Resolve(wire.PermissionResponse) error                { return nil }
func (f *fakeKillTermSession) AnswerQuestion(wire.QuestionAnswer) error             { return nil }
func (f *fakeKillTermSession) Stop() error                                          { return nil }
func (f *fakeKillTermSession) Close() error                                         { return nil }
func (f *fakeKillTermSession) ForceKill() error                                     { f.forceKilled = true; return nil }
func (f *fakeKillTermSession) WriteInput([]byte) error                              { return nil }
func (f *fakeKillTermSession) Resize(uint16, uint16) error                          { return nil }
func (f *fakeKillTermSession) Snapshot() ([]byte, int64, uint16, uint16)            { return nil, 0, 0, 0 }
func (f *fakeKillTermSession) AttachFile(string, string, []byte) (string, error)    { return "", nil }
func (f *fakeKillTermSession) ComposeDraft(string, []composeAttachment, bool) error { return nil }
func (f *fakeKillTermSession) AttachFileRef(string, string) (string, error)         { return "", nil }
func (f *fakeKillTermSession) SelectMenu(string, int) error                         { return nil }

var (
	_ forceKiller = (*fakeForceKillSession)(nil)
	_ forceKiller = (*fakeKillTermSession)(nil)
	_ termSession = (*fakeKillTermSession)(nil)
)

// ── 设计 B：同步强制清理 ──────────────────────────────────────────────────────

// 早退不碰会话：替换二进制前的任何早退（此处防降级）绝不调 cleanup——
// 否则过 cap 的机器每次重连「杀会话却零升级进度」反复屠杀。
func TestUpgradeEarlyExitDoesNotKillSessions(t *testing.T) {
	// 目标比当前旧 → 防降级预检即拒，绝不走到替换/cleanup。
	fr := newFakeRelease(t, "v0.1.0-rc1", "v0.1.0-rc1", false, "")
	ex, _, exited, _ := newExec(t, fr, "v0.1.0-rc3")
	cleanupCalled := false
	ex.cleanup = func() { cleanupCalled = true }
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc1"})
	if *exited {
		t.Fatal("降级应早退，不 exit")
	}
	if cleanupCalled {
		t.Error("[红线] 替换前早退绝不能调 cleanup 杀会话（否则杀会话却零升级进度、反复屠杀）")
	}

	// 自动更新下发的帧也带 Force，但没人按过按钮：上报里不能记成用户强制。
	l := newResumeTestLink(t)
	l.cfg.UpgradeForcedGrace = time.Millisecond
	go l.handleUpgrade(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc3", Force: true})
	var status wire.DaemonUpgradeStatus
	if err := receiveResumeDaemonFrame(t, l, wire.TypeDaemonUpgradeStatus).Decode(&status); err != nil ||
		status.Event != wire.UpgradeEventForced || !strings.Contains(status.Detail, "reason=relay-forced") {
		t.Fatalf("an automatic update was reported as %q %q (%v)", status.Event, status.Detail, err)
	}
}

// ── 设计 B.6：draining 拒新会话 ──────────────────────────────────────────────

// recordingPTYBackend 记录 Close / ForceKill 是否被调（不起真进程）。
type recordingPTYBackend struct {
	closeCalled     bool
	forceKillCalled bool
}

func (b *recordingPTYBackend) Read([]byte) (int, error)    { return 0, errors.New("eof") }
func (b *recordingPTYBackend) Write([]byte) (int, error)   { return 0, nil }
func (b *recordingPTYBackend) Resize(uint16, uint16) error { return nil }
func (b *recordingPTYBackend) Close() error                { b.closeCalled = true; return nil }
func (b *recordingPTYBackend) ForceKill() error            { b.forceKillCalled = true; return nil }
func (b *recordingPTYBackend) Wait() error                 { return nil }

var _ ptyBackend = (*recordingPTYBackend)(nil)

func TestDaemonRunKillAndAdmission(t *testing.T) {
	t.Run("preflight_leaves_dispatch_available", testResumeKillPreflight)
	t.Run("cancel_before_registration", testResumeKillAtSpawn)
	t.Run("stale_run_does_not_close_current_run", testResumeKillMismatch)
	t.Run("nack", func(t *testing.T) {
		t.Run("terminal", func(t *testing.T) {
			l := newResumeTestLink(t)
			seedTerminalResumeFixture(t, l, resumeDaemonSID)
			spawned := make(chan struct{}, 1)
			stubResumeTerminal(t, func(*resumableTermFixture) error {
				spawned <- struct{}{}
				return errors.New("NACK must prevent terminal spawn")
			})
			dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
			run := daemonResumeInFlight(l, resumeDaemonSID)
			admitResumeForDaemon(t, l, "N", false)
			requireDaemonResumeDone(t, l, "N", "start_rejected", true)
			waitDaemonResumeSettled(t, run)
			select {
			case <-spawned:
				t.Fatal("NACK let the terminal spawn")
			default:
			}
			requireOnlyResumeDone(t, l, "N")
		})
		t.Run("acp", func(t *testing.T) { testACPResumeDeniedOrCanceled(t, false) })
	})
	t.Run("cancel_removes_only_its_held_start", testCancelHeldResume)
	t.Run("pre_admission_failure", func(t *testing.T) {
		l := newResumeTestLink(t)
		dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
		requireDaemonResumeDone(t, l, "N", "resume_no_record", false)
		var event wire.SessionError
		if err := receiveResumeDaemonFrame(t, l, wire.TypeSessionError).Decode(&event); err != nil || event.RunID != "N" || event.Code != "resume_no_record" {
			t.Fatalf("error = %+v, %v", event, err)
		}
		testResumeOrphanReconcileUsesHelloResumability(t, l)
	})
}

func receiveResumeDaemonFrame(t *testing.T, l *RelayLink, typ wire.Type) wire.Frame {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case frame := <-l.send:
			if frame.Type == typ {
				return frame.Frame
			}
		case <-timer.C:
			t.Fatalf("daemon did not send %s", typ)
		}
	}
}

func requireOnlyResumeDone(t *testing.T, l *RelayLink, runID string) {
	t.Helper()
	count := 0
	for _, frame := range resumeOutboxFrames(l) {
		if resumeFrameIsRun(wire.TypeSessionReady, runID)(frame) {
			t.Fatalf("failed run %s reported ready", runID)
		}
		if resumeFrameIsRun(wire.TypeSessionDone, runID)(frame) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("run %s has %d reliable done frames, want exactly one", runID, count)
	}
	for {
		select {
		case frame := <-l.send:
			if frame.Type == wire.TypeSessionError {
				t.Fatalf("cancellation sent session.error: %s", frame.Payload)
			}
		default:
			return
		}
	}
}

func testResumeKillPreflight(t *testing.T) {
	const otherID = "s-preflight-neighbor"
	l := newResumeTestLink(t)
	original := &resumableTermFixture{fakeKillTermSession: fakeKillTermSession{park: make(chan struct{})}}
	other := &resumableTermFixture{fakeKillTermSession: fakeKillTermSession{park: make(chan struct{})}, stop: make(chan struct{})}
	l.sup.mu.Lock()
	l.sup.sessions[resumeDaemonSID], l.sup.sessions[otherID] = original, other
	l.sup.sessMeta[resumeDaemonSID] = sessionMeta{lifecycleRunID: "R0", vendor: "claude-code", workspace: l.cfg.Workspace}
	l.sup.mu.Unlock()
	cmd := wire.SessionKill{SessionID: resumeDaemonSID, RequestID: "preflight", Reason: "permission_switch", PreflightMode: "auto", RunID: "R0"}
	dispatchResumeTestFrame(t, l, wire.TypeSessionKill, cmd)
	var receipt wire.SessionKillResult
	if err := receiveResumeDaemonFrame(t, l, wire.TypeSessionKillResult).Decode(&receipt); err != nil || receipt.Code != "resume_unavailable" {
		t.Fatalf("unrecoverable preflight reply = %+v, %v", receipt, err)
	}
	select {
	case <-original.park:
		t.Fatal("preflight closed the original without a local record")
	default:
	}
	seedTerminalResumeFixture(t, l, resumeDaemonSID)
	entered := make(chan struct{})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	old := preflightPermissionModeFn
	preflightPermissionModeFn = func(ctx context.Context, _ AgentSpec, _ string, mode wire.PermissionMode, _ ...string) error {
		if mode == "auto" {
			close(entered)
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	t.Cleanup(func() { preflightPermissionModeFn = old })
	dispatchResumeTestFrame(t, l, wire.TypeSessionKill, cmd)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("permission preflight did not start")
	}
	dispatchResumeTestFrame(t, l, wire.TypeSessionStop, wire.SessionStop{SessionID: otherID})
	select {
	case <-other.stop:
	default:
		t.Fatal("preflight blocked stop on the other session")
	}
	release()
	if err := receiveResumeDaemonFrame(t, l, wire.TypeSessionKillResult).Decode(&receipt); err != nil || receipt.Status != wire.SessionKillAccepted {
		t.Fatalf("kill reply = %+v, %v", receipt, err)
	}
	select {
	case <-original.park:
	default:
		t.Fatal("preflight passed without closing R0")
	}
}

func testResumeKillAtSpawn(t *testing.T) {
	l := newResumeTestLink(t)
	seedTerminalResumeFixture(t, l, resumeDaemonSID)
	entered := make(chan struct{})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	stubResumeTerminal(t, func(*resumableTermFixture) error {
		close(entered)
		<-gate
		return nil
	})
	dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
	run := daemonResumeInFlight(l, resumeDaemonSID)
	admitResumeForDaemon(t, l, "N", true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("resume did not reach the spawn gate")
	}
	dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: resumeDaemonSID, RunID: "N"})
	release()
	requireDaemonResumeDone(t, l, "N", "resume_cancelled", true)
	waitDaemonResumeSettled(t, run)
	requireOnlyResumeDone(t, l, "N")
	l.sup.mu.Lock()
	defer l.sup.mu.Unlock()
	if l.sup.sessions[resumeDaemonSID] != nil {
		t.Fatal("canceled child was registered")
	}
}

func testResumeKillMismatch(t *testing.T) {
	l := newResumeTestLink(t)
	current := &resumableTermFixture{fakeKillTermSession: fakeKillTermSession{park: make(chan struct{})}}
	l.sup.mu.Lock()
	l.sup.sessions[resumeDaemonSID] = current
	l.sup.sessMeta[resumeDaemonSID] = sessionMeta{lifecycleRunID: "B"}
	l.sup.mu.Unlock()
	dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: resumeDaemonSID, RunID: "A"})
	var receipt wire.SessionKillResult
	if err := receiveResumeDaemonFrame(t, l, wire.TypeSessionKillResult).Decode(&receipt); err != nil || receipt.Status != wire.SessionKillAccepted {
		t.Fatalf("stale kill reply = %+v, %v", receipt, err)
	}
	select {
	case <-current.park:
		t.Fatal("kill for run A closed run B")
	default:
	}
}

func testCancelHeldResume(t *testing.T) {
	l := newResumeTestLink(t)
	seedTerminalResumeFixture(t, l, resumeDaemonSID)
	dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
	run := daemonResumeInFlight(l, resumeDaemonSID)
	start := waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionStarted, "N"))
	box := l.currentEventOutbox()
	z, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: resumeDaemonSID, RunID: "Z", AwaitReady: true})
	other, err := box.Enqueue(z)
	if err != nil {
		t.Fatal(err)
	}
	l.startBarrierMu.Lock()
	l.startBySession[resumeDaemonSID] = other.DeliveryID
	l.startBarrierMu.Unlock()
	dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: resumeDaemonSID, RunID: "N"})
	requireDaemonResumeDone(t, l, "N", "resume_cancelled", true)
	waitDaemonResumeSettled(t, run)
	if box.Has(start.DeliveryID) || !box.Has(other.DeliveryID) {
		t.Fatal("cancellation did not delete precisely its own held reservation")
	}
	requireOnlyResumeDone(t, l, "N")
}

func testACPResumeDeniedOrCanceled(t *testing.T, cancelHandshake bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the managed ACP process fixture requires a POSIX shell")
	}
	l := newResumeTestLink(t)
	dir := l.sup.deliveryDir(resumeDaemonSID)
	snapshot := dshStateDoc{ClosedAt: time.Now().UTC().Truncate(time.Millisecond), RunID: "previous",
		Identity: dshIdentity{PermissionMode: "readOnly"}, NativeID: "d375f779",
		NativeIDs: []string{"d375f779"}, Agent: "deepseek", Workspace: l.cfg.Workspace,
	}
	if err := saveDurableJSON(dir, dshStateFile, snapshot); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEEPSEEK_API_KEY", "kite-test-fixture")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "trace.jsonl")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	original := agentRows["deepseek-harness"]
	row, profile := original, *original.acp
	profile.startManaged = func(lifetime, _ context.Context, _ AgentSpec) (*managedCmd, error) {
		shell := "/bin/sh"
		args := []string{"-c", `export KITE_ACP_FAKE_ENTRY=main KITE_ACP_FAKE_MODE=dsh_shape KITE_ACP_FAKE_TRACE="$2"; exec "$1"`, "fixture", self, trace}
		if cancelHandshake {
			args = []string{"-c", `IFS= read -r frame && printf i >&3; while IFS= read -r frame; do :; done`}
		}
		cmd := exec.CommandContext(lifetime, shell, args...)
		cmd.ExtraFiles = []*os.File{writer}
		return &managedCmd{Cmd: cmd, ctx: lifetime, launch: managedLaunch{Exe: shell, Source: dshSourceOverride}}, nil
	}
	row.acp = &profile
	agentRows["deepseek-harness"] = row
	t.Cleanup(func() { agentRows["deepseek-harness"] = original })
	dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{
		SessionID: resumeDaemonSID, PermissionMode: "auto", RunID: "N", KeySource: wire.AgentKeySourceLocal,
	})
	run := daemonResumeInFlight(l, resumeDaemonSID)
	code := "start_rejected"
	if cancelHandshake {
		initialized := make(chan error, 1)
		go func() {
			var b [1]byte
			_, err := reader.Read(b[:])
			initialized <- err
		}()
		select {
		case err := <-initialized:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ACP did not enter the initialize handshake")
		}
		dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: resumeDaemonSID})
		code = "resume_cancelled"
	} else {
		admitResumeForDaemon(t, l, "N", false)
	}
	requireDaemonResumeDone(t, l, "N", code, true)
	waitDaemonResumeSettled(t, run)
	requireOnlyResumeDone(t, l, "N")
	got, ok, err := l.sup.dshResumeState(resumeDaemonSID)
	if err != nil || !ok || !acpStateResumable(got) || !reflect.DeepEqual(snapshot, got) {
		t.Fatalf("restored ACP state = %+v (resumable %v, err %v), want %+v", got, acpStateResumable(got), err, snapshot)
	}
	l.sup.mu.Lock()
	defer l.sup.mu.Unlock()
	if l.sup.sessions[resumeDaemonSID] != nil {
		t.Fatal("failed ACP process entered the registry")
	}
}

// Host supplement 3, T10e: use the same hello record classification for restart compensation.
func testResumeOrphanReconcileUsesHelloResumability(t *testing.T, l *RelayLink) {
	t.Helper()
	const term = "s-orphan-term"
	const acp = "s-orphan-acp"
	const missing = "s-orphan-missing"
	seedTerminalResumeFixture(t, l, term)
	dir := l.sup.deliveryDir(acp)
	if err := saveDurableJSON(dir, dshStateFile, dshStateDoc{
		ClosedAt: time.Now(), Agent: "deepseek", Workspace: l.cfg.Workspace, NativeID: "native",
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveDeliveryLedger(dir, deliveryLedger{SessionID: acp}); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{term, acp, missing} {
		frame, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, RunID: sid, AwaitReady: true})
		if _, err := l.eventOutbox.Enqueue(frame); err != nil {
			t.Fatal(err)
		}
	}
	l.eventOutboxNeedsStartupReconcile = true
	reopened, err := l.openEventOutbox()
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Retire(nil)
	resumable := l.sup.ResumableSessionIDs()
	checked := 0
	for _, entry := range reopened.disk.Entries {
		if entry.Frame.Type != wire.TypeSessionDone || entry.SessionID == resumeDaemonSID {
			continue
		}
		var done wire.SessionDone
		if err := entry.Frame.Decode(&done); err != nil || done.Resumable != (entry.SessionID != missing) ||
			done.Resumable != slices.Contains(resumable, entry.SessionID) || done.Code != "daemon_restart_before_start_commit" {
			t.Fatalf("startup compensation = %+v, hello resumable = %v, err = %v", done, resumable, err)
		}
		checked++
	}
	if checked != 3 {
		t.Fatalf("checked %d terminal frames, want three", checked)
	}
}
