package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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
				c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
				if entry == "credential" {
					c.Set("agentCredential", ext.AgentCredential(credential))
				}
				a.postSessionMCP(c)
			})
			router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
				c.Set(ext.CtxActor, owner)
				c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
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
		c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
		c.Set("agentCredential", ext.AgentCredential(caller))
		a.postSessionMCP(c)
	})
	router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
		c.Set(ext.CtxActor, owner)
		c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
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

// 发卡之后用户在别处先改了同一个对象：同意后不执行，结局是「情况已变」，对象保持用户写入的值。
func TestConsentStaleTable(t *testing.T) {
	const owner = "userA"
	host := agentCredential{ID: "session:sLead", Owner: owner, Scopes: agentScopes}
	str := func(s string) *string { return &s }
	// 用户本人在网页上点「同意」的那条路。
	approveCard := func(t *testing.T, a *App, id string) {
		t.Helper()
		router := gin.New()
		router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
			c.Set(ext.CtxActor, owner)
			c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
			a.postDecisionAnswer(c)
		})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+id+"/answer", strings.NewReader(`{"answer":"approval.approve"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("approve %s: %d %s", id, w.Code, w.Body.String())
		}
	}
	call := func(t *testing.T, a *App, c agentCredential, tool string, args map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(args)
		result, err := a.agentToolCall(t.Context(), c, tool, raw)
		if err != nil {
			t.Fatalf("issue card: %v", err)
		}
		out, _ := json.Marshal(result)
		var receipt struct {
			Status     string `json:"status"`
			DecisionID string `json:"decisionId"`
			Token      string `json:"confirmationToken"`
		}
		if json.Unmarshal(out, &receipt) != nil || receipt.Status != "user_decision_required" || !strings.HasPrefix(receipt.DecisionID, "ap_") || receipt.Token != "" {
			t.Fatalf("expected a consent card: %s", out)
		}
		return receipt.DecisionID
	}
	rows := []struct {
		name string
		run  func(t *testing.T, a *App) (issue func() string, change func(), check func() string)
	}{
		{"dispatch_policy", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			base, err := a.dispatchPolicies.put(ctx, owner, 0, dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}}}, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			tier := func(effort string) dispatchPolicy {
				return dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: effort}}}
			}
			return func() string {
					return call(t, a, host, sessiontools.UpdateDispatchPolicy, map[string]any{"expectedRevision": base.Revision, "policy": tier("high")})
				}, func() {
					if _, err := a.applyDispatchPolicy(ctx, owner, owner, base.Revision, tier("low")); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					got, _ := a.dispatchPolicies.get(ctx, owner)
					return got.Policy.Tiers[0].Effort
				}
		}},
		{"machine_settings", func(t *testing.T, a *App) (func() string, func(), func() string) {
			seedOwnedMachine(a, owner, "ms1", "")
			return func() string {
					return call(t, a, host, "kite_update_machine_settings", map[string]any{"machineId": "ms1", "displayName": "智能体起的名字"})
				}, func() {
					if res := a.applyMachineSettings(owner, "ms1", machineSettingsReq{DisplayName: str("用户起的名字")}, auditOrigin{}, nil); res.Code != 0 {
						t.Fatalf("web settings: %+v", res)
					}
				}, func() string {
					m, _ := a.ownedMachine(owner, "ms1")
					return m.DisplayName
				}
		}},
		{"put_action_doc", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			id := seedCodenameTask(t, a, "定稿后改目标")
			if _, err := a.dossier.(*memActionDossierStore).finalizeDocs(ctx, owner, id, []string{"目标.md"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			return func() string {
					return call(t, a, host, sessiontools.PutActionDoc, map[string]any{"actionId": id, "path": "目标.md", "content": "# 目标\n智能体改的"})
				}, func() {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					if _, err := a.updateActionDossier(ctx, owner, codenameActor(true), id, task.DossierRev, []dossierOp{{Op: "set_goal", Text: "# 目标\n用户改的"}}); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					doc, _, _ := a.dossier.GetDoc(ctx, owner, id, "目标.md", 0)
					return string(doc.Content)
				}
		}},
		{"criteria_refs_all", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			id := seedCodenameTask(t, a, "引用全部判据")
			a.projectDocuments = robinScaleFixture("prj-stale", "mls-stale", 12)
			task, _ := a.loadCodenameTask(ctx, owner, id)
			bind, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "binding": map[string]any{"projects": []any{map[string]any{"robinProjectId": "prj-stale", "milestoneIds": []string{"mls-stale"}}}}})
			if _, err := a.agentToolCall(ctx, host, sessiontools.BindActionProject, bind); err != nil {
				t.Fatal(err)
			}
			if _, err := a.dossier.(*memActionDossierStore).finalizeDocs(ctx, owner, id, []string{"目标.md"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			refs := func() string {
				task, _ := a.loadCodenameTask(ctx, owner, id)
				g, _ := governanceOf(task)
				raw, _ := json.Marshal(g.CriterionRefs)
				return string(raw)
			}
			var userRefs string
			return func() string {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					return call(t, a, host, "kite_add_action_criteria_refs", map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "projectId": "prj-stale", "milestoneId": "mls-stale", "all": true})
				}, func() {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					one := []ActionCriterionRef{{ProjectID: "prj-stale", MilestoneID: "mls-stale", Code: "C1"}}
					if _, _, err := a.setActionCriterionRefs(ctx, owner, codenameActor(true), id, task.DossierRev, one); err != nil {
						t.Fatal(err)
					}
					userRefs = refs()
				}, func() string {
					if got := refs(); got != userRefs {
						return got
					}
					return "user"
				}
		}},
		{"bind_after_rename", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			id := seedCodenameTask(t, a, "绑定前改名")
			a.projectDocuments = robinScaleFixture("prj-rename", "mls-rename", 12)
			if _, err := a.dossier.(*memActionDossierStore).finalizeDocs(ctx, owner, id, []string{"目标.md"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			return func() string {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					return call(t, a, host, sessiontools.BindActionProject, map[string]any{"actionId": id, "expectedRevision": task.DossierRev,
						"binding": map[string]any{"projects": []any{map[string]any{"robinProjectId": "prj-rename", "milestoneIds": []string{"mls-rename"}}}}})
				}, func() {
					if _, err := a.renameAction(ctx, owner, codenameActor(true), id, renameActionInput{Name: "用户改的代号"}); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					g, _ := governanceOf(task)
					if len(g.Binding.Projects) != 0 {
						return "bound"
					}
					return task.Codename
				}
		}},
		{"dispatch_grant", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			id := seedCodenameTask(t, a, "授权被网页换过")
			dispatcher := agentCredential{ID: "stale-dispatcher", Owner: owner, Scopes: agentScopes, ExpiresAt: time.Now().Add(time.Hour)}
			if err := a.agentAuth.createCredential(ctx, dispatcher); err != nil {
				t.Fatal(err)
			}
			if err := a.actionGrants.setDispatcher(ctx, id, owner, actionDispatcher{ByCredential: dispatcher.ID}); err != nil {
				t.Fatal(err)
			}
			return func() string {
					return call(t, a, dispatcher, sessiontools.GrantActionDispatch, map[string]any{"actionId": id, "agents": []string{"claude"}})
				}, func() {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					if _, err := a.createActionGrant(ctx, task, actionGrantSpec{Agents: []string{"codex"}}, owner, grantViaWeb, writeGrantReplace); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					g, _, _ := a.actionGrants.get(ctx, id)
					return g.Via
				}
		}},
		{"authz_revoke", func(t *testing.T, a *App) (func() string, func(), func() string) {
			seedOwnedMachine(a, owner, "az1", "")
			seedOwnedMachine(a, owner, "az2", "")
			first := time.Now().Add(-time.Hour).UTC()
			a.crossAuthz.AddCommandRule(CommandRule{Owner: owner, OriginMachine: "az1", TargetMachine: "az2", Action: "exec", Command: "ls", CreatedAt: first})
			again := first.Add(time.Minute)
			return func() string {
					return call(t, a, host, "kite_revoke_authorization", map[string]any{"kind": "command_rule", "originMachine": "az1", "targetMachine": "az2", "action": "exec", "command": "ls"})
				}, func() {
					a.crossAuthz.RevokeCommandRule(owner, "az1", "az2", "exec", "ls")
					a.crossAuthz.AddCommandRule(CommandRule{Owner: owner, OriginMachine: "az1", TargetMachine: "az2", Action: "exec", Command: "ls", CreatedAt: again})
				}, func() string {
					for _, r := range a.crossAuthz.ListCommandRules(owner) {
						if r.Command == "ls" && r.CreatedAt.Equal(again) {
							return "user"
						}
					}
					return "revoked"
				}
		}},
		{"bot_delete", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			bot, err := a.bots.create(ctx, botRow{Owner: owner, BotView: wire.BotView{
				BotID: groupIDWithPrefix("bot_"), Name: "夜间检查", MachineID: "m1", Agent: "claude", State: "enabled",
				Triggers: []wire.BotTrigger{{Kind: "event", Event: "ci_failed"}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			return func() string {
					return call(t, a, host, sessiontools.BotDelete, map[string]any{"botId": bot.BotID})
				}, func() {
					if _, _, err := a.bots.setState(ctx, owner, bot.BotID, "paused", time.Now()); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					got, err := a.bots.get(ctx, owner, bot.BotID)
					if err != nil || got.DeletedAt != nil {
						return "deleted"
					}
					return got.State
				}
		}},
		{"machine_purpose", func(t *testing.T, a *App) (func() string, func(), func() string) {
			seedOwnedMachine(a, owner, "mp1", "")
			seedOwnedMachine(a, owner, "mp2", "")
			purpose, err := a.createMachinePurpose(owner, owner, "夜间构建", false, auditOrigin{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.setMachinePurposes(owner, owner, "mp1", []string{purpose.ID}, auditOrigin{}); err != nil {
				t.Fatal(err)
			}
			return func() string {
					return call(t, a, host, "kite_update_machine_purpose", map[string]any{"purposeId": purpose.ID, "noDispatch": true})
				}, func() {
					if _, err := a.setMachinePurposes(owner, owner, "mp2", []string{purpose.ID}, auditOrigin{}); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					list, _ := a.listMachinePurposes(owner)
					for _, item := range list {
						if item.ID == purpose.ID && !item.NoDispatch && slices.Contains(item.MachineIDs, "mp2") {
							return "user"
						}
					}
					return "changed"
				}
		}},
		{"handoff", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			id := seedCodenameTask(t, a, "交接前换了主持")
			return func() string {
					return call(t, a, host, sessiontools.HandoffTask, map[string]any{"taskId": id, "summary": "交接说明：进度见档案", "successorSessionId": "sMember"})
				}, func() {
					if _, err := a.performHandoff(ctx, owner, handoffSpec{TaskID: id, Successor: "sMember", By: "user"}); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					task, _, _ := a.tasks.GetTask(ctx, id)
					return task.MainSessionID
				}
		}},
		{"launch_defaults", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			seedOwnedMachine(a, owner, "ml1", "")
			launcher := agentCredential{ID: "launch-defaults", Owner: owner, Scopes: []string{"sessions.write"}, ExpiresAt: time.Now().Add(time.Hour)}
			if err := a.agentAuth.createCredential(ctx, launcher); err != nil {
				t.Fatal(err)
			}
			draft, err := a.createActionDraft(ctx, owner, userActor, createDraftInput{
				Codename: "启动前改默认", Goal: "检查默认值", Launch: &actionLaunchSpec{MachineID: "ml1", Workspace: "~/work", Agent: "claude"},
			})
			if err != nil {
				t.Fatal(err)
			}
			return func() string {
					return call(t, a, launcher, sessiontools.LaunchAction, map[string]any{"actionId": draft.ID})
				}, func() {
					cur, _ := a.actionGrants.getDefaults(ctx, owner)
					five := 5
					if _, err := a.writeActionDefaults(ctx, owner, owner, true, cur.Revision, actionDefaultsChange{MaxConcurrent: &five}, ""); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					cur, _ := a.actionGrants.getDefaults(ctx, owner)
					task, _, _ := a.tasks.GetTask(ctx, draft.ID)
					return strconv.Itoa(cur.MaxConcurrent) + "/" + task.MainSessionID
				}
		}},
		{"criteria_refs_milestone", func(t *testing.T, a *App) (func() string, func(), func() string) {
			ctx := t.Context()
			id := seedCodenameTask(t, a, "发卡后里程碑加判据")
			fixture := robinScaleFixture("prj-grow", "mls-grow", 12)
			a.projectDocuments = fixture
			task, _ := a.loadCodenameTask(ctx, owner, id)
			bind, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "binding": map[string]any{"projects": []any{map[string]any{"robinProjectId": "prj-grow", "milestoneIds": []string{"mls-grow"}}}}})
			if _, err := a.agentToolCall(ctx, host, sessiontools.BindActionProject, bind); err != nil {
				t.Fatal(err)
			}
			if _, err := a.dossier.(*memActionDossierStore).finalizeDocs(ctx, owner, id, []string{"目标.md"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			refs := func() string {
				task, _ := a.loadCodenameTask(ctx, owner, id)
				g, _ := governanceOf(task)
				raw, _ := json.Marshal(g.CriterionRefs)
				return string(raw)
			}
			before := refs()
			return func() string {
					task, _ := a.loadCodenameTask(ctx, owner, id)
					return call(t, a, host, "kite_add_action_criteria_refs", map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "projectId": "prj-grow", "milestoneId": "mls-grow", "all": true})
				}, func() {
					// 里程碑那边新加了一条判据，行动档案没动。
					milestones := fixture.milestones["prj-grow"]
					milestones[0].Criteria = append(milestones[0].Criteria, ext.ProjectCriterion{Code: "C99", Text: "发卡之后新加的判据"})
				}, func() string {
					if refs() != before {
						return refs()
					}
					return "kept"
				}
		}},
		{"machine_purpose_set", func(t *testing.T, a *App) (func() string, func(), func() string) {
			seedOwnedMachine(a, owner, "ps1", "")
			seedOwnedMachine(a, owner, "ps2", "")
			purpose, err := a.createMachinePurpose(owner, owner, "打包专用", true, auditOrigin{})
			if err != nil {
				t.Fatal(err)
			}
			return func() string {
					return call(t, a, host, "kite_set_machine_purposes", map[string]any{"machineId": "ps1", "purposeIds": []string{purpose.ID}})
				}, func() {
					if _, err := a.setMachinePurposes(owner, owner, "ps2", []string{purpose.ID}, auditOrigin{}); err != nil {
						t.Fatal(err)
					}
				}, func() string {
					list, _ := a.listMachinePurposes(owner)
					for _, item := range list {
						if item.ID == purpose.ID && !slices.Contains(item.MachineIDs, "ps1") && slices.Contains(item.MachineIDs, "ps2") {
							return "user"
						}
					}
					return "changed"
				}
		}},
		{"adopt_new_member", func(t *testing.T, a *App) (func() string, func(), func() string) {
			id := seedCodenameTask(t, a, "收编前加了成员")
			seedTUISession(t, a, "m1", "sLoose", "claude-code")
			seedTUISession(t, a, "m1", "sJoined", "claude-code")
			return func() string {
					return call(t, a, host, sessiontools.AdoptActionMembers, map[string]any{"actionId": id, "items": []any{map[string]any{"sessionId": "sLoose", "laneKey": "K"}}})
				}, func() {
					sessionMutationOK(a.sessions.SetTask("sJoined", id, taskRoleMember))
				}, func() string {
					loose, _ := a.sessions.Get("sLoose")
					if loose.TaskID == id {
						return "adopted"
					}
					return "kept"
				}
		}},
	}
	want := map[string]string{
		"dispatch_policy": "low", "machine_settings": "用户起的名字", "put_action_doc": "# 目标\n用户改的", "criteria_refs_all": "user",
		"bind_after_rename": "用户改的代号", "dispatch_grant": "web", "authz_revoke": "user", "bot_delete": "paused",
		"machine_purpose": "user", "handoff": "sMember", "launch_defaults": "5/",
		"criteria_refs_milestone": "kept", "machine_purpose_set": "user", "adopt_new_member": "kept",
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			a := newTestApp()
			issue, change, check := row.run(t, a)
			id := issue()
			change()
			approveCard(t, a, id)
			card, found := a.approvalOf(id)
			if !found || card.Outcome == nil || card.Outcome.Status != "failed" || card.Outcome.Code != "preview_stale" || card.Outcome.Retryable {
				t.Fatalf("outcome after the object changed: %+v", card.Outcome)
			}
			if got := check(); got != want[row.name] {
				t.Fatalf("object after the stale approval = %q, want the value the user wrote %q", got, want[row.name])
			}
		})
	}
}
