package relay

import (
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
	a.drainTerminalEventInbox(t.Context(), 10)
	var ack wire.DaemonEventAck
	if err := receiveResumeFixtureFrame(t, conn, wire.TypeDaemonEventAck).Decode(&ack); err != nil || ack.DeliveryID != id {
		t.Fatalf("ACK for %s = %+v, %v", id, ack, err)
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
	for _, name := range []string{"a_wait_for_done_before_revert", "f_old_daemon_error_is_unconfirmed"} {
		t.Run(name, func(t *testing.T) {
			a, conn := newReliableResumeFixture(t)
			now := time.Now()
			var advance atomic.Int64
			a.sessions.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
			done := make(chan error, 1)
			go func() { done <- a.switchSessionPermission(t.Context(), resumeTestOwner, resumeTestSID, "auto") }()
			receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill)
			applyResumeFixtureFrame(t, a, conn, 1, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, Code: "killed", Resumable: true})
			var resume wire.SessionResume
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&resume); err != nil || resume.PermissionMode != "auto" {
				t.Fatalf("new mode resume = %+v, %v", resume, err)
			}
			admitResumeFixture(t, a, conn, 2, resume)
			if name == "f_old_daemon_error_is_unconfirmed" {
				a.handleDaemonFrame(resumeTestMachine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: resumeTestSID, Code: "resume_failed"}))
				select {
				case err := <-done:
					if err == nil || err.Error() != "switch_failed_ended" {
						t.Fatalf("switch returned %v", err)
					}
				case outbound := <-conn.send:
					if outbound.json.Type == wire.TypeSessionResume {
						t.Fatal("old daemon was sent a rollback before confirming the prior run ended")
					}
					t.Fatalf("unexpected frame while awaiting switch result: %s", outbound.json.Type)
				case <-time.After(time.Second):
					t.Fatal("unconfirmed error did not settle the switch without advancing time")
				}
				return
			}
			advance.Store(int64(90 * time.Second))
			if scans, ok := any(a).(interface{ expireResumeRuns() }); ok {
				scans.expireResumeRuns()
			}
			receiveResumeFixtureFrame(t, conn, wire.TypeSessionKill)
			for frame, ok := nextRouted(conn); ok; frame, ok = nextRouted(conn) {
				if frame.Type == wire.TypeSessionResume {
					t.Fatal("rollback sent before done")
				}
			}
			applyResumeFixtureFrame(t, a, conn, 3, wire.TypeSessionDone, wire.SessionDone{SessionID: resumeTestSID, RunID: resume.RunID, Code: "resume_cancelled", Resumable: true})
			var rollback wire.SessionResume
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&rollback); err != nil || rollback.PermissionMode != "bypassPermissions" || rollback.RunID == resume.RunID {
				t.Fatalf("rollback resume = %+v, %v", rollback, err)
			}
			admitResumeFixture(t, a, conn, 4, rollback)
			applyResumeFixtureFrame(t, a, conn, 5, wire.TypeSessionReady, wire.SessionReady{SessionID: resumeTestSID, RunID: rollback.RunID})
			select {
			case err := <-done:
				if err == nil || err.Error() != "switch_reverted" {
					t.Fatalf("switch returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ready did not settle the rollback")
			}
		})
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
		status   int
		code     string
	}{{"switch", 0, 200, ""}, {"revert", 1, 409, "switch_reverted"}, {"ended", 2, 409, "switch_failed_ended"}} {
		t.Run(tc.name, func(t *testing.T) {
			const owner, machine, sid, cardID = "owner", "m-switch", "s-switch", "sm_switch"
			a := newTestApp()
			a.plugins = append(a.plugins, permissionSwitchTestPlugin{app: a})
			dc := seedOwnedMachine(a, owner, machine, "")
			dc.sessionResumeModeCap = true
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
			go func() {
				reply := postDecisionChoice(t, router, cardID, "secret_mode.switch:auto")
				if tc.code != "" && !strings.Contains(reply.Body.String(), tc.code) {
					t.Errorf("unexpected switch error: %s", reply.Body)
				}
				done <- reply.Code
			}()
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
			select {
			case code := <-done:
				if code != tc.status {
					t.Fatalf("decision status %d, want %d", code, tc.status)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("decision did not finish")
			}
			after, _ := a.stagedDo(t.Context(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
			if want := map[bool]string{true: wire.StagedModeEnded, false: queued.List.Mode}[tc.name == "ended"]; after.List.Mode != want || len(after.List.Items) != 1 {
				t.Fatalf("queued message state %q with %d items, want %q", after.List.Mode, len(after.List.Items), want)
			}
			rows, _ := a.deliveries.list(t.Context(), "", sid, false)
			if notice := slices.ContainsFunc(rows, func(d sessionDelivery) bool { return strings.HasPrefix(d.DeliveryID, "permission-switch:") }); notice != (tc.status == 200) {
				t.Fatalf("switch notice queued=%v", notice)
			}
			row, _, _ := a.decisions.GetDecision(t.Context(), owner, cardID)
			if (row.Status == decisionAnswered) != (tc.status == 200) {
				t.Fatalf("unexpected decision state %s", row.Status)
			}
		})
	}
}
