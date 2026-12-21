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
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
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
	} {
		t.Run(name, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			conn.runCancelCap = strings.HasPrefix(name, "a_") || strings.HasPrefix(name, "b_")
			conn.watchCap = strings.HasPrefix(name, "a_")
			now := time.Now()
			var advance atomic.Int64
			a.sessions.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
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
		// 用户自己开的普通对话也带着任务编号，但没有派发关系：续接后不关原生定时工具。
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
	if err := p.app.Sessions().SwitchPermission(c.Request.Context(), owner, "s-switch", mode); err != nil {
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
		code     string
		notice   string
	}{{"switch", 0, "", "secret.notice.mode_switched"}, {"revert", 1, "switch_reverted", "secret.notice.mode_reverted"}, {"ended", 2, "switch_failed_ended", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			const owner, machine, sid, cardID = "owner", "m-switch", "s-switch", "sm_switch"
			a := newTestApp()
			a.plugins = append(a.plugins, permissionSwitchTestPlugin{app: a})
			dc := seedOwnedMachine(a, owner, machine, "")
			dc.sessionResumeModeCap = true
			web := fakeWebConn(owner, false)
			a.hub.addWeb(web)
			a.registry.Connect(machine, "fixture", "~/work", []AgentInfo{{Name: "claude", Installed: true, RunIDEcho: true, Caps: &wire.AgentCaps{Resume: true, SecretModes: []string{"auto"}}}}, MachineScope{})
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: sid, MachineID: machine, StartedBy: owner, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "bypassPermissions"})
			if _, _, err := a.recordReviewDecision(t.Context(), owner, wire.ReviewRequest{ReqID: cardID, Question: "Change mode", Persistent: true}, "", ""); err != nil {
				t.Fatal(err)
			}
			queued, err := a.stagedDo(t.Context(), sid, stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{ID: "queued", Text: "later", At: a.staged.nowMs(), Owner: owner, Source: "web"}}, nil)
			if err != nil || !queued.OK {
				t.Fatalf("stage: %+v %v", queued, err)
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
			for i := 0; i < min(2, tc.failures+1); i++ {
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
			after, _ := a.stagedDo(t.Context(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
			if want := map[bool]string{true: wire.StagedModeEnded, false: queued.List.Mode}[tc.name == "ended"]; after.List.Mode != want || len(after.List.Items) != 1 {
				t.Fatalf("queued message state %q with %d items, want %q", after.List.Mode, len(after.List.Items), want)
			}
			rows, _ := a.deliveries.list(t.Context(), "", sid, false)
			want := ""
			if tc.notice != "" {
				want = agenttext.T(agenttext.Normalize(""), tc.notice, agenttext.P{"mode": "auto", "name": ""})
			}
			notice := slices.IndexFunc(rows, func(d sessionDelivery) bool { return strings.HasPrefix(d.DeliveryID, "permission-switch:") })
			if (notice >= 0) != (want != "") || notice >= 0 && !strings.Contains(rows[notice].Text, want) {
				t.Fatalf("switch notice index %d in %+v, want %q", notice, rows, want)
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
		requireSwitchResult(t, done, "switch_timeout")
		applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, Code: "killed", Resumable: true})
		rollback := receiveResumeFixtureRequest(t, conn)
		if rollback.PermissionMode != "bypassPermissions" {
			t.Fatalf("rollback mode = %s", rollback.PermissionMode)
		}
		admitResumeFixture(t, a, conn, 2, rollback)
		applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: rollback.RunID})
		requireResumeFixtureState(t, a, wire.PhaseReady, "", false)
	})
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
	expireSwitchDeadline(t, deadlines, 90*time.Second)
	rollback := receiveResumeFixtureRequest(t, conn)
	if rollback.PermissionMode != "bypassPermissions" {
		t.Fatalf("legacy rollback mode = %s", rollback.PermissionMode)
	}
	a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: resumeTestSID, RunID: rollback.RunID, Agent: "claude", Vendor: "claude-code",
		Workspace: "~/work", StartedBy: resumeTestOwner, TUI: true, PermissionMode: string(rollback.PermissionMode),
	}))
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
