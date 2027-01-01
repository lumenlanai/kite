package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/internal/updatedownload"
	"github.com/lumenlanai/kite/wire"
)

func newResumeTestLink(t *testing.T) *RelayLink {
	t.Helper()
	l := newDMTestLink(t)
	l.ctx = t.Context()
	l.eventAckMode.Store(eventAckModeReliable)
	l.cfg.Workspace = t.TempDir()
	l.cfg.TUIResume = true
	l.cfg.AgentBins = map[string]AgentSpec{"codex": {Bin: "codex"}, "claude-code": {Bin: "claude"}}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "kite-test-fixture")
	t.Setenv("ANTHROPIC_API_KEY", "kite-test-fixture")
	l.sup = NewProcSupervisor(l.ctx, l.cfg, l.emit, nil, l.log)
	l.sup.SetCriticalEmitter(l.emitCritical)
	l.sup.SetSessionStartedBarrier(l.reserveAndAwaitSessionStartedWithTimeout)
	l.sup.SetSessionStartedResolvers(l.commitSessionStarted, l.cancelSessionStarted)
	l.sup.finishResumeStartReservation = l.completeUnstartedSession
	t.Cleanup(func() {
		// 续接协程在回了启动帧之后还要记收尾计数、写状态文件，等它跑完再收尾。
		eventuallyWithin(t, 5*time.Second, "续接协程收尾", func() bool {
			l.sup.mu.Lock()
			defer l.sup.mu.Unlock()
			return len(l.sup.resumeRuns) == 0
		})
		releaseAndWaitTestSessions(t, l.sup, l.sup.CloseAll)
	})
	return l
}

func dispatchResumeTestFrame(t *testing.T, l *RelayLink, typ wire.Type, payload any) {
	t.Helper()
	f, err := wire.NewFrame(typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	l.dispatch(f)
}

// ============================================================================
// 验证 daemon 重启后恢复的会话状态，以及传给智能体的续接参数。
// ============================================================================

// ttySpec resume argv plumbing：三家 vendor 的 resume / dictatedID argv 形状正确。
func TestTTYSpecResumeArgv(t *testing.T) {
	claude := ttySpecFor("claude-code")
	if !claude.canResume() || !claude.canDictateID() {
		t.Fatal("claude 应支持 resume + dictateID")
	}
	if got := claude.dictatedIDArgv("UUID", nil); !equalArgs(got, []string{"--session-id", "UUID"}) {
		t.Errorf("claude dictatedIDArgv got %v", got)
	}
	if got := claude.resumeArgv("UUID", nil); !equalArgs(got, []string{"--resume", "UUID"}) {
		t.Errorf("claude resumeArgv got %v", got)
	}

	codex := ttySpecFor("codex")
	if codex.canDictateID() {
		t.Error("codex 不该支持 dictateID（id 由 codex 落盘文件名分配）")
	}
	if !codex.canResume() {
		t.Fatal("codex 应支持 resume")
	}
	if got := codex.resumeArgv("CID", nil); !equalArgs(got, []string{"resume", "CID"}) {
		t.Errorf("codex resumeArgv got %v", got)
	}

	oc := ttySpecFor("opencode")
	if got := oc.resumeArgv("OID", []string{"--extra"}); !equalArgs(got, []string{"--session", "OID", "--extra"}) {
		t.Errorf("opencode resumeArgv（含 extraArgs）got %v", got)
	}

	// key 空 → 回落普通 argv（起新会话、不带 resume）。
	if got := codex.resumeArgv("", nil); len(got) != 0 {
		t.Errorf("空 key 应回落普通 argv（这里 baseArgs 空 → 空），got %v", got)
	}
}

func equalArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

const resumeDaemonSID = "s-resume-fixture"

func seedTerminalResumeFixture(t *testing.T, l *RelayLink, sid string) {
	t.Helper()
	const nativeID = "25036bfa-0000-4000-8000-000000000020"
	project := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", encodeClaudeCwd(l.cfg.Workspace))
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, nativeID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.sup.state.upsertChecked(persistedSession{
		SessionID: sid, Agent: "claude", Vendor: "claude-code", Workspace: l.cfg.Workspace,
		ResumeKey: nativeID, Cols: 80, Rows: 24,
	}); err != nil {
		t.Fatal(err)
	}
	l.sup.state.markEnded(sid, true)
}

func resumeOutboxFrames(l *RelayLink) []wire.Frame {
	box := l.currentEventOutbox()
	box.mu.Lock()
	defer box.mu.Unlock()
	out := make([]wire.Frame, 0, len(box.disk.Entries))
	for _, entry := range box.disk.Entries {
		out = append(out, entry.Frame)
	}
	return out
}

func waitResumeOutbox(t *testing.T, l *RelayLink, match func(wire.Frame) bool) wire.Frame {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		for _, frame := range resumeOutboxFrames(l) {
			if match(frame) {
				return frame
			}
		}
		select {
		case <-l.eventWake:
		case <-timer.C:
			var details []string
			for _, frame := range resumeOutboxFrames(l) {
				switch frame.Type {
				case wire.TypeSessionStarted, wire.TypeSessionReady, wire.TypeSessionDone:
					details = append(details, string(frame.Type)+" "+string(frame.Payload))
				}
			}
			t.Fatalf("expected lifecycle event did not reach the daemon outbox: %v", details)
		}
	}
}

func resumeFrameIsRun(typ wire.Type, runID string) func(wire.Frame) bool {
	return func(frame wire.Frame) bool {
		if frame.Type != typ {
			return false
		}
		var run struct {
			RunID string `json:"runId"`
		}
		return frame.Decode(&run) == nil && run.RunID == runID
	}
}

func admitResumeForDaemon(t *testing.T, l *RelayLink, runID string, accepted bool) wire.Frame {
	t.Helper()
	started := waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionStarted, runID))
	dispatchResumeTestFrame(t, l, wire.TypeDaemonEventAck, wire.DaemonEventAck{
		DeliveryID: started.DeliveryID, Accepted: &accepted,
	})
	return started
}

func requireDaemonResumeDone(t *testing.T, l *RelayLink, runID, code string, resumable bool) wire.Frame {
	t.Helper()
	frame := waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionDone, runID))
	var done wire.SessionDone
	if err := frame.Decode(&done); err != nil || done.Code != code || done.Resumable != resumable {
		t.Fatalf("done = %+v, decode=%v; want (%s, %t)", done, err, code, resumable)
	}
	return frame
}

func waitDaemonResumeSettled(t *testing.T, run *resumeRun) {
	t.Helper()
	if run == nil {
		return
	}
	select {
	case <-run.settled:
	case <-time.After(2 * time.Second):
		t.Fatal("resume goroutine did not settle")
	}
}

func daemonResumeInFlight(l *RelayLink, sid string) *resumeRun {
	l.sup.mu.Lock()
	defer l.sup.mu.Unlock()
	return l.sup.resumeRuns[sid]
}

type resumableTermFixture struct {
	fakeKillTermSession
	closeOnce sync.Once
	stop      chan struct{}
	onExit    func()
}

func (s *resumableTermFixture) Run() {
	s.fakeKillTermSession.Run()
	if s.onExit != nil {
		s.onExit()
	}
}

func (s *resumableTermFixture) Close() error {
	s.closeOnce.Do(func() { close(s.park) })
	return nil
}
func (s *resumableTermFixture) ForceKill() error { return s.Close() }
func (s *resumableTermFixture) Stop() error {
	if s.stop != nil {
		close(s.stop)
	}
	return nil
}

func stubResumeTerminal(t *testing.T, onSpawn func(*resumableTermFixture) error) {
	t.Helper()
	old := newTermSession
	newTermSession = func(_ *ProcSupervisor, sid string, _ ttySpec, _ string, _ []string, _ string, _ []string, _, _ uint16) (termSession, error) {
		term := &resumableTermFixture{fakeKillTermSession: fakeKillTermSession{id: sid, park: make(chan struct{})}}
		t.Cleanup(func() { _ = term.Close() })
		if onSpawn != nil {
			if err := onSpawn(term); err != nil {
				return nil, err
			}
		}
		return term, nil
	}
	t.Cleanup(func() { newTermSession = old })
}

func TestDaemonResumeRunBoundaries(t *testing.T) {
	for _, name := range []string{"rebind", "legacy_to_scoped", "reject_unscoped_input", "replace_registered", "replace_starting"} {
		t.Run(name, func(t *testing.T) {
			l := newResumeTestLink(t)
			seedTerminalResumeFixture(t, l, resumeDaemonSID)
			a := l.sup.sessionTurnArbiter(resumeDaemonSID, "claude-code")
			switch name {
			case "rebind":
				for _, runID := range []string{"run-2", ""} {
					sid := resumeDaemonSID + runID
					seedTerminalResumeFixture(t, l, sid)
					if err := l.sup.bindArbiterRun(sid, "claude-code", "run-1", ""); err != nil {
						t.Fatal(err)
					}
					stubResumeTerminal(t, nil)
					dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: sid, RunID: runID})
					admitResumeForDaemon(t, l, runID, true)
					waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionReady, runID))
					waitDaemonResumeSettled(t, daemonResumeInFlight(l, sid))
					if got := l.sup.sessionTurnArbiter(sid, "claude-code").currentRun(); got != runID {
						t.Fatalf("arbiter run = %q, want %q", got, runID)
					}
				}
			case "legacy_to_scoped", "reject_unscoped_input":
				a.mu.Lock()
				a.openGen, a.openPrompt, a.backgroundLive = "old-gen", "old-prompt", true
				a.mu.Unlock()
				stubResumeTerminal(t, nil)
				dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
				admitResumeForDaemon(t, l, "N", true)
				waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionReady, "N"))
				waitDaemonResumeSettled(t, daemonResumeInFlight(l, resumeDaemonSID))
				if name == "legacy_to_scoped" {
					a.mu.Lock()
					open, background := a.openGen, a.backgroundLive
					a.mu.Unlock()
					if open != "" || background {
						t.Fatalf("legacy state survived rebind: %q %v", open, background)
					}
				} else if err := l.sup.acceptArbiterInput(AcceptedInput{SessionID: resumeDaemonSID}, "claude-code"); err == nil {
					t.Fatal("unscoped input was admitted")
				}
			default:
				testResumeRunReplacement(t, l, name == "replace_starting")
			}
		})
	}
}

func testResumeRunReplacement(t *testing.T, l *RelayLink, starting bool) {
	t.Helper()
	gate := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(gate) })
	defer unblock()
	spawned := make(chan *resumableTermFixture, 2)
	spawns := 0
	stubResumeTerminal(t, func(term *resumableTermFixture) error {
		spawns++
		if spawns == 1 && !starting {
			term.onExit = func() {
				frame, _ := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: resumeDaemonSID, RunID: "N", Code: "killed", Resumable: true})
				l.emit(frame)
			}
		}
		spawned <- term
		if starting {
			<-gate
		}
		return nil
	})
	dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
	admitResumeForDaemon(t, l, "N", true)
	select {
	case <-spawned:
	case <-time.After(2 * time.Second):
		t.Fatal("N did not enter spawn")
	}
	if !starting {
		waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionReady, "N"))
		waitDaemonResumeSettled(t, daemonResumeInFlight(l, resumeDaemonSID))
		dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N"})
	}
	dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "O"})
	unblock()
	code := "killed"
	if starting {
		code = "run_superseded"
	}
	done := requireDaemonResumeDone(t, l, "N", code, true)
	start := admitResumeForDaemon(t, l, "O", true)
	if done.SessionSeq >= start.SessionSeq {
		t.Fatalf("N done seq %d, O started seq %d", done.SessionSeq, start.SessionSeq)
	}
	waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionReady, "O"))
	waitDaemonResumeSettled(t, daemonResumeInFlight(l, resumeDaemonSID))
	l.sup.mu.Lock()
	replaced := len(l.sup.sessions) == 1 && l.sup.sessMeta[resumeDaemonSID].lifecycleRunID == "O"
	l.sup.mu.Unlock()
	if !replaced {
		t.Fatal("replacement did not leave exactly one registered run")
	}
	want := []wire.RunningRun{{SessionID: resumeDaemonSID, RunID: "O", Ready: true}}
	if ids, got, starting := l.sup.helloSessionRuns(); !slices.Equal(got, want) || !slices.Equal(ids, []string{resumeDaemonSID}) || len(starting) != 0 {
		t.Fatalf("hello sessions = %v, running = %+v, starting = %+v, want only %+v", ids, got, starting, want)
	}
}

func TestResumeAfterCLIReprobe(t *testing.T) {
	l := newResumeTestLink(t)
	seedTerminalResumeFixture(t, l, resumeDaemonSID)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	l.agents = []wire.AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, Path: bin, Features: map[string]string{"plugin.resume": "yes"}}}
	l.modelsCache = &agentModelsCache{data: agentModelsFile{Agents: map[string]agentModelsRecord{}}}
	l.modelsVersionProbe = func(context.Context, string, []string) wire.AgentInfo {
		return wire.AgentInfo{Name: "claude", Vendor: "claude-code", Installed: true, Path: bin, Version: "2.1.307"}
	}
	if err := l.sup.bindArbiterRun(resumeDaemonSID, "claude-code", "run-1", ""); err != nil {
		t.Fatal(err)
	}
	stubResumeTerminal(t, nil)
	report := l.refreshModelsBinaryVersions(t.Context(), slices.Clone(l.agents))
	if len(report) != 1 {
		t.Fatal("reprobe lost agent")
	}
	runID := ""
	if report[0].RunIDEcho {
		runID = "run-2"
	}
	dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: runID})
	admitResumeForDaemon(t, l, runID, true)
	waitResumeOutbox(t, l, resumeFrameIsRun(wire.TypeSessionReady, runID))
	waitDaemonResumeSettled(t, daemonResumeInFlight(l, resumeDaemonSID))
}

func TestEndedSessionStateIsPrunedAfterRetention(t *testing.T) {
	now, root := time.Now(), t.TempDir()
	stale := now.Add(-181 * 24 * time.Hour)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := &ProcSupervisor{state: &sessionStateStore{path: filepath.Join(root, "tui-sessions.json")}, log: zap.NewNop(),
		sessions: map[string]adapter.Session{"live": nil}, starting: map[string]*startingSession{"starting-only": nil}}
	check(p.state.writeAll([]persistedSession{{SessionID: "restorable", Ended: true, Vendor: "codex", ResumeKey: "resume"}}))
	names := make(map[string]bool)
	save := func(dir, name string, value any, modified time.Time, keep bool) {
		check(saveDurableJSON(dir, name, value))
		path := filepath.Join(dir, name+".json")
		for _, entry := range []string{path, dir} {
			check(os.Chtimes(entry, modified, modified))
		}
		names[dir] = keep
	}
	delivery := func(id string, modified time.Time, keep bool) string {
		dir := filepath.Join(root, "session-deliveries", deliveryDigest(id))
		save(dir, "ledger", deliveryLedger{SessionID: id}, modified, keep)
		return dir
	}
	delivery("live", stale, true)
	delivery("restorable", stale, true)
	delivery("starting-only", stale, true)
	for _, acp := range []struct {
		id               string
		closed, modified time.Time
		keep             bool
	}{{"retained-acp", now.Add(-24 * time.Hour), stale, true}, {"expired-acp", stale, stale, false}, {"crashed-acp", time.Time{}, now, true}} {
		dir := delivery(acp.id, acp.modified, acp.keep)
		save(dir, dshStateFile, dshStateDoc{Agent: "antigravity", NativeID: "native", Workspace: root,
			ClosedAt: acp.closed, ResumeMethod: "session/load"}, acp.modified, acp.keep)
	}
	// Closed an hour ago in files with old timestamps and no delivery ledger: still on the
	// resumable list by its ClosedAt, so the pruner keeps it too.
	save(filepath.Join(root, "session-deliveries", deliveryDigest("ledgerless-acp")), dshStateFile, dshStateDoc{Agent: "antigravity",
		NativeID: "native", Workspace: root, ClosedAt: now.Add(-time.Hour), ResumeMethod: "session/load"}, stale, true)
	records := filepath.Join(root, "dsh-records")
	check(os.Mkdir(records, 0700))
	record := func(id string, modified time.Time, keep bool) {
		path := filepath.Join(records, safeRecordName(id)+".jsonl")
		check(os.WriteFile(path, nil, 0600))
		check(os.Chtimes(path, modified, modified))
		names[path] = keep
	}
	for i := range 495 {
		id := fmt.Sprintf("expired-%d", i)
		delivery(id, stale, false)
		if i < 65 {
			record(id, stale, false)
		}
	}
	record("retained-acp", stale, true)
	record("expired-acp", now, false)
	record("live", stale, true)
	record("old-orphan", stale, false)
	record("recent-orphan", now, true)
	if ok, _ := p.CheckResumable("expired-acp"); ok {
		t.Error("a 181-day ACP state outside the resumable list was offered for resume")
	}
	p.pruneEndedSessionState(now)
	for path, keep := range names {
		_, err := os.Stat(path)
		if (keep && err != nil) || (!keep && !os.IsNotExist(err)) {
			t.Errorf("retained=%t for %s: %v", keep, path, err)
		}
	}
	// The download attempt record keeps only attempts inside its 24-hour window once written.
	day := 24 * time.Hour
	at := func(ago time.Duration) string { return now.Add(-ago).UTC().Format(time.RFC3339Nano) }
	attempts := `{"version":1,"files":{"expired":{"attempts":["` + at(2*day) + `"],"last":"` + at(2*day) + `","step":1},` +
		`"mixed":{"attempts":["` + at(day+time.Hour) + `","` + at(time.Hour) + `"],"last":"` + at(time.Hour) + `","step":2}}}`
	check(os.WriteFile(filepath.Join(root, updatedownload.StateName), []byte(attempts), 0600))
	check(updatedownload.Reserve(root, "fresh-download", now))
	raw, err := os.ReadFile(filepath.Join(root, updatedownload.StateName))
	check(err)
	var ledger struct {
		Files map[string]struct{ Attempts []time.Time }
	}
	check(json.Unmarshal(raw, &ledger))
	if _, expired := ledger.Files["expired"]; expired || len(ledger.Files) != 2 || len(ledger.Files["mixed"].Attempts) != 1 {
		t.Errorf("download attempts outside the window survived a write: %s", raw)
	}
}

// 换权限的续接与停前预检走新建对话的同一套权限解析：默认档按出厂顺序选，只在 ACP 表里的档能过预检，
// 退回默认算没换成。
func resumeTestRunning(l *RelayLink) bool {
	l.sup.mu.Lock()
	defer l.sup.mu.Unlock()
	return l.sup.sessions[resumeDaemonSID] != nil
}

// killForSwitch 从停止帧进：换档目标 target，回滚档是默认。
func killForSwitch(t *testing.T, l *RelayLink, runID string, target wire.PermissionMode) (result wire.SessionKillResult) {
	t.Helper()
	// 启动帧在进程起来之前就进了发件箱：等会话登记好再发停止。
	eventuallyWithin(t, 5*time.Second, "进程登记", func() bool { return resumeTestRunning(l) })
	dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: resumeDaemonSID, RunID: runID, RequestID: "kill-" + runID,
		Reason: "permission_switch", PreflightMode: target, PermissionResolve: true})
	if err := receiveResumeDaemonFrame(t, l, wire.TypeSessionKillResult).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestResumeResolvesPermissionLikeStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	for _, tc := range []struct {
		name, help string
		applied    bool
	}{{"default", "exit 0", true}, {"fallback_is_a_failure", "exit 2", false}, {"rollback_to_fallback_default", "exit 2", true}} {
		t.Run(tc.name, func(t *testing.T) {
			l := newResumeTestLink(t)
			bin := filepath.Join(t.TempDir(), "claude")
			script := "#!/bin/sh\ncase \"$*\" in\n  --version) echo '9.9.9 (Claude Code)';;\n  *--help*) " + tc.help + ";;\nesac\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			l.cfg.AgentBins["claude-code"] = AgentSpec{Bin: bin}
			seedTerminalResumeFixture(t, l, resumeDaemonSID)
			rec, _ := l.sup.state.get(resumeDaemonSID)
			rec.PermissionMode = "manual"
			if tc.name == "rollback_to_fallback_default" {
				rec.PermissionMode = "default"
			}
			if err := l.sup.state.upsertChecked(rec); err != nil {
				t.Fatal(err)
			}
			spawned := make(chan []string, 1)
			previous := newTermSession
			newTermSession = func(_ *ProcSupervisor, sid string, _ ttySpec, _ string, args []string, _ string, _ []string, _, _ uint16) (termSession, error) {
				spawned <- args
				term := &resumableTermFixture{fakeKillTermSession: fakeKillTermSession{id: sid, park: make(chan struct{})}}
				t.Cleanup(func() { _ = term.Close() })
				return term, nil
			}
			t.Cleanup(func() { newTermSession = previous })
			// 批准档是默认、这台电脑一档都起不来、原对话本来就退回默认：停前预检放行回滚，续接同样放行。
			want, source := "auto", wire.RuntimePermissionFactory
			if tc.name == "rollback_to_fallback_default" {
				want, source = "default", wire.RuntimePermissionFallback
				if l.sup.preflightSwitchModes(t.Context(), wire.SessionKill{SessionID: resumeDaemonSID, PermissionResolve: true, PreflightMode: "default"}, nil,
					sessionMeta{vendor: "claude-code", workspace: l.cfg.Workspace, permissionMode: "manual"}) == nil {
					t.Fatal("原对话不在默认下跑着，回滚档退回默认仍放行了")
				}
				// 普通续接一次（不带来由），再停下换档。
				dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "O"})
				admitResumeForDaemon(t, l, "O", true)
				<-spawned
				if got := killForSwitch(t, l, "O", "default"); got.Status != wire.SessionKillAccepted {
					t.Fatalf("回滚到原样被拒：%+v", got)
				}
				eventuallyWithin(t, 5*time.Second, "原进程退出", func() bool { return !resumeTestRunning(l) })
			}
			dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: resumeDaemonSID, RunID: "N", PermissionResolve: true})
			if !tc.applied {
				requireDaemonResumeDone(t, l, "N", "permission_mode_unavailable", true)
				if len(spawned) != 0 {
					t.Fatal("退回默认仍起了进程")
				}
				return
			}
			var started wire.SessionStarted
			if err := admitResumeForDaemon(t, l, "N", true).Decode(&started); err != nil {
				t.Fatal(err)
			}
			if o := started.RuntimeOptions; o == nil || o.Permission != want || o.PermissionSource != source || o.Source != wire.RuntimeSourceUserSwitch || string(started.PermissionMode) != want {
				t.Fatalf("续接后的权限 = %+v（%q）", o, started.PermissionMode)
			}
			select {
			case args := <-spawned:
				if joined := strings.Join(args, " "); strings.Contains(joined, "--permission-mode auto") != (want == "auto") || strings.Contains(joined, "manual") {
					t.Fatalf("续接参数 = %v", args)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("没有起续接进程")
			}
			// 空串目标退回默认：停前就拒，上次留下的放行记录不算数，原进程不停。
			if tc.name == "rollback_to_fallback_default" {
				if got := killForSwitch(t, l, "N", ""); got.Code != "permission_mode_unavailable" || !resumeTestRunning(l) {
					t.Fatalf("空串目标 = %+v", got)
				}
			}
		})
	}

	// 配置里是裸名：试过的档按 PATH 上实际那个程序记，程序换了要重试。
	t.Run("bare_name_rechecks_a_replaced_program", func(t *testing.T) {
		l := newResumeTestLink(t)
		dir, probes := t.TempDir(), filepath.Join(t.TempDir(), "probes")
		link := filepath.Join(dir, "claude")
		install := func(version, help string) {
			t.Helper()
			target := filepath.Join(dir, "claude-"+version)
			script := "#!/bin/sh\ncase \"$*\" in\n  --version) echo '" + version + " (Claude Code)';;\n  *--help*) echo " + version + " >>'" + probes + "'; " + help + ";;\nesac\n"
			if err := os.WriteFile(target, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(link)
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		l.cfg.AgentBins["claude-code"] = AgentSpec{Bin: "claude"}
		check := func() error {
			return l.sup.preflightSwitchModes(t.Context(), wire.SessionKill{SessionID: resumeDaemonSID, PreflightMode: "auto"}, nil,
				sessionMeta{vendor: "claude-code", workspace: l.cfg.Workspace, permissionMode: "default"})
		}
		install("9.9.9", "exit 0")
		for range 2 {
			if err := check(); err != nil {
				t.Fatalf("可用的程序没过预检：%v", err)
			}
		}
		install("9.9.10", "exit 2")
		if check() == nil {
			t.Fatal("程序换过后仍沿用旧的通过结果")
		}
		if got, err := os.ReadFile(probes); err != nil || string(got) != "9.9.9\n9.9.10\n" {
			t.Fatalf("试过的程序 = %q %v，应是每个只试一次", got, err)
		}
	})

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for agent, fixture := range map[string]string{"grok": "grok_shape", "hermes": "agy_shape"} {
		t.Run(agent, func(t *testing.T) {
			l := newResumeTestLink(t)
			trace := filepath.Join(t.TempDir(), "trace.jsonl")
			t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
			t.Setenv("KITE_ACP_FAKE_MODE", fixture)
			t.Setenv("KITE_ACP_FAKE_TRACE", trace)
			// 假智能体就是带竞态检测的测试程序，默认退出前停 1 秒；预检起两回就超过收帧的 2 秒。
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			l.cfg.AgentBins[agent] = AgentSpec{Bin: self}
			l.sup.permissionStartFailures.sandboxFS = &sandboxFS{}
			starts := make(chan wire.SessionStarted, 2)
			l.sup.SetSessionStartedBarrier(func(_ context.Context, frame wire.Frame, _ time.Duration) error {
				var started wire.SessionStarted
				err := frame.Decode(&started)
				starts <- started
				return err
			})
			sid, err := l.sup.StartAgent(wire.SessionStart{Agent: agent, Workspace: l.cfg.Workspace, Transport: wire.SessionTransportACP, RunID: "R0"})
			if err != nil {
				t.Fatal(err)
			}
			<-starts
			dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: sid, RunID: "R0", RequestID: "preflight",
				Reason: "permission_switch", PreflightMode: "yolo", PermissionResolve: true})
			var receipt wire.SessionKillResult
			if err := receiveResumeDaemonFrame(t, l, wire.TypeSessionKillResult).Decode(&receipt); err != nil || receipt.Status != wire.SessionKillAccepted {
				t.Fatalf("停前预检 = %+v, %v", receipt, err)
			}
			eventuallyWithin(t, 5*time.Second, "原进程退出", func() bool { return l.sup.acpSessionFor(sid) == nil })
			dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: sid, RunID: "N", PermissionMode: "yolo", PermissionResolve: true})
			select {
			case started := <-starts:
				if o := started.RuntimeOptions; o == nil || o.Permission != "yolo" || o.PermissionSource != wire.RuntimePermissionMachine {
					t.Fatalf("续接后的权限 = %+v", o)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("没有续接起来")
			}
		})
	}
}
