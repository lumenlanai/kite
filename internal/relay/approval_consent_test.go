package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestConsentLaunchActionRunsOnce(t *testing.T) {
	for _, entry := range []string{"credential", "user", "conversation"} {
		t.Run(entry, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			a := newTestApp()
			const owner, machine, callerSession = "userA", "m1", "s-caller"
			daemon := seedOwnedMachine(a, owner, machine, "")
			daemon.initialDeliveryCap = true
			seedTUISession(t, a, machine, callerSession, "claude-code")
			draft, err := a.createActionDraft(ctx, owner, userActor, createDraftInput{
				Codename: "一次确认", Goal: "检查本次启动", Launch: &actionLaunchSpec{MachineID: machine, Workspace: "~/work", Agent: "claude"},
			})
			if err != nil {
				t.Fatal(err)
			}
			credential := agentCredential{ID: "launch-fixture", Owner: owner, Scopes: []string{"sessions.write"}, ExpiresAt: time.Now().Add(time.Hour)}
			if err := a.agentAuth.createCredential(ctx, credential); err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.POST("/v1/mcp", func(c *gin.Context) {
				c.Set("identity", Identity{Actor: owner})
				if entry == "credential" {
					c.Set("agentCredential", ext.AgentCredential(credential))
				}
				a.postSessionMCP(c)
			})
			router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
				c.Set(ext.CtxActor, owner)
				c.Set("identity", Identity{Actor: owner})
				a.postDecisionAnswer(c)
			})
			call := func(raw json.RawMessage) (map[string]any, string) {
				t.Helper()
				var result json.RawMessage
				if entry == "conversation" {
					req := wire.ActionToolRequest{ReqID: "launch", SessionID: callerSession, Method: sessiontools.LaunchAction, Arguments: raw}
					a.handleActionToolRequest(machine, mustFrame(t, wire.TypeActionToolRequest, req))
					for _, frame := range collectDaemonFrames(daemon) {
						if frame.Type == wire.TypeActionToolResponse {
							var reply wire.ActionToolResponse
							if err := frame.Decode(&reply); err != nil {
								t.Fatal(err)
							}
							if reply.ErrorCode != "" {
								return nil, reply.ErrorCode
							}
							result = reply.Data
						}
					}
				} else {
					body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kite_launch_action","arguments":` + string(raw) + `}}`
					w := httptest.NewRecorder()
					router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(body)))
					var reply struct {
						Result struct {
							StructuredContent struct {
								Error string `json:"error"`
							} `json:"structuredContent"`
							Content []struct {
								Text string `json:"text"`
							} `json:"content"`
						} `json:"result"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || len(reply.Result.Content) == 0 {
						t.Fatalf("MCP launch: %d %s", w.Code, w.Body.String())
					}
					if reply.Result.StructuredContent.Error != "" {
						return nil, reply.Result.StructuredContent.Error
					}
					result = json.RawMessage(reply.Result.Content[0].Text)
				}
				var out map[string]any
				if err := json.Unmarshal(result, &out); err != nil {
					t.Fatalf("launch receipt: %s, %v", result, err)
				}
				return out, ""
			}
			args := map[string]any{"actionId": draft.ID, "idempotencyKey": "launch-fixture-one"}
			raw, _ := json.Marshal(args)
			receipt, code := call(raw)
			id, _ := receipt["decisionId"].(string)
			if code != "" || id == "" || receipt["confirmationToken"] != nil {
				t.Fatalf("launch did not produce a card: %+v %s", receipt, code)
			}
			args["workspace"] = "~/different"
			different, _ := json.Marshal(args)
			if _, code := call(different); code != "idempotency_key_reused" {
				t.Fatalf("same key with different data: %q", code)
			}
			var dispatched atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-ctx.Done():
						return
					case msg := <-daemon.send:
						if msg.json.Type != wire.TypeSessionStart {
							continue
						}
						dispatched.Add(1)
						var start wire.SessionStart
						if msg.json.Decode(&start) != nil {
							continue
						}
						started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{
							SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: machine,
							Agent: "claude", Vendor: "claude-code", StartedBy: owner, Workspace: start.Workspace, TUI: true, AwaitReady: true,
						})
						a.handleDaemonFrame(machine, started)
						ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
						a.handleDaemonFrame(machine, ready)
						return
					}
				}
			}()
			defer func() { cancel(); <-done }()
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+id+"/answer", strings.NewReader(`{"answer":"approval.approve"}`)))
			card, found := a.approvalOf(id)
			if w.Code != http.StatusOK || !found || card.Outcome == nil || card.Outcome.Status != "started" || card.Outcome.Receipt["taskId"] != draft.ID {
				t.Fatalf("approval did not start the action: %d %s, %+v", w.Code, w.Body.String(), card.Outcome)
			}
			<-done
			got, code := call(raw)
			if code != "" || got["decisionId"] != id || got["replayed"] != true || got["decisionStatus"] != "started" {
				t.Fatalf("replayed live result: %+v %s", got, code)
			}
			a.sweepApprovals(ctx)
			if dispatched.Load() != 1 {
				t.Fatalf("dispatch count = %d, want 1", dispatched.Load())
			}
			for _, frame := range collectDaemonFrames(daemon) {
				if frame.Type == wire.TypeSessionStart {
					t.Fatal("replay enqueued another launch")
				}
			}
		})
	}
}

func TestConsentRestartRunsFrozenPlan(t *testing.T) {
	a := newTestApp()
	ctx := t.Context()
	const owner, machine = "restart-owner", "restart-machine"
	daemon := seedOwnedMachine(a, owner, machine, "")
	daemon.restartPlanCap = true
	now := time.Now().UTC()
	a.agentAuth.now = func() time.Time { return now }
	caller := agentCredential{ID: "restart-credential", Owner: owner, Scopes: []string{"machines.read", "remote.exec"}, ExpiresAt: now.Add(time.Hour)}
	if err := a.agentAuth.createCredential(ctx, caller); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.POST("/v1/mcp", func(c *gin.Context) {
		c.Set("identity", Identity{Actor: owner})
		c.Set("agentCredential", ext.AgentCredential(caller))
		a.postSessionMCP(c)
	})
	router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
		c.Set(ext.CtxActor, owner)
		c.Set("identity", Identity{Actor: owner})
		a.postDecisionAnswer(c)
	})
	call := func(tool string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool +
			`","arguments":{"machineId":"restart-machine","mode":"now"}}}`
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(body)))
		return w
	}
	read := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var response struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK ||
			response.Result.IsError || len(response.Result.Content) != 1 {
			t.Fatalf("MCP result: %d %s", w.Code, w.Body.String())
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	preview := read(call(sessiontools.PreviewMachineRestart))
	plan, _ := preview["plan"].(map[string]any)
	if preview["method"] != "daemon" || preview["confirmationToken"] != nil || plan["planToken"] != nil {
		t.Fatalf("expected a token-free plan: %+v", preview)
	}
	receipt := read(call(sessiontools.RestartMachine))
	id, _ := receipt["decisionId"].(string)
	if id == "" || receipt["status"] != "user_decision_required" || receipt["confirmationToken"] != nil {
		t.Fatalf("expected a decision receipt: %+v", receipt)
	}
	for _, frame := range collectDaemonFrames(daemon) {
		if frame.Type == wire.TypeDaemonRestart {
			t.Fatal("restart was sent before approval")
		}
	}
	now = now.Add(6 * time.Minute)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+id+"/answer", strings.NewReader(`{"answer":"approval.approve"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve after preview lifetime: %d %s", w.Code, w.Body.String())
	}
	count := 0
	for _, frame := range collectDaemonFrames(daemon) {
		if frame.Type == wire.TypeDaemonRestart {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("sent %d restart frames, want one", count)
	}
	caller.Scopes = []string{"machines.read"}
	if w := call(sessiontools.RestartMachine); w.Code != http.StatusForbidden {
		t.Fatalf("read-only credential initiated restart: %d %s", w.Code, w.Body.String())
	}
}
