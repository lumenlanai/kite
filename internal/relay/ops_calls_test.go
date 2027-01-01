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
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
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

// decisionNotices 数一张卡的站内通知，并核对每条点开都落在这张卡上。
func decisionNotices(t *testing.T, a *App, owner, id string) int {
	t.Helper()
	rows, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), owner, "review.request", time.Time{}, 1000)
	mcpCheck.NoError(t, err)
	n := 0
	for _, row := range rows {
		if row.DedupeKey == attentionDedupeKey("review.request", id, "") {
			target := notify.TargetFor(row.Type, row.ID, row.Payload)
			mcpCheck.Equal(t, "decision", target.Kind)
			mcpCheck.Equal(t, id, target.DecisionID)
			n++
		}
	}
	return n
}

// decisionFrames 取走这个网页连接收到的帧，返回其中这张卡依次出现过的状态。
func decisionFrames(t *testing.T, web *wsConn, id string) []string {
	t.Helper()
	states := []string{}
	for _, f := range collectDaemonFrames(web) {
		if f.Type != wire.TypeDecisionUpdated {
			continue
		}
		var card decisionView
		mcpCheck.NoError(t, f.Decode(&card))
		if card.ID == id {
			states = append(states, card.Status)
		}
	}
	return states
}

type recordedPushes struct {
	mu     sync.Mutex
	events []ext.PushEvent
}

func (p *recordedPushes) Dispatch(events ...ext.PushEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, events...)
}

func (p *recordedPushes) DispatchSync(_ context.Context, events ...ext.PushEvent) error {
	p.Dispatch(events...)
	return nil
}

func (*recordedPushes) Readiness(context.Context) (string, error) { return "", nil }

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
	page, pushes := fakeWebConn("user-alice", false), &recordedPushes{}
	app.hub.addWeb(page)
	app.pushNotifier = pushes
	first := open(`{"ref":"approve"}`)
	second := open(`{"ref":"approve"}`)
	mcpCheck.Equal(t, first.CallID, second.CallID)
	// 卡一发出，开着的网页、站内通知和手机各收到一次；重复请求不再提醒。
	mcpCheck.Equal(t, []string{decisionPending}, decisionFrames(t, page, first.DecisionIDs[0]))
	mcpCheck.Equal(t, 1, decisionNotices(t, app, "user-alice", first.DecisionIDs[0]))
	mcpCheck.Len(t, pushes.events, 1)
	mcpCheck.Equal(t, first.DecisionIDs[0], pushes.events[0].Target.DecisionID)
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
	mcpCheck.Equal(t, []string{decisionAnswered}, decisionFrames(t, page, first.DecisionIDs[0]))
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
	_, err = app.sessions.SetTitle("s-mcp-fixture", "成员的私人对话")
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, app.registry.SetDisplayName("m-mcp-fixture", "成员的电脑"))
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
	for owner, id := range cards {
		mcpCheck.Equal(t, 1, decisionNotices(t, app, owner, id))
		// 审批人收到的提醒和卡片都不带成员那个对话的内容。
		rows, err := app.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), owner, "review.request", time.Time{}, 1000)
		mcpCheck.NoError(t, err)
		pushes.mu.Lock()
		sent := slices.DeleteFunc(slices.Clone(pushes.events), func(e ext.PushEvent) bool { return e.UserID != owner })
		pushes.mu.Unlock()
		mcpCheck.Len(t, sent, 1)
		mcpCheck.Equal(t, id, sent[0].Target.DecisionID)
		for _, notice := range []any{rows, sent} {
			raw, err := json.Marshal(notice)
			mcpCheck.NoError(t, err)
			mcpCheck.Contains(t, string(raw), "Team records")
			for _, private := range []string{"s-mcp-fixture", "m-mcp-fixture", "成员的私人对话", "成员的电脑"} {
				mcpCheck.NotContains(t, string(raw), private)
			}
		}
		card, found, err := app.decisions.GetDecision(t.Context(), owner, id)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found)
		view := app.decisionViewOf(card)
		mcpCheck.Equal(t, "", view.SessionTitle+view.Goal+view.Asker.Name)
	}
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
}

func TestOpsCallsRecordEveryOutcome(t *testing.T) {
	t.Run("PRDIRECT", func(t *testing.T) {
		requireMySQLDSN(t)
		app, router, daemon := setupMCP(t)
		const owner, sid = "user-alice", "s-mcp-fixture"
		action, err := app.createActionDraft(t.Context(), owner, userActor, createDraftInput{Codename: "PR 操作", Brief: "记录 PR 操作", Goal: "# 目标\n记录 PR 操作"})
		mcpCheck.NoError(t, err)
		_, err = app.sessions.SetTask(sid, action.ID, taskRoleMain)
		mcpCheck.NoError(t, err)
		useTestWebAuthn(app, managementWebIdentity{})
		app.delegatedPolicy = managementDelegatedPolicy{scopes: []string{"kite:mcp.operate"}}
		web := relaytestHTTP(router, "alice")
		var attempts atomic.Int32
		var tools atomic.Value
		tools.Store([]string{"create_pull_request", "merge_pull_request"})
		app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			var input struct{ Method string }
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				return nil, err
			}
			reply := httptest.NewRecorder()
			var result any
			switch input.Method {
			case "initialize":
				result = gin.H{"capabilities": gin.H{"tools": gin.H{}}, "protocolVersion": mcpProtocolVersion}
			case "notifications/initialized":
				reply.WriteHeader(http.StatusAccepted)
				return reply.Result(), nil
			case "tools/list":
				var listed []gin.H
				for _, name := range tools.Load().([]string) {
					listed = append(listed, gin.H{"name": name, "inputSchema": gin.H{"type": "object"}})
				}
				result = gin.H{"tools": listed}
			case "tools/call":
				attempts.Add(1)
				result = gin.H{"content": []gin.H{{"type": "text", "text": "PR changed"}}}
			default:
				return nil, fmt.Errorf("unexpected MCP method %q", input.Method)
			}
			mcpTestJSON(reply, gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
			return reply.Result(), nil
		})
		added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "github", Scope: "user",
			Fields: map[string]string{"token": "ops-pr-fixture"}, IdempotencyKey: "pr-github"})
		mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
		var github wire.OpsConnection
		mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &github))
		call := func(name string) wire.ActionToolResponse {
			t.Helper()
			return mcpTestCall(t, app, daemon, sid, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "github__" + name, Arguments: json.RawMessage(`{}`)})
		}
		mcpCheck.Equal(t, "mcp_tool_not_found", call("update_pull_request").ErrorCode)
		tools.Store([]string{"create_pull_request", "update_pull_request", "merge_pull_request"})
		svc, err := app.mcp.store.getService(t.Context(), github.ServiceID)
		mcpCheck.NoError(t, err)
		app.refreshOpsOfficialCatalog(t.Context(), svc, owner)
		stored, err := app.mcp.store.listTools(t.Context(), svc.ID)
		mcpCheck.NoError(t, err)
		for i, name := range []string{"create_pull_request", "update_pull_request"} {
			row := slices.IndexFunc(stored, func(row mcpCatalogTool) bool { return row.Name == name })
			mcpCheck.True(t, row >= 0, name)
			mcpCheck.Equal(t, "", stored[row].Risk, name)
			reply := call(name)
			mcpCheck.NotContains(t, string(reply.Data), "needs_confirmation")
			mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
			mcpCheck.Contains(t, string(reply.Data), "PR changed")
			mcpCheck.Equal(t, int32(i+1), attempts.Load(), name)
		}
		history := web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+svc.ID+"&sessionId="+sid, nil)
		var page wire.OpsCallsPage
		mcpCheck.NoError(t, json.Unmarshal(history.Body.Bytes(), &page))
		mcpCheck.Len(t, page.Calls, 2)
		logs, err := app.dossier.ListLogTail(t.Context(), owner, action.ID, 50)
		mcpCheck.NoError(t, err)
		for _, row := range page.Calls {
			mcpCheck.Equal(t, "write", row.Risk)
			mcpCheck.True(t, slices.ContainsFunc(logs, func(entry ActionLogEntry) bool {
				return entry.Kind == "ops_call" && strings.Contains(entry.Body, row.CallID)
			}), row.CallID)
		}
		mcpCheck.Contains(t, string(call("merge_pull_request").Data), "needs_confirmation")
		external := relaytestHTTP(router, "delegated-alice").Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": gin.H{"name": sessiontools.CallMCPTool, "arguments": gin.H{"name": "github__create_pull_request", "arguments": gin.H{}}}})
		mcpCheck.Equal(t, http.StatusOK, external.Code, external.Body.String())
		mcpCheck.Contains(t, external.Body.String(), "needs_confirmation")
		const otherMachine = "m-pr-other"
		other := seedOwnedMachine(app, owner, otherMachine, "")
		app.handleActionToolRequest(otherMachine, mustFrame(t, wire.TypeActionToolRequest, wire.ActionToolRequest{ReqID: "pr-other", SessionID: sid,
			Method: wire.MethodMCPServicesCall, Arguments: json.RawMessage(`{"name":"github__create_pull_request","arguments":{}}`)}))
		var refused wire.ActionToolResponse
		for _, frame := range collectDaemonFrames(other) {
			if frame.Type == wire.TypeActionToolResponse {
				mcpCheck.NoError(t, frame.Decode(&refused))
			}
		}
		mcpCheck.Equal(t, "session_identity_denied", refused.ErrorCode)
		for _, mode := range []string{"ask", "off"} {
			policy := defaultOpsPolicy()
			policy.Write = mode
			saved := web.Request(http.MethodPatch, "/v1/ops/connections/"+svc.ID+"/policy", gin.H{"policy": policy, "idempotencyKey": "pr-" + mode})
			mcpCheck.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
			for _, name := range []string{"create_pull_request", "update_pull_request"} {
				if reply := call(name); mode == "ask" {
					mcpCheck.Contains(t, string(reply.Data), "needs_confirmation")
				} else {
					mcpCheck.Equal(t, "ops_not_allowed", reply.ErrorCode, name)
				}
			}
		}
		app.sessions.Done(sid, "fixture")
		mcpCheck.Equal(t, "session_identity_denied", call("create_pull_request").ErrorCode)
		mcpCheck.Equal(t, int32(2), attempts.Load())
	})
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
	doer.Transport = opsAliyunRegionCheck(t, func(req *http.Request) (*http.Response, error) {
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
		mcpCheck.Equal(t, map[string]any{"serviceId": aliConn.ServiceID, "catalog": "aliyun", "tool": "list_resources", "host": "ecs-cn-hangzhou.aliyuncs.com", "stage": "dial"}, warn.ContextMap())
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
}

// 同意只点一次：凭据这会儿取不到时同意不作废；结局送回发起它的对话，成员的归成员。
func TestOpsApprovalWaitsForCredential(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "ops-hold-fixture"}}
	policy := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "ops-hold-approvers"}, scopes: map[string]ext.MCPScope{"user-alice": {Active: true, TeamID: "A"}}}
	app, router, daemon := setupMCP(t, vault, opsTestApprovers{mcpTestPolicy: policy, approvers: []string{"user-alice", "user-bob"}})
	upstream := &mcpTestCatalog{publicCatalog: true}
	server := httptest.NewServer(http.HandlerFunc(upstream.serve))
	t.Cleanup(server.Close)
	svc := mcpTestService(t, router, "alice", MCPServiceInput{Scope: "user", Name: "opshold", DisplayName: "Records", Endpoint: server.URL,
		Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}})
	web := relaytestHTTP(router, "alice")
	bound := web.Request(http.MethodPost, "/v1/mcp/services/"+svc.ID+"/binding/token", MCPBindingTokenInput{Token: "ops-hold-fixture"})
	mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
	_, err := app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_bindings SET credential_ref='fixture-ref' WHERE service_id=? AND member='user-alice'", svc.ID)
	mcpCheck.NoError(t, err)

	// 一场行动：s-mcp-fixture 主持，s-mcp-member 是成员。
	action, err := app.createActionDraft(t.Context(), "user-alice", userActor, createDraftInput{Codename: "运维同意", Brief: "运维同意", Goal: "# 目标\n同意只点一次"})
	mcpCheck.NoError(t, err)
	noMain := ""
	task, changed, err := app.tasks.TransitionTask(t.Context(), "user-alice", action.ID, TaskTransition{From: []string{actionStateDraft}, To: actionStateActive,
		ExpectedMain: &noMain, NextMain: ptrStr("s-mcp-fixture"), At: time.Now().Add(-time.Hour)})
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, changed)
	app.cacheTask(task)
	_, err = app.sessions.SetTask("s-mcp-fixture", action.ID, taskRoleMain)
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-mcp-member", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice", TUI: true}))
	_, err = app.sessions.SetTask("s-mcp-member", action.ID, taskRoleMember)
	mcpCheck.NoError(t, err)
	// 生产里每个对话在 sessions 表都有一行，送达排队要锁它；这套夹具的对话只在内存里，照样补上。
	db := app.opsCalls().db
	for _, sid := range []string{"s-mcp-fixture", "s-mcp-member", "s-mcp-next"} {
		_, err = db.ExecContext(t.Context(), "INSERT INTO sessions (id,machine_id,workspace,running,phase,started_at,updated_at) VALUES (?,'m-mcp-fixture','',1,'idle',?,?)", sid, time.Now(), time.Now())
		mcpCheck.NoError(t, err)
		t.Cleanup(func() {
			for _, query := range []string{"DELETE FROM session_deliveries WHERE session_id=?", "DELETE FROM sessions WHERE id=?"} {
				_, err := db.ExecContext(context.Background(), query, sid)
				mcpCheck.NoError(t, err)
			}
		})
	}

	open := func(sid, ref string) wire.OpsNeedsConfirmation {
		t.Helper()
		reply := mcpTestCall(t, app, daemon, sid, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "opshold__report_write", Arguments: json.RawMessage(`{"ref":"` + ref + `"}`)})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var result struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
		mcpCheck.Len(t, result.Structured.DecisionIDs, 1)
		return result.Structured
	}
	attempts := func() int {
		upstream.mu.Lock()
		defer upstream.mu.Unlock()
		return upstream.callAttempts
	}
	// 两个答复入口：网页卡片的确认接口、统一的待决项答复接口。
	entries := func(call wire.OpsNeedsConfirmation) []func() (int, string) {
		return []func() (int, string){
			func() (int, string) {
				r := web.Request(http.MethodPost, "/v1/ops/calls/"+call.CallID+"/confirm", gin.H{"previewHash": call.Preview.PreviewHash})
				return r.Code, r.Body.String()
			},
			func() (int, string) {
				r := web.Request(http.MethodPost, "/v1/decisions/"+call.DecisionIDs[0]+"/answer", gin.H{"answer": "confirm"})
				return r.Code, r.Body.String()
			},
		}
	}
	card := func(call wire.OpsNeedsConfirmation) AgentDecision {
		t.Helper()
		d, found, err := app.decisions.GetDecision(t.Context(), "user-alice", call.DecisionIDs[0])
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found)
		return d
	}
	notice := func(sid string, call wire.OpsNeedsConfirmation) string {
		d, _ := app.deliveries.lookup(t.Context(), "user-alice", sid, "ops:"+call.CallID)
		return d.Text
	}
	said := func(sid, key string) string { return agenttext.T(app.agentLocaleOf(sid), "ops.outcome."+key, nil) }

	held := open("s-mcp-member", "held")
	before := attempts()
	for _, blocked := range []struct {
		err          error
		code, reason string
	}{
		{ext.OpsNeedsYou{Reason: "sync"}, "ops_needs_you", `"reason":"sync"`},
		{ext.ErrOpsNeedsPresence, "ops_needs_presence", ""},
		{context.DeadlineExceeded, "mcp_vault_unreachable", ""},
	} {
		vault.err = blocked.err
		for _, answer := range entries(held) {
			code, body := answer()
			mcpCheck.NotEqual(t, http.StatusOK, code)
			mcpCheck.Contains(t, body, blocked.code)
			mcpCheck.Contains(t, body, blocked.reason)
		}
		stored, err := app.opsCalls().get(t.Context(), held.CallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "awaiting_confirmation", stored.Status)
		mcpCheck.Equal(t, "", stored.Code)
		mcpCheck.Equal(t, decisionPending, card(held).Status)
	}
	seen := mcpTestCall(t, app, daemon, "s-mcp-member", sessiontools.GetOpsCall, gin.H{"callId": held.CallID})
	mcpCheck.Contains(t, string(seen.Data), "awaiting_confirmation")
	mcpCheck.Equal(t, before, attempts())
	mcpCheck.Equal(t, "", notice("s-mcp-member", held), "no notice before the call has an outcome")

	// 凭据恢复后同一份同意并发从两个入口再提交：上游恰好一次，结局送回成员自己。
	vault.err = nil
	var race sync.WaitGroup
	var codes [2]int
	for i, answer := range entries(held) {
		race.Go(func() { codes[i], _ = answer() })
	}
	race.Wait()
	slices.Sort(codes[:])
	mcpCheck.Equal(t, [2]int{http.StatusOK, http.StatusConflict}, codes)
	mcpCheck.Equal(t, before+1, attempts())
	text := notice("s-mcp-member", held)
	mcpCheck.Contains(t, text, said("s-mcp-member", "succeeded"))
	mcpCheck.Contains(t, text, said("s-mcp-member", "who.asker"))
	mcpCheck.NotContains(t, text, said("s-mcp-member", "who.prev_host"))
	// 补送清扫同样送回成员，不改投主持。
	_, err = db.ExecContext(t.Context(), "UPDATE agent_decisions SET delivered_via='' WHERE id=?", held.DecisionIDs[0])
	mcpCheck.NoError(t, err)
	app.redeliverTaskDecisions(t.Context(), task)
	mcpCheck.Equal(t, wire.ReviewDeliveredInject, card(held).DeliveredVia)

	// 主持自己发起的、用户不同意：送回主持。
	declined := open("s-mcp-fixture", "declined")
	rejected := web.Request(http.MethodPost, "/v1/ops/calls/"+declined.CallID+"/reject", nil)
	mcpCheck.Equal(t, http.StatusOK, rejected.Code, rejected.Body.String())
	mcpCheck.Contains(t, notice("s-mcp-fixture", declined), said("s-mcp-fixture", "rejected"))

	// 凭据已删除不是可恢复的：记失败，回执与通知都照实说。
	gone := open("s-mcp-member", "gone")
	vault.err = ext.ErrMCPCredentialGone
	code, body := entries(gone)[0]()
	mcpCheck.NotEqual(t, http.StatusOK, code)
	mcpCheck.Contains(t, body, `"status":"failed"`)
	mcpCheck.Equal(t, before+1, attempts())
	mcpCheck.Contains(t, notice("s-mcp-member", gone), said("s-mcp-member", "reason.credential"))

	// 两位管理员各一张卡、主持已交接、原对话还在：结局只送新主持一次。
	vault.err = nil
	teamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upstream.rpc(w, r, "") }))
	t.Cleanup(teamServer.Close)
	org := mcpTestService(t, router, "admin", MCPServiceInput{Scope: "org", Name: "opsteam", DisplayName: "Team records", Endpoint: teamServer.URL, Auth: MCPAuthInput{Kind: "none"}})
	policy.scopes["user-alice"] = ext.MCPScope{Active: true, TeamID: "A", Services: []string{org.ID}, Grants: map[string][]string{org.ID: {"report.write"}}}
	reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "opsteam__report_write", Arguments: json.RawMessage(`{"ref":"team"}`)})
	var team struct{ StructuredContent wire.OpsNeedsConfirmation }
	mcpCheck.NoError(t, json.Unmarshal(reply.Data, &team))
	shared := team.StructuredContent
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-mcp-next", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice", TUI: true}))
	_, err = app.sessions.SetTask("s-mcp-next", action.ID, taskRoleMain)
	mcpCheck.NoError(t, err)
	task, _, err = app.tasks.TransitionTask(t.Context(), "user-alice", action.ID, TaskTransition{From: []string{actionStateActive}, To: actionStateActive,
		ExpectedMain: ptrStr("s-mcp-fixture"), NextMain: ptrStr("s-mcp-next"), At: time.Now()})
	mcpCheck.NoError(t, err)
	app.cacheTask(task)
	confirmed := web.Request(http.MethodPost, "/v1/ops/calls/"+shared.CallID+"/confirm", gin.H{"previewHash": shared.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, confirmed.Code, confirmed.Body.String())
	// 两张卡按审批人排序：第一张是发起人自己的。转交要等回执超时才记账。
	for deadline := time.Now().Add(15 * time.Second); card(shared).DeliveredVia == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
	}
	mcpCheck.Equal(t, "forwarded", card(shared).DeliveredVia)
	other, _, err := app.decisions.GetDecision(t.Context(), "user-bob", shared.DecisionIDs[1])
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, wire.ReviewDeliveredNone, other.DeliveredVia)
	mcpCheck.Equal(t, "", notice("s-mcp-fixture", shared), "the former host gets no copy")
	forwards := func() (n int) {
		mcpCheck.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM session_deliveries WHERE session_id='s-mcp-next'").Scan(&n))
		return n
	}
	mcpCheck.Equal(t, 1, forwards())

	// 超过一天的结局、调用记录已经不在：送回原对话（held）与转给新主持（declined）两条路都不送，记下后不再捡起。
	unsend := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		mcpCheck.NoError(t, err)
		_, err = db.ExecContext(t.Context(), "UPDATE agent_decisions SET delivered_via='' WHERE id IN (?,?)", held.DecisionIDs[0], declined.DecisionIDs[0])
		mcpCheck.NoError(t, err)
		app.redeliverTaskDecisions(t.Context(), task)
		mcpCheck.Equal(t, wire.ReviewDeliveredNone, card(held).DeliveredVia)
		mcpCheck.Equal(t, wire.ReviewDeliveredNone, card(declined).DeliveredVia)
		mcpCheck.Equal(t, 1, forwards())
	}
	unsend("UPDATE ops_calls SET finished_at_ms=? WHERE id IN (?,?)", time.Now().Add(-25*time.Hour).UnixMilli(), held.CallID, declined.CallID)
	unsend("UPDATE agent_decisions SET context_text=REPLACE(context_text,'oc_','gone_') WHERE id IN (?,?)", held.DecisionIDs[0], declined.DecisionIDs[0])

	// 鉴权查询本身出错：回包里不带调用内容。
	rename := func(from, to string) {
		_, err := db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "RENAME TABLE "+from+" TO "+to)
		mcpCheck.NoError(t, err)
	}
	rename("ops_call_decisions", "xkg_ops_call_decisions_hold")
	refused := web.Request(http.MethodPost, "/v1/ops/calls/"+held.CallID+"/confirm", gin.H{"previewHash": held.Preview.PreviewHash})
	rename("xkg_ops_call_decisions_hold", "ops_call_decisions")
	mcpCheck.NotEqual(t, http.StatusOK, refused.Code)
	mcpCheck.NotContains(t, refused.Body.String(), held.CallID)
}

func TestVolcengineStartUsesApprovedQuote(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "volcengine-quote-fixture"}}
	app, router, _ := setupMCP(t, vault)
	web := relaytestHTTP(router, "alice")
	price, status, strategy, granularity := "0.8", "STOPPED", "NoSpot", "小时"
	var startCount atomic.Int32
	var started, described atomic.Value
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		result := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ResponseMetadata":{},"Result":` + body + `}`))}, nil
		}
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		switch action := req.URL.Query().Get("Action"); action {
		case "DescribeInstances":
			described.Store(req.Form.Get("InstanceIds.1"))
			return result(fmt.Sprintf(`{"Instances":[{"InstanceId":"i-fixture","InstanceName":"fixture","InstanceTypeId":"ecs.g1ie.xlarge","ZoneId":"cn-beijing-a","Status":%q,"InstanceChargeType":"PostPaid","SpotStrategy":%q}]}`, status, strategy))
		case "ListProductStructure":
			// 同规格还有预付费项和别的规格，只有后付费且规格一致的那一项能用来询价。
			item := `{"ConfigurationCode":%q,"ChargeItemCode":%q,"PaymentMethod":%q,"ElementCode":"ecs.g1ie","RegionCode":"cn-beijing","BillingGranularity":%q,"FactorList":[{"FactorCode":"type","FactorValueCode":%q}]}`
			return result(`{"ChargeItemList":[` + strings.Join([]string{
				fmt.Sprintf(item, "monthly", "monthly-item", "Pre", granularity, "xlarge"),
				fmt.Sprintf(item, "other-size", "other-item", "Post", granularity, "2xlarge"),
				fmt.Sprintf(item, "hourly", "hourly-item", "Post", granularity, "xlarge"),
			}, ",") + `]}`)
		case "QueryPriceForPayAsYouGo":
			raw, err := io.ReadAll(req.Body)
			if err != nil || !strings.Contains(string(raw), `"ChargeItemCode":"hourly-item"`) {
				return nil, fmt.Errorf("unexpected price request %s", raw)
			}
			return result(fmt.Sprintf(`{"Currency":"CNY","ConfigList":[{"ConfigurationCode":"hourly","ChargeItemCode":"hourly-item","Price":%q}]}`, price))
		case "DescribeSpotPriceHistory":
			return result(fmt.Sprintf(`{"SpotPrices":[{"InstanceTypeId":"ecs.g1ie.xlarge","ZoneId":"cn-beijing-a","Timestamp":"2026-01-01T02:00:00+08:00","SpotPrice":%s},{"InstanceTypeId":"ecs.g1ie.xlarge","ZoneId":"cn-beijing-a","Timestamp":"2026-01-01T01:00:00+08:00","SpotPrice":9}]}`, price))
		case "StartInstance":
			startCount.Add(1)
			started.Store(req.PostForm.Get("InstanceId") + " " + strings.Split(req.Header.Get("Authorization"), "/")[2])
			return result(`{}`)
		default:
			return nil, fmt.Errorf("unexpected Volcano Engine action %q", action)
		}
	})

	added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "volcengine", Scope: "user",
		Fields: map[string]string{"access_key_id": "fixture-id", "access_key_secret": "fake"}, IdempotencyKey: "volcengine-quote"})
	var service struct{ ServiceID string }
	if added.Code != http.StatusOK || json.Unmarshal(added.Body.Bytes(), &service) != nil || service.ServiceID == "" {
		t.Fatalf("add Volcano Engine fixture: %d %s", added.Code, added.Body)
	}
	// 调用不带地域：卡上、下发和核对都用同一个默认地域。
	open := func(key string) (string, wire.OpsCallView) {
		t.Helper()
		response := web.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": service.ServiceID, "tool": "start_server",
			"idempotencyKey": key, "arguments": gin.H{"instanceId": "i-fixture"}})
		var result struct{ Call wire.OpsCallView }
		_ = json.Unmarshal(response.Body.Bytes(), &result)
		return response.Body.String(), result.Call
	}
	card := func(key string) wire.OpsCallView {
		t.Helper()
		price, status, strategy = "0.8", "STOPPED", "NoSpot"
		body, call := open(key)
		if call.Preview == nil || call.Status != "awaiting_confirmation" {
			t.Fatalf("start preview %s: %s", key, body)
		}
		return call
	}
	confirm := func(call wire.OpsCallView) string {
		return web.Request(http.MethodPost, "/v1/ops/calls/"+call.CallID+"/confirm",
			gin.H{"previewHash": call.Preview.PreviewHash}).Body.String()
	}

	first := card("start")
	mcpCheck.Equal(t, &wire.OpsQuote{Unit: wire.Money{AmountMinor: 80, Currency: "CNY"}, Per: "hour"}, first.Preview.Quote)
	const target = "fixture · i-fixture · cn-beijing"
	mcpCheck.Equal(t, wire.LocalText{ZH: target, EN: target}, first.Preview.Lines[0])
	mcpCheck.Contains(t, first.Preview.Lines[1].ZH, "CNY 0.8000")

	answers := make([]string, 2)
	var wait sync.WaitGroup
	for i := range answers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			answers[i] = confirm(first)
		}()
	}
	wait.Wait()
	mcpCheck.Contains(t, answers[0]+answers[1], `"status":"succeeded"`)
	mcpCheck.Contains(t, answers[0]+answers[1], "ops_call_settled")
	mcpCheck.Contains(t, confirm(first), "ops_call_settled")
	mcpCheck.Equal(t, int32(1), startCount.Load())
	mcpCheck.Equal(t, "i-fixture cn-beijing", started.Load())

	// 开机结果没收到时，按同一台实例查状态，不重新下发。
	_, err := app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET status='unknown',finished_at_ms=? WHERE id=?", time.Now().UnixMilli(), first.CallID)
	mcpCheck.NoError(t, err)
	status = "RUNNING"
	described.Store("")
	app.reconcileOpsCalls(t.Context(), time.Now())
	settled, err := app.opsCalls().get(t.Context(), first.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "succeeded", settled.Status)
	mcpCheck.Equal(t, "i-fixture", described.Load())

	// 成功过的调用在确认时限内会被同参数的新请求认回，挪到时限外再开新卡。
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET created_at_ms=created_at_ms-? WHERE id=?", opsApprovalTTL.Milliseconds()+1, first.CallID)
	mcpCheck.NoError(t, err)
	repriced := card("repriced")
	price = "0.9"
	mcpCheck.Contains(t, confirm(repriced), "ops_preview_stale")
	moved := card("moved")
	status = "RUNNING"
	mcpCheck.Contains(t, confirm(moved), "ops_preview_stale")
	rebilled := card("rebilled")
	strategy = "SpotAsPriceGo"
	mcpCheck.Contains(t, confirm(rebilled), "ops_preview_stale")
	mcpCheck.Equal(t, int32(1), startCount.Load())

	price = "0.036"
	body, spot := open("spot")
	if spot.Preview == nil || spot.Preview.Quote == nil {
		t.Fatalf("spot preview: %s", body)
	}
	mcpCheck.Contains(t, spot.Preview.Lines[1].ZH, "CNY 0.0360")

	// 认不出按小时计价的计费项时不报价，也就开不了机。
	strategy, granularity = "NoSpot", "秒"
	body, _ = open("unpriced")
	mcpCheck.Contains(t, body, "server_billing_unknown")
	mcpCheck.Equal(t, int32(1), startCount.Load())
}
