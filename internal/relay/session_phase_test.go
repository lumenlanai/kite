package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const (
	nativeTurnSID = "s_25036bfa-0000-4000-8000-000000000001"
	nativeTurnOne = "d:s_25036bfa-0000-4000-8000-000000000001:1"
	nativeTurnTwo = "d:s_25036bfa-0000-4000-8000-000000000001:2"
)

func TestReliableResumeDoneFromOlderDaemon(t *testing.T) {
	a, conn := newReliableResumeFixture(t)
	now := time.Now()
	var advance atomic.Int64
	a.sessions.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
	if _, _, err := a.sessions.DoneDurable(resumeTestSID, "killed", true); err != nil {
		t.Fatal(err)
	}
	first := sendResumeFixture(t, a, conn)
	admitResumeFixture(t, a, conn, 1, first)
	advance.Store(int64(90 * time.Second))
	a.expireResumeRuns()
	var kill wire.SessionKill
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill).Decode(&kill); err != nil || kill.RunID != "" {
		t.Fatalf("old daemon cancel = %+v, %v", kill, err)
	}
	a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionKillResult, wire.SessionKillResult{
		SessionID: kill.SessionID, RequestID: kill.RequestID, Status: wire.SessionKillFailed, Code: wire.SessionKillCodeNotFound,
	}))
	requireResumeFixtureState(t, a, wire.PhasePreparing, "", false)
	applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionDone, wire.SessionDone{
		SessionID: resumeTestSID, RunID: first.RunID, Code: "pty_spawn_failed",
	})
	requireResumeFixtureState(t, a, wire.PhaseEnded, "pty_spawn_failed", true)
	second := sendResumeFixture(t, a, conn)
	applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: first.RunID})
	for _, frame := range collectDaemonFrames(conn) {
		if frame.Type == wire.TypeSessionKill {
			t.Fatal("late ready closed a newer run on the older daemon")
		}
	}
	applyResumeFixtureFrame(t, a, conn, 4, wire.TypeSessionDone, wire.SessionDone{
		SessionID: resumeTestSID, RunID: second.RunID, Code: "resume_no_record",
	})
	requireResumeFixtureState(t, a, wire.PhaseEnded, "resume_no_record", false)
}

func TestNativeStartDoesNotReplaceRunningRelayTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy bool
	}{
		{name: "legacy", legacy: true},
		// 带 runId 的会话已有重叠轮次拒绝规则。撤掉旧式会话的修复，这一行仍通过。
		{name: "with_run_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, generation, runID := openRelayTurnForNativeStart(t, tc.legacy)
			applyNativeTurnTestFrame(t, a, 4, "native-start-1", "turn.started", wire.TurnStarted{
				SessionID: nativeTurnSID, RunID: runID, Generation: nativeTurnOne,
			})
			if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "turn_running" || s.PhaseGeneration != generation {
				t.Errorf("late native start changed the running relay turn: phase=%q generation=%q, want turn_running/%s", s.Phase, s.PhaseGeneration, generation)
			}
			if _, found, err := a.sessions.repo.LoadEventByGeneration(nativeTurnSID, "turn.started", nativeTurnOne); err != nil || found {
				t.Errorf("late native start history: found=%v err=%v, want no event", found, err)
			}
			applyNativeTurnTestFrame(t, a, 5, "relay-done", "turn.done", wire.TurnDone{
				SessionID: nativeTurnSID, RunID: runID, Generation: generation, Code: "completed", Message: "这一轮已完成，后台命令还在运行。",
				Background: []wire.BackgroundTask{{Type: "shell", Status: "running"}},
			})
			if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "ready" {
				t.Errorf("after relay turn.done: phase=%q, want ready", s.Phase)
			}
			if staged := admitNativeTurnTestWebMessage(t, a, "next-web"); staged {
				t.Error("web message after the relay turn ended entered the staged queue")
			}
			if list := nativeTurnTestStagedList(t, a); !slices.Equal(list.Turns, []string{"turn:" + generation}) {
				t.Errorf("staged queue turn ends=%v, want exactly the relay turn", list.Turns)
			}
		})
	}
}

func TestNativeCompletionWaitsForRelayTurnBeforeReleasingQueue(t *testing.T) {
	a, generation, _ := openRelayTurnForNativeStart(t, true)
	applyNativeTurnTestFrame(t, a, 4, "native-start-1", "turn.started", wire.TurnStarted{
		SessionID: nativeTurnSID, Generation: nativeTurnOne,
	})
	for _, id := range []string{"first-web", "second-web"} {
		if !admitNativeTurnTestWebMessage(t, a, id) {
			t.Fatalf("web message %q did not enter the staged queue during the running turn", id)
		}
	}
	applyNativeTurnTestFrame(t, a, 5, "native-done-1", "turn.done", wire.TurnDone{
		SessionID: nativeTurnSID, Generation: nativeTurnOne, Code: "completed", Message: "原生轮已完成。",
	})
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "turn_running" || s.PhaseGeneration != generation {
		t.Errorf("after native turn.done: phase=%q generation=%q, want turn_running/%s", s.Phase, s.PhaseGeneration, generation)
	}
	if list := nativeTurnTestStagedList(t, a); len(list.Items) != 2 || len(list.Turns) != 0 || len(list.Sent) != 0 {
		t.Errorf("native turn.done changed the staged queue: %+v", list)
	}
	applyNativeTurnTestFrame(t, a, 6, "relay-done", "turn.done", wire.TurnDone{
		SessionID: nativeTurnSID, Generation: generation, Code: "completed", Message: "Relay 轮已完成。",
		Background: []wire.BackgroundTask{{Type: "shell", Status: "running"}},
	})
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "ready" {
		t.Errorf("after relay turn.done: phase=%q, want ready", s.Phase)
	}
	if list := nativeTurnTestStagedList(t, a); !slices.Equal(list.Turns, []string{"turn:" + generation}) ||
		!slices.Equal(list.Sent, []string{"first-web"}) || len(list.Items) != 1 || list.Items[0].ID != "second-web" {
		t.Errorf("relay turn.done must release only the first queued message: %+v", list)
	}
	if _, err := a.deliveries.lookup(context.Background(), "alice", nativeTurnSID, "first-web"); err != nil {
		t.Errorf("released head did not reach delivery: %v", err)
	}
}

// 变异检验：如果把拒绝条件放宽为「在跑就拒绝所有原生开轮」，第二个原生代际就不能顶替第一个。
func TestNativeStartStillReplacesOlderNativeTurn(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "alice", "M1", "")
	seedTUISession(t, a, "M1", nativeTurnSID, "claude-code")
	applyNativeTurnTestFrame(t, a, 4, "native-start-1", "turn.started", wire.TurnStarted{
		SessionID: nativeTurnSID, Generation: nativeTurnOne,
	})
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "turn_running" || s.PhaseGeneration != nativeTurnOne {
		t.Fatalf("first native start: phase=%q generation=%q, want turn_running/%s", s.Phase, s.PhaseGeneration, nativeTurnOne)
	}
	applyNativeTurnTestFrame(t, a, 5, "native-start-2", "turn.started", wire.TurnStarted{
		SessionID: nativeTurnSID, Generation: nativeTurnTwo,
	})
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "turn_running" || s.PhaseGeneration != nativeTurnTwo {
		t.Errorf("second native start: phase=%q generation=%q, want turn_running/%s", s.Phase, s.PhaseGeneration, nativeTurnTwo)
	}
	applyNativeTurnTestFrame(t, a, 6, "native-done-2", "turn.done", wire.TurnDone{
		SessionID: nativeTurnSID, Generation: nativeTurnTwo, Code: "completed", Message: "第二个原生轮已完成。",
		Background: []wire.BackgroundTask{{Type: "shell", Status: "running"}},
	})
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "ready" {
		t.Errorf("after second native turn.done: phase=%q, want ready", s.Phase)
	}
}

func openRelayTurnForNativeStart(t *testing.T, legacy bool) (*App, string, string) {
	t.Helper()
	a := newTestApp()
	dc := seedOwnedMachine(a, "alice", "M1", "")
	var runID string
	if legacy {
		seedTUISession(t, a, "M1", nativeTurnSID, "claude-code")
	} else {
		prepared, _, err := a.sessions.prepareSession(wire.SessionStart{
			RequestedSessionID: nativeTurnSID, MachineID: "M1", Agent: "claude", Workspace: "~/work", StartedBy: "alice",
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		runID = prepared.RunID
		if err := a.sessions.Start(wire.SessionStarted{
			SessionID: nativeTurnSID, MachineID: "M1", Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, StartedBy: "alice", RunID: runID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "ready" || s.PhaseLegacy != legacy || (!legacy && (runID == "" || s.RunID != runID)) {
		t.Fatalf("session fixture not ready for legacy=%v: %+v", legacy, s)
	}
	d, frames := sendAndReady(t, a, dc, nativeTurnSID, "first-delivery", "queue")
	if len(frames) != 1 || frames[0].SessionID != nativeTurnSID || frames[0].Generation == "" || strings.HasPrefix(frames[0].Generation, "d:") {
		t.Fatalf("want a term.deliver with a relay generation, got %+v", frames)
	}
	generation := frames[0].Generation
	if s, _ := a.sessions.Get(nativeTurnSID); s.Phase != "turn_running" || s.PhaseGeneration != generation {
		t.Fatalf("the term.deliver generation did not open the relay turn: phase=%q generation=%q", s.Phase, s.PhaseGeneration)
	}
	a.noteSessionDelivered("M1", wire.TermDelivered{
		SessionID: nativeTurnSID, DeliveryID: daemonDeliveryID(d), Generation: generation, Outcome: "delivered",
	})
	return a, generation, runID
}

func applyNativeTurnTestFrame(t *testing.T, a *App, seq int64, id string, typ wire.Type, payload any) {
	t.Helper()
	f := mustFrame(t, typ, payload)
	f.MachineID, f.DeliveryID, f.SessionSeq = "M1", id, seq
	if err := a.applyTerminalInboxEvent(context.Background(), TerminalInboxEvent{
		MachineID: "M1", SessionID: nativeTurnSID, SessionSeq: seq, DeliveryID: id, Type: typ, Frame: f, ReceivedAt: time.Now(),
	}); err != nil {
		t.Fatalf("apply %s at sessionSeq %d: %v", typ, seq, err)
	}
}

func admitNativeTurnTestWebMessage(t *testing.T, a *App, id string) bool {
	t.Helper()
	out, staged, err := a.admitQueuedSend(context.Background(), nativeTurnSID, nil, stagedq.Message{
		ID: id, Text: "网页消息", Owner: "alice", Source: "web", At: time.Now().UnixMilli(),
	}, true, nil)
	if err != nil || !out.OK {
		t.Fatalf("admit web message %q: ok=%v err=%v", id, out.OK, err)
	}
	return staged
}

func nativeTurnTestStagedList(t *testing.T, a *App) stagedq.List {
	t.Helper()
	out, _, err := a.staged.apply(context.Background(), nativeTurnSID, stagedq.Op{Kind: stagedq.OpExpire})
	if err != nil {
		t.Fatal(err)
	}
	return out.List
}

func TestLateFrameCannotChangeResumedLifecycle(t *testing.T) {
	{
		a := newTestApp()
		seedOwnedMachine(a, "u-wait", "m-wait", "")
		seedTUISession(t, a, "m-wait", "s-wait", "claude-code")
		for i, step := range []struct {
			blocked bool
			episode uint64
		}{{true, 1}, {false, 0}, {true, 2}} {
			a.handleDaemonFrame("m-wait", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-wait", Blocked: step.blocked, Tool: "Bash"}))
			if s, _ := a.sessions.Get("s-wait"); s.Blocked != step.blocked {
				t.Fatalf("step %d: session blocked=%v, want %v", i, s.Blocked, step.blocked)
			}
		}
	}

	a := newTestApp()
	startNonLegacySession(t, a, "m", phaseTestSID)
	a.sessions.mu.Lock()
	a.sessions.sessions[phaseTestSID].RunID = "new-run"
	a.sessions.mu.Unlock()
	beforeMismatch, beforeMissing := phaseRejectedCount(t, a, "run_mismatch"), phaseRejectedCount(t, a, "missing_run_id")
	if a.phaseFrameAllowed("m", phaseTestSID, "old-run", wire.TypeSessionDone) || a.phaseFrameAllowed("m", phaseTestSID, "", wire.TypeTurnDone) {
		t.Fatal("old or missing run id must be rejected")
	}
	if !a.phaseFrameAllowed("m", phaseTestSID, "new-run", wire.TypeTurnDone) {
		t.Fatal("current lifecycle must be accepted")
	}
	if got := phaseRejectedCount(t, a, "run_mismatch") - beforeMismatch; got != 1 {
		t.Fatalf("late run id must increment the run_mismatch counter once, got %v", got)
	}
	if got := phaseRejectedCount(t, a, "missing_run_id") - beforeMissing; got != 1 {
		t.Fatalf("missing run id must increment the missing_run_id counter once, got %v", got)
	}
	if entries := a.audit.Query(AuditQuery{SessionID: phaseTestSID}); len(entries) != 0 {
		for _, entry := range entries {
			if string(entry.Kind) == "session.phase_frame_rejected" {
				t.Fatalf("diagnostic drops must not enter platform audit: %+v", entry)
			}
		}
	}
	if s, _ := a.sessions.Get(phaseTestSID); s.Phase != wire.PhaseReady || !s.Running {
		t.Fatalf("late frames changed state: %+v", s)
	}
}

func phaseRejectedCount(t *testing.T, a *App, reason string) float64 {
	t.Helper()
	families, err := a.metrics.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "kite_relay_session_phase_rejected_total" {
			continue
		}
		for _, m := range f.Metric {
			for _, l := range m.Label {
				if l.GetValue() == reason {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// 智能体自己开的一轮（启动时带的第一句话、终端里敲的）：阶段停在 ready，快照照样说得出这一轮在跑。
func TestAgentOpenedTurnShownWithoutChangingPhase(t *testing.T) {
	a := newTestApp()
	const sid = "s-own-turn"
	seedOwnedMachine(a, "u-own-turn", "m-own-turn", sid)
	web := fakeWebConn("u-own-turn", false)
	a.hub.addWeb(web)
	turn := func(state string) Session {
		t.Helper()
		a.handleDaemonFrame("m-own-turn", mustFrame(t, wire.TypeConvTurn, wire.ConvTurn{SessionID: sid, TurnKey: "native", State: state}))
		s, _ := a.sessions.Get(sid)
		return s
	}
	before, _ := a.sessions.Get(sid)
	open := turn(wire.ConvTurnRunning)
	if !open.TurnOpen || open.Phase != wire.PhaseReady || open.PhaseAt <= before.PhaseAt {
		t.Fatalf("agent-opened turn = %+v", open)
	}
	if done := turn(wire.ConvTurnDone); done.TurnOpen || done.PhaseAt <= open.PhaseAt {
		t.Fatalf("finished agent-opened turn = %+v", done)
	}
	// 一轮进行中断开、关闭，再接回来：那一轮不再算在跑。
	resume := func() bool { _, ok := a.sessions.Resume(sid); return ok }
	revive := func() bool { _, ok := a.sessions.Revive(sid, "r2", true, true); return ok }
	for _, tc := range []struct {
		name        string
		leave, back func() bool
	}{
		{"suspended", func() bool { return a.sessions.Suspend(sid, "") }, resume},
		{"ended while suspended", func() bool { return a.sessions.Suspend(sid, "") && a.sessions.DoneIfSuspended(sid, "machine_offline") }, revive},
		{"closed", func() bool { done, _, err := a.sessions.DoneDurable(sid, "exited", true); return done && err == nil }, revive},
	} {
		if s := turn(wire.ConvTurnRunning); !s.TurnOpen {
			t.Fatalf("%s: turn not shown: %+v", tc.name, s)
		}
		if !tc.leave() || !tc.back() {
			t.Fatalf("%s: could not leave and come back", tc.name)
		}
		if s, _ := a.sessions.Get(sid); s.TurnOpen || s.Phase != wire.PhaseReady {
			t.Fatalf("%s: back with the old turn: %+v", tc.name, s)
		}
	}
	// 经 relay 开的一轮由阶段说了算。
	turn(wire.ConvTurnRunning)
	if err := a.transitionAndPublish(sid, phaseTurnStarted, "", "g1", nil); err != nil {
		t.Fatal(err)
	}
	if s := turn(wire.ConvTurnRunning); s.TurnOpen || s.Phase != wire.PhaseTurnRunning {
		t.Fatalf("relay turn = %+v", s)
	}
}

func TestSessionShellsShownWithoutChangingPhase(t *testing.T) {
	a := newTestApp()
	const sid = "s-shells"
	dc := seedOwnedMachine(a, "u-shells", "m-shells", sid)
	web := fakeWebConn("u-shells", false)
	a.hub.addWeb(web)
	send := func(n int) {
		a.handleDaemonFrame("m-shells", mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: sid, Shells: n}))
	}
	before, _ := a.sessions.Get(sid)
	send(2)
	if s, _ := a.sessions.Get(sid); s.BackgroundShells != 0 {
		t.Fatal("old daemon set shell count")
	}
	dc.sessionShellsCap = true
	send(2)
	s, _ := a.sessions.Get(sid)
	if s.BackgroundShells != 2 || s.Phase != wire.PhaseReady || s.Running != before.Running || s.PhaseWaiting != before.PhaseWaiting {
		t.Fatalf("display telemetry changed lifecycle: %+v", s)
	}
	found := false
	for _, f := range collectDaemonFrames(web) {
		if f.Type == wire.TypeSessionPhase {
			var v wire.SessionPhase
			if f.Decode(&v) != nil || v.BackgroundShells != 2 || v.Phase != wire.PhaseReady {
				t.Fatalf("published phase: %+v", v)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("shell change did not publish session.phase")
	}
	for _, method := range []string{sessiontools.Get, sessiontools.List} {
		args := json.RawMessage(`{}`)
		if method == sessiontools.Get {
			args = json.RawMessage(`{"sessionId":"s-shells"}`)
		}
		result, err := a.sessionToolRead(context.Background(), "u-shells", method, args)
		raw, _ := json.Marshal(result)
		if err != nil || !strings.Contains(string(raw), `"backgroundShells":2`) {
			t.Fatalf("%s: %s %v", method, raw, err)
		}
	}
	dc.sessionShellsCap = false
	if err := a.publishCurrentPhase(sid); err != nil {
		t.Fatal(err)
	}
	for _, f := range collectDaemonFrames(web) {
		if f.Type == wire.TypeSessionPhase {
			var v wire.SessionPhase
			if f.Decode(&v) != nil || v.BackgroundShells != 0 {
				t.Fatalf("old daemon phase exposes count: %+v", v)
			}
		}
	}
	result, err := a.sessionToolRead(context.Background(), "u-shells", sessiontools.Get, json.RawMessage(`{"sessionId":"s-shells"}`))
	raw, _ := json.Marshal(result)
	if err != nil || strings.Contains(string(raw), "backgroundShells") {
		t.Fatalf("old reconnected daemon exposes stale count: %s %v", raw, err)
	}
	dc.sessionShellsCap = true
	send(0)
	s, _ = a.sessions.Get(sid)
	if s.BackgroundShells != 0 || s.Phase != before.Phase {
		t.Fatalf("zero: %+v", s)
	}
	// 智能体自己开的一轮里后台命令数变了：帧里也说得出这一轮在跑。
	a.handleDaemonFrame("m-shells", mustFrame(t, wire.TypeConvTurn, wire.ConvTurn{SessionID: sid, TurnKey: "native", State: wire.ConvTurnRunning}))
	collectDaemonFrames(web)
	send(2)
	var shown wire.SessionPhase
	if err := groupAwaitFrame(t, web, wire.TypeSessionPhase).Decode(&shown); err != nil || !shown.TurnOpen || shown.BackgroundShells != 2 || shown.Phase != wire.PhaseReady {
		t.Fatalf("phase during an agent-opened turn: %+v %v", shown, err)
	}
	if !a.sessions.Suspend(sid, "") {
		t.Fatal("suspend")
	}
	if s, _ = a.sessions.Get(sid); s.BackgroundShells != 0 {
		t.Fatal("suspend must clear")
	}
	if _, ok := a.sessions.Resume(sid); !ok {
		t.Fatal("resume")
	}
	send(2)
	a.handleDaemonFrame("m-shells", mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid, Code: "completed"}))
	send(2)
	if s, _ = a.sessions.Get(sid); s.BackgroundShells != 0 || s.Phase != wire.PhaseEnded {
		t.Fatalf("end or late frame: %+v", s)
	}
}

func TestDSHKeyMissingTurnFailsEitherOrder(t *testing.T) {
	ctx := context.Background()
	quiet := memberNoticeDebounce
	t.Cleanup(func() { memberNoticeDebounce = quiet })
	memberNoticeDebounce = 0
	memberTurn := func(t *testing.T, vendor string) (*App, *wsConn, string, sessionDelivery, string) {
		t.Helper()
		a, peer, _, hostTurn := hostWakeFixture(t, true)
		mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
			SessionID: "sMember", MachineID: "m1", Agent: vendor, Vendor: vendor,
			Transport: wire.SessionTransportACP, StartedBy: "userA",
		})
		d, err := a.queueSessionDelivery(ctx, "userA", "sMember", "first", "插一句", "web", nil, deliveryOpts{WhenBusy: "queue"})
		if err != nil {
			t.Fatal(err)
		}
		termDelivers(peer)
		a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: "sMember", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
		sent := termDelivers(peer)
		if len(sent) != 1 || sent[0].Generation == "" {
			t.Fatal("first delivery did not start a turn")
		}
		return a, peer, hostTurn, d, sent[0].Generation
	}
	unconfirmedTurn := func(t *testing.T, a *App, d sessionDelivery, gen string) {
		t.Helper()
		a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: "sMember", DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: wire.DeliverWritten})
		a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: "sMember", DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: wire.DeliverNotConfirmed, Reason: wire.DeliverReasonUncertain})
		origNow := a.deliveries.now
		base := a.deliveries.timeNow()
		a.deliveries.now = func() time.Time { return base.Add(2 * sessionDeliveryReplayWindow) }
		a.expireUnconfirmedTurns(ctx)
		a.deliveries.now = origNow
		stored, found, err := a.sessions.TurnDoneByGeneration("sMember", gen)
		if err != nil || !found {
			t.Fatalf("unconfirmed turn was not settled: found=%v err=%v", found, err)
		}
		var done wire.TurnDone
		if stored.Frame.Decode(&done) != nil || done.Code != turnInputUnconfirmedCode {
			t.Fatalf("unconfirmed record = %+v, want %q", done, turnInputUnconfirmedCode)
		}
	}
	memberKinds := func(t *testing.T, a *App) []string {
		t.Helper()
		events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []string
		for _, ev := range events {
			if ev.SessionID == "sMember" {
				kinds = append(kinds, ev.Kind)
			}
		}
		return kinds
	}
	for _, row := range []struct{ vendor, tc string }{
		{"deepseek-harness", "delivery-first"}, {"deepseek-harness", "turn-first"},
		{"antigravity", "delivery-first"}, {"antigravity", "turn-first"},
		{"deepseek-harness", "ready"}, {"deepseek-harness", "quota-delivery-first"},
	} {
		tc := row.tc
		t.Run(row.vendor+"/"+tc, func(t *testing.T) {
			// 余额不足：电脑端先到的送达回执是笼统原因，带码的 turn.done 随后到，不能被它顶掉。
			reason, code, quota := wire.DeliverReasonKeyMissing, wire.DeliverReasonKeyMissing, tc == "quota-delivery-first"
			if quota {
				reason, code = wire.DeliverReasonAgentError, wire.DSRErrorAgentQuotaExhausted
			} else if row.vendor == "antigravity" {
				reason, code = wire.DeliverReasonAgentError, wire.DSRErrorAgentError
			}
			// 成员挂在行动主持名下：报错停下时主持要收到提醒。
			a, peer, _, _ := hostWakeFixture(t, true)
			web := fakeWebConn("userA", false)
			a.hub.addWeb(web)
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
				SessionID: "sMember", MachineID: "m1", Agent: row.vendor, Vendor: row.vendor,
				Transport: wire.SessionTransportACP, StartedBy: "userA",
			})
			send := func(id string) (sessionDelivery, []wire.TermDeliver) {
				d, err := a.queueSessionDelivery(ctx, "userA", "sMember", id, "插一句", "web", nil, deliveryOpts{WhenBusy: "queue"})
				if err != nil {
					t.Fatal(err)
				}
				termDelivers(peer)
				a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: "sMember", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
				return d, termDelivers(peer)
			}
			if tc != "ready" {
				d, sent := send("first")
				if len(sent) != 1 || sent[0].Generation == "" {
					t.Fatal("first delivery did not start a turn")
				}
				gen := sent[0].Generation
				notify := func(outcome, reason string) {
					a.noteSessionDelivered("m1", wire.TermDelivered{
						SessionID: "sMember", DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: outcome, Reason: reason, TurnDoneFollows: quota,
					})
				}
				notify(wire.DeliverWritten, "")
				done := func() {
					f := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{
						SessionID: "sMember", Generation: gen, Code: code,
					})
					if err := a.applyReliableTurnDone(ctx, TerminalInboxEvent{MachineID: "m1", SessionID: "sMember", DeliveryID: "done-" + tc, Type: f.Type, Frame: f}); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "turn-first" {
					done()
				}
				notify(wire.DeliverFailed, reason)
				if tc == "delivery-first" || quota {
					done()
				}
				s, _ := a.sessions.Get("sMember")
				if s.Phase != wire.PhaseTurnFailed || s.Code != code {
					t.Errorf("failure phase = %s/%s", s.Phase, s.Code)
				}
				published := false
				for _, f := range collectDaemonFrames(web) {
					var phase wire.SessionPhase
					if f.Type == wire.TypeSessionPhase && f.Decode(&phase) == nil && phase.Phase == wire.PhaseTurnFailed && phase.Code == code {
						published = true
					}
				}
				if !published {
					t.Error("failure phase was not published")
				}
				events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 100)
				if err != nil {
					t.Fatal(err)
				}
				var kinds []string
				for _, ev := range events {
					if ev.SessionID == "sMember" {
						kinds = append(kinds, ev.Kind)
					}
				}
				if !slices.Equal(kinds, []string{sessiontools.EventSessionStatus}) {
					t.Fatalf("member events = %v, want exactly one session.status", kinds)
				}
				for range 2 {
					if err := a.dispatchMemberNotices(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if got := hostNotices(t, peer); len(got) != 1 || !strings.Contains(got[0].Text, "报错中断了") {
					t.Fatalf("host notices = %+v, want one error notice", got)
				}
			}
			next, sent := send("next")
			if len(sent) != 1 || sent[0].Generation == "" {
				t.Fatal("queued delivery did not start the next turn")
			}
			// rc5：重发撞上 daemon 正在写这一条，回的是带同一代际的等待；代际不能丢，随后的送达结果照常配上。
			reply := func(outcome, reason string) {
				a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: "sMember", DeliveryID: daemonDeliveryID(next), Generation: sent[0].Generation, Outcome: outcome, Reason: reason})
			}
			reply(wire.DeliverWaiting, wire.WaitTurn)
			reply(wire.DeliverDelivered, "")
			if row, err := a.deliveries.lookup(ctx, "userA", "sMember", next.DeliveryID); err != nil || row.State != "done" || row.Outcome != wire.DeliverDelivered {
				t.Fatalf("delivered reply was not paired after a waiting replay: %+v err=%v", row, err)
			}
		})
	}
	t.Run("unconfirmed-then-error", func(t *testing.T) {
		a, peer, _, d, gen := memberTurn(t, "deepseek-harness")
		unconfirmedTurn(t, a, d, gen)
		done := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "sMember", Generation: gen, Code: wire.DSRErrorAgentError, Message: "upstream refused"})
		for range 2 {
			if err := a.applyReliableTurnDone(ctx, TerminalInboxEvent{MachineID: "m1", SessionID: "sMember", DeliveryID: "done-unconfirmed-error", Type: done.Type, Frame: done, ReceivedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		if kinds := memberKinds(t, a); !slices.Equal(kinds, []string{sessiontools.EventSessionStatus}) {
			t.Fatalf("member events = %v, want exactly one session.status", kinds)
		}
		for range 2 {
			if err := a.dispatchMemberNotices(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := hostNotices(t, peer); len(got) != 1 || !strings.Contains(got[0].Text, "报错中断了") {
			t.Fatalf("host notices = %+v, want one error notice", got)
		}
	})
	t.Run("unconfirmed-then-completed", func(t *testing.T) {
		a, peer, hostTurn, d, gen := memberTurn(t, "deepseek-harness")
		unconfirmedTurn(t, a, d, gen)
		done := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "sMember", Generation: gen, Code: "completed", Message: "做完了"})
		for range 2 {
			if err := a.applyReliableTurnDone(ctx, TerminalInboxEvent{MachineID: "m1", SessionID: "sMember", DeliveryID: "done-unconfirmed-completed", Type: done.Type, Frame: done, ReceivedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		if kinds := memberKinds(t, a); !slices.Equal(kinds, []string{sessiontools.EventSessionIdle}) {
			t.Fatalf("member events = %v, want exactly one session.idle", kinds)
		}
		endTurn(t, a, "sLead", hostTurn)
		for range 2 {
			if err := a.dispatchMemberNotices(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := hostNotices(t, peer); len(got) != 1 || !strings.Contains(got[0].Text, "这一轮做完了") {
			t.Fatalf("host notices = %+v, want one completion notice", got)
		}
	})
	t.Run("legacy-stream-replay-ignored", func(t *testing.T) {
		a, peer, id, _ := hostWakeFixture(t, true)
		if err := a.memberPrefs.set(ctx, "userA", memberEventPrefs{TaskID: id, Events: []string{sessiontools.EventSessionStatus}, Version: 2}); err != nil {
			t.Fatal(err)
		}
		first, ok := a.prepareTurnStarted("sMember")
		if !ok {
			t.Fatal("cannot open the first member turn")
		}
		second, reason, ok := a.prepareUserTurnStartedReason("sMember")
		if !ok || second.Generation == "" || second.Generation == first.Generation {
			t.Fatalf("cannot supersede the member turn: reason=%s ok=%v", reason, ok)
		}
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "sMember", Generation: first.Generation, Code: wire.DSRErrorAgentError}))
		stored, found, err := a.sessions.TurnDoneByGeneration("sMember", first.Generation)
		if err != nil || !found || stored.DeliveryID != "" || stored.Frame.MachineID != "" {
			t.Fatalf("legacy record setup: found=%v delivery=%q machine=%q err=%v", found, stored.DeliveryID, stored.Frame.MachineID, err)
		}
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "sMember", Generation: second.Generation, Code: "completed"}))
		if s, _ := a.sessions.Get("sMember"); s.Phase != wire.PhaseReady {
			t.Fatalf("member phase after second turn = %q, want ready", s.Phase)
		}
		replay := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "sMember", Generation: first.Generation, Code: wire.DSRErrorAgentError})
		if err := a.applyReliableTurnDone(ctx, TerminalInboxEvent{MachineID: "m1", SessionID: "sMember", DeliveryID: "legacy-replay", Type: replay.Type, Frame: replay, ReceivedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if kinds := memberKinds(t, a); !slices.Equal(kinds, []string{sessiontools.EventSessionIdle}) {
			t.Fatalf("member events = %v, want only the second turn's session.idle", kinds)
		}
		for range 2 {
			if err := a.dispatchMemberNotices(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := hostNotices(t, peer); len(got) != 0 {
			t.Fatalf("legacy replay produced late notices: %+v", got)
		}
	})
	t.Run("non-dsh-acp-mismatched-receipt", func(t *testing.T) {
		a, _, _, d, gen := memberTurn(t, "antigravity")
		a.noteSessionDelivered("m1", wire.TermDelivered{
			SessionID: "sMember", DeliveryID: daemonDeliveryID(d), Generation: "stale-generation",
			Outcome: wire.DeliverFailed, Reason: wire.DeliverReasonAgentError,
		})
		if s, _ := a.sessions.Get("sMember"); s.Phase != wire.PhaseTurnRunning || s.PhaseGeneration != gen {
			t.Fatalf("mismatched failure receipt changed the current turn: %+v", s)
		}
		if _, found, err := a.sessions.TurnDoneByGeneration("sMember", gen); err != nil || found {
			t.Fatalf("mismatched failure receipt ended the turn: found=%v err=%v", found, err)
		}
		if row, err := a.deliveries.lookup(ctx, "userA", "sMember", d.DeliveryID); err != nil || row.State == "failed" || row.Outcome == wire.DeliverFailed {
			t.Fatalf("mismatched failure receipt marked delivery failed: %+v err=%v", row, err)
		}
		// 不带轮次的合法失败回执不能一起忽略：仍要结案，免得送达一直挂着。
		a.noteSessionDelivered("m1", wire.TermDelivered{
			SessionID: "sMember", DeliveryID: daemonDeliveryID(d),
			Outcome: wire.DeliverFailed, Reason: wire.DeliverReasonAgentError,
		})
		if s, _ := a.sessions.Get("sMember"); s.Phase != wire.PhaseTurnFailed || s.Code != wire.DeliverReasonAgentError {
			t.Fatalf("empty-generation failure receipt was ignored: phase=%s code=%s", s.Phase, s.Code)
		}
	})
}

// 阶段时刻 PhaseAt：Phase / PhaseWaiting / BackgroundShells 任一变化就严格增大（同一毫秒内连变也分得出先后），
// 没变化的重复写入不动；session.phase 帧的 at 与快照的 PhaseAt 是同一个值。
func TestPhaseAtOrdersFrameAndSnapshot(t *testing.T) {
	a := newTestApp()
	const sid = "s-phaseat"
	dc := seedOwnedMachine(a, "u-phaseat", "m-phaseat", sid)
	dc.sessionShellsCap = true
	web := fakeWebConn("u-phaseat", false)
	a.hub.addWeb(web)
	fixed := time.Now()
	a.sessions.now = func() time.Time { return fixed } // 固定时钟：所有步骤落在同一毫秒
	cur := func() Session {
		s, _ := a.sessions.Get(sid)
		return s
	}
	frameAt := func() int64 {
		t.Helper()
		if err := a.publishCurrentPhase(sid); err != nil {
			t.Fatal(err)
		}
		at := int64(-1)
		for _, f := range collectDaemonFrames(web) {
			var v wire.SessionPhase
			if f.Type == wire.TypeSessionPhase && f.Decode(&v) == nil {
				at = v.At
			}
		}
		return at
	}
	prev := cur().PhaseAt
	if prev == 0 {
		t.Fatal("会话必须带阶段时刻")
	}
	for _, step := range []struct {
		name string
		do   func()
	}{
		{"开轮", func() {
			if err := a.transitionAndPublish(sid, phaseTurnStarted, "", "g1", nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"置等待", func() { a.sessions.SetBlocked(sid, true, "Bash") }},
		{"一轮结束", func() {
			if err := a.transitionAndPublish(sid, phaseTurnSucceeded, "", "g1", nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"后台任务数 0→2", func() { a.sessions.SetBackgroundShells(sid, 2) }},
		{"后台任务数 2→0", func() { a.sessions.SetBackgroundShells(sid, 0) }},
		{"后台任务数再 0→2", func() { a.sessions.SetBackgroundShells(sid, 2) }},
		{"挂起", func() { a.sessions.Suspend(sid, "") }},
	} {
		step.do()
		got := cur().PhaseAt
		if got <= prev {
			t.Fatalf("%s：PhaseAt %d 没有比上一步 %d 更大", step.name, got, prev)
		}
		if at := frameAt(); at != got {
			t.Fatalf("%s：帧 at=%d 与快照 PhaseAt=%d 不是同一个值", step.name, at, got)
		}
		prev = got
	}
	if _, ok := a.sessions.Resume(sid); !ok {
		t.Fatal("resume")
	}
	a.sessions.SetBackgroundShells(sid, 0)
	if got := cur().PhaseAt; got != prev {
		t.Fatalf("三项都没变的写入不该改 PhaseAt：%d → %d", prev, got)
	}
	if at := frameAt(); at != prev {
		t.Fatalf("没变化时帧 at=%d 应仍是 %d", at, prev)
	}
}

func TestReopenClearsOriginalStartRequest(t *testing.T) {
	for _, carrier := range []string{"original_start_failure", "container_ready"} {
		t.Run(carrier, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
				SessionID: resumeTestSID, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
				RequestID: "original-start", Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true,
			})
			_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
			resume := sendResumeFixture(t, a, conn)
			if s, _ := a.sessions.Get(resumeTestSID); s.StartRequestID != "" || !s.startRequestIDAt.IsZero() {
				t.Fatalf("original start request on reopened session: %s at %v", s.StartRequestID, s.startRequestIDAt)
			}
			if carrier == "original_start_failure" {
				a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: resumeTestSID, Code: "start_failed"}))
				requireResumeFixtureState(t, a, wire.PhaseEnded, "start_failed", true)
				return
			}
			conn.containerMode = true
			admitResumeFixture(t, a, conn, 1, resume)
			applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
			requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
		})
	}
}

func sendResumeFixture(t *testing.T, a *App, conn *wsConn) wire.SessionResume {
	t.Helper()
	if code := a.reopenSessionAs(t.Context(), resumeTestOwner, resumeTestSID, "", ""); code != "" {
		t.Fatalf("reopen: %s", code)
	}
	var request wire.SessionResume
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&request); err != nil {
		t.Fatal(err)
	}
	return request
}

func requireResumeFixtureState(t *testing.T, a *App, phase wire.SessionPhaseValue, code string, resumable bool) {
	t.Helper()
	s, found := a.sessions.Get(resumeTestSID)
	if !found || s.Phase != phase || s.Code != code || s.Resumable != resumable {
		t.Fatalf("phase=%s code=%s resumable=%t; want %s %s %t", s.Phase, s.Code, s.Resumable, phase, code, resumable)
	}
}

func TestReconcileReviveKeepsRun(t *testing.T) {
	t.Run("fresh ACP start survives reconnect before acknowledgement", func(t *testing.T) {
		for _, report := range []string{"matching", "stale", "legacy", "legacy_unreadable", "legacy_capped"} {
			matching := report != "stale"
			a := newTestApp()
			seedOwnedMachine(a, "userA", "m1", "")
			s, _, err := a.sessions.prepareSession(wire.SessionStart{
				RequestedSessionID: nativeTurnSID, MachineID: "m1", StartedBy: "userA",
				Agent: "agy", Workspace: "~/work", Transport: wire.SessionTransportACP,
			}, false)
			if err != nil {
				t.Fatal(err)
			}
			hello := wire.Hello{HasRunningSessions: true, StartingRuns: []wire.RunningRun{{SessionID: s.ID, RunID: s.RunID}}}
			if !matching {
				hello.StartingRuns[0].RunID = "stale-run"
			}
			if strings.HasPrefix(report, "legacy") {
				// An older daemon has no StartingRuns; the in-lease member reservation keeps the start alive.
				// legacy_capped carries CapHelloStartingRunsV1 despite its old version: an empty list means nothing is starting.
				hello = wire.Hello{HasRunningSessions: true, Version: "0.48.3"}
				if report == "legacy_capped" {
					hello.Version = "0.42.0"
					hello.Caps = []string{wire.CapHelloStartingRunsV1}
					matching = false
				}
				if _, _, err := a.actionGrants.reserveRow(t.Context(), memberReservation{SessionID: s.ID, TaskID: "t1", Owner: "userA", MachineID: "m1", Kind: reservationKindStart}); err != nil {
					t.Fatal(err)
				}
			}
			if report == "legacy_unreadable" {
				// A failed reservation read is unknown, not "nothing starting": the start is kept.
				unreadable, err := sql.Open("mysql", "kite:kite@tcp(127.0.0.1:1)/unreadable")
				if err != nil {
					t.Fatal(err)
				}
				_ = unreadable.Close()
				a.actionGrants.db = unreadable
			}
			if !a.reconcileDaemonSessions("m1", hello, a.helloStartingFor("m1", hello), false, 0) {
				t.Fatal("hello reconciliation failed")
			}
			current, _ := a.sessions.Get(s.ID)
			if !matching {
				if current.Phase != wire.PhaseEnded || current.Code != reconcileAbsentCode {
					t.Fatalf("a different run protected an absent session: %+v", current)
				}
				continue
			}
			if current.Phase != wire.PhasePreparing || current.EndedAt != nil {
				t.Fatalf("reconnect ended a start still in flight: %+v", current)
			}
			if strings.HasPrefix(report, "legacy") {
				continue
			}
			started := mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
				SessionID: s.ID, RunID: s.RunID, RequestID: "agy-start", Agent: s.Agent,
				Vendor: "antigravity", StartedBy: s.StartedBy, Workspace: s.Workspace,
				Transport: s.Transport, AwaitReady: true,
			})
			if err := a.applyReliableSessionStarted(t.Context(), TerminalInboxEvent{
				MachineID: "m1", Frame: started, DeliveryID: "agy-started",
			}); err != nil {
				t.Fatal(err)
			}
			if err := a.applySessionReadyFact("m1", wire.SessionReady{SessionID: s.ID, RunID: s.RunID, RequestID: "agy-start"}); err != nil {
				t.Fatal(err)
			}
			if ready, _ := a.sessions.Get(s.ID); ready.Phase != wire.PhaseReady || ready.RunID != s.RunID {
				t.Fatalf("startup did not reach ready for the same run: %+v", ready)
			}
		}
	})
	for _, tc := range []struct {
		name  string
		phase wire.SessionPhaseValue
	}{
		{"preparing_then_ready", wire.PhasePreparing},
		{"already_ready", wire.PhaseReady},
		{"legacy_hello", wire.PhaseReady},
		{"conflict", wire.PhaseEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			conn.runCancelCap = true
			if _, _, err := a.sessions.DoneDurable(resumeTestSID, "closed", true); err != nil {
				t.Fatal(err)
			}
			resume := sendResumeFixture(t, a, conn)
			if resume.RunID == "" {
				t.Fatal("resume command needs a run ID")
			}
			admitResumeFixture(t, a, conn, 1, resume)
			if ended, _, err := a.sessions.DoneDurable(resumeTestSID, reconcileAbsentCode, true); !ended || err != nil {
				t.Fatalf("mark absent: ended=%t err=%v", ended, err)
			}
			hello := wire.Hello{MachineID: resumeTestMachine, HasRunningSessions: true, RunningSessions: []string{resumeTestSID}}
			reportedRun := resume.RunID
			var before dto.Metric
			if tc.name == "conflict" {
				reportedRun = "M"
				if err := Metrics().reconcileRunConflict.Write(&before); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name != "legacy_hello" {
				hello.RunningRuns = []wire.RunningRun{{SessionID: resumeTestSID, RunID: reportedRun, Ready: tc.phase != wire.PhasePreparing}}
			}
			if !a.reconcileDaemonSessions(resumeTestMachine, hello, a.helloStartingFor(resumeTestMachine, hello), false, 0) {
				t.Fatal("reconciliation failed")
			}
			current, found := a.sessions.Get(resumeTestSID)
			if !found || current.RunID != resume.RunID || current.Phase != tc.phase {
				t.Fatalf("reconciled lifecycle = %+v, want run %q and phase %s", current, resume.RunID, tc.phase)
			}
			if tc.name == "conflict" {
				if current.EndedAt == nil || current.Code != reconcileAbsentCode || !current.Resumable {
					t.Fatalf("conflicting report changed the stored end: %+v", current)
				}
				requireResumeCancelFrame(t, conn, "M")
				var after dto.Metric
				if err := Metrics().reconcileRunConflict.Write(&after); err != nil {
					t.Fatal(err)
				}
				if delta := after.GetCounter().GetValue() - before.GetCounter().GetValue(); delta != 1 {
					t.Fatalf("run conflict counter changed by %g, want 1", delta)
				}
				return
			}
			if current.EndedAt != nil {
				t.Fatalf("revived run is still ended: %+v", current)
			}
			switch tc.name {
			case "preparing_then_ready":
				applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
				requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
				for _, frame := range collectDaemonFrames(conn) {
					if frame.Type == wire.TypeSessionKill {
						t.Fatal("reconciliation killed the revived run")
					}
				}
			case "already_ready":
				applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionDone, wire.SessionDone{
					SessionID: resumeTestSID, RunID: resume.RunID, Code: "killed", Resumable: true,
				})
				ended, _ := a.sessions.Get(resumeTestSID)
				if ended.EndedAt == nil || ended.Code != "killed" {
					t.Fatalf("revived run did not accept its end: %+v", ended)
				}
			}
		})
	}
}

func TestReliableResumeRunBudgets(t *testing.T) {
	for _, name := range []string{"admission_expiry", "ready_expiry", "cancellation_expiry", "tracking_scope", "restart_replay", "done_clears_failure"} {
		t.Run(name, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			conn.runCancelCap = true
			var offset atomic.Int64
			base := time.Now()
			a.sessions.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
			at := func(elapsed time.Duration) {
				offset.Store(int64(elapsed))
				a.expireResumeRuns()
			}
			if name == "tracking_scope" {
				testResumeTrackingScope(t, a, conn, at)
				return
			}
			_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
			resume := sendResumeFixture(t, a, conn)
			if name == "admission_expiry" {
				at(60 * time.Second)
				requireResumeFixtureState(t, a, wire.PhaseEnded, "resume_no_response", true)
				for _, f := range collectDaemonFrames(conn) {
					if f.Type == wire.TypeSessionKill {
						t.Fatal("admission expiry sent a kill")
					}
				}
				ack := applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionStarted, wire.SessionStarted{
					SessionID: resumeTestSID, MachineID: resumeTestMachine, RunID: resume.RunID, AwaitReady: true,
				})
				if ack.IsAccepted() || ack.Reason != "run_not_current" {
					t.Fatalf("late started got %+v", ack)
				}
				return
			}
			if name == "done_clears_failure" {
				a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionError, wire.SessionError{
					SessionID: resumeTestSID, RunID: resume.RunID, Code: "agent_not_logged_in",
				}))
				requireResumeFixtureState(t, a, wire.PhasePreparing, "", false)
				applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{
					SessionID: resumeTestSID, RunID: resume.RunID, Code: "agent_not_logged_in", Resumable: true,
				})
				requireResumeFixtureState(t, a, wire.PhaseEnded, "agent_not_logged_in", true)
				if s, _ := a.sessions.Get(resumeTestSID); s.ResumeFailure != "agent_not_logged_in" || a.resumeInflight.active(resumeTestSID) {
					t.Fatalf("failed run not settled: %+v", s)
				}
				next := sendResumeFixture(t, a, conn)
				applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionDone, wire.SessionDone{
					SessionID: resumeTestSID, RunID: next.RunID, Code: "resume_failed",
				})
				requireResumeFixtureState(t, a, wire.PhaseEnded, "resume_failed", false)
				return
			}
			admitResumeFixture(t, a, conn, 1, resume)
			if name == "restart_replay" {
				testResumeStartedRestart(t, a, resume)
				return
			}
			at(90 * time.Second)
			requireResumeCancelFrame(t, conn, resume.RunID)
			requireResumeFixtureState(t, a, wire.PhasePreparing, "", false)
			if name == "ready_expiry" {
				applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionDone, wire.SessionDone{
					SessionID: resumeTestSID, RunID: resume.RunID, Code: "resume_cancelled", Resumable: true,
				})
				requireResumeFixtureState(t, a, wire.PhaseEnded, "resume_cancelled", true)
				return
			}
			at(120 * time.Second)
			requireResumeFixtureState(t, a, wire.PhaseEnded, "run_cancel_unconfirmed", true)
			applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
			requireResumeCancelFrame(t, conn, resume.RunID)
			applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionDone, wire.SessionDone{
				SessionID: resumeTestSID, RunID: resume.RunID, Code: "killed", Resumable: true,
			})
			requireResumeFixtureState(t, a, wire.PhaseEnded, "killed", true)
		})
	}
}

func testResumeTrackingScope(t *testing.T, a *App, conn *wsConn, advance func(time.Duration)) {
	t.Helper()
	const fresh = "s_25036bfa-0000-4000-8000-000000000010"
	_, _, err := a.sessions.prepareSession(wire.SessionStart{
		RequestedSessionID: fresh, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
		Agent: "claude", Workspace: "~/work",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
		SessionID: resumeTestSID, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", Transport: wire.SessionTransportACP,
	})
	_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
	acp := sendResumeFixture(t, a, conn)
	advance(10 * time.Minute)
	requireResumeFixtureState(t, a, wire.PhasePreparing, "", false)
	if s, _ := a.sessions.Get(fresh); s.Phase != wire.PhasePreparing {
		t.Fatalf("new start changed phase to %s", s.Phase)
	}
	if entry := a.resumeRuns.get(resumeTestSID, acp.RunID); entry.state != resumeRunUnknown {
		t.Fatal("ordinary ACP resume entered the deadline table")
	}

	_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
	_, _ = a.sessions.ClearPendingResume(resumeTestSID, "")
	a.resumeInflight.clear(resumeTestSID)
	switching := &permissionSwitch{machineID: resumeTestMachine, step: permissionStepStopping}
	a.permissionSwitching = map[string]*permissionSwitch{resumeTestSID: switching}
	var dispatch resumeDispatch
	if code := a.reopenSessionAsWithDispatch(t.Context(), resumeTestOwner, resumeTestSID, "permission_switch", "auto", &dispatch); code != "" {
		t.Fatal(code)
	}
	var resume wire.SessionResume
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&resume); err != nil {
		t.Fatal(err)
	}
	advance(10*time.Minute + 100*time.Second)
	ack := applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: resumeTestSID, MachineID: resumeTestMachine, RunID: resume.RunID, RequestID: resume.RequestID,
		Agent: "claude", Vendor: "claude-code", StartedBy: resumeTestOwner, Workspace: "~/work",
		Transport: wire.SessionTransportACP, AwaitReady: true, PermissionMode: "auto",
	})
	if !ack.IsAccepted() {
		t.Fatalf("ACP missed its admission budget: %+v", ack)
	}
	advance(10*time.Minute + 189*time.Second)
	applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
	requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
}

func testResumeStartedRestart(t *testing.T, previous *App, resume wire.SessionResume) {
	t.Helper()
	a := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{TerminalInbox: previous.terminalInbox, Repo: previous.sessions.repo})
	a.terminalInboxReady = true
	if err := a.sessions.Hydrate(); err != nil {
		t.Fatal(err)
	}
	conn := seedOwnedMachine(a, resumeTestOwner, resumeTestMachine, "")
	conn.eventAckCap, conn.runCancelCap = true, true
	if _, found := a.sessions.Get(resumeTestSID); !found {
		t.Fatal("restarted relay did not hydrate the session")
	}
	if !a.reconcileDaemonSessions(resumeTestMachine, wire.Hello{HasRunningSessions: true, ResumableSessions: []string{resumeTestSID}}, a.helloStartingFor(resumeTestMachine, wire.Hello{HasRunningSessions: true, ResumableSessions: []string{resumeTestSID}}), false, 0) {
		t.Fatal("reconnect reconciliation failed")
	}
	requireResumeFixtureState(t, a, wire.PhaseEnded, reconcileAbsentCode, true)
	admitResumeFixture(t, a, conn, 1, resume)
	applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
	requireResumeCancelFrame(t, conn, resume.RunID)
}

func requireResumeCancelFrame(t *testing.T, conn *wsConn, runID string) {
	t.Helper()
	var cmd wire.SessionKill
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill).Decode(&cmd); err != nil || cmd.RunID != runID || cmd.SessionID != resumeTestSID {
		t.Fatalf("kill = %+v, %v; want run %q", cmd, err, runID)
	}
}

func TestNewStartDoneResumabilityIsUnchanged(t *testing.T) {
	a, conn := newReliableResumeFixture(t)
	s, _ := a.sessions.Get(resumeTestSID)
	applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, Code: "pty_spawn_failed"})
	if ended, _ := a.sessions.Get(s.ID); ended.EndedAt == nil || ended.Resumable {
		t.Fatalf("new start done = %+v", ended)
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var advance atomic.Int64
	waitUpgradeExecutorIdle(t, a, s.MachineID)
	a.sessions.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
	reopened, ok := a.sessions.Reopen(s.ID, true)
	if !ok || !reopened.UpdatedAt.Equal(now) {
		t.Fatalf("reopen did not advance activity: %+v", reopened)
	}
	a.sessions.Suspend(s.ID, "relay_restart")
	advance.Store(int64(time.Hour))
	revived, ok := a.sessions.Resume(s.ID)
	if !ok || !revived.UpdatedAt.Equal(reopened.UpdatedAt) {
		t.Fatalf("passive resume advanced activity: %+v", revived)
	}
	endedAt := a.sessions.now()
	a.sessions.Done(s.ID, "daemon_replaced")
	advance.Store(int64(25 * time.Hour))
	a.sessions.SetResumable(s.ID, true)
	a.sessions.ReconcileResumable(resumeTestMachine, nil, true)
	if _, err := a.sessions.SetTitle(s.ID, "Renamed after closing"); err != nil {
		t.Fatal(err)
	}
	a.sessions.SetDaemonTurnSeq(s.ID, 42)
	applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionDone, wire.SessionDone{SessionID: s.ID, Code: "completed"})
	got, _ := a.sessions.Get(s.ID)
	if !got.UpdatedAt.Equal(endedAt) || got.Code != "completed" {
		t.Fatalf("terminal refinement activity=%v code=%s", got.UpdatedAt, got.Code)
	}
	rows, err := a.sessions.repo.LoadSessions()
	if err != nil || len(rows) != 1 || !rows[0].UpdatedAt.Equal(endedAt) {
		t.Fatalf("durable activity was changed: %+v, %v", rows, err)
	}
}
