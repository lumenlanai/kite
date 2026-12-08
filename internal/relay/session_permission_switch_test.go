package relay

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/wire"
)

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
