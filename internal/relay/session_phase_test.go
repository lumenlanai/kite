package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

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
	if _, _, err := a.sessions.DoneDurable(resumeTestSID, "killed", true); err != nil {
		t.Fatal(err)
	}
	for i, code := range []string{"pty_spawn_failed", "resume_no_record"} {
		if failure := a.reopenSessionAs(t.Context(), resumeTestOwner, resumeTestSID, "", ""); failure != "" {
			t.Fatalf("reopen: %s", failure)
		}
		var resume wire.SessionResume
		if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&resume); err != nil {
			t.Fatal(err)
		}
		applyResumeFixtureFrame(t, a, conn, int64(2*i+1), wire.TypeSessionDone, wire.SessionDone{
			SessionID: resumeTestSID, RunID: resume.RunID, Code: code,
		})
		if session, _ := a.sessions.Get(resumeTestSID); session.EndedAt == nil || session.Resumable != (i == 0) {
			t.Fatalf("%s: phase=%s resumable=%t", code, session.Phase, session.Resumable)
		}
	}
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
	}, nil)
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
	send(2)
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
	for _, tc := range []string{"delivery-first", "turn-first", "ready"} {
		t.Run(tc, func(t *testing.T) {
			a := newTestApp()
			peer := seedOwnedMachine(a, "alice", "M1", "")
			web := fakeWebConn("alice", false)
			a.hub.addWeb(web)
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
				SessionID: phaseTestSID, MachineID: "M1", Agent: "deepseek", Vendor: "deepseek-harness",
				Transport: wire.SessionTransportACP, StartedBy: "alice",
			})
			if tc != "ready" {
				d, sent := sendAndReady(t, a, peer, phaseTestSID, "first", "queue")
				if len(sent) != 1 || sent[0].Generation == "" {
					t.Fatal("first delivery did not start a turn")
				}
				gen := sent[0].Generation
				s, _ := a.sessions.Get(phaseTestSID)
				notify := func(outcome, reason string) {
					a.noteSessionDelivered("M1", wire.TermDelivered{
						SessionID: phaseTestSID, DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: outcome, Reason: reason,
					})
				}
				notify(wire.DeliverWritten, "")
				done := func() {
					f := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{
						SessionID: phaseTestSID, RunID: s.RunID, Generation: gen, Code: wire.DeliverReasonKeyMissing,
					})
					if err := a.applyReliableTurnDone(ctx, TerminalInboxEvent{MachineID: "M1", SessionID: phaseTestSID, DeliveryID: "done-" + tc, Type: f.Type, Frame: f}); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "turn-first" {
					done()
				}
				notify(wire.DeliverFailed, wire.DeliverReasonKeyMissing)
				if tc == "delivery-first" {
					done()
				}
				s, _ = a.sessions.Get(phaseTestSID)
				if s.Phase != wire.PhaseTurnFailed || s.Code != wire.DeliverReasonKeyMissing {
					t.Fatalf("failure phase = %s/%s", s.Phase, s.Code)
				}
				published := false
				for _, f := range collectDaemonFrames(web) {
					var phase wire.SessionPhase
					if f.Type == wire.TypeSessionPhase && f.Decode(&phase) == nil && phase.Phase == wire.PhaseTurnFailed && phase.Code == wire.DeliverReasonKeyMissing {
						published = true
					}
				}
				if !published {
					t.Fatal("failure phase was not published")
				}
			}
			next, sent := sendAndReady(t, a, peer, phaseTestSID, "next", "queue")
			if len(sent) != 1 || sent[0].Generation == "" {
				t.Fatal("queued delivery did not start the next turn")
			}
			// rc5：重发撞上 daemon 正在写这一条，回的是带同一代际的等待；代际不能丢，随后的送达结果照常配上。
			reply := func(outcome, reason string) {
				a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: phaseTestSID, DeliveryID: daemonDeliveryID(next), Generation: sent[0].Generation, Outcome: outcome, Reason: reason})
			}
			reply(wire.DeliverWaiting, wire.WaitTurn)
			reply(wire.DeliverDelivered, "")
			if row, err := a.deliveries.lookup(ctx, "alice", phaseTestSID, next.DeliveryID); err != nil || row.State != "done" || row.Outcome != wire.DeliverDelivered {
				t.Fatalf("delivered reply was not paired after a waiting replay: %+v err=%v", row, err)
			}
		})
	}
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
