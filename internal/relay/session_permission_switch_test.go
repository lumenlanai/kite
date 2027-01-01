package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

const (
	resumeTestOwner   = "owner"
	resumeTestMachine = "m-resume"
	resumeTestSID     = "s-resume"
)

func newReliableResumeFixture(t *testing.T) (*App, *wsConn) {
	t.Helper()
	a := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{TerminalInbox: newDurableMemTerminalInbox()})
	a.terminalInboxReady = true
	conn := seedOwnedMachine(a, resumeTestOwner, resumeTestMachine, "")
	conn.sessionResumeModeCap, conn.eventAckCap = true, true
	a.registry.ApplyReportedAgents(resumeTestMachine, []AgentInfo{{Name: "claude", Installed: true, RunIDEcho: true, Caps: &wire.AgentCaps{Resume: true, SecretModes: []string{"auto"}}}}, MachineScope{})
	a.registry.SetDaemonVersion(resumeTestMachine, "0.45.3", "")
	settleAtOnce(a)
	a.sessions.NoteDispatch(resumeTestSID, sessionDispatch{BySession: "sHost"}) // 被派出来的成员：续接时才会带上 nativeTimers
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
		SessionID: resumeTestSID, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "bypassPermissions",
	})
	return a, conn
}

func receiveResumeFixtureFrame(t *testing.T, conn *wsConn, wanted wire.Type) wire.Frame {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case outbound := <-conn.send:
			if outbound.json.Type == wanted {
				return outbound.json
			}
		case <-timer.C:
			t.Fatalf("daemon did not receive %s", wanted)
		}
	}
}

func applyResumeFixtureFrame(t *testing.T, a *App, conn *wsConn, seq int64, typ wire.Type, payload any) wire.DaemonEventAck {
	t.Helper()
	id := fmt.Sprintf("resume-fixture-%d", seq)
	frame := reliableFrame(t, typ, payload, id, seq)
	if !a.acceptReliableTerminalFrame(resumeTestMachine, conn, frame) {
		t.Fatalf("reliable ingress rejected %s", typ)
	}
	if typ == wire.TypeSessionStarted {
		a.drainTerminalEventInbox(t.Context(), 10)
	}
	var ack wire.DaemonEventAck
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeDaemonEventAck).Decode(&ack); err != nil || ack.DeliveryID != id {
		t.Fatalf("ACK for %s = %+v, %v", id, ack, err)
	}
	if typ != wire.TypeSessionStarted {
		a.drainTerminalEventInbox(t.Context(), 10)
	}
	return ack
}

func admitResumeFixture(t *testing.T, a *App, conn *wsConn, seq int64, resume wire.SessionResume) {
	t.Helper()
	ack := applyResumeFixtureFrame(t, a, conn, seq, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: resumeTestSID, RunID: resume.RunID, RequestID: resume.RequestID, AwaitReady: true,
		MachineID: resumeTestMachine, StartedBy: resumeTestOwner, Agent: "claude", Vendor: "claude-code",
		Workspace: "~/work", TUI: true, PermissionMode: string(resume.PermissionMode),
	})
	if !ack.IsAccepted() {
		t.Fatalf("session.started was not admitted: %+v", ack)
	}
}

func TestPermissionSwitchReliableOrdering(t *testing.T) {
	for _, name := range []string{
		"a_wait_for_done_before_revert",
		"b_new_daemon_unconfirmed_reverts",
		"c_old_daemon_unconfirmed_ends",
		"e_old_daemon_reconnect_is_unconfirmed",
		"f_old_daemon_error_is_unconfirmed",
		"g_previous_run_done_during_settle",
		"h_offline_during_settle",
		"i_suspended_during_settle",
		"j_reconnected_during_settle",
	} {
		t.Run(name, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			conn.runCancelCap = strings.HasPrefix(name, "a_") || strings.HasPrefix(name, "b_")
			conn.watchCap = strings.HasPrefix(name, "a_")
			now := time.Now()
			var advance atomic.Int64
			a.sessions.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
			settling := strings.HasSuffix(name, "_during_settle")
			var deadlines <-chan switchFixtureDeadline
			if settling {
				deadlines = fakeSwitchDeadlines(a)
			}
			done := switchOutcome(t, a)
			receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill)
			original, _ := a.sessions.Get(resumeTestSID)
			runID := ""
			if !original.PhaseLegacy {
				runID = original.RunID
			}
			applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, RunID: runID, Code: "killed", Resumable: true})
			var resume wire.SessionResume
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&resume); err != nil || resume.PermissionMode != "auto" || (conn.watchCap && resume.NativeTimers != wire.NativeTimersOff) {
				t.Fatalf("new mode resume = %+v, %v", resume, err)
			}
			admitResumeFixture(t, a, conn, 2, resume)
			if settling {
				applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
				settle := receiveSettleDeadline(t, deadlines)
				// 观察期内又要换：占位还在。
				if err := a.switchSessionPermission(t.Context(), resumeTestOwner, resumeTestSID, "auto"); err == nil || err.Error() != errSwitchInProgress {
					t.Fatalf("second switch during settle = %v", err)
				}
				if name[0] == 'g' {
					applyResumeFixtureFrame(t, a, conn, 4, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, RunID: uuid.NewString(), Code: "exited", Resumable: true})
				} else if name[0] == 'h' {
					a.hub.removeDaemon(resumeTestMachine, conn)
				} else if name[0] == 'i' { // 连接没换、只是挂起
					if !a.sessions.Suspend(resumeTestSID, "daemon_replaced") {
						t.Fatal("suspend failed")
					}
				} else { // 重连了、对账还没做
					a.hub.addDaemon(resumeTestMachine, fakeDaemonConn())
				}
				settle.expire()
				if name[0] == 'g' {
					requireSwitchResult(t, done, "")
					requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
				} else {
					waitFor(t, func() bool { return a.permissionSwitchOf(resumeTestSID) == nil }, "offline switch never settled")
					if s, _ := a.sessions.Get(resumeTestSID); s.PermissionRecord.Last.State != wire.PermissionRequestUnconfirmed || s.PermissionRecord.Approved != "bypassPermissions" {
						t.Fatalf("outcome unseen at the end of settle = %+v, approved %s", s.PermissionRecord.Last, s.PermissionRecord.Approved)
					}
					rows, err := a.deliveries.list(t.Context(), "", resumeTestSID, false)
					if err != nil || slices.ContainsFunc(rows, func(d sessionDelivery) bool { return strings.HasPrefix(d.DeliveryID, "permission-switch:") }) {
						t.Fatalf("an unseen outcome told the agent: %+v %v", rows, err)
					}
				}
				assertNoSwitchResume(t, conn)
				return
			}
			if strings.HasPrefix(name, "e_") {
				if !a.reconcileDaemonSessions(resumeTestMachine, wire.Hello{HasRunningSessions: true, ResumableSessions: []string{resumeTestSID}}, a.helloStartingFor(resumeTestMachine, wire.Hello{HasRunningSessions: true, ResumableSessions: []string{resumeTestSID}}), false, 0) {
					t.Fatal("reconcile failed")
				}
				requireSwitchResult(t, done, "switch_failed_ended")
				requireResumeFixtureState(t, a, wire.PhaseEnded, reconcileAbsentCode, true)
				applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
				requireResumeCancelFrame(t, conn, "")
				if !a.reconcileDaemonSessions(resumeTestMachine, wire.Hello{HasRunningSessions: true, RunningSessions: []string{resumeTestSID}}, a.helloStartingFor(resumeTestMachine, wire.Hello{HasRunningSessions: true, RunningSessions: []string{resumeTestSID}}), false, 0) {
					t.Fatal("live reconciliation failed")
				}
				requireResumeCancelFrame(t, conn, "")
				requireResumeFixtureState(t, a, wire.PhaseEnded, reconcileAbsentCode, false)
				assertNoSwitchResume(t, conn)
				testResumeRestartCompensation(t)
				return
			}
			if strings.HasPrefix(name, "f_") {
				a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: resumeTestSID, Code: "resume_failed"}))
				requireSwitchResult(t, done, "switch_failed_ended")
				assertNoSwitchResume(t, conn)
				return
			}
			advance.Store(int64(90 * time.Second))
			a.expireResumeRuns()
			cancelRun := ""
			if conn.runCancelCap {
				cancelRun = resume.RunID
			}
			requireResumeCancelFrame(t, conn, cancelRun)
			assertNoSwitchResume(t, conn)
			if strings.HasPrefix(name, "a_") {
				applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, RunID: resume.RunID, Code: "resume_cancelled", Resumable: true})
			} else {
				advance.Store(int64(120 * time.Second))
				a.expireResumeRuns()
				if strings.HasPrefix(name, "c_") {
					requireSwitchResult(t, done, "switch_failed_ended")
					assertNoSwitchResume(t, conn)
					requireResumeFixtureState(t, a, wire.PhaseEnded, "run_cancel_unconfirmed", true)
					return
				}
			}
			var rollback wire.SessionResume
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&rollback); err != nil || rollback.PermissionMode != "bypassPermissions" || rollback.RunID == resume.RunID {
				t.Fatalf("rollback resume = %+v, %v", rollback, err)
			}
			admitResumeFixture(t, a, conn, 4, rollback)
			applyResumeFixtureFrame(t, a, conn, 5, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: rollback.RunID})
			requireSwitchResult(t, done, "switch_reverted")
			if strings.HasPrefix(name, "b_") {
				applyResumeFixtureFrame(t, a, conn, 6, wire.TypeSessionDone, wire.SessionDone{
					SessionID: resumeTestSID, RunID: resume.RunID, Code: "resume_cancelled", Resumable: true,
				})
				requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
			}
		})
	}
}

func testResumeRestartCompensation(t *testing.T) {
	t.Helper()
	for _, resumable := range []bool{true, false} {
		a, conn := newReliableResumeFixture(t)
		conn.runCancelCap = true
		_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
		conn.watchCap = true
		a.sessions.mu.Lock()
		a.sessions.sessions[resumeTestSID].DispatchedBySession, a.sessions.sessions[resumeTestSID].TaskID = "", "task-plain"
		a.sessions.mu.Unlock()
		resume := sendResumeFixture(t, a, conn)
		if resume.NativeTimers != "" {
			t.Fatalf("没有派发关系的对话续接不该关原生定时工具：%q", resume.NativeTimers)
		}
		admitResumeFixture(t, a, conn, 1, resume)
		hello := wire.Hello{HasRunningSessions: true}
		if resumable {
			hello.ResumableSessions = []string{resumeTestSID}
		}
		if !a.reconcileDaemonSessions(resumeTestMachine, hello, a.helloStartingFor(resumeTestMachine, hello), false, 0) {
			t.Fatal("daemon restart reconciliation failed")
		}
		applyResumeFixtureFrame(t, a, conn, 2, wire.TypeSessionDone, wire.SessionDone{
			SessionID: resumeTestSID, RunID: resume.RunID, Code: "daemon_restart_before_start_commit", Resumable: resumable,
		})
		requireResumeFixtureState(t, a, wire.PhaseEnded, "daemon_restart_before_start_commit", resumable)
	}
}

func requireSwitchResult(t *testing.T, done <-chan error, code string) {
	t.Helper()
	select {
	case err := <-done:
		if code == "" && err != nil || code != "" && (err == nil || err.Error() != code) {
			t.Fatalf("switch result = %v; want %s", err, code)
		}
	case <-time.After(time.Second):
		t.Fatalf("switch did not settle as %s", code)
	}
}

func assertNoSwitchResume(t *testing.T, conn *wsConn) {
	t.Helper()
	for _, frame := range collectDaemonFrames(conn) {
		if frame.Type == wire.TypeSessionResume {
			t.Fatal("rollback sent before a permitted terminal result")
		}
	}
}

type permissionSwitchTestPlugin struct {
	ext.RelayPlugin
	absentHooks
	app *App
}

func (p permissionSwitchTestPlugin) RelayDecisions() ext.RelayDecisions { return p }
func (p permissionSwitchTestPlugin) DecisionRoute(id string) string {
	if strings.HasPrefix(id, "sm_") {
		return ext.DecisionRoutePlugin
	}
	return p.absentHooks.DecisionRoute(id)
}
func (p permissionSwitchTestPlugin) AnswerPluginDecision(c *gin.Context, owner, id, answer string) {
	mode := wire.PermissionMode(strings.TrimPrefix(answer, "secret_mode.switch:"))
	ctx := context.WithValue(c.Request.Context(), ext.PermissionSwitchCardKey{}, id)
	if err := p.app.Sessions().SwitchPermission(ctx, owner, "s-switch", mode); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	_, _, _ = p.app.finishDecision(c.Request.Context(), owner, id, decisionAnswered, answer, decisionByUser, "web")
	c.Status(http.StatusOK)
}

func TestSecretModeSwitchResumesSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		exits    int // 前几次续接就绪后在观察期内自己结束
		code     string
		notice   string
		// receipts 是电脑对提示每一次发送的最终回答；between 是补发前的等待里发生的事。
		receipts []string
		between  string
		alert    bool
	}{
		{name: "switch", notice: "secret.notice.mode_switched"},
		{name: "revert", failures: 1, code: "switch_reverted", notice: "secret.notice.mode_reverted"},
		{name: "ended", failures: 2, code: "switch_failed_ended"},
		{name: "exits after ready", exits: 1, code: "switch_reverted", notice: "secret.notice.mode_reverted"},
		{name: "both exit after ready", exits: 2, code: "switch_failed_ended"},
		{name: "notice taken on retry", notice: "secret.notice.mode_switched", receipts: []string{"refused", wire.DeliverDelivered}},
		{name: "written then refused", notice: "secret.notice.mode_switched", receipts: []string{"written+refused", wire.DeliverDelivered}},
		{name: "written then unconfirmed", notice: "secret.notice.mode_switched", receipts: []string{"written+" + wire.DeliverNotConfirmed}, alert: true},
		{name: "notice cannot be sent", notice: "secret.notice.mode_switched", receipts: []string{}, between: "unsupported", alert: true},
		{name: "notice never taken", failures: 1, code: "switch_reverted", notice: "secret.notice.mode_reverted", receipts: []string{"refused", "refused", "refused", "refused"}, alert: true},
		{name: "notice unconfirmed", notice: "secret.notice.mode_switched", receipts: []string{wire.DeliverNotConfirmed}, alert: true},
		{name: "retry window used up", notice: "secret.notice.mode_switched", receipts: []string{"refused", "refused"}, between: "slow", alert: true},
		{name: "conversation moved on", notice: "secret.notice.mode_switched", receipts: []string{"refused"}, between: "turn"},
		{name: "conversation ended", notice: "secret.notice.mode_switched", receipts: []string{"refused"}, between: "end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const owner, machine, sid, cardID = "owner", "m-switch", "s-switch", "sm_switch"
			a := newTestApp()
			a.plugins = append(a.plugins, permissionSwitchTestPlugin{app: a})
			dc := seedOwnedMachine(a, owner, machine, "")
			dc.sessionResumeModeCap = true
			web := fakeWebConn(owner, false)
			a.hub.addWeb(web)
			a.registry.Connect(machine, "fixture", "~/work", []AgentInfo{{Name: "claude", Installed: true, RunIDEcho: true, Caps: &wire.AgentCaps{Resume: true, SecretModes: []string{"auto"}}}}, MachineScope{})
			settles := make(chan func(), 2)
			a.permissionSwitchTimeout = func(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
				if budget != 3*time.Second {
					return context.WithTimeout(parent, budget)
				}
				ctx, cancel := context.WithCancel(parent)
				settles <- cancel
				return ctx, cancel
			}
			var skew atomic.Int64
			a.sessions.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
			waits := make(chan time.Duration, 8)
			a.permissionNoticeSleep = func(_ context.Context, delay time.Duration) bool {
				waits <- delay
				switch tc.between {
				case "slow":
					skew.Add(int64(200 * time.Second))
				case "turn":
					if _, ok := a.prepareTurnStarted(sid); !ok {
						t.Error("cannot open another turn")
					}
				case "end":
					done := wire.SessionDone{SessionID: sid, Code: "closed"}
					if s, ok := a.sessions.Get(sid); ok && !s.PhaseLegacy {
						done.RunID = s.RunID
					}
					a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionDone, done))
				}
				return true
			}
			if tc.receipts != nil {
				dc.memberEventsCap, dc.termDeliverCap = true, tc.between != "unsupported"
				seedTUISession(t, a, machine, "s-host", "codex")
				a.sessions.NoteDispatch(sid, sessionDispatch{BySession: "s-host"})
			}
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: sid, MachineID: machine, StartedBy: owner, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "bypassPermissions"})
			if _, _, err := a.recordReviewDecision(t.Context(), owner, wire.ReviewRequest{ReqID: cardID, Question: "Change mode", Persistent: true}, "", ""); err != nil {
				t.Fatal(err)
			}
			var queued stagedq.Outcome
			if tc.receipts == nil { // 排着的消息会在提示之后开新一轮，补发的几格不放
				var err error
				if queued, err = a.stagedDo(t.Context(), sid, stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{ID: "queued", Text: "later", At: a.staged.nowMs(), Owner: owner, Source: "web"}}, nil); err != nil || !queued.OK {
					t.Fatalf("stage: %+v %v", queued, err)
				}
			}
			choice := mustFrame(t, wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: cardID, Answer: "secret_mode.switch:auto"})
			if a.resolveSessionReview(owner, choice, "web") {
				t.Fatal("websocket answered a permissions card")
			}
			router := decisionChoiceRouter(a, owner)
			done := make(chan int, 1)
			go func() { done <- postDecisionChoice(t, router, cardID, "secret_mode.switch:auto").Code }()
			// C1：答复在受理后立即返回，daemon 还没回 session.done。
			select {
			case code := <-done:
				if code != http.StatusOK {
					t.Fatalf("decision status %d before the switch finished", code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("answer waited for the switch to finish")
			}
			if row, _, _ := a.decisions.GetDecision(t.Context(), owner, cardID); row.Status != decisionAnswered {
				t.Fatalf("decision state %s right after acceptance", row.Status)
			}
			if sw, ok := nextPermissionSwitchFrame(t, web, time.Second); !ok || sw.State != wire.PermissionSwitchSwitching || sw.Mode != "auto" || sw.From != "bypassPermissions" || sw.SwitchID == "" {
				t.Fatalf("switching frame = %+v, %v", sw, ok)
			}
			// 受理只说明停机指令发出去了：按卡号读到的是受理中，不是已换上。
			if got, found := a.Sessions().CardPermissionSwitch(sid, cardID); !found || got.State != "accepted" {
				t.Fatalf("card switch right after acceptance = %+v %v", got, found)
			}
			// C8：切换中，智能体读到的会话快照带 permissionSwitch。
			if view, _ := a.Sessions().GetSession(sid); view.PermissionSwitch == nil || view.PermissionSwitch.State != wire.PermissionSwitchSwitching {
				t.Fatalf("snapshot during switch = %+v", view.PermissionSwitch)
			}
			next := func(wanted wire.Type) wire.Frame {
				t.Helper()
				timeout := time.After(4 * time.Second)
				for {
					select {
					case m := <-dc.send:
						if m.json.Type == wanted {
							return m.json
						}
					case <-timeout:
						t.Fatalf("daemon did not receive %s", wanted)
					}
				}
			}
			var kill wire.SessionKill
			if next(wire.TypeSessionKill).Decode(&kill) != nil || kill.PreflightMode != "auto" || kill.Reason != "permission_switch" {
				t.Fatalf("unexpected stop: %+v", kill)
			}
			a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid, Code: "killed", Resumable: true}))
			for i := 0; i < min(2, tc.failures+tc.exits+1); i++ {
				var resume wire.SessionResume
				mode := wire.PermissionMode("auto")
				if i == 1 {
					mode = "bypassPermissions"
				}
				if next(wire.TypeSessionResume).Decode(&resume) != nil || resume.SessionID != sid || resume.PermissionMode != mode {
					t.Fatalf("unexpected resume: %+v", resume)
				}
				if i < tc.failures {
					a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: sid, RequestID: resume.RequestID, Code: "resume_failed"}))
					continue
				}
				a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{RunID: resume.RunID, RequestID: resume.RequestID, SessionID: sid, MachineID: machine, StartedBy: owner, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: string(mode)}))
				var expire func()
				select {
				case expire = <-settles:
				case <-time.After(time.Second): // 没有观察期时照常往下，让结局断言说话
				}
				if i < tc.exits {
					s, _ := a.sessions.Get(sid)
					done := wire.SessionDone{SessionID: sid, Code: "exited", Resumable: true}
					if !s.PhaseLegacy {
						done.RunID = s.RunID
					}
					a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionDone, done))
				} else if expire != nil {
					expire()
				}
			}
			// C2：恰好一个终态帧，码正确。
			wantState := map[bool]string{true: wire.PermissionSwitchSwitched, false: wire.PermissionSwitchFailed}[tc.code == ""]
			if sw, ok := nextPermissionSwitchFrame(t, web, 5*time.Second); !ok || sw.State != wantState || sw.Code != tc.code || sw.SwitchID != kill.RequestID {
				t.Fatalf("terminal frame = %+v, %v; want %s %q", sw, ok, wantState, tc.code)
			}
			if extra, ok := nextPermissionSwitchFrame(t, web, time.Second); ok {
				t.Fatalf("second switch frame: %+v", extra)
			}
			if view, _ := a.Sessions().GetSession(sid); view.PermissionSwitch != nil {
				t.Fatalf("snapshot still switching: %+v", view.PermissionSwitch)
			}
			wantCard := map[bool]string{true: "applied", false: "failed"}[tc.code == ""]
			if got, found := a.Sessions().CardPermissionSwitch(sid, cardID); !found || got.State != wantCard {
				t.Fatalf("card switch after the end = %+v %v, want %s", got, found, wantCard)
			}
			after, _ := a.stagedDo(t.Context(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
			audited := a.audit.Query(AuditQuery{Kind: AuditSessionResume, MachineID: machine, SessionID: sid, Limit: 20})
			wantResult := map[bool]string{true: "ok", false: "failed"}[tc.code == ""]
			if !slices.ContainsFunc(audited, func(e AuditEntry) bool {
				return strings.HasPrefix(e.Detail, "permission_switch mode=auto") && e.Result == wantResult
			}) || tc.code != "" && slices.ContainsFunc(audited, func(e AuditEntry) bool {
				return strings.HasPrefix(e.Detail, "permission_switch mode=auto") && e.Result == "ok"
			}) {
				t.Fatalf("audit = %+v, want only %s", audited, wantResult)
			}
			wantMode, wantItems := queued.List.Mode, 0
			if tc.code == "switch_failed_ended" {
				wantMode, wantItems = wire.StagedModeEnded, 1
			}
			if tc.receipts == nil && (after.List.Mode != wantMode || len(after.List.Items) != wantItems) {
				t.Fatalf("queued message state %q with %d items, want %q with %d", after.List.Mode, len(after.List.Items), wantMode, wantItems)
			}
			rows, _ := a.deliveries.list(t.Context(), "", sid, false)
			want := ""
			if tc.notice != "" && tc.between != "unsupported" {
				want = agenttext.T(agenttext.Normalize(""), tc.notice, agenttext.P{"mode": "auto", "name": ""})
			}
			notice := slices.IndexFunc(rows, func(d sessionDelivery) bool { return strings.HasPrefix(d.DeliveryID, "permission-switch:") })
			switched := agenttext.T(agenttext.Normalize(""), "secret.notice.mode_switched", agenttext.P{"mode": "auto", "name": ""})
			if tc.code != "" && slices.ContainsFunc(rows, func(d sessionDelivery) bool { return strings.Contains(d.Text, switched) }) {
				t.Fatalf("a failed switch told the agent it switched: %+v", rows)
			}
			if (notice >= 0) != (want != "") || notice >= 0 && !strings.Contains(rows[notice].Text, want) {
				t.Fatalf("switch notice index %d in %+v, want %q", notice, rows, want)
			}
			if tc.receipts == nil {
				return
			}
			for i, outcome := range tc.receipts {
				var send wire.TermDeliver
				if err := next(wire.TypeTermDeliver).Decode(&send); err != nil || !strings.Contains(send.Text, want) {
					t.Fatalf("send %d = %+v, %v", i, send, err)
				}
				answer := func(res wire.TermDelivered) {
					res.SessionID, res.DeliveryID = sid, send.DeliveryID
					a.handleDaemonFrame(machine, mustFrame(t, wire.TypeTermDelivered, res))
				}
				if send.Generation == "" {
					answer(wire.TermDelivered{Outcome: wire.DeliverReady})
					if err := next(wire.TypeTermDeliver).Decode(&send); err != nil || send.Generation == "" {
						t.Fatalf("send %d after ready = %+v, %v", i, send, err)
					}
				}
				for j, step := range strings.Split(outcome, "+") {
					if j > 0 {
						time.Sleep(300 * time.Millisecond) // 结果晚到：这时观察方早已看到「已写入」
					}
					res := wire.TermDelivered{Generation: send.Generation, Outcome: step}
					if step == "refused" {
						res.Outcome, res.Reason, res.Erased = wire.DeliverFailed, wire.DeliverReasonSubmitNotTaken, true
					}
					answer(res)
				}
			}
			alerts := func() (host, user int) {
				events, err := a.agentEvents.ListAgentEvents(t.Context(), owner, 0, 200)
				if err != nil {
					t.Fatal(err)
				}
				for _, ev := range events {
					if eventDetail(ev)["noticeKind"] == "permission_notice_lost" {
						host++
					}
				}
				notes, err := testLocalNotificationCenter(t, a.notifyStore).List(t.Context(), owner, notify.CategorySession, "", 50)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range notes {
					if n.Title == "对话可能没收到通知" {
						user++
					}
				}
				return host, user
			}
			wantAlerts := map[bool]int{true: 1}[tc.alert]
			for deadline := time.Now().Add(3 * time.Second); tc.alert && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if host, user := alerts(); host > 0 && user > 0 {
					break
				}
			}
			time.Sleep(200 * time.Millisecond) // 给「不该再发生的事」留出发生的机会
			if host, user := alerts(); host != wantAlerts || user != wantAlerts {
				t.Fatalf("alerts host=%d user=%d, want %d", host, user, wantAlerts)
			}
			if n := countFrames(collectDaemonFrames(dc), wire.TypeTermDeliver); n != 0 {
				t.Fatalf("%d extra sends", n)
			}
			var delays []time.Duration
			for len(waits) > 0 {
				delays = append(delays, <-waits)
			}
			all := []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}
			wantWaits := max(len(tc.receipts)-1, 0)
			if tc.between == "turn" || tc.between == "end" {
				wantWaits = 1
			}
			if !slices.Equal(delays, all[:wantWaits]) {
				t.Fatalf("waits = %v, want %v", delays, all[:wantWaits])
			}
			if tc.alert {
				a.hub.mu.Lock() // 后台广播在读连接能力
				dc.termDeliverCap = true
				a.hub.mu.Unlock()
				if err := a.dispatchMemberNotices(t.Context()); err != nil {
					t.Fatal(err)
				}
				told := 0
				for _, f := range collectDaemonFrames(dc) {
					var n wire.MemberNotice
					if f.Type == wire.TypeMemberNotice && f.Decode(&n) == nil && n.SessionID == "s-host" && strings.Contains(n.Text, "对话可能没收到通知") {
						told++
					}
				}
				if told != 1 {
					t.Fatalf("host was told %d times", told)
				}
			}
		})
	}
}

func TestPermissionSwitchRecovery(t *testing.T) {
	t.Run("a_pre_admission_failure", func(t *testing.T) {
		for _, acp := range []bool{false, true} {
			name := "older_terminal_daemon"
			if acp {
				name = "run_cancel_acp_daemon"
			}
			t.Run(name, func(t *testing.T) {
				a, conn := newReliableResumeFixture(t)
				conn.runCancelCap = acp
				carrier := wire.SessionTransport("")
				if acp {
					carrier = wire.SessionTransportACP
				}
				mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
					SessionID: resumeTestSID, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
					RequestID: "original-start", Agent: "claude", Vendor: "claude-code",
					Workspace: "~/work", PermissionMode: "bypassPermissions", Transport: carrier, TUI: !acp,
				})
				done := startFixtureSwitch(t, a, conn)
				applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, Code: "killed", Resumable: true})
				newMode := receiveResumeFixtureRequest(t, conn)
				err := wire.SessionError{SessionID: resumeTestSID, Code: "start_failed", RequestID: newMode.RequestID}
				if acp {
					err.RunID = newMode.RunID
				}
				a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionError, err))
				seq := int64(2)
				if acp {
					requireResumeFixtureState(t, a, wire.PhasePreparing, "", false)
					applyResumeFixtureFrame(t, a, conn, seq, wire.TypeSessionDone, wire.SessionDone{
						SessionID: resumeTestSID, RunID: newMode.RunID, Code: "start_failed", Resumable: true,
					})
					seq++
				}
				rollback := receiveResumeFixtureRequest(t, conn)
				if rollback.PermissionMode != "bypassPermissions" || acp && (rollback.RequestID == "" || rollback.RequestID == newMode.RequestID) {
					t.Fatalf("rollback = %+v, first resume = %+v", rollback, newMode)
				}
				ack := applyResumeFixtureFrame(t, a, conn, seq, wire.TypeSessionStarted, wire.SessionStarted{
					SessionID: resumeTestSID, RunID: rollback.RunID, RequestID: rollback.RequestID,
					MachineID: resumeTestMachine, StartedBy: resumeTestOwner, Agent: "claude", Vendor: "claude-code",
					Workspace: "~/work", Transport: carrier, AwaitReady: true, PermissionMode: string(rollback.PermissionMode),
				})
				if !ack.IsAccepted() {
					t.Fatalf("rollback admission = %+v", ack)
				}
				applyResumeFixtureFrame(t, a, conn, seq+1, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: rollback.RunID})
				requireSwitchResult(t, done, "switch_reverted")
			})
		}
	})
	t.Run("b_resume_unavailable_preserves_original", func(t *testing.T) {
		a, conn := newReliableResumeFixture(t)
		done := switchOutcome(t, a)
		var kill wire.SessionKill
		if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill).Decode(&kill); err != nil {
			t.Fatal(err)
		}
		a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionKillResult, wire.SessionKillResult{
			SessionID: resumeTestSID, RequestID: kill.RequestID, Status: wire.SessionKillFailed, Code: "resume_unavailable",
		}))
		requireSwitchResult(t, done, "resume_unavailable")
		requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
		assertNoSwitchResume(t, conn)
	})
	t.Run("c_slow_stop_restores_original_mode", func(t *testing.T) {
		a, conn := newReliableResumeFixture(t)
		deadlines := fakeSwitchDeadlines(a)
		done := startFixtureSwitch(t, a, conn)
		expireSwitchDeadline(t, deadlines, 45*time.Second)
		if late := receiveSwitchDeadline(t, deadlines); late.budget != 60*time.Second {
			t.Fatalf("late stop budget = %v", late.budget)
		}
		applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, Code: "killed", Resumable: true})
		rollback := receiveResumeFixtureRequest(t, conn)
		if rollback.PermissionMode != "bypassPermissions" {
			t.Fatalf("rollback mode = %s", rollback.PermissionMode)
		}
		admitResumeFixture(t, a, conn, 2, rollback)
		applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: rollback.RunID})
		receiveSettleDeadline(t, deadlines).expire()
		requireSwitchResult(t, done, "switch_reverted")
		requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
	})
	for _, name := range []string{"e_both_resumes_fail", "f_resume_rejected_synchronously", "g_never_stops"} {
		t.Run(name, func(t *testing.T) {
			f := newPermissionFlow(t)
			// 读回值比批准档宽：回滚仍用批准档。
			tracked := true
			if _, err := f.a.sessions.SetRuntimeOptions(f.sid, wire.RuntimeOptions{Source: "user_switch", At: f.a.sessions.now(), PermissionLive: "acceptEdits", PermissionTracked: &tracked}); err != nil {
				t.Fatal(err)
			}
			deadlines := fakeSwitchDeadlines(f.a)
			f.request("auto", "now")
			receiveResumeFixtureFrame(t, f.conn, wire.TypeSessionKill)
			reason := "switch_failed_ended"
			switch name {
			case "e_both_resumes_fail":
				f.stopped(true)
				f.refused(f.resume())
				rollback := f.resume()
				if rollback.PermissionMode != "manual" {
					t.Fatalf("rollback = %+v", rollback)
				}
				f.refused(rollback)
			case "f_resume_rejected_synchronously":
				f.stopped(false) // 电脑端说续不回来，两次续接都当场被拒
			case "g_never_stops":
				expireSwitchDeadline(t, deadlines, 45*time.Second)
				expireSwitchDeadline(t, deadlines, 60*time.Second)
				reason = "switch_timeout"
			}
			f.outcome(wire.PermissionRequestFailed, reason)
			if n := countFrames(collectDaemonFrames(f.conn), wire.TypeSessionResume); n != 0 {
				t.Fatalf("extra resume: %d", n)
			}
		})
	}
	t.Run("h_native_default_rollback", func(t *testing.T) {
		f := newPermissionFlow(t)
		mustStartLegacySessionFixture(f.a.sessions, wire.SessionStarted{SessionID: "s-native", MachineID: f.machine, StartedBy: f.owner, Agent: "claude", Vendor: "claude-code",
			Workspace: "~/work", TUI: true, PermissionMode: "default", RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: f.a.sessions.now(), PermissionSource: wire.RuntimePermissionMachine}})
		f.sid = "s-native"
		f.request("auto", "now")
		receiveResumeFixtureFrame(t, f.conn, wire.TypeSessionKill)
		f.stopped(true)
		f.refused(f.resume())
		rollback := f.resume()
		if rollback.PermissionMode != "default" {
			t.Fatalf("rollback = %+v", rollback)
		}
		f.started(rollback)
		f.ready(rollback)
		f.outcome(wire.PermissionRequestFailed, "switch_reverted")
		if s, _ := f.a.sessions.Get(f.sid); approvedPermission(s) != "default" || !approvedNativeDefault(s) {
			t.Fatalf("native default lost: %+v", s.PermissionRecord)
		}
	})
	// 读不到这台电脑的设置、机主身份失效：停止之前就退回，旧进程不动。
	for _, tc := range []struct {
		name, mode string
		approved   wire.PermissionMode
		err        error
	}{
		{"i_target_settings_unreadable", "default", "manual", errors.New("settings unavailable")},
		{"j_rollback_identity_revoked", "auto", "default", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPermissionFlow(t)
			if err := f.a.sessions.SetPermissionRecord(f.sid, &permissionRecord{Approved: tc.approved}); err != nil {
				t.Fatal(err)
			}
			f.a.authn = permissionScopeAuthn{Authn: f.a.authn, err: tc.err}
			code, got := permissionPost(t, f.a, Identity{Actor: f.owner, Kind: credentialWeb}, f.sid+"/permission-switch", map[string]any{"mode": tc.mode, "when": "now"})
			if code == http.StatusOK || got.Error != "request_unavailable" {
				t.Fatalf("request = %d %+v", code, got)
			}
			if s, _ := f.a.sessions.Get(f.sid); s.PermissionRecord.Pending != nil || f.a.permissionSwitchOf(f.sid) != nil {
				t.Fatalf("left behind: %+v", s.PermissionRecord)
			}
			if n := countFrames(collectDaemonFrames(f.conn), wire.TypeSessionKill); n != 0 {
				t.Fatalf("stopped the old process: %d", n)
			}
		})
	}
	t.Run("d_stale_start_request_late_ready", func(t *testing.T) {
		// 录制样本（12-11 生产）：首次启动 seq 210528 带 requestId、awaitReady；续接 seq 210700 带 runId、
		// permissionMode=auto；daemon 日志里 started（02:52:13.89）到 MCP 就绪发 ready（02:52:17.15）隔约 4 秒。
		a, conn := newReliableResumeFixture(t)
		now := time.Now()
		var advance atomic.Int64
		a.sessions.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
		mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
			SessionID: resumeTestSID, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
			RequestID: "mcp_c1fe72f9", AwaitReady: true, SecretReason: "permission_mode", Agent: "claude",
			Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "bypassPermissions",
		})
		if original, _ := a.sessions.Get(resumeTestSID); original.StartRequestID == "" {
			t.Fatal("fixture lost the first start request")
		}
		done := startFixtureSwitch(t, a, conn)
		applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, Code: "killed", Resumable: true})
		resume := receiveResumeFixtureRequest(t, conn)
		if resume.PermissionMode != "auto" || resume.RunID == "" {
			t.Fatalf("resume = %+v", resume)
		}
		admitResumeFixture(t, a, conn, 2, resume)
		advance.Store(int64(4 * time.Second))
		a.expireResumeRuns()
		applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: resume.RunID})
		requireSwitchResult(t, done, "")
		if current, _ := a.sessions.Get(resumeTestSID); current.PermissionMode != "auto" || current.Phase == wire.PhasePreparing || current.EndedAt != nil {
			t.Fatalf("session after switch: mode=%s phase=%s ended=%v", current.PermissionMode, current.Phase, current.EndedAt)
		}
		assertNoSwitchResume(t, conn)
	})
}

func TestPermissionSwitchWithoutReliableACK(t *testing.T) {
	a, conn := newReliableResumeFixture(t)
	conn.eventAckCap, conn.runCancelCap = false, true
	_, _, _ = a.sessions.DoneDurable(resumeTestSID, "closed", true)
	original, opened := a.sessions.Reopen(resumeTestSID, false)
	if !opened {
		t.Fatal("could not prepare the original scoped run")
	}
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
		SessionID: resumeTestSID, MachineID: resumeTestMachine, StartedBy: resumeTestOwner, RunID: original.RunID,
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "bypassPermissions",
	})
	deadlines := fakeSwitchDeadlines(a)
	done := switchOutcome(t, a)
	var kill wire.SessionKill
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill).Decode(&kill); err != nil || kill.RunID != "" {
		t.Fatalf("non-ACK mode switch kill = %+v, %v", kill, err)
	}
	stopDeadline := receiveSwitchDeadline(t, deadlines)
	if stopDeadline.budget != 45*time.Second {
		t.Fatalf("stop budget = %v", stopDeadline.budget)
	}
	a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{
		SessionID: resumeTestSID, RunID: original.RunID, Code: "killed", Resumable: true,
	}))
	_ = receiveResumeFixtureRequest(t, conn)
	expireSwitchDeadline(t, deadlines, 240*time.Second)
	rollback := receiveResumeFixtureRequest(t, conn)
	if rollback.PermissionMode != "bypassPermissions" {
		t.Fatalf("legacy rollback mode = %s", rollback.PermissionMode)
	}
	a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: resumeTestSID, RunID: rollback.RunID, Agent: "claude", Vendor: "claude-code",
		Workspace: "~/work", StartedBy: resumeTestOwner, TUI: true, PermissionMode: string(rollback.PermissionMode),
	}))
	receiveSettleDeadline(t, deadlines).expire()
	requireSwitchResult(t, done, "switch_reverted")
	for _, frame := range collectDaemonFrames(conn) {
		if frame.Type == wire.TypeDaemonEventAck {
			t.Fatal("legacy path retained a reliable ACK")
		}
		if frame.Type == wire.TypeSessionKill {
			if runID, present := rawPayloadHasRunID(t, frame); present || runID != "" {
				t.Fatalf("legacy path sent run-scoped kill: %s", frame.Payload)
			}
		}
	}
}

// permissionFlow 是走真停止与续接的夹具上的几步，帧一律从电脑端入口进。
type permissionFlow struct {
	t                   *testing.T
	a                   *App
	conn                *wsConn
	owner, machine, sid string
}

func newPermissionFlow(t *testing.T) permissionFlow {
	t.Helper()
	a, conn, _ := newPermissionRequestFixture(t)
	a.permissionLaunch = a.launchPermissionSwitch
	settleAtOnce(a)
	return permissionFlow{t: t, a: a, conn: conn, owner: permTestOwner, machine: permTestMachine, sid: permTestSID}
}

func (f permissionFlow) request(mode, when string) {
	f.t.Helper()
	identity := Identity{Actor: f.owner, Kind: credentialWeb}
	if code, got := permissionPost(f.t, f.a, identity, f.sid+"/permission-switch", map[string]any{"mode": mode, "when": when}); code != http.StatusOK {
		f.t.Fatalf("request = %d %+v", code, got)
	}
}

func (f permissionFlow) stopped(resumable bool) {
	f.t.Helper()
	s, _ := f.a.sessions.Get(f.sid)
	done := wire.SessionDone{SessionID: f.sid, Code: "killed", Resumable: resumable}
	if !s.PhaseLegacy {
		done.RunID = s.RunID
	}
	f.a.handleDaemonFrame(f.machine, mustFrame(f.t, wire.TypeSessionDone, done))
}

func (f permissionFlow) resume() wire.SessionResume {
	f.t.Helper()
	var resume wire.SessionResume
	if err := receiveResumeFixtureFrame(f.t, f.conn, wire.TypeSessionResume).Decode(&resume); err != nil {
		f.t.Fatal(err)
	}
	return resume
}

func (f permissionFlow) started(resume wire.SessionResume) {
	f.t.Helper()
	f.a.handleDaemonFrame(f.machine, mustFrame(f.t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: f.sid, RunID: resume.RunID, RequestID: resume.RequestID,
		MachineID: f.machine, StartedBy: f.owner, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, AwaitReady: true, PermissionMode: string(resume.PermissionMode)}))
}

func (f permissionFlow) ready(resume wire.SessionResume) {
	f.t.Helper()
	f.a.handleDaemonFrame(f.machine, mustFrame(f.t, wire.TypeSessionReady, wire.SessionReady{SessionID: f.sid, RunID: resume.RunID}))
}

func (f permissionFlow) refused(resume wire.SessionResume) {
	f.t.Helper()
	f.a.handleDaemonFrame(f.machine, mustFrame(f.t, wire.TypeSessionError, wire.SessionError{SessionID: f.sid, RunID: resume.RunID, RequestID: resume.RequestID, Code: "resume_failed"}))
}

// outcome 等这次请求有结局。
func (f permissionFlow) outcome(state, reason string) {
	f.t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		s, _ := f.a.sessions.Get(f.sid)
		if r := s.PermissionRecord; r != nil && r.Pending == nil && r.Last != nil && f.a.permissionSwitchOf(f.sid) == nil {
			if r.Last.State != state || r.Last.Reason != reason {
				f.t.Fatalf("outcome = %s %s, want %s %s", r.Last.State, r.Last.Reason, state, reason)
			}
			return
		}
		select {
		case <-deadline:
			f.t.Fatalf("no outcome, record = %+v", s.PermissionRecord)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// permissionScopeAuthn 让读电脑设置出错（err 非空），或回「机主凭据已撤销」。
type permissionScopeAuthn struct {
	Authn
	err error
}

func (p permissionScopeAuthn) ScopeOfChecked(string) (MachineScope, bool, error) {
	return MachineScope{}, false, p.err
}

func countFrames(frames []wire.Frame, typ wire.Type) int {
	n := 0
	for _, frame := range frames {
		if frame.Type == typ {
			n++
		}
	}
	return n
}

func TestPermissionSwitchAfterTurn(t *testing.T) {
	for _, entry := range []string{"reliable", "frame"} {
		t.Run(entry, func(t *testing.T) {
			f := newPermissionFlow(t)
			turn, ok := f.a.prepareTurnStarted(f.sid)
			if !ok {
				t.Fatal("turn did not start")
			}
			f.request("auto", "after_turn")
			send := func(id, text string) {
				t.Helper()
				out, staged, err := f.a.admitQueuedSend(t.Context(), f.sid, nil, stagedq.Message{ID: id, Text: text, At: f.a.staged.nowMs(), Owner: f.owner, Source: "web"}, true, nil)
				if err != nil || !staged || !out.OK {
					t.Fatalf("send %s = %+v staged=%v %v", id, out, staged, err)
				}
			}
			send("A", "先到的")
			if n := countFrames(collectDaemonFrames(f.conn), wire.TypeSessionKill); n != 0 {
				t.Fatalf("stopped before the turn ended: %d", n)
			}
			done := wire.TurnDone{SessionID: f.sid, Generation: turn.Generation, Code: "completed"}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				if entry == "frame" {
					f.a.handleDaemonFrame(f.machine, mustFrame(t, wire.TypeTurnDone, done))
				} else if err := f.a.applyReliableTurnDone(context.Background(), TerminalInboxEvent{MachineID: f.machine, DeliveryID: "perm-turn", SessionID: f.sid, Type: wire.TypeTurnDone, Frame: mustFrame(t, wire.TypeTurnDone, done), ReceivedAt: time.Now()}); err != nil {
					t.Error(err)
				}
			}()
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("turn end deadlocked")
			}
			var kill wire.SessionKill
			if err := receiveResumeFixtureFrame(t, f.conn, wire.TypeSessionKill).Decode(&kill); err != nil || kill.PreflightMode != "auto" || kill.FallbackMode != "manual" || !kill.PermissionResolve {
				t.Fatalf("stop = %+v %v", kill, err)
			}
			send("B", "换档中发的")
			f.stopped(true)
			resume := f.resume()
			if resume.PermissionMode != "auto" || !resume.PermissionResolve {
				t.Fatalf("resume = %+v", resume)
			}
			f.started(resume)
			if frames := collectDaemonFrames(f.conn); countFrames(frames, wire.TypeTermDeliver)+countFrames(frames, wire.TypeSessionKill) != 0 {
				t.Fatalf("wrote or stopped again before ready: %+v", frames)
			}
			f.ready(resume)
			f.outcome(wire.PermissionRequestApplied, "")
			var first wire.TermDeliver
			if err := receiveResumeFixtureFrame(t, f.conn, wire.TypeTermDeliver).Decode(&first); err != nil || first.Text != "先到的" {
				t.Fatalf("first write = %+v %v", first, err)
			}
			list, err := f.a.staged.snapshot(t.Context(), f.sid)
			if s, _ := f.a.sessions.Get(f.sid); err != nil || len(list.Items) != 1 || list.Items[0].ID != "B" || s.PermissionRecord.Approved != "auto" {
				t.Fatalf("after switch: list=%+v approved=%s %v", list.Items, s.PermissionRecord.Approved, err)
			}
			if n := countFrames(collectDaemonFrames(f.conn), wire.TypeSessionKill); n != 0 {
				t.Fatalf("stopped twice: %d", n)
			}
		})
	}
}

func TestPermissionSwitchClosedByUser(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		f := newPermissionFlow(t)
		turn, ok := f.a.prepareTurnStarted(f.sid)
		if !ok {
			t.Fatal("turn did not start")
		}
		f.request("auto", "after_turn")
		if code := f.a.killSessionAs(f.owner, nil, "", "web", wire.SessionKill{RequestID: "close", SessionID: f.sid}, ""); code != "" {
			t.Fatal(code)
		}
		f.outcome(wire.PermissionRequestFailed, errSwitchSessionEnded)
		// 关闭指令还没落地时这一轮先结束：不能再开始换。
		f.a.handleDaemonFrame(f.machine, mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: f.sid, Generation: turn.Generation, Code: "completed"}))
		time.Sleep(50 * time.Millisecond)
		for _, frame := range collectDaemonFrames(f.conn) {
			var kill wire.SessionKill
			if frame.Type == wire.TypeSessionKill && frame.Decode(&kill) == nil && kill.Reason == "permission_switch" {
				t.Fatalf("switch started after close: %+v", kill)
			}
		}
	})
	for _, moment := range []string{"stopping", "stopped", "resuming", "settling"} {
		t.Run(moment, func(t *testing.T) {
			f := newPermissionFlow(t)
			var deadlines <-chan switchFixtureDeadline
			if moment == "settling" {
				deadlines = fakeSwitchDeadlines(f.a)
			}
			f.request("auto", "now")
			receiveResumeFixtureFrame(t, f.conn, wire.TypeSessionKill)
			card := askPermission(t, f.a, f.owner, f.sid, "acceptEdits", "after_turn")
			closeIt := func() {
				t.Helper()
				if code := f.a.killSessionAs(f.owner, nil, "", "web", wire.SessionKill{RequestID: "close", SessionID: f.sid}, ""); code != "" {
					t.Fatal(code)
				}
			}
			switch moment {
			case "stopping":
				closeIt()
				f.stopped(true)
			case "stopped":
				// 续接前要写阶段：拿住记录锁，让旧进程停了、新进程还没派出去。
				f.a.permissionRequestMu.Lock()
				f.stopped(true)
				// 经智能体工具关：旧进程停了也不能只回「早已关闭」。
				out, _, err := f.a.executeSessionControl(t.Context(), f.owner, sessiontools.Close, sessionToolArgs{SessionID: f.sid})
				if got, ok := out.(map[string]any); err != nil || !ok || got["status"] != "closed" || got["alreadyClosed"] != nil {
					t.Errorf("agent close = %+v %v", out, err)
				}
				f.a.permissionRequestMu.Unlock()
			case "resuming":
				f.stopped(true)
				resume := f.resume()
				closeIt()
				f.refused(resume)
			case "settling":
				f.stopped(true)
				resume := f.resume()
				f.started(resume)
				f.ready(resume)
				receiveSettleDeadline(t, deadlines)
				closeIt()
				f.stopped(true)
			}
			f.outcome(wire.PermissionRequestFailed, errSwitchSessionEnded)
			waitFor(t, func() bool {
				d, _, _ := f.a.decisions.GetDecision(t.Context(), f.owner, card)
				return d.Status == decisionWithdrawn
			}, "card outlived a conversation closed mid-switch")
			if n := countFrames(collectDaemonFrames(f.conn), wire.TypeSessionResume); n != 0 {
				t.Fatalf("resumed after close: %d", n)
			}
		})
	}
}

// 换档中来的网页消息、智能体消息和到点的定时：就绪前一条都不写，之后按时间顺序。
func TestPermissionSwitchHoldsMessages(t *testing.T) {
	for _, name := range []string{"reverted", "both_fail"} {
		t.Run(name, func(t *testing.T) {
			r := newWatchRig(t, "s-perm-hold-"+name)
			settleAtOnce(r.app)
			r.setMode("manual")
			r.dc.sessionResumeModeCap, r.dc.sessionResumeModeV2Cap, r.dc.termDeliverCap = true, true, true
			r.app.registry.ApplyReportedAgents("M1", []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true,
				Caps: &wire.AgentCaps{Resume: true, PermissionModes: []string{"manual", "auto"}}}}, MachineScope{})
			f := permissionFlow{t: t, a: r.app, conn: r.dc, owner: watchRigOwner, machine: "M1", sid: r.sid}
			timer := "tm-" + name
			if _, err := r.db.Exec(`INSERT INTO session_timers(id,owner,session_id,note,delay_s,every_s,max_wakes,fired,next_at_ms,state,end_reason,args_hash,created_at_ms) VALUES(?,?,?,'回来看看',60,300,3,0,?,'active','','h',?)`,
				timer, watchRigOwner, r.sid, r.now.UnixMilli()-1000, r.now.UnixMilli()-61000); err != nil {
				t.Fatal(err)
			}
			if err := r.app.approvals.Add(wire.PermissionRequest{ReqID: "ap-" + name, SessionID: r.sid, MachineID: "M1", Command: "rm"}, "claude"); err != nil {
				t.Fatal(err)
			}
			f.request("auto", "now")
			receiveResumeFixtureFrame(t, r.dc, wire.TypeSessionKill)
			send := func(id, source, text string) {
				t.Helper()
				if _, err := r.app.queueSessionDelivery(t.Context(), watchRigOwner, r.sid, id, text, source, nil, deliveryOpts{}); err != nil {
					t.Fatalf("%s: %v", id, err)
				}
				time.Sleep(5 * time.Millisecond) // 送达按受理毫秒排序
			}
			// 旧进程还在停：这时发的也不写给它。
			send("web-1", "web", "网页消息")
			if n := countFrames(collectDaemonFrames(r.dc), wire.TypeTermDeliver); n != 0 {
				t.Fatalf("wrote to the old process: %d", n)
			}
			// 拿住记录锁：旧进程停了、续接还没登记的那一段。智能体发消息照常受理，按键一律不写。
			r.app.permissionRequestMu.Lock()
			f.stopped(true)
			_, _, keyErr := r.app.executeSessionControl(t.Context(), watchRigOwner, sessiontools.Input, sessionToolArgs{SessionID: r.sid, Keys: []string{"enter"}})
			_, sendErr := r.app.executeSessionToolWrite(t.Context(), watchRigOwner, sessiontools.Send, sessionToolArgs{SessionID: r.sid, Text: "智能体消息", DeliveryID: "mcp-1", Key: "mcp-1"})
			r.app.permissionRequestMu.Unlock()
			if keyErr == nil || !strings.Contains(keyErr.Error(), "session_unavailable") || sendErr != nil {
				t.Fatalf("between stop and resume: keys=%v send=%v", keyErr, sendErr)
			}
			time.Sleep(5 * time.Millisecond)
			target := f.resume()
			if pending := r.app.approvals.Pending(); len(pending) != 0 {
				t.Fatalf("old approval card survived: %+v", pending)
			}
			r.now = time.Now()
			if !r.w.fireTimer(r.ctx, timer) {
				t.Fatal("timer did not fire")
			}
			f.refused(target)
			original := f.resume()
			rows := func() []sessionDelivery {
				t.Helper()
				rows, err := r.app.deliveries.list(t.Context(), "", r.sid, false)
				if err != nil {
					t.Fatal(err)
				}
				slices.SortFunc(rows, func(x, y sessionDelivery) int { return x.CreatedAt.Compare(y.CreatedAt) })
				return rows
			}
			for _, d := range rows() {
				if d.State == "failed" {
					t.Fatalf("failed before the rollback: %+v", d)
				}
			}
			if n := countFrames(collectDaemonFrames(r.dc), wire.TypeTermDeliver); n != 0 {
				t.Fatalf("wrote while switching: %d", n)
			}
			if name == "both_fail" {
				f.refused(original)
				f.outcome(wire.PermissionRequestFailed, "switch_failed_ended")
				got := rows()
				// 结局先写、消息随后收，等一下。
				for wait := time.Now().Add(3 * time.Second); time.Now().Before(wait) && slices.ContainsFunc(got, func(d sessionDelivery) bool { return d.State != "failed" }); got = rows() {
					time.Sleep(10 * time.Millisecond)
				}
				if len(got) != 2 || got[0].State != "failed" || got[1].State != "failed" {
					t.Fatalf("messages = %+v", got)
				}
				var state string
				if err := r.db.QueryRow(`SELECT state FROM session_hold_wakes WHERE session_id=?`, r.sid).Scan(&state); err != nil || state != "pending" {
					t.Fatalf("wake = %s %v", state, err)
				}
				return
			}
			f.started(original)
			f.ready(original)
			f.outcome(wire.PermissionRequestFailed, "switch_reverted")
			var first wire.TermDeliver
			if err := receiveResumeFixtureFrame(t, r.dc, wire.TypeTermDeliver).Decode(&first); err != nil || first.Text != "网页消息" {
				t.Fatalf("first write = %+v %v", first, err)
			}
			got := rows()
			if len(got) != 3 || got[0].Text != "网页消息" || got[1].Text != "智能体消息" || !strings.Contains(got[2].Text, "回来看看") {
				t.Fatalf("order = %+v", got)
			}
		})
	}
	// 占位登记了、忙闲还没定下时发来的消息，仍排在暂存的后面。
	t.Run("before_busy_known", func(t *testing.T) {
		f := newPermissionFlow(t)
		startPermissionTurn(t, f.a)
		send := func(id string) {
			t.Helper()
			out, staged, err := f.a.admitQueuedSend(t.Context(), f.sid, nil, stagedq.Message{ID: id, Text: id, At: f.a.staged.nowMs(), Owner: f.owner, Source: "web"}, true, nil)
			if err != nil || !staged || !out.OK {
				t.Fatalf("send %s = %+v staged=%v %v", id, out, staged, err)
			}
		}
		send("A")
		launch := f.a.permissionLaunch
		f.a.permissionLaunch = func(sid, request string) error {
			send("B")
			return launch(sid, request)
		}
		if code, got := permissionPost(t, f.a, Identity{Actor: f.owner, Kind: credentialWeb}, f.sid+"/permission-switch",
			map[string]any{"mode": "auto", "when": "now", "acknowledge": []string{"interrupt"}}); code != http.StatusOK {
			t.Fatalf("request = %d %+v", code, got)
		}
		list, err := f.a.staged.snapshot(t.Context(), f.sid)
		if err != nil || len(list.Items) != 2 || list.Items[0].ID != "A" || list.Items[1].ID != "B" {
			t.Fatalf("list = %+v %v", list.Items, err)
		}
	})
}

// 服务端重启后只按对账结果收口，不再发停止或续接。
func TestPermissionSwitchSurvivesRelayRestart(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	for _, tc := range []struct{ name, state, reason string }{
		{"target_run", wire.PermissionRequestApplied, ""},
		{"original_run", wire.PermissionRequestFailed, "switch_reverted"},
		{"old_run", wire.PermissionRequestFailed, "switch_timeout"},
		{"stopped", wire.PermissionRequestFailed, "switch_failed_ended"},
		{"offline", wire.PermissionRequestUnconfirmed, ""},
		{"stale", wire.PermissionRequestUnconfirmed, ""},
		{"resume_dies", wire.PermissionRequestFailed, "switch_failed_ended"},
		{"stage_unwritable", wire.PermissionRequestFailed, "switch_failed_ended"},
		{"exits_while_settling", wire.PermissionRequestFailed, "switch_failed_ended"},
		{"restarted_while_settling", wire.PermissionRequestApplied, ""},
		{"suspended_then_ended", wire.PermissionRequestFailed, "switch_failed_ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := "s_" + uuid.NewString() // 受理只认生产格式的编号
			repo := NewMysqlSessionRepo(pg)
			_ = repo.DeleteSession(sid)
			t.Cleanup(func() { _ = repo.DeleteSession(sid) })
			var shutdown context.CancelFunc
			server := func() (*App, *wsConn) {
				var store SessionRepo = repo
				if tc.name == "stage_unwritable" {
					store = stageFailingRepo{repo}
				}
				a := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Repo: store})
				a.backgroundCtx, shutdown = context.WithCancel(context.Background())
				conn := seedOwnedMachine(a, permTestOwner, permTestMachine, "")
				conn.sessionResumeModeCap, conn.sessionResumeModeV2Cap = true, true
				a.registry.ApplyReportedAgents(permTestMachine, []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, RunIDEcho: true,
					Caps: &wire.AgentCaps{Resume: true, PermissionModes: []string{"manual", "auto"}}}}, MachineScope{})
				a.registry.SetDaemonVersion(permTestMachine, "0.45.3", "") // 版本够新续接才回显运行号
				return a, conn
			}
			first, conn := server()
			// 按生产顺序先受理再回启动帧，对话才带着运行号。
			prepared, _, err := first.sessions.prepareSession(wire.SessionStart{RequestedSessionID: sid, MachineID: permTestMachine, StartedBy: permTestOwner, Agent: "claude", Workspace: "~/work"}, false)
			if err != nil {
				t.Fatal(err)
			}
			mustStartLegacySessionFixture(first.sessions, wire.SessionStarted{SessionID: sid, RunID: prepared.RunID, MachineID: permTestMachine, StartedBy: permTestOwner,
				Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "manual"})
			f := permissionFlow{t: t, a: first, conn: conn, owner: permTestOwner, machine: permTestMachine, sid: sid}
			settleAtOnce(first)
			f.request("auto", "now")
			receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill)
			running := prepared.RunID
			if tc.name == "stage_unwritable" {
				f.stopped(true)
				f.refused(f.resume())
				f.outcome(tc.state, tc.reason)
				if n := countFrames(collectDaemonFrames(conn), wire.TypeSessionResume); n != 0 {
					t.Fatalf("resumed without the stage recorded: %d", n)
				}
				return
			}
			settling := tc.name == "exits_while_settling" || tc.name == "restarted_while_settling"
			suspended := tc.name == "suspended_then_ended"
			if tc.name == "target_run" || tc.name == "original_run" || tc.name == "resume_dies" || settling || suspended {
				f.stopped(true)
				resume := f.resume()
				if tc.name == "original_run" {
					f.refused(resume)
					resume = f.resume()
				}
				running = resume.RunID
			}

			// 正常关停：根 ctx 取消，流程里的等待全部返回，记录原样留给重启后。
			stage := map[string]string{"target_run": "target", "original_run": "original", "resume_dies": "target",
				"exits_while_settling": "target", "restarted_while_settling": "target", "suspended_then_ended": "target"}[tc.name]
			requireApplying := func(a *App) {
				t.Helper()
				for wait := time.Now().Add(300 * time.Millisecond); time.Now().Before(wait); time.Sleep(10 * time.Millisecond) {
					s, _ := a.sessions.Get(sid)
					if s.EndedAt != nil {
						t.Fatalf("shutdown ended the session: %s", s.Code)
					}
					if r := s.PermissionRecord; r == nil || r.Pending == nil || r.Pending.State != wire.PermissionRequestApplying || r.Pending.Stage != stage {
						t.Fatalf("shutdown rewrote the record: %+v", s.PermissionRecord)
					}
				}
			}
			shutdown()
			requireApplying(first)
			if n := countFrames(collectDaemonFrames(conn), wire.TypeSessionResume); n != 0 {
				t.Fatalf("resumed while shutting down: %d", n)
			}
			if tc.name == "target_run" { // 重启后还在判定时再关一次
				again, _ := server()
				if err := again.sessions.Hydrate(); err != nil {
					t.Fatal(err)
				}
				again.restorePermissionSwitches()
				shutdown()
				requireApplying(again)
			}

			a, dc := server()
			if err := a.sessions.Hydrate(); err != nil {
				t.Fatal(err)
			}
			deadlines := fakeSwitchDeadlines(a)
			if tc.name == "stale" {
				a.sessions.now = func() time.Time { return time.Now().Add(time.Hour) }
			}
			a.restorePermissionSwitches()
			after := permissionFlow{t: t, a: a, conn: dc, owner: permTestOwner, machine: permTestMachine, sid: sid}
			switch tc.name {
			case "stale": // 当场收口，不等电脑
			case "offline":
				expireSwitchDeadline(t, deadlines, 2*time.Minute)
			default:
				receiveSwitchDeadline(t, deadlines)
				hello := wire.Hello{MachineID: permTestMachine, HasRunningSessions: true}
				if suspended { // 重启回填先标挂起：就绪帧叫醒判定时不能开始观察
					after.ready(wire.SessionResume{RunID: running})
					if s, _ := a.sessions.Get(sid); s.SuspendedAt == nil || s.Phase == wire.PhasePreparing {
						t.Fatalf("not a ready suspended session: %+v", s)
					}
					select {
					case early := <-deadlines:
						early.expire()
					case <-time.After(200 * time.Millisecond):
					}
				}
				if tc.name != "stopped" && !suspended {
					hello.RunningSessions = []string{sid}
					hello.RunningRuns = []wire.RunningRun{{SessionID: sid, RunID: running, Ready: tc.name != "resume_dies"}}
				}
				if !a.reconcileDaemonSessions(permTestMachine, hello, a.helloStartingFor(permTestMachine, hello), false, 0) {
					t.Fatal("reconcile failed")
				}
				if tc.name == "target_run" || tc.name == "original_run" || settling {
					after.ready(wire.SessionResume{RunID: running})
				}
				if tc.name == "resume_dies" { // 对账后续接进程才没起来：当场判，不等期限
					a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid, RunID: running, Code: "resume_failed"}))
				}
				if tc.name == "old_run" {
					expireSwitchDeadline(t, deadlines, 45*time.Second)
				}
				switch tc.name {
				case "target_run", "original_run":
					receiveSettleDeadline(t, deadlines).expire()
				case "exits_while_settling":
					receiveSettleDeadline(t, deadlines)
					a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid, RunID: running, Code: "exited", Resumable: true}))
				case "restarted_while_settling": // 观察中再关停一次，下一次启动照样收口
					receiveSettleDeadline(t, deadlines)
					shutdown()
					requireApplying(a)
					a, dc = server()
					if err := a.sessions.Hydrate(); err != nil {
						t.Fatal(err)
					}
					settleAtOnce(a)
					a.restorePermissionSwitches()
					if !a.reconcileDaemonSessions(permTestMachine, hello, a.helloStartingFor(permTestMachine, hello), false, 0) {
						t.Fatal("reconcile after the second restart failed")
					}
					after.a, after.conn = a, dc
				}
			}
			after.outcome(tc.state, tc.reason)
			if s, _ := a.sessions.Get(sid); tc.state != wire.PermissionRequestApplied && s.PermissionRecord.Approved != "manual" {
				t.Fatalf("approved = %s after %s", s.PermissionRecord.Approved, tc.state)
			}
			if frames := collectDaemonFrames(dc); countFrames(frames, wire.TypeSessionKill)+countFrames(frames, wire.TypeSessionResume) != 0 {
				t.Fatalf("restarted server sent stop or resume: %+v", frames)
			}
		})
	}
}

// stageFailingRepo 写不进「退回原权限」这一步。
type stageFailingRepo struct{ *mysqlSessionRepo }

func (r stageFailingRepo) SaveEvent(e StoredEvent) (bool, error) {
	var slot switchSlotRecord
	if e.Type == switchSlotEvent && e.Frame.Decode(&slot) == nil && slot.Permission != nil &&
		slot.Permission.Pending != nil && slot.Permission.Pending.Stage == "original" {
		return false, errors.New("write failed")
	}
	return r.mysqlSessionRepo.SaveEvent(e)
}

// settleAtOnce 让就绪后的观察期当场到点，其余期限照常。
func settleAtOnce(a *App) {
	a.permissionSwitchTimeout = func(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(parent, budget)
		if budget == 3*time.Second {
			cancel()
		}
		return ctx, cancel
	}
}

type switchFixtureDeadline struct {
	budget time.Duration
	expire func()
}

func fakeSwitchDeadlines(a *App) <-chan switchFixtureDeadline {
	calls := make(chan switchFixtureDeadline, 8)
	a.permissionSwitchTimeout = func(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancelCause(parent)
		calls <- switchFixtureDeadline{budget: budget, expire: func() { cancel(context.DeadlineExceeded) }}
		return ctx, func() { cancel(nil) }
	}
	return calls
}

func receiveSwitchDeadline(t *testing.T, calls <-chan switchFixtureDeadline) switchFixtureDeadline {
	t.Helper()
	select {
	case deadline := <-calls:
		return deadline
	case <-time.After(time.Second):
		t.Fatal("switch did not register a deadline")
		return switchFixtureDeadline{}
	}
}

// receiveSettleDeadline 跳过停止与续接的期限，等到就绪后观察期的那一个。
func receiveSettleDeadline(t *testing.T, calls <-chan switchFixtureDeadline) switchFixtureDeadline {
	t.Helper()
	for {
		if deadline := receiveSwitchDeadline(t, calls); deadline.budget == 3*time.Second {
			return deadline
		}
	}
}

func expireSwitchDeadline(t *testing.T, calls <-chan switchFixtureDeadline, budget time.Duration) {
	t.Helper()
	deadline := receiveSwitchDeadline(t, calls)
	if deadline.budget != budget {
		t.Fatalf("switch budget = %v, want %v", deadline.budget, budget)
	}
	deadline.expire()
}

func startFixtureSwitch(t *testing.T, a *App, conn *wsConn) <-chan error {
	t.Helper()
	done := switchOutcome(t, a)
	receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill)
	return done
}

// switchOutcome 受理一次换到 auto 的切换，并按对话主人网页收到的终态帧给出结论：nil = switched，否则为 failed 的码。
func switchOutcome(t *testing.T, a *App) <-chan error {
	t.Helper()
	web := fakeWebConn(resumeTestOwner, false)
	a.hub.addWeb(web)
	done := make(chan error, 4)
	if err := a.switchSessionPermission(t.Context(), resumeTestOwner, resumeTestSID, "auto"); err != nil {
		done <- err
		return done
	}
	go func() {
		for {
			select {
			case m := <-web.send:
				var sw wire.SessionPermissionSwitch
				if m.json.Type != wire.TypeSessionPermissionSwitch || m.json.Decode(&sw) != nil || sw.State == wire.PermissionSwitchSwitching {
					continue
				}
				if sw.State == wire.PermissionSwitchSwitched {
					done <- nil
				} else {
					done <- errors.New(sw.Code)
				}
			case <-t.Context().Done():
				return
			}
		}
	}()
	return done
}

func nextPermissionSwitchFrame(t *testing.T, web *wsConn, wait time.Duration) (wire.SessionPermissionSwitch, bool) {
	t.Helper()
	timeout := time.After(wait)
	for {
		select {
		case m := <-web.send:
			var sw wire.SessionPermissionSwitch
			if m.json.Type == wire.TypeSessionPermissionSwitch && m.json.Decode(&sw) == nil {
				return sw, true
			}
		case <-timeout:
			return wire.SessionPermissionSwitch{}, false
		}
	}
}

func receiveResumeFixtureRequest(t *testing.T, conn *wsConn) wire.SessionResume {
	t.Helper()
	var cmd wire.SessionResume
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&cmd); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestHandoffKeepsApprovedPermission(t *testing.T) {
	for _, tc := range []struct {
		name, startedBy string
		mode, source    string
		want            wire.PermissionMode
	}{
		{"approved", permTestOwner, "auto", "", "auto"},
		{"default_is_not_pinned", permTestOwner, "auto", wire.RuntimePermissionFactory, ""},
		{"native_default", permTestOwner, "default", wire.RuntimePermissionMachine, "default"},
		{"grantee_host", "guest", "auto", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, conn, _ := newPermissionRequestFixture(t)
			main := "s-handoff-" + tc.name
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: main, MachineID: permTestMachine, StartedBy: tc.startedBy,
				Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: tc.mode,
				RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: a.sessions.now(), PermissionSource: tc.source}})
			// 读回值比批准档宽，不能带出去。
			tracked := true
			if _, err := a.sessions.SetRuntimeOptions(main, wire.RuntimeOptions{Source: "user_switch", At: a.sessions.now(), PermissionLive: "acceptEdits", PermissionTracked: &tracked}); err != nil {
				t.Fatal(err)
			}
			if err := a.tasks.CreateTask(t.Context(), AgentTask{ID: "tk_perm_handoff", Owner: permTestOwner, Codename: "交接", MainSessionID: main}); err != nil {
				t.Fatal(err)
			}
			if _, err := a.sessions.SetTask(main, "tk_perm_handoff", taskRoleMain); err != nil {
				t.Fatal(err)
			}
			collectDaemonFrames(conn)
			result := make(chan error, 1)
			go func() {
				_, err := a.performHandoff(context.Background(), permTestOwner, handoffSpec{TaskID: "tk_perm_handoff", By: handoffByUser})
				result <- err
			}()
			var start wire.SessionStart
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionStart).Decode(&start); err != nil || start.PermissionMode != tc.want {
				t.Fatalf("successor permission = %q %v, want %q", start.PermissionMode, err, tc.want)
			}
			a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID,
				MachineID: permTestMachine, StartedBy: permTestOwner, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true}))
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("handoff did not return")
			}
		})
	}
}
