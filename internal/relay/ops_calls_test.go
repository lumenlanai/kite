package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/secretguard"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// opsTestApprovers stands in for the team edition: every team or org service
// is approved by the two administrators.
type opsTestApprovers struct {
	*mcpTestPolicy
	approvers []string
}

func (opsTestApprovers) CatalogOverlay(base []ext.OpsCatalogEntry) []ext.OpsCatalogEntry { return base }
func (opsTestApprovers) HasSharedCredential(context.Context, string) (bool, error)       { return false, nil }
func (opsTestApprovers) SharedCredential(context.Context, string) (*ext.OpsCredential, error) {
	return nil, ext.ErrMCPCredentialGone
}
func (p opsTestApprovers) Approvers(context.Context, string, string) ([]string, error) {
	return p.approvers, nil
}
func (opsTestApprovers) PutSharedCredentialTx(context.Context, *sql.Tx, string, string, map[string][]byte, *int64) error {
	return nil
}

func TestOpsCallConfirmRunsOnce(t *testing.T) {
	policy := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "ops-approvers"}, scopes: map[string]ext.MCPScope{"user-alice": {Active: true, TeamID: "A"}}}
	app, router, daemon := setupMCP(t, opsTestApprovers{mcpTestPolicy: policy, approvers: []string{"user-admin", "user-bob"}})
	upstream := &mcpTestCatalog{publicCatalog: true}
	server := httptest.NewServer(http.HandlerFunc(upstream.serve))
	t.Cleanup(server.Close)
	svc := mcpTestService(t, router, "alice", MCPServiceInput{Scope: "user", Name: "opswrites", DisplayName: "Records", Endpoint: server.URL,
		Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}})
	web := relaytestHTTP(router, "alice")
	bound := web.Request(http.MethodPost, "/v1/mcp/services/"+svc.ID+"/binding/token", MCPBindingTokenInput{Token: "ops-confirm-fixture"})
	mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
	open := func(value string) wire.OpsNeedsConfirmation {
		t.Helper()
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "opswrites__report_write", Arguments: json.RawMessage(value)})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var result struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
		mcpCheck.Equal(t, "needs_confirmation", result.Structured.Status)
		mcpCheck.Len(t, result.Structured.DecisionIDs, 1)
		return result.Structured
	}
	first := open(`{"ref":"approve"}`)
	second := open(`{"ref":"approve"}`)
	mcpCheck.Equal(t, first.CallID, second.CallID)
	callAttempts := func() int {
		upstream.mu.Lock()
		defer upstream.mu.Unlock()
		return upstream.callAttempts
	}
	before := callAttempts()
	var concurrent sync.WaitGroup
	var codes [4]int
	for i := range codes {
		concurrent.Go(func() {
			if i%2 == 0 {
				codes[i] = web.Request(http.MethodPost, "/v1/ops/calls/"+first.CallID+"/confirm", gin.H{"previewHash": first.Preview.PreviewHash}).Code
			} else {
				codes[i] = web.Request(http.MethodPost, "/v1/decisions/"+first.DecisionIDs[0]+"/answer", gin.H{"answer": "confirm"}).Code
			}
		})
	}
	concurrent.Wait()
	success := 0
	for _, code := range codes {
		if code == http.StatusOK {
			success++
			continue
		}
		mcpCheck.Equal(t, http.StatusConflict, code)
	}
	mcpCheck.Equal(t, 1, success)
	after := callAttempts()
	mcpCheck.Equal(t, before+1, after)
	stored, err := app.opsCalls().get(t.Context(), first.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "succeeded", stored.Status)
	mcpCheck.Len(t, stored.ArgsCT, 0)
	crashed := open(`{"ref":"interrupted"}`)
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET status='running',decided_at_ms=? WHERE id=?", time.Now().Add(-3*time.Minute).UnixMilli(), crashed.CallID)
	mcpCheck.NoError(t, err)
	app.sweepOpsCalls(t.Context(), time.Time{})
	stored, err = app.opsCalls().get(t.Context(), crashed.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "unknown", stored.Status)
	retry := open(`{"ref":"interrupted"}`)
	mcpCheck.NotEqual(t, crashed.CallID, retry.CallID)
	card, found, err := app.decisions.GetDecision(t.Context(), "user-alice", retry.DecisionIDs[0])
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.True(t, app.decisionViewOf(card).OpsCall.PriorUnknown)

	// C3：团队服务由两名管理员审批，各自一张卡；两人各从网页与卡两个入口同轮确认，上游恰好执行一次，两张卡都结清。
	teamUpstream := &mcpTestCatalog{}
	teamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		teamUpstream.mu.Lock()
		defer teamUpstream.mu.Unlock()
		teamUpstream.rpc(w, r, "")
	}))
	t.Cleanup(teamServer.Close)
	org := mcpTestService(t, router, "admin", MCPServiceInput{Scope: "org", Name: "opsteam", DisplayName: "Team records", Endpoint: teamServer.URL, Auth: MCPAuthInput{Kind: "none"}})
	policy.scopes["user-alice"] = ext.MCPScope{Active: true, TeamID: "A", Services: []string{org.ID}, Grants: map[string][]string{org.ID: {"report.write"}}}
	reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "opsteam__report_write", Arguments: json.RawMessage(`{"ref":"team"}`)})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
	var team struct {
		Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
	}
	mcpCheck.NoError(t, json.Unmarshal(reply.Data, &team))
	mcpCheck.Len(t, team.Structured.DecisionIDs, 2)
	cards := map[string]string{}
	for _, id := range team.Structured.DecisionIDs {
		for _, owner := range []string{"user-admin", "user-bob"} {
			if _, found, err := app.decisions.GetDecision(t.Context(), owner, id); err == nil && found {
				cards[owner] = id
			}
		}
	}
	mcpCheck.Len(t, cards, 2)
	mcpCheck.Equal(t, "ops_not_approver", mcpFailureCode(func() error {
		_, err := app.answerOpsCall(t.Context(), team.Structured.CallID, "user-alice", team.Structured.Preview.PreviewHash, false)
		return err
	}()))
	teamUpstream.mu.Lock()
	teamBefore := teamUpstream.callAttempts
	teamUpstream.mu.Unlock()
	var race sync.WaitGroup
	var teamCodes [4]int
	for i := range teamCodes {
		race.Go(func() {
			admin := relaytestHTTP(router, []string{"admin", "bob"}[i/2])
			if i%2 == 0 {
				teamCodes[i] = admin.Request(http.MethodPost, "/v1/ops/calls/"+team.Structured.CallID+"/confirm", gin.H{"previewHash": team.Structured.Preview.PreviewHash}).Code
			} else {
				teamCodes[i] = admin.Request(http.MethodPost, "/v1/decisions/"+cards["user-"+[]string{"admin", "bob"}[i/2]]+"/answer", gin.H{"answer": "confirm"}).Code
			}
		})
	}
	race.Wait()
	won := 0
	for _, code := range teamCodes {
		if code == http.StatusOK {
			won++
			continue
		}
		mcpCheck.Equal(t, http.StatusConflict, code)
	}
	mcpCheck.Equal(t, 1, won)
	teamUpstream.mu.Lock()
	mcpCheck.Equal(t, teamBefore+1, teamUpstream.callAttempts)
	teamUpstream.mu.Unlock()
	settled, err := app.opsCalls().get(t.Context(), team.Structured.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "succeeded", settled.Status)
	for owner, id := range cards {
		card, found, err := app.decisions.GetDecision(t.Context(), owner, id)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found)
		mcpCheck.Equal(t, decisionAnswered, card.Status)
	}

	teamReply := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{
		Name: "opsteam__report_write", Arguments: json.RawMessage(`{"ref":"dismiss-one"}`),
	})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, teamReply.Status, teamReply.Message)
	mcpCheck.NoError(t, json.Unmarshal(teamReply.Data, &team))
	callID := team.Structured.CallID
	adminCard, err := app.opsCalls().decisionFor(t.Context(), callID, "user-admin")
	mcpCheck.NoError(t, err)
	admin := relaytestHTTP(router, "admin")
	dismissed := admin.Request(http.MethodPost, "/v1/decisions/"+adminCard+"/dismiss", nil)
	mcpCheck.Equal(t, http.StatusOK, dismissed.Code, dismissed.Body.String())
	closed := admin.Request(http.MethodPost, "/v1/decisions/"+adminCard+"/answer", gin.H{"answer": "confirm"})
	mcpCheck.Equal(t, http.StatusConflict, closed.Code, closed.Body.String())
	mcpCheck.Contains(t, closed.Body.String(), "ops_call_settled")
	bob := relaytestHTTP(router, "bob")
	approved := bob.Request(http.MethodPost, "/v1/ops/calls/"+callID+"/confirm", gin.H{"previewHash": team.Structured.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	teamUpstream.mu.Lock()
	mcpCheck.Equal(t, teamBefore+2, teamUpstream.callAttempts)
	teamUpstream.mu.Unlock()

	withdraw := func(id string) wire.ActionToolResponse {
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.WithdrawDecision, gin.H{"decisionId": id})
	}
	withdrawn := withdraw(retry.DecisionIDs[0])
	mcpCheck.Equal(t, wire.ActionToolStatusOK, withdrawn.Status, withdrawn.Message)
	mcpCheck.Contains(t, string(withdrawn.Data), `"status":"withdrawn"`)
	late := web.Request(http.MethodPost, "/v1/ops/calls/"+retry.CallID+"/confirm", gin.H{"previewHash": retry.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusConflict, late.Code, late.Body.String())
	stored, err = app.opsCalls().get(t.Context(), retry.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "ops_call_withdrawn", stored.Code)
	mcpCheck.Len(t, stored.ArgsCT, 0)
	mcpCheck.Equal(t, after, callAttempts())
	mcpCheck.Equal(t, wire.ActionToolStatusOK, withdraw(retry.DecisionIDs[0]).Status)
	resent := open(`{"ref":"interrupted"}`)
	mcpCheck.NotEqual(t, retry.CallID, resent.CallID)
	mcpCheck.NotEqual(t, retry.DecisionIDs[0], resent.DecisionIDs[0])

	db := app.opsCalls().db
	_, err = db.ExecContext(t.Context(), "UPDATE agent_decisions SET status='withdrawn' WHERE id=?", resent.DecisionIDs[0])
	mcpCheck.NoError(t, err)
	checkRetainedRows := func(callID string, wantCalls, wantDecisions int) {
		t.Helper()
		var calls, decisions int
		err := db.QueryRowContext(t.Context(), `SELECT
			(SELECT COUNT(*) FROM ops_calls WHERE id=?),
			(SELECT COUNT(*) FROM ops_call_decisions WHERE call_id=?)`, callID, callID).Scan(&calls, &decisions)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, wantCalls, calls, callID)
		mcpCheck.Equal(t, wantDecisions, decisions, callID)
	}
	checkRetainedRows(first.CallID, 1, 1)
	_, err = db.ExecContext(t.Context(), "UPDATE ops_calls SET created_at_ms=? WHERE id=?", time.Now().AddDate(0, 0, -181).UnixMilli(), first.CallID)
	mcpCheck.NoError(t, err)
	app.sweepOpsCalls(t.Context(), time.Time{})
	checkRetainedRows(first.CallID, 0, 0)
	checkRetainedRows(retry.CallID, 1, 1)
	stored, err = app.opsCalls().get(t.Context(), resent.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "ops_call_withdrawn", stored.Code)
	mcpCheck.Len(t, stored.ArgsCT, 0)
	racing := open(`{"ref":"approve-or-withdraw"}`)
	var approveOrWithdraw sync.WaitGroup
	approveOrWithdraw.Go(func() {
		web.Request(http.MethodPost, "/v1/ops/calls/"+racing.CallID+"/confirm", gin.H{"previewHash": racing.Preview.PreviewHash})
	})
	approveOrWithdraw.Go(func() {
		web.Request(http.MethodPost, "/v1/decisions/"+racing.DecisionIDs[0]+"/dismiss", nil)
	})
	approveOrWithdraw.Wait()
	outcome, err := app.opsCalls().get(t.Context(), racing.CallID)
	mcpCheck.NoError(t, err)
	switch outcome.Status {
	case "succeeded":
		mcpCheck.Equal(t, after+1, callAttempts())
	case "rejected":
		mcpCheck.Equal(t, "ops_call_withdrawn", outcome.Code)
		mcpCheck.Equal(t, after, callAttempts())
	default:
		t.Fatalf("approval and withdrawal did not settle the call: %s", outcome.Status)
	}
	after = callAttempts()

	// C23
	_, err = db.ExecContext(t.Context(), "UPDATE mcp_service_tools SET risk='write',write_mode='direct' WHERE service_id=? AND tool_name='report.write'", svc.ID)
	mcpCheck.NoError(t, err)
	useTestWebAuthn(app, managementWebIdentity{})
	app.delegatedPolicy = managementDelegatedPolicy{scopes: []string{"kite:mcp.read"}}
	client := relaytestHTTP(router, "delegated-alice")
	tools := listedMCPTools(t, router, func(req *http.Request) { req.Header.Set("Authorization", "Bearer delegated-alice") })
	for _, name := range []string{sessiontools.GetOpsOverview, sessiontools.ListOpsResources, sessiontools.ListOpsCalls, sessiontools.GetOpsCall, sessiontools.ListOpsTools} {
		mcpCheck.True(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == name }), name)
	}
	pluginRequiredFields := map[string]any{
		sessiontools.SearchPlugins: nil, sessiontools.ListPlugins: nil, sessiontools.GetPlugin: nil,
		sessiontools.InstallPlugin: []any{"reason"}, sessiontools.UpgradePlugin: []any{"installId", "reason"},
		sessiontools.SetPluginState: []any{"installId", "state", "reason"}, sessiontools.UninstallPlugin: []any{"installId", "reason"},
	}
	for name, required := range pluginRequiredFields {
		mcpCheck.Equal(t, required == nil, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == name }), name)
	}
	mcpCheck.False(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == sessiontools.CallMCPTool }))
	mcpCheck.False(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == sessiontools.WithdrawDecision }))
	call := func() []byte {
		resp := client.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": gin.H{"name": sessiontools.CallMCPTool, "arguments": gin.H{"name": "opswrites__report_write", "arguments": gin.H{"ref": "external"}}}})
		mcpCheck.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		return resp.Body.Bytes()
	}
	mcpCheck.Contains(t, string(call()), "unknown_tool")
	var catalog struct{ Tools []wire.MCPServiceTool }
	mcpCheck.True(t, client.Tool(t, sessiontools.ListOpsTools, gin.H{}, &catalog))
	index := slices.IndexFunc(catalog.Tools, func(tool wire.MCPServiceTool) bool { return tool.Name == "opswrites__report_write" })
	mcpCheck.True(t, index >= 0)
	mcpCheck.JSONEq(t, `{"type":"object"}`, string(catalog.Tools[index].InputSchema))
	mcpCheck.Equal(t, "write", catalog.Tools[index].Risk)
	app.delegatedPolicy = managementDelegatedPolicy{scopes: []string{"kite:mcp.operate"}}
	var rpc struct {
		Result struct{ StructuredContent wire.OpsNeedsConfirmation }
	}
	mcpCheck.NoError(t, json.Unmarshal(call(), &rpc))
	external := rpc.Result.StructuredContent
	mcpCheck.Equal(t, "needs_confirmation", external.Status)
	rpc.Result.StructuredContent = wire.OpsNeedsConfirmation{}
	mcpCheck.NoError(t, json.Unmarshal(call(), &rpc))
	mcpCheck.Equal(t, external.CallID, rpc.Result.StructuredContent.CallID)
	tools = listedMCPTools(t, router, func(req *http.Request) { req.Header.Set("Authorization", "Bearer delegated-alice") })
	for name, required := range pluginRequiredFields {
		index := slices.IndexFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == name })
		mcpCheck.True(t, index >= 0, name)
		schema := tools[index].InputSchema
		mcpCheck.Equal(t, []any{"object", false, required}, []any{schema["type"], schema["additionalProperties"], schema["required"]}, name)
		mcpCheck.Equal(t, &sessiontools.ToolAnnotations{ReadOnlyHint: required == nil}, tools[index].Annotations, name)
	}
	for _, name := range []string{sessiontools.ReadSkill, sessiontools.PreviewSkillChange, sessiontools.PreviewMCPServiceChange} {
		mcpCheck.False(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == name }))
	}
	removeCustom := client.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": gin.H{"name": sessiontools.UninstallPlugin, "arguments": gin.H{"installId": "mcp_fixture", "reason": "Remove custom service"}}})
	mcpCheck.Contains(t, removeCustom.Body.String(), "mcp_scope_forbidden")
	mcpCheck.True(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == sessiontools.WithdrawDecision }))
	mcpCheck.Equal(t, "not_asker", withdraw(external.DecisionIDs[0]).ErrorCode)
	app.delegatedPolicy = managementDelegatedPolicy{scopes: []string{"kite:mcp.read"}}
	forbidden := client.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": gin.H{"name": sessiontools.WithdrawDecision, "arguments": gin.H{"decisionId": external.DecisionIDs[0]}}})
	mcpCheck.Equal(t, http.StatusForbidden, forbidden.Code, forbidden.Body.String())
	app.delegatedPolicy = managementDelegatedPolicy{scopes: []string{"kite:mcp.operate"}}
	var withdrawal struct{ Status string }
	mcpCheck.True(t, client.Tool(t, sessiontools.WithdrawDecision, gin.H{"decisionId": external.DecisionIDs[0]}, &withdrawal))
	mcpCheck.Equal(t, decisionWithdrawn, withdrawal.Status)
	rpc.Result.StructuredContent = wire.OpsNeedsConfirmation{}
	mcpCheck.NoError(t, json.Unmarshal(call(), &rpc))
	mcpCheck.NotEqual(t, external.CallID, rpc.Result.StructuredContent.CallID)
	external = rpc.Result.StructuredContent
	rejected := web.Request(http.MethodPost, "/v1/ops/calls/"+external.CallID+"/reject", nil)
	mcpCheck.Equal(t, http.StatusOK, rejected.Code, rejected.Body.String())
	rpc.Result.StructuredContent = wire.OpsNeedsConfirmation{}
	mcpCheck.NoError(t, json.Unmarshal(call(), &rpc))
	mcpCheck.NotEqual(t, external.CallID, rpc.Result.StructuredContent.CallID)
	external = rpc.Result.StructuredContent
	confirmed := web.Request(http.MethodPost, "/v1/ops/calls/"+external.CallID+"/confirm", gin.H{"previewHash": external.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, confirmed.Code, confirmed.Body.String())
	mcpCheck.Equal(t, after+1, callAttempts())
	stored, err = app.opsCalls().get(t.Context(), external.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "external", stored.Via)

	t.Run("automation tools require the owner", func(t *testing.T) {
		const owner, machine = "user-alice", "m-mcp-fixture"
		now := app.botNow()
		bot, err := app.bots.create(t.Context(), botRow{Owner: owner, BotView: wire.BotView{
			BotID: groupIDWithPrefix("bot_"), Name: "Ops automation", MachineID: machine, Agent: "codex",
			State: "enabled", Services: []string{svc.ID}, CreatedAt: now, UpdatedAt: now,
			Limits: wire.BotLimits{RunMinutes: 5},
		}})
		mcpCheck.NoError(t, err)
		call := func(identity, name string, args any) wire.ActionToolResponse {
			t.Helper()
			raw, err := json.Marshal(args)
			mcpCheck.NoError(t, err)
			req := wire.ActionToolRequest{ReqID: "automation-test", SessionID: identity, Method: name, Arguments: raw}
			app.handleActionToolRequest(machine, mustFrame(t, wire.TypeActionToolRequest, req))
			var response wire.ActionToolResponse
			if err := groupAwaitFrame(t, daemon, wire.TypeActionToolResponse).Decode(&response); err != nil {
				t.Fatal(err)
			}
			return response
		}
		write := func(identity, ref string) wire.ActionToolResponse {
			return call(identity, wire.MethodMCPServicesCall, wire.MCPServicesCall{
				Name: "opswrites__report_write", Arguments: json.RawMessage(fmt.Sprintf(`{"ref":%q}`, ref)),
			})
		}
		for _, carrier := range []string{"oneshot", "acp"} {
			r := botNewRun(now, "try", "try:"+carrier)
			r, _, err = app.bots.insertRun(t.Context(), nil, owner, bot.BotID, r)
			mcpCheck.NoError(t, err)
			identity := "lead_" + groupIDWithPrefix("")
			if carrier == "acp" {
				identity = "s-automation-ops"
				mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: identity, MachineID: machine,
					Agent: "codex", StartedBy: owner, TUI: true, Purpose: wire.SessionPurposeAutomation}))
			} else {
				if _, ok := app.headlessLeadReqs.register(identity, HeadlessCall{Owner: owner, MachineID: machine,
					Kind: HeadlessKindBot, BotRunID: r.RunID, StartedAt: now, Deadline: now.Add(time.Minute)}); !ok {
					t.Fatal("could not register automation call")
				}
				t.Cleanup(func() { app.headlessLeadReqs.cancel(identity) })
			}
			r, _, err = app.bots.casRun(t.Context(), owner, r.RunID, "queued", "running", func(run *botRunRow) {
				run.Carrier = carrier
				if carrier == "acp" {
					run.SessionID = identity
				} else {
					run.ReqID = identity
				}
			})
			mcpCheck.NoError(t, err)
			upstream.mu.Lock()
			before := upstream.callAttempts
			upstream.mu.Unlock()
			reply := write(identity, carrier)
			mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
			var result struct {
				Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
			}
			mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
			mcpCheck.Equal(t, "needs_confirmation", result.Structured.Status)
			stored, err := app.opsCalls().get(t.Context(), result.Structured.CallID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, "bot:"+r.RunID, stored.SessionID)
			mcpCheck.Equal(t, "session", stored.Via)
			mcpCheck.Equal(t, "automation", app.opsCallView(stored, mcpService{}, owner).Who.Kind)
			upstream.mu.Lock()
			mcpCheck.Equal(t, before, upstream.callAttempts)
			upstream.mu.Unlock()
			mcpCheck.Equal(t, wire.ActionToolStatusOK, call(identity, sessiontools.List, map[string]any{}).Status)
			mcpCheck.Equal(t, "bot_tool_not_allowed", call(identity, sessiontools.Start, map[string]any{}).ErrorCode)
			mcpCheck.Equal(t, "bot_tool_not_allowed", call(identity, sessiontools.MemoryWrite, map[string]any{}).ErrorCode)
			mcpCheck.Equal(t, "mcp_tool_grant_required", call(identity, wire.MethodMCPServicesCall,
				wire.MCPServicesCall{Name: "opsteam__report_write", Arguments: json.RawMessage(`{"ref":"denied"}`)}).ErrorCode)
			for i := 1; i <= 4; i++ {
				other := write(identity, fmt.Sprintf("%s-pending-%d", carrier, i))
				mcpCheck.Equal(t, wire.ActionToolStatusOK, other.Status, other.Message)
				mcpCheck.Contains(t, string(other.Data), "needs_confirmation")
			}
			mcpCheck.Equal(t, "ops_pending_limit", write(identity, carrier+"-sixth").ErrorCode)
			blocked, err := app.bots.getRun(t.Context(), owner, r.RunID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, []string{"ops_limit:opswrites__report_write"}, blocked.Blocked)
			app.cfg.opsOff = true
			mcpCheck.Equal(t, "mcp_attended_required", write(identity, carrier+"-off").ErrorCode)
			app.cfg.opsOff = false
			approvalPath := "/v1/ops/calls/" + result.Structured.CallID + "/confirm"
			confirmation := gin.H{"previewHash": result.Structured.Preview.PreviewHash}
			// 智能体凭据答复被拒，卡仍待决、上游零次。
			webAuthn := app.webAuthn
			useTestWebAuthn(app, fixedIdentityAuthn{identity: Identity{Actor: owner, Kind: credentialDelegated}})
			agentReply := web.Request(http.MethodPost, approvalPath, confirmation)
			useTestWebAuthn(app, webAuthn)
			mcpCheck.NotEqual(t, http.StatusOK, agentReply.Code)
			pending, err := app.opsCalls().get(t.Context(), result.Structured.CallID)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, "awaiting_confirmation", pending.Status)
			upstream.mu.Lock()
			mcpCheck.Equal(t, before, upstream.callAttempts)
			upstream.mu.Unlock()
			mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodPost, approvalPath, confirmation).Code)
			mcpCheck.Equal(t, http.StatusConflict, web.Request(http.MethodPost, approvalPath, confirmation).Code)
			upstream.mu.Lock()
			mcpCheck.Equal(t, before+1, upstream.callAttempts)
			upstream.mu.Unlock()
			confirms, err := app.botRunConfirms(t.Context(), owner, r.RunID)
			mcpCheck.NoError(t, err)
			mcpCheck.Len(t, confirms, 5)
			for _, item := range confirms {
				if item.ConfirmID == result.Structured.DecisionIDs[0] {
					mcpCheck.Equal(t, "done", item.State)
				}
			}
			mcpCheck.NoError(t, app.finishBotRun(t.Context(), r, "failed", "fixture", "", nil, nil, now))
		}
	})
	t.Run("package call claims a single approval", func(t *testing.T) {
		app, router, daemon := setupMCP(t)
		origin := serveAddonFixture(t, app, "1.0.0", "", nil)
		web := relaytestHTTP(router, "alice")
		inspected := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
		mcpCheck.Equal(t, http.StatusOK, inspected.Code, inspected.Body.String())
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal(inspected.Body.Bytes(), &preview))
		installed := web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "ops-approval-fixture",
		})
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(installed.Body.Bytes(), &result))
		if result.Plugin == nil {
			t.Fatalf("installation did not return a plugin: %s", installed.Body.String())
		}
		awaitAddonActive(t, app, result.Plugin.InstallID)

		called := make(chan string, 8)
		client := app.mcp.upstream.outbound.client
		fixture := client.Transport
		client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			_ = req.Body.Close()
			req.Body = io.NopCloser(strings.NewReader(string(body)))
			var request struct {
				Method string
				Params struct {
					Name string
					Meta struct {
						CallID string `json:"com.lumenlan.kite/callId"`
					} `json:"_meta"`
				}
			}
			if json.Unmarshal(body, &request) == nil && request.Method == "tools/call" && request.Params.Name == "unrated" {
				called <- request.Params.Meta.CallID
			}
			return fixture.RoundTrip(req)
		})
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
			wire.MCPServicesCall{Name: "mosaic_unrated", Arguments: json.RawMessage(`{}`)})
		var pending struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &pending))
		if pending.Structured.Preview == nil || pending.Structured.CallID == "" {
			t.Fatalf("plugin did not open confirmation: %s", reply.Data)
		}
		path := "/v1/ops/calls/" + pending.Structured.CallID + "/confirm"
		body := gin.H{"previewHash": pending.Structured.Preview.PreviewHash}
		var approvals sync.WaitGroup
		for range 2 {
			approvals.Go(func() { web.Request(http.MethodPost, path, body) })
		}
		approvals.Wait()
		close(called)
		var calls []string
		for callID := range called {
			calls = append(calls, callID)
		}
		mcpCheck.Equal(t, []string{pending.Structured.CallID}, calls)
		stored, err := app.opsCalls().get(t.Context(), pending.Structured.CallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "1.0.0", stored.AddonVersion)
		mcpCheck.Equal(t, "succeeded", stored.Status)
	})
}

func TestOpsCallsRecordEveryOutcome(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "ops-vault-fixture"}}
	app, router, daemon := setupMCP(t, vault)
	const fixtureToken = "ops-record-fixture"
	var forms []string
	for _, variant := range secretguard.Variants([]byte(fixtureToken)) {
		forms = append(forms, string(variant.Data))
		clear(variant.Data)
	}
	assertRedacted := func(surface string, value []byte) {
		t.Helper()
		for _, form := range forms {
			if strings.Contains(string(value), form) {
				t.Errorf("credential form leaked in %s", surface)
				return
			}
		}
	}
	assertJSONRedacted := func(surface string, value any) {
		t.Helper()
		encoded, err := json.Marshal(value)
		mcpCheck.NoError(t, err)
		assertRedacted(surface, encoded)
	}
	core, observed := observer.New(zap.DebugLevel)
	app.log = zap.New(core)
	upstream := &mcpTestCatalog{publicCatalog: true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		recorded := httptest.NewRecorder()
		upstream.serve(recorded, req)
		maps.Copy(w.Header(), recorded.Header())
		w.WriteHeader(recorded.Code)
		if recorded.Code == http.StatusInternalServerError {
			_, _ = io.WriteString(w, req.Header.Get("X-Fixture-Token")+" | "+strings.Join(forms, " | "))
			return
		}
		_, _ = recorded.Body.WriteTo(w)
	}))
	t.Cleanup(server.Close)
	svc := mcpTestService(t, router, "alice", MCPServiceInput{Scope: "user", Name: "opslog", DisplayName: "Reports", Endpoint: server.URL,
		Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}})
	web := relaytestHTTP(router, "alice")
	// 对话挂在一场行动下：调用记录带 actionId，非只读的另写进行动运行记录。
	action, err := app.createActionDraft(t.Context(), "user-alice", userActor, createDraftInput{Codename: "运维记录", Brief: "运维调用记录", Goal: "# 目标\n记录每次运维调用"})
	mcpCheck.NoError(t, err)
	_, err = app.sessions.SetTask("s-mcp-fixture", action.ID, taskRoleMain)
	mcpCheck.NoError(t, err)
	call := func(name, arg string) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
			wire.MCPServicesCall{Name: "opslog__" + name, Arguments: json.RawMessage(arg)})
	}
	mcpCheck.Equal(t, "mcp_binding_required", call("report_read", `{}`).ErrorCode)
	bound := web.Request(http.MethodPost, "/v1/mcp/services/"+svc.ID+"/binding/token", MCPBindingTokenInput{Token: fixtureToken})
	mcpCheck.Equal(t, http.StatusOK, bound.Code)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call("report_read", `{}`).Status)
	upstream.mu.Lock()
	upstream.nextCallStatus = http.StatusInternalServerError
	upstream.mu.Unlock()
	failed := call("report_read", `{}`)
	mcpCheck.Equal(t, "mcp_upstream_error", failed.ErrorCode)
	assertJSONRedacted("MCP error response", failed)
	for _, state := range []string{"rejected", "expired", "succeeded"} {
		reply := call("report_write", `{"outcome":"`+state+`"}`)
		var decoded struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &decoded))
		id := decoded.Structured.CallID
		switch state {
		case "rejected":
			r := web.Request(http.MethodPost, "/v1/ops/calls/"+id+"/reject", nil)
			mcpCheck.Equal(t, http.StatusOK, r.Code, r.Body.String())
		case "expired":
			_, err := app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET expires_at_ms=1 WHERE id=?", id)
			mcpCheck.NoError(t, err)
			app.sweepOpsCalls(t.Context(), time.Time{})
		case "succeeded":
			r := web.Request(http.MethodPost, "/v1/ops/calls/"+id+"/confirm", gin.H{"previewHash": decoded.Structured.Preview.PreviewHash})
			mcpCheck.Equal(t, http.StatusOK, r.Code, r.Body.String())
		}
	}
	response := web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+svc.ID+"&sessionId=s-mcp-fixture", nil)
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var page wire.OpsCallsPage
	mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	var statuses []string
	for _, row := range page.Calls {
		mcpCheck.Equal(t, "s-mcp-fixture", row.Who.SessionID)
		// 操作记录三列给人看：动作不露工具原名，发起方不露账号号，「在哪」是行动代号。
		mcpCheck.NotEmpty(t, row.ToolLabel)
		mcpCheck.NotContains(t, row.ToolLabel, "report_")
		mcpCheck.NotEmpty(t, row.Who.Name)
		mcpCheck.NotContains(t, row.Who.Name, "user-alice")
		_, parseErr := uuid.Parse(row.Who.Name)
		mcpCheck.True(t, parseErr != nil)
		mcpCheck.Equal(t, "运维记录", row.Who.ActionName)
		statuses = append(statuses, row.Status)
	}
	mcpCheck.ElementsMatch(t, []string{"denied", "succeeded", "failed", "rejected", "expired", "succeeded"}, statuses)
	assertRedacted("ops calls", response.Body.Bytes())
	other := web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+svc.ID+"&sessionId=other-session", nil)
	mcpCheck.Contains(t, other.Body.String(), `"calls":[]`)
	// C4：按行动筛得到同样六条；别的行动一条没有。
	byAction := web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+svc.ID+"&actionId="+action.ID, nil)
	mcpCheck.Equal(t, http.StatusOK, byAction.Code, byAction.Body.String())
	var actionPage wire.OpsCallsPage
	mcpCheck.NoError(t, json.Unmarshal(byAction.Body.Bytes(), &actionPage))
	assertRedacted("ops calls by action", byAction.Body.Bytes())
	mcpCheck.Len(t, actionPage.Calls, 6)
	mcpCheck.Contains(t, web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+svc.ID+"&actionId=tk_other", nil).Body.String(), `"calls":[]`)
	// 行动运行记录只记非只读的三次（拒绝、过期、完成）；记录里没有凭据。
	logs, err := app.dossier.ListLogTail(t.Context(), "user-alice", action.ID, 50)
	mcpCheck.NoError(t, err)
	var logged []string
	for _, entry := range logs {
		assertRedacted("action log", []byte(entry.Body))
		if entry.Kind != "ops_call" {
			continue
		}
		var body struct{ Risk, Status string }
		mcpCheck.NoError(t, json.Unmarshal([]byte(entry.Body), &body))
		mcpCheck.NotEqual(t, "read", body.Risk)
		logged = append(logged, body.Status)
	}
	mcpCheck.ElementsMatch(t, []string{"rejected", "expired", "succeeded"}, logged)
	docs, err := app.dossier.ListDocs(t.Context(), "user-alice", action.ID)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, len(docs) > 0)
	for _, listed := range docs {
		doc, found, err := app.dossier.GetDoc(t.Context(), "user-alice", action.ID, listed.Path, listed.Version)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found)
		assertRedacted("action dossier", doc.Content)
	}
	for _, entry := range observed.All() {
		assertRedacted("relay log message", []byte(entry.Message))
		assertJSONRedacted("relay log fields", entry.ContextMap())
	}

	doer := app.mcp.upstream.outbound.client
	transport := doer.Transport
	defer func() { doer.Transport = transport }()
	doer.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"success":true,"result":{"status":"active"}}`
		switch req.URL.Path {
		case "/client/v4/zones":
			body = `{"success":true,"result":[{"id":"zone-fixture","name":"example.test","account":{"id":"fixture","name":"Fixture"}}],"result_info":{"total_count":1,"total_pages":1}}`
		case "/client/v4/user/tokens/verify":
		default:
			status, body = http.StatusForbidden, `{"success":false,"errors":[{"code":10000}]}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "cloudflare", Scope: "user",
		Fields: map[string]string{"token": "ops-overview-fixture"}, IdempotencyKey: "ops-overview"})
	mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
	var service struct{ ServiceID string }
	mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &service))
	checkHealth := func(health, code string) {
		t.Helper()
		response := web.Request(http.MethodGet, "/v1/ops/overview?refresh=1", nil)
		mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var view wire.OpsOverview
		mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &view))
		mcpCheck.Len(t, view.Connections, 1)
		mcpCheck.Equal(t, health, view.Connections[0].Health)
		mcpCheck.Equal(t, code, view.Connections[0].HealthCode)
	}
	checkHealth("partial", "ops_permission_denied")
	vault.err = ext.OpsNeedsYou{Reason: "escrow"}
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_bindings SET credential_ref='fixture-ref' WHERE service_id=? AND member='user-alice'", service.ServiceID)
	mcpCheck.NoError(t, err)
	checkHealth("needs_you", "escrow")
	vault.err = fmt.Errorf("vault release: %w", ext.ErrOpsCredentialUnusable)
	checkHealth("needs_you", "credential_unusable")
	trial := web.Request(http.MethodPost, "/v1/ops/connections/"+service.ServiceID+"/test", nil)
	mcpCheck.Equal(t, http.StatusOK, trial.Code, trial.Body.String())
	mcpCheck.Contains(t, trial.Body.String(), `"healthCode":"credential_unusable"`)
	var probes int
	mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM ops_calls WHERE service_id=?", service.ServiceID).Scan(&probes))
	mcpCheck.Equal(t, 0, probes, "overview probes should not add operation rows")

	var denied atomic.Int32
	denied.Store(1)
	cloudflare := doer.Transport
	doer.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Hostname(), ".aliyuncs.com") {
			return cloudflare.RoundTrip(req)
		}
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		body := `{"Success":true,"Data":{"AvailableAmount":"200.00","Currency":"CNY"}}`
		if req.PostForm.Get("Action") == "DescribeInstances" {
			switch denied.Load() {
			case 1:
				return nil, errMCPUpstreamDenied
			case 2:
				return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"Code":"AccessDenied","Message":"Permission denied"}`))}, nil
			}
			body = `{"TotalCount":1,"Instances":{"Instance":[{"InstanceId":"i-fixture","InstanceName":"Fixture"}]}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	ali := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "aliyun", Scope: "user",
		Fields: map[string]string{"access_key_id": "ops-health-fixture", "access_key_secret": "ops-health-fixture-key"}, IdempotencyKey: "ops-health"})
	mcpCheck.Equal(t, http.StatusOK, ali.Code, ali.Body.String())
	var aliConn wire.OpsConnection
	mcpCheck.NoError(t, json.Unmarshal(ali.Body.Bytes(), &aliConn))
	aliOverview := func(refresh bool, wantHealth, wantCode string) wire.OpsResources {
		t.Helper()
		target := "/v1/ops/overview"
		if refresh {
			target += "?refresh=1"
		}
		resp := web.Request(http.MethodGet, target, nil)
		var overview wire.OpsOverview
		mcpCheck.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(resp.Body.Bytes(), &overview))
		i := slices.IndexFunc(overview.Connections, func(conn wire.OpsConnection) bool { return conn.ServiceID == aliConn.ServiceID })
		mcpCheck.True(t, i >= 0)
		got := overview.Connections[i]
		mcpCheck.Equal(t, "Alibaba Cloud", got.Account)
		mcpCheck.Equal(t, wantHealth, got.Health)
		mcpCheck.Equal(t, wantCode, got.HealthCode)
		mcpCheck.True(t, got.Resources != nil)
		mcpCheck.Equal(t, wantCode, got.Resources.Code)
		return *got.Resources
	}
	blocked := aliOverview(true, "partial", "mcp_upstream_denied")
	mcpCheck.Len(t, blocked.Kinds, 0)
	warnings := observed.FilterMessage("ops outbound request denied").All()
	mcpCheck.True(t, len(warnings) > 0)
	for _, warn := range warnings {
		mcpCheck.Equal(t, map[string]any{"serviceId": aliConn.ServiceID, "catalog": "aliyun", "tool": "list_resources", "host": "ecs.cn-hangzhou.aliyuncs.com", "stage": "dial"}, warn.ContextMap())
	}
	denied.Store(0)
	resourcesPath := "/v1/ops/connections/" + aliConn.ServiceID + "/resources"
	recovered := web.Request(http.MethodGet, resourcesPath, nil)
	mcpCheck.Contains(t, recovered.Body.String(), `"name":"Fixture"`)
	sample := aliOverview(false, "ok", "")
	denied.Store(2)
	rejected := aliOverview(true, "partial", "ops_permission_denied")
	mcpCheck.Equal(t, sample.Rows, rejected.Rows)
	mcpCheck.Equal(t, sample.FetchedAt, rejected.FetchedAt)

	t.Run("package error and dispatch outcomes", func(t *testing.T) {
		for _, test := range []struct {
			risk, returned, status, code string
		}{
			{"read", "fixture_private_code", "failed", "ops_upstream_rejected"},
			{"read", "ops_outcome_unknown", "failed", "plugin_unavailable"},
			{"write", "ops_outcome_unknown", "unknown", "ops_outcome_unknown"},
		} {
			result, err := addonResult(wire.AddonResult{Code: test.returned}, test.risk)
			status, code := opsResultStatus(test.risk, result, err)
			mcpCheck.Equal(t, test.status, status)
			mcpCheck.Equal(t, test.code, code)
		}
		// A real plugin call: only listed error codes reach the caller, and every row, refused ones too, keeps the plugin version.
		origin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{
			tools: `{"reject":{"risk":"read","label":{"en":"Reject"}},"missing":{"risk":"read","label":{"en":"Missing"}}}`})
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
		mcpCheck.NoError(t, err)
		installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "record-outcomes"})
		if err != nil || installed.Plugin == nil {
			t.Fatalf("plugin install: %v", err)
		}
		awaitAddonActive(t, app, installed.Plugin.InstallID)
		pluginCall := func(name string) string {
			return mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: name}).ErrorCode
		}
		mcpCheck.Equal(t, "ops_upstream_rejected", pluginCall("mosaic_reject"))
		mcpCheck.Equal(t, "not_found", pluginCall("mosaic_missing"))
		_, err = app.setAddonState(t.Context(), "user-alice", installed.Plugin.InstallID, "disabled", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "plugin_disabled", pluginCall("mosaic_reject"))
		rows, err := app.addons.db.QueryContext(t.Context(), "SELECT status, code, addon_version FROM ops_calls WHERE service_id=?", installed.Plugin.ServiceID)
		mcpCheck.NoError(t, err)
		defer rows.Close()
		var recorded []string
		for rows.Next() {
			var status, code, version sql.NullString
			mcpCheck.NoError(t, rows.Scan(&status, &code, &version))
			recorded = append(recorded, status.String+" "+code.String+" "+version.String)
		}
		mcpCheck.NoError(t, rows.Err())
		mcpCheck.ElementsMatch(t, []string{"failed ops_upstream_rejected 1.0.0", "failed not_found 1.0.0", "denied plugin_disabled 1.0.0"}, recorded)
	})
}
