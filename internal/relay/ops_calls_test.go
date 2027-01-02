package relay

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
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
	"github.com/lumenlanai/kite/internal/addonpins"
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

// pushedCards takes the decision updates sent to an open page so far.
func pushedCards(page *wsConn) (pushed []string) {
	for _, frame := range collectDaemonFrames(page) {
		var card decisionView
		if frame.Type == wire.TypeDecisionUpdated && frame.Decode(&card) == nil {
			pushed = append(pushed, card.ID+" "+card.Status)
		}
	}
	return pushed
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
	defer app.hub.removeWeb(page)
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
	// 新请求、同一入参：旧调用已结清（成功或失败）时不再并过去，新开一张卡，确认后上游再执行一次。
	settledBefore := first.CallID
	for _, outcome := range []string{"failed", "succeeded"} {
		again := open(`{"ref":"approve"}`)
		mcpCheck.NotEqual(t, settledBefore, again.CallID)
		pending, err := app.opsCalls().get(t.Context(), again.CallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "awaiting_confirmation", pending.Status)
		attempts := callAttempts()
		if outcome == "failed" {
			upstream.mu.Lock()
			upstream.nextCallStatus = http.StatusBadRequest
			upstream.mu.Unlock()
		}
		web.Request(http.MethodPost, "/v1/ops/calls/"+again.CallID+"/confirm", gin.H{"previewHash": again.Preview.PreviewHash})
		mcpCheck.Equal(t, attempts+1, callAttempts(), outcome)
		settled, err := app.opsCalls().get(t.Context(), again.CallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, outcome, settled.Status)
		settledBefore = again.CallID
	}
	// A long result: whole up to 64 KiB for the caller, its beginning in the
	// record. The key is all over it, so no cut can miss it.
	for _, size := range []int{40 << 10, 200 << 10} {
		upstream.mu.Lock()
		upstream.rawReply = func(token string) string {
			return `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"` + strings.Repeat("中 "+token+" ", size/(len(token)+5)) + `"}]}}`
		}
		upstream.mu.Unlock()
		long := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "opswrites__report_read"})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, long.Status, string(long.Detail))
		var id string
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT id FROM ops_calls WHERE service_id=? AND risk='read' ORDER BY created_at_ms DESC LIMIT 1", svc.ID).Scan(&id))
		kept, err := app.opsCalls().get(t.Context(), id)
		mcpCheck.NoError(t, err)
		// Not a map: the two can be the same text, and one row would swallow the other.
		for _, got := range []struct {
			text string
			cut  bool
		}{{string(long.Data), size > 64<<10}, {string(kept.Result), true}} {
			text, cut := got.text, got.cut
			mcpCheck.Equal(t, cut, strings.Contains(text, "只给了前面一部分"))
			mcpCheck.Contains(t, text, "以下内容来自第三方服务")
			mcpCheck.Contains(t, text, "中 [已隐藏]")
			mcpCheck.NotContains(t, text, "ops-")
		}
		mcpCheck.True(t, len(long.Data) <= 64<<10 && len(kept.Result) < 20<<10, len(long.Data), len(kept.Result))
		time.Sleep(2 * time.Millisecond) // the next record must sort after this one
	}
	// Neither another product's _meta nor a first block that grows when escaped
	// takes a result past its limit.
	wide, err := json.Marshal(gin.H{"content": []gin.H{{"type": "text", "text": strings.Repeat("<", 4000)}, {"type": "text", "text": "body"}},
		"_meta": gin.H{"vendor/blob": strings.Repeat("m", 44<<10)}})
	mcpCheck.NoError(t, err)
	for _, limit := range []int{opsResultMaxBytes, opsAgentResultMaxBytes} {
		bounded := boundOpsResult(wide, false, limit)
		mcpCheck.True(t, len(bounded) <= limit, limit, len(bounded))
		mcpCheck.Contains(t, string(bounded), "kite/truncated")
		mcpCheck.NotContains(t, string(bounded), "vendor/blob")
	}
	after = callAttempts()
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
	// 夹进一条没下发过的记录（用户拒绝）后，上一笔结果未知仍要提示。
	refused := web.Request(http.MethodPost, "/v1/ops/calls/"+retry.CallID+"/reject", nil)
	mcpCheck.Equal(t, http.StatusOK, refused.Code, refused.Body.String())
	retry = open(`{"ref":"interrupted"}`)
	card, found, err = app.decisions.GetDecision(t.Context(), "user-alice", retry.DecisionIDs[0])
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
	// 外部服务的写操作做完还能再做：同参数再发起出新卡，不把上次的成功当这次的结果。
	mcpCheck.Equal(t, "succeeded", stored.Status)
	rpc.Result.StructuredContent = wire.OpsNeedsConfirmation{}
	repeated := call()
	mcpCheck.NoError(t, json.Unmarshal(repeated, &rpc))
	mcpCheck.Equal(t, "needs_confirmation", rpc.Result.StructuredContent.Status, string(repeated))
	mcpCheck.NotEqual(t, external.CallID, rpc.Result.StructuredContent.CallID)
	again := web.Request(http.MethodPost, "/v1/ops/calls/"+rpc.Result.StructuredContent.CallID+"/reject", nil)
	mcpCheck.Equal(t, http.StatusOK, again.Code, again.Body.String())

	// 直接执行的写工具：上一笔结果未知时先问人，拒绝之后再发起仍要问，不能直接下发。
	sent := callAttempts()
	reply = mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
		wire.MCPServicesCall{Name: "opswrites__report_write", Arguments: json.RawMessage(`{"ref":"direct"}`)})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
	mcpCheck.Equal(t, sent+1, callAttempts())
	changed, err := db.ExecContext(t.Context(), "UPDATE ops_calls SET status='unknown' WHERE service_id=? AND via='session' AND status='succeeded' AND decided_at_ms IS NULL", svc.ID)
	mcpCheck.NoError(t, mcpRequireWrite(changed, err))
	warned := open(`{"ref":"direct"}`)
	declined := web.Request(http.MethodPost, "/v1/ops/calls/"+warned.CallID+"/reject", nil)
	mcpCheck.Equal(t, http.StatusOK, declined.Code, declined.Body.String())
	warned = open(`{"ref":"direct"}`)
	mcpCheck.Equal(t, sent+1, callAttempts())
	declined = web.Request(http.MethodPost, "/v1/ops/calls/"+warned.CallID+"/reject", nil)
	mcpCheck.Equal(t, http.StatusOK, declined.Code, declined.Body.String())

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

	t.Run("C3 app calls share one key end to end", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		view := []byte(`<!doctype html><html><body>ops</body></html>`)
		builtinDecl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"运维","en":"Ops"}}],"entry":"main","uses":["category:ops","kite:kite_get_ops_overview"],"nav":{"default":"shown"}},"requires":[]`
		serveSignedAddonFixture(t, app, "official", "1.0.0", `,"credentials":{"type":"token",
			"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`, addonFixtureOptions{name: "opsfixture", prefix: "opsfixture",
			category: "ops", tools: `{"read":{"risk":"read","label":{"en":"Read"}},"write":{"risk":"write","label":{"en":"Write"}},"ask":{"risk":"unrated","label":{"en":"Ask"}}}`})
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "opsfixture"})
		mcpCheck.NoError(t, err)
		web := relaytestHTTP(router, "alice")
		var installed wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "app-c3-ops"}).Body.Bytes(), &installed))
		if installed.Plugin == nil {
			t.Fatal("opsfixture was not installed")
		}
		// It waits for its account before it is ready.
		bound := web.Request(http.MethodPost, "/v1/mcp/services/"+installed.Plugin.ServiceID+"/binding/token", MCPBindingTokenInput{Token: "app-read-fixture"})
		mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
		awaitAddonActive(t, app, installed.Plugin.InstallID)
		serveSignedAddonFixture(t, app, "builtin", "1.0.1", "", addonFixtureOptions{name: "ops", prefix: "ops",
			category: "ops", protocol: "1.1", servers: `{}`, tools: `{}`, app: builtinDecl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
		builtinPreview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "ops"})
		mcpCheck.NoError(t, err)
		builtinInstall, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: builtinPreview.InspectID, PreviewHash: builtinPreview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "app-c3-builtin",
		})
		mcpCheck.NoError(t, err)
		appID := builtinInstall.Plugin.InstallID
		awaitAddonActive(t, app, appID)
		// A local program and a release with no summary, beside the remote service.
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: "opslocal", prefix: "opslocal",
			category: "ops", tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`, servers: `{"main":{"type":"stdio","command":"./bin/server"}}`})
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: "opsbare", prefix: "opsbare",
			category: "ops", noSummary: true})
		app.addonPinsForTest = []addonpins.Pin{{Name: "opsbare"}}
		reads := countAddonReads(app)
		listed := func() map[string]string {
			t.Helper()
			response := web.Request(http.MethodGet, "/v1/ops/catalog", nil)
			mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var view struct{ Entries []wire.OpsCatalogItem }
			mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &view))
			sources := map[string]string{}
			for _, entry := range view.Entries {
				sources[entry.ID] = entry.Source
			}
			return sources
		}
		// What opening the operations app asks: connected services only, described
		// by their installed plugins, with nothing asked of the directory.
		opened, err := app.callOpsTool(t.Context(), mcpCaller{member: "user-alice", attended: true, via: "web"}, sessiontools.GetOpsOverview, json.RawMessage(`{"probe":false}`))
		mcpCheck.NoError(t, err)
		overview := opened.(wire.OpsOverview)
		described := make([]string, 0, len(overview.Entries))
		for _, entry := range overview.Entries {
			described = append(described, entry.ID)
		}
		mcpCheck.True(t, slices.Contains(described, "opsfixture"), described)
		mcpCheck.True(t, !slices.Contains(described, "ops"), "the operations app lists itself", described)
		for _, connection := range overview.Connections {
			mcpCheck.True(t, connection.CatalogID != "ops" && connection.Name != "Ops", "the operations app is listed as connected", connection.Name)
		}
		mcpCheck.Equal(t, map[string]string{"opsfixture": "official", "opslocal": "kite", "opsbare": ""}, listed())
		mcpCheck.Equal(t, [4]int32{}, reads.counts(), "directory, details, icons, packages")

		// A directory that cannot be read takes nothing from what is connected.
		app.addons.mu.Lock()
		directory := app.addons.catalog.index
		app.addons.catalog.index = nil
		app.addons.mu.Unlock()
		without, err := app.callOpsTool(t.Context(), mcpCaller{member: "user-alice", attended: true, via: "web"}, sessiontools.GetOpsOverview, json.RawMessage(`{"probe":false,"includeCatalog":true}`))
		app.addons.mu.Lock()
		app.addons.catalog.index = directory
		app.addons.mu.Unlock()
		mcpCheck.NoError(t, err)
		kept := without.(wire.OpsOverview)
		mcpCheck.Equal(t, "plugin_unavailable", kept.CatalogCode)
		mcpCheck.True(t, len(kept.Catalog) == 0 && len(kept.Connections) == len(overview.Connections) && len(kept.Entries) > 0, kept)

		// One service, from the web and from an agent: the same fields and tools.
		response := web.Request(http.MethodGet, "/v1/ops/catalog/opslocal", nil)
		mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var one wire.OpsCatalogEntry
		mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &one))
		looked, err := app.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.GetPlugin, json.RawMessage(`{"name":"opslocal"}`))
		mcpCheck.NoError(t, err)
		raw, err := json.Marshal(looked)
		mcpCheck.NoError(t, err)
		var agent struct{ Ops wire.OpsCatalogEntry }
		mcpCheck.NoError(t, json.Unmarshal(raw, &agent))
		for from, entry := range map[string]wire.OpsCatalogEntry{"web": one, "agent": agent.Ops} {
			mcpCheck.Equal(t, "kite", entry.Source, from)
			mcpCheck.Equal(t, []string{"activity"}, entry.Provides, from)
			mcpCheck.Equal(t, 1, len(entry.Tools), from)
			mcpCheck.Equal(t, 0, len(entry.Fields), from)
		}
		mcpCheck.True(t, one.Version == "1.0.0" && one.PreviewHash != "" && agent.Ops.Version == "" && agent.Ops.PreviewHash == "")
		mcpCheck.Equal(t, [4]int32{0, 1, 0, 0}, reads.counts())
		mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "opsbare", Version: "1.0.0", SeenAtMS: mcpNow()}))
		mcpCheck.Equal(t, map[string]string{"opsfixture": "official", "opslocal": "kite"}, listed())
		granted := web.Request(http.MethodPost, "/v1/plugins/"+appID+":set-permissions", gin.H{"choices": gin.H{"ops_view": "allow", "ops_act": "allow"}})
		mcpCheck.Equal(t, http.StatusOK, granted.Code, granted.Body.String())
		allowWrites := web.Request(http.MethodPatch, "/v1/ops/connections/"+installed.Plugin.ServiceID+"/policy", gin.H{"idempotencyKey": "app-c3-direct",
			"policy": gin.H{"read": "direct", "write": "direct", "cost": "ask", "delete": "ask", "unrated": "ask"}})
		mcpCheck.Equal(t, http.StatusOK, allowWrites.Code, allowWrites.Body.String())
		call := func(key, name string, args map[string]any) wire.AppCallReply {
			t.Helper()
			raw, err := json.Marshal(args)
			mcpCheck.NoError(t, err)
			res := web.Request(http.MethodPost, "/v1/apps/"+appID+"/calls", wire.AppCallRequest{
				View: "main", Name: name, Arguments: raw, IdempotencyKey: key,
			})
			mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
			var reply wire.AppCallReply
			mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &reply))
			return reply
		}
		countCalls := func() int {
			var n int
			mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM ops_calls WHERE app_install_id=?", appID).Scan(&n))
			return n
		}
		directBefore := countCalls()
		first := call("app:direct", "opsfixture_write", map[string]any{"value": 1})
		mcpCheck.Equal(t, "done", first.Status, string(first.Result))
		if first.Status != "done" {
			t.Fatalf("builtin app write did not run directly: %+v", first)
		}
		rows := countCalls()
		mcpCheck.Equal(t, directBefore+1, rows)
		replay := call("app:direct", "opsfixture_write", map[string]any{"value": 1})
		mcpCheck.Equal(t, "done", replay.Status)
		mcpCheck.Equal(t, rows, countCalls(), "settled replay must not add a row")
		var via string
		var appInstallID string
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), `SELECT via, app_install_id FROM ops_calls WHERE app_install_id=? ORDER BY created_at_ms DESC, id DESC LIMIT 1`, appID).Scan(&via, &appInstallID))
		mcpCheck.Equal(t, "app", via)
		mcpCheck.Equal(t, appID, appInstallID)
		ask := call("app:cost", "opsfixture_ask", map[string]any{"region": "cn"})
		mcpCheck.Equal(t, "needs_confirmation", ask.Status)
		mcpCheck.True(t, ask.CallID != "" && ask.Decision != nil && len(ask.Decision.DecisionIDs) == 1)
		rowsAfterAsk := countCalls()
		sameAsk := call("app:cost", "opsfixture_ask", map[string]any{"region": "cn"})
		mcpCheck.Equal(t, ask.CallID, sameAsk.CallID)
		mcpCheck.Equal(t, rowsAfterAsk, countCalls(), "pending replay must not add a row")
		confirmed := web.Request(http.MethodPost, "/v1/ops/calls/"+ask.CallID+"/confirm", gin.H{"previewHash": ask.Decision.Preview.PreviewHash})
		mcpCheck.Equal(t, http.StatusOK, confirmed.Code, confirmed.Body.String())
		got := web.Request(http.MethodGet, "/v1/apps/"+appID+"/calls/"+ask.CallID, nil)
		var result wire.AppCallReply
		mcpCheck.NoError(t, json.Unmarshal(got.Body.Bytes(), &result))
		mcpCheck.Equal(t, "done", result.Status)
		afterSettle := countCalls()
		again := call("app:cost", "opsfixture_ask", map[string]any{"region": "cn"})
		mcpCheck.Equal(t, "done", again.Status)
		mcpCheck.Equal(t, afterSettle, countCalls(), "settled ask replay must not add a row")
		_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET status='running' WHERE id=?", ask.CallID)
		mcpCheck.NoError(t, err)
		inProgress := call("app:cost", "opsfixture_ask", map[string]any{"region": "cn"})
		mcpCheck.Equal(t, "failed", inProgress.Status)
		mcpCheck.Equal(t, wire.AppErrCallInProgress, inProgress.Code)
		// A long result: a read hands the application up to 64 KiB, again on a
		// repeat, while the record keeps the start. A write is not run again.
		client := app.mcp.upstream.outbound.client
		prior := client.Transport
		defer func() { client.Transport = prior }()
		size, sent := 45<<10, 0
		client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(raw))
			if !bytes.Contains(raw, []byte(`"method":"tools/call"`)) {
				return prior.RoundTrip(req)
			}
			sent++
			body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "result": gin.H{"content": []gin.H{
				{"type": "text", "text": strings.Repeat("app-read-fixture ", size/17) + "the-end"}}}})
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/json"}}}, err
		})
		for _, test := range []struct {
			key, tool                 string
			size, runs                int
			firstWhole, repeatedWhole bool
		}{
			{"app:long-read", "opsfixture_read", 45 << 10, 2, true, true},
			{"app:long-write", "opsfixture_write", 45 << 10, 1, false, false},
			{"app:longer-read", "opsfixture_read", 200 << 10, 2, false, false},
		} {
			size, sent = test.size, 0
			before := countCalls()
			for _, whole := range []bool{test.firstWhole, test.repeatedWhole} {
				got := call(test.key, test.tool, map[string]any{})
				text := string(got.Result)
				mcpCheck.Equal(t, "done", got.Status, test.key)
				mcpCheck.Equal(t, whole, strings.Contains(text, "the-end"), test.key)
				mcpCheck.Equal(t, !whole, strings.Contains(text, `"kite/truncated":true`), test.key)
				mcpCheck.NotContains(t, text, "app-read-fixture")
				mcpCheck.True(t, len(text) <= 64<<10 && (test.size <= 64<<10 || len(text) > 60<<10), test.key, len(text))
			}
			mcpCheck.Equal(t, test.runs, sent, test.key)
			mcpCheck.Equal(t, before+1, countCalls(), test.key)
			var kept []byte
			mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT result_json FROM ops_calls WHERE app_install_id=? AND idem_key=?", appID, test.key).Scan(&kept))
			mcpCheck.True(t, len(kept) <= 16<<10 && opsResultCut(kept), test.key, len(kept))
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
		serveSignedAddonFixture(t, app, "official", "1.0.0", `,"hosts":["mosaic.example"],"credentials":{"type":"token",
			"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`,
			addonFixtureOptions{name: "github", prefix: "github", category: "ops", tools: `{"create_pull_request":{"risk":"write","label":{"en":"Create"}},"update_pull_request":{"risk":"write","label":{"en":"Update"}},"merge_pull_request":{"label":{"en":"Merge"}}}`})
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
		added := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "github", Scope: "user",
			Fields: map[string]string{"token": "ops-pr-fixture"}, IdempotencyKey: "pr-github"}))
		mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
		var github wire.OpsConnection
		mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &github))
		svc, err := app.mcp.store.getService(t.Context(), github.ServiceID)
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, app, svc.AddonInstallID)
		call := func(name string) wire.ActionToolResponse {
			t.Helper()
			return mcpTestCall(t, app, daemon, sid, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "github_" + name, Arguments: json.RawMessage(`{}`)})
		}
		mcpCheck.Equal(t, "mcp_tool_not_found", call("update_pull_request").ErrorCode)
		tools.Store([]string{"create_pull_request", "update_pull_request", "merge_pull_request"})
		install, err := app.addons.getInstall(t.Context(), svc.AddonInstallID)
		mcpCheck.NoError(t, err)
		manifest, err := install.manifest()
		mcpCheck.NoError(t, err)
		app.finishAddonPrepare(t.Context(), install, svc, manifest, nil)
		_, err = app.mcp.store.db.ExecContext(t.Context(), "UPDATE mcp_service_tools SET risk=NULL WHERE service_id=?", svc.ID)
		mcpCheck.NoError(t, err)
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
			"params": gin.H{"name": sessiontools.CallMCPTool, "arguments": gin.H{"name": "github_create_pull_request", "arguments": gin.H{}}}})
		mcpCheck.Equal(t, http.StatusOK, external.Code, external.Body.String())
		mcpCheck.Contains(t, external.Body.String(), "needs_confirmation")
		const otherMachine = "m-pr-other"
		other := seedOwnedMachine(app, owner, otherMachine, "")
		app.handleActionToolRequest(otherMachine, mustFrame(t, wire.TypeActionToolRequest, wire.ActionToolRequest{ReqID: "pr-other", SessionID: sid,
			Method: wire.MethodMCPServicesCall, Arguments: json.RawMessage(`{"name":"github_create_pull_request","arguments":{}}`)}))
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
	t.Run("the overview reads a plugin on a computer", func(t *testing.T) {
		app, router, daemon := setupMCP(t)
		t.Cleanup(func() {
			_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'")
			mcpCheck.NoError(t, err)
		})
		recipient, err := ecdh.X25519().GenerateKey(rand.Reader)
		mcpCheck.NoError(t, err)
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64", RecipientPK: base64.StdEncoding.EncodeToString(recipient.PublicKey().Bytes())}
		daemon.mcpServicesCap = true
		origin := serveAddonFixture(t, app, "1.0.0", `,"connect":{"site":{"id":"mosaic-site","name":{"en":"Mosaic"}},"methods":[{"id":"token","type":"secret",
			"label":{"en":"Access token"},"credentialType":"api_token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
			"delivery":{"mode":"handoff"}}]}`, nil, addonFixtureOptions{name: "cloudbox", prefix: "cloudbox", category: "ops", protocol: "1.2",
			platform: "linux-amd64", servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`,
			tools: `{"whoami":{"risk":"read","role":"health","label":{"en":"Check"}},
				"get_billing":{"risk":"read","role":"billing","label":{"en":"Billing"}},
				"list_resources":{"risk":"read","role":"resources","timeoutSec":45,"label":{"en":"Resources"}}}`})
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
		mcpCheck.NoError(t, err)
		_, err = app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, IdempotencyKey: "cloudbox", RunOn: wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}})
		mcpCheck.NoError(t, err)
		var prepare wire.AddonPrepare
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version,
			PrepareID: prepare.PrepareID, PackageSha256: prepare.Artifact.SHA256, Tools: map[string]json.RawMessage{"mosaic": json.RawMessage(
				`{"tools":[{"name":"whoami","inputSchema":{"type":"object"}},{"name":"get_billing","inputSchema":{"type":"object"}},{"name":"list_resources","inputSchema":{"type":"object","properties":{
				"region":{"type":"string","default":"reg-a"},"kind":{"type":"string","enum":["server","disk","region"]}}}}]}`)}})
		awaitAddonActive(t, app, prepare.InstallID)
		drain(daemon)
		// The computer's plugin: reg-a has two pages, reg-b never answers when
		// silent, and reg-c reads one of its two kinds.
		names := map[string]string{"reg-a": "甲地", "reg-b": "乙地", "reg-c": "丙地"}
		region := func(id string) string {
			return `{"id":"` + id + `","name":{"zh":"` + names[id] + `","en":"` + id + `"}}`
		}
		silent, unplug := true, false
		broken := ""                  // the status every answer reports instead of reading
		var reads []map[string]string // what each resources call was given
		result := func(invoke wire.AddonInvoke) wire.AddonResult {
			if invoke.Tool != "list_resources" {
				return wire.AddonResult{Result: json.RawMessage(`{"content":[],"structuredContent":{"status":"ok","rows":[]}}`)}
			}
			var args map[string]string
			mcpCheck.NoError(t, json.Unmarshal(invoke.Arguments, &args))
			reads = append(reads, args)
			id, body := args["region"], `"rows":[]`
			switch {
			case args["kind"] == "region":
				id, body = "", `"rows":[],"regions":[`+region("reg-a")+`,`+region("reg-b")+`,`+region("reg-c")+`,{"id":"Not An ID"}]`
			case id == "reg-b" && silent:
				return wire.AddonResult{Code: "ops_outcome_unknown"}
			case id == "reg-a" && args["cursor"] == "":
				body = `"total":2,"next":"p2","rows":[{"id":"a-1","region":"reg-a","kind":"server","actions":[]}]`
			case id == "reg-a":
				body = `"total":2,"rows":[{"id":"a-2","region":"reg-a","kind":"server","actions":[]}]`
			case id == "reg-c":
				body = `"total":1,"rows":[{"id":"c-1","region":"reg-c","kind":"server","actions":[]}],
					"kinds":[{"kind":"server","status":"ok"},{"kind":"disk","status":"unreachable"}]`
			}
			if id != "" {
				body += `,"regions":[` + region(id) + `]`
			}
			status := "ok"
			if broken != "" {
				status, body = broken, `"rows":[]`
			}
			return wire.AddonResult{Result: json.RawMessage(`{"content":[],"structuredContent":{"status":"` + status + `",` + body + `}}`)}
		}
		// serve answers as the computer does until the request is over.
		serve := func(method, path string, body any) (*httptest.ResponseRecorder, []string) {
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- relaytestHTTP(router, "alice").Request(method, path, body) }()
			var asked []string
			for {
				select {
				case message := <-daemon.send:
					if message.json.Type != wire.TypeAddonInvoke {
						continue
					}
					var invoke wire.AddonInvoke
					mcpCheck.NoError(t, message.json.Decode(&invoke))
					asked = append(asked, invoke.Tool)
					answer := result(invoke)
					answer.ReqID = invoke.ReqID
					if unplug && len(reads) > 0 && reads[len(reads)-1]["region"] == "reg-b" {
						app.hub.removeDaemon("m-mcp-fixture", daemon)
						app.addonInvokes.resolve(daemon, answer)
						continue
					}
					if args := reads; len(args) > 0 && args[len(args)-1]["region"] == "reg-c" {
						mcpCheck.Equal(t, 14_000, invoke.TimeoutMs)
					}
					app.handleDaemonConnectionFrame("m-mcp-fixture", daemon, mustFrame(t, wire.TypeAddonResult, answer))
				case reply := <-done:
					return reply, asked
				case <-time.After(10 * time.Second):
					t.Fatalf("%s %s did not answer; the computer was asked %v", method, path, asked)
				}
			}
		}
		saved, _ := serve(http.MethodPost, "/v1/plugins/"+prepare.InstallID+"/connection/secret",
			gin.H{"methodId": "token", "name": "cloud", "fields": gin.H{"token": "cloudbox-key"}})
		mcpCheck.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
		drain(daemon)
		// A caller that leaves halfway leaves no failure for the next one to read.
		app.mcp.overview.mu.Lock()
		clear(app.mcp.overview.rows) // an earlier reading must not answer for this one
		app.mcp.overview.mu.Unlock()
		left, leave := context.WithCancel(t.Context())
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			request := httptest.NewRequestWithContext(left, http.MethodGet, "/v1/ops/overview?refresh=1", nil)
			relaytestHTTP(router, "alice").ServeHTTP(httptest.NewRecorder(), request)
		}()
		for range 3 {
			groupAwaitFrame(t, daemon, wire.TypeAddonInvoke)
		}
		leave()
		<-gone
		other := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/ops/overview?probe=false&serviceId=none", nil)
		mcpCheck.Contains(t, other.Body.String(), `"connections":[]`)
		reply, asked := serve(http.MethodGet, "/v1/ops/overview", nil)
		mcpCheck.ElementsMatch(t, []string{"whoami", "get_billing", "list_resources"}, asked)
		var view wire.OpsOverview
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &view))
		mcpCheck.Len(t, view.Connections, 1)
		got := view.Connections[0]
		mcpCheck.True(t, got.Health == "ok" && got.Billing != nil && got.Billing.Status == "ok" &&
			got.Resources != nil && got.Resources.Status == "ok", reply.Body.String())

		// Opening asked for the default region alone, and not for the list.
		mcpCheck.Equal(t, []map[string]string{{"region": "reg-a"}}, reads)
		mcpCheck.Equal(t, []string{"server", "disk"}, got.Resources.KindOptions)
		mcpCheck.Len(t, got.Resources.Regions, 1)
		mcpCheck.Equal(t, "p2", got.Resources.Regions[0].Next)
		path := "/v1/ops/connections/" + got.ServiceID + "/resources?"
		read := func(query string) (view wire.OpsResources, sent []map[string]string) {
			t.Helper()
			reads = nil
			reply, _ := serve(http.MethodGet, path+query, nil)
			mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &view))
			return view, reads
		}
		states := func(view wire.OpsResources) (out []string) {
			for _, one := range view.Regions {
				name := ""
				if one.Name != nil {
					name = one.Name.ZH
				}
				out = append(out, one.ID+" "+name+" "+one.Status)
			}
			return out
		}
		uses := func() (n uint64) {
			families, err := app.metrics.reg.Gather()
			mcpCheck.NoError(t, err)
			for _, family := range families {
				for _, metric := range family.GetMetric() {
					for _, label := range metric.GetLabel() {
						if family.GetName() == "kite_relay_credential_use_seconds" && label.GetValue() == credentialPhaseTotal {
							n += metric.GetHistogram().GetSampleCount()
						}
					}
				}
			}
			return n
		}
		records := func() (all, succeeded int) {
			mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), `SELECT COUNT(*), COALESCE(SUM(status='succeeded'),0)
				FROM ops_calls WHERE service_id=? AND tool='list_resources'`, got.ServiceID).Scan(&all, &succeeded))
			return all, succeeded
		}
		others := "otherRegions=" + got.Resources.OtherRegions
		list := map[string]string{"kind": "region"}
		page2 := map[string]string{"region": "reg-a", "cursor": "p2"}
		one, sent := read("region=reg-a&cursor=p2")
		mcpCheck.Equal(t, []map[string]string{page2}, sent)
		mcpCheck.Equal(t, "", one.OtherRegions)
		usedBefore := uses()
		all, succeeded := records()
		rest, sent := read(others)
		mcpCheck.Equal(t, []map[string]string{list, {"region": "reg-b"}, {"region": "reg-c"}}, sent)
		mcpCheck.Equal(t, []string{"reg-b 乙地 unreachable", "reg-c 丙地 unreachable"}, states(rest))
		mcpCheck.True(t, len(rest.Rows) == 1 && rest.Rows[0].ID == "c-1" && rest.Total == 1 && rest.OtherRegions == "")
		mcpCheck.Equal(t, usedBefore+1, uses())
		allAfter, succeededAfter := records()
		mcpCheck.Equal(t, []int{all + 1, succeeded + 1}, []int{allAfter, succeededAfter})
		_, sent = read("region=reg-a&cursor=p2")
		mcpCheck.Equal(t, []map[string]string{page2}, sent)

		// A later batch asks for the list only to name a region that failed.
		later := func(queue ...string) string {
			return "otherRegions=" + opsRegionCursor{State: "left", Queue: queue}.encode()
		}
		rest, sent = read(later("reg-b", "reg-c"))
		mcpCheck.Equal(t, []map[string]string{{"region": "reg-b"}, {"region": "reg-c"}, list}, sent)
		mcpCheck.Equal(t, "reg-b 乙地 unreachable", states(rest)[0])
		_, sent = read(later("reg-a"))
		mcpCheck.Equal(t, []map[string]string{{"region": "reg-a"}}, sent)
		bad := relaytestHTTP(router, "alice").Request(http.MethodGet, path+others+"&cursor=p2", nil)
		mcpCheck.Contains(t, bad.Body.String(), "mcp_input_invalid")

		// A batch or a page that read nothing is a failed record, not a success.
		recorded := func(query string) (wire.OpsResources, string) {
			view, _ := read(query)
			var outcome string
			mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), `SELECT CONCAT(status,' ',COALESCE(code,'')) FROM ops_calls
				WHERE service_id=? AND tool='list_resources' ORDER BY id DESC LIMIT 1`, got.ServiceID).Scan(&outcome))
			return view, outcome
		}
		broken = "unreachable"
		for _, query := range []string{later("reg-a"), "region=reg-a"} {
			_, outcome := recorded(query)
			mcpCheck.Equal(t, "failed mcp_upstream_unreachable", outcome, query)
		}
		// Nor is a list that was not read "no other regions".
		unlisted, outcome := recorded(others)
		mcpCheck.True(t, unlisted.Status == "unreachable" && unlisted.OtherRegions == "" && outcome == "failed mcp_upstream_unreachable", outcome)
		broken = "permission_denied"
		_, outcome = recorded("region=reg-a")
		mcpCheck.Equal(t, "failed ops_permission_denied", outcome)
		broken = ""
		// The cursor carries the kind; a kind the service does not have is refused.
		diskOnly := "otherRegions=" + opsRegionCursor{State: "left", Kind: "disk", Queue: []string{"reg-a"}}.encode()
		_, sent = read(diskOnly)
		mcpCheck.Equal(t, []map[string]string{{"region": "reg-a", "kind": "disk"}}, sent)
		bogus := "otherRegions=" + opsRegionCursor{State: "left", Kind: "bogus", Queue: []string{"reg-a"}}.encode()
		for query, field := range map[string]string{diskOnly + "&kind=server": "otherRegions", "kind=region&region=reg-a": "kind", bogus: "otherRegions"} {
			refused := relaytestHTTP(router, "alice").Request(http.MethodGet, path+query, nil)
			mcpCheck.True(t, strings.Contains(refused.Body.String(), `"field":"`+field+`"`), query, refused.Body.String())
		}

		// A computer that goes offline ends the batch; the rest stays queued.
		silent, unplug = false, true
		rest, sent = read(others)
		mcpCheck.Equal(t, []map[string]string{list, {"region": "reg-b"}}, sent)
		mcpCheck.Equal(t, []string{"reg-b 乙地 ok"}, states(rest))
		queued, valid := decodeOpsRegionCursor(rest.OtherRegions, "", nil)
		mcpCheck.True(t, valid && rest.RegionsLeft == 1)
		mcpCheck.Equal(t, []string{"reg-c"}, queued.Queue)
		unplug = false
		host := daemon.addonHost
		daemon = seedOwnedMachine(app, "user-alice", "m-mcp-fixture", "")
		daemon.addonHost, daemon.mcpServicesCap = host, true

		// A default region alone does not make a service regional.
		_, err = app.mcp.store.db.ExecContext(t.Context(), `UPDATE mcp_service_tools SET input_schema=? WHERE service_id=? AND tool_name='list_resources'`,
			[]byte(`{"type":"object","properties":{"region":{"default":"reg-a"},"kind":{"enum":["server"]}}}`), got.ServiceID)
		mcpCheck.NoError(t, err)
		plain, sent := read("region=reg-b&" + others)
		mcpCheck.Equal(t, []map[string]string{{}}, sent)
		mcpCheck.True(t, plain.Regions == nil && plain.OtherRegions == "" && plain.KindOptions == nil)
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

	t.Run("package overview and credential health", func(t *testing.T) {
		serveSignedAddonFixture(t, app, "official", "1.0.0", `,"credentials":{"type":"token",
			"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
			"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`,
			addonFixtureOptions{category: "ops", name: "overview", prefix: "overview",
				tools: `{"probe":{"risk":"read","role":"health","label":{"en":"Health"}},
					"list_resources":{"risk":"read","role":"resources","label":{"en":"Resources"}}}`})
		// With a custody application the key is chosen there, never typed here.
		vault.secret = `{"v":2,"fields":{"token":"overview-fixture"}}`
		candidate, _, err := app.opsCatalogCandidate(t.Context(), "overview")
		mcpCheck.NoError(t, err)
		request := addonInstallInput{Name: "overview", Policy: defaultOpsPolicy(), IdempotencyKey: "ops-overview"}
		request.PreviewHash = candidate.preview(request).PreviewHash
		installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice", via: "web"}, request)
		mcpCheck.NoError(t, err)
		if installed.Plugin == nil {
			t.Fatal("overview plugin was not installed")
		}
		service := struct{ ServiceID string }{installed.Plugin.ServiceID}
		bound := web.Request(http.MethodPost, "/v1/mcp/services/"+service.ServiceID+"/binding/token", MCPBindingTokenInput{CredentialRef: "mb_fixture"})
		mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
		stored, err := app.mcp.store.getService(t.Context(), service.ServiceID)
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, app, stored.AddonInstallID)
		client := app.mcp.upstream.outbound.client
		prior := client.Transport
		defer func() { client.Transport = prior }()
		var resourcesDenied atomic.Bool
		var asked atomic.Int32
		flowTestVendor(app, func(tool string, _ gin.H, _ []byte) any {
			asked.Add(1)
			if tool != "list_resources" {
				return gin.H{"account": "Fixture"}
			}
			if resourcesDenied.Load() {
				return flowTestReply{broken: "denied"}
			}
			return json.RawMessage(`{"status":"ok","rows":[{"id":"fixture","name":"Fixture"}]}`)
		})
		checkHealth := func(health, code string) wire.OpsConnection {
			t.Helper()
			response := web.Request(http.MethodGet, "/v1/ops/overview?refresh=1", nil)
			mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var view wire.OpsOverview
			mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &view))
			mcpCheck.Len(t, view.Connections, 1)
			mcpCheck.Equal(t, health, view.Connections[0].Health)
			mcpCheck.Equal(t, code, view.Connections[0].HealthCode)
			return view.Connections[0]
		}
		before := checkHealth("ok", "")
		// 先列名称、再按连接读：列名称时不向服务商发任何请求。
		read := func(args string) wire.OpsConnection {
			t.Helper()
			value, err := app.callOpsTool(t.Context(), mcpCaller{member: "user-alice", attended: true, via: "web"}, sessiontools.GetOpsOverview, json.RawMessage(args))
			mcpCheck.NoError(t, err)
			view := value.(wire.OpsOverview)
			mcpCheck.Len(t, view.Connections, 1)
			return view.Connections[0]
		}
		askedBefore := asked.Load()
		named := read(`{"probe":false,"refresh":true}`)
		mcpCheck.Equal(t, askedBefore, asked.Load(), "listing the connections asked the service")
		mcpCheck.True(t, named.Pending)
		mcpCheck.Equal(t, before.Name, named.Name)
		mcpCheck.Equal(t, "ok", read(`{"serviceId":"`+service.ServiceID+`","refresh":true}`).Health)
		resourcesDenied.Store(true)
		after := checkHealth("partial", "ops_permission_denied")
		mcpCheck.Equal(t, before.Resources.Rows, after.Resources.Rows)
		vault.err = ext.OpsNeedsYou{Reason: "escrow"}
		_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_bindings SET credential_ref='fixture-ref', secret_ct=NULL WHERE service_id=? AND member='user-alice'", service.ServiceID)
		mcpCheck.NoError(t, err)
		checkHealth("needs_you", "escrow")
		vault.err = fmt.Errorf("vault release: %w", ext.ErrOpsCredentialUnusable)
		checkHealth("needs_you", "credential_unusable")
		trial := web.Request(http.MethodPost, "/v1/ops/connections/"+service.ServiceID+"/test", nil)
		mcpCheck.Equal(t, http.StatusOK, trial.Code, trial.Body.String())
		mcpCheck.Contains(t, trial.Body.String(), `"healthCode":"credential_unusable"`)
		var probes int
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM ops_calls WHERE service_id=?", service.ServiceID).Scan(&probes))
		mcpCheck.Equal(t, 0, probes)
		vault.err = nil
	})

	t.Run("package error and dispatch outcomes", func(t *testing.T) {
		for _, test := range []struct {
			risk, returned, status, code string
		}{
			{"read", "fixture_private_code", "failed", "ops_upstream_rejected"},
			{"read", "ops_outcome_unknown", "failed", "ops_upstream_rejected"},
			{"write", "ops_outcome_unknown", "unknown", "ops_outcome_unknown"},
		} {
			response, err := json.Marshal(gin.H{
				"content": []gin.H{}, "isError": true, "structuredContent": gin.H{"code": test.returned},
			})
			mcpCheck.NoError(t, err)
			result, err := formatAddonResult(response, "Ops fixture", test.risk, true, false, mcpCredential{})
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
		// A code of the plugin's own comes back as the plugin's result, not as a refusal.
		refused := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_reject"})
		mcpCheck.Equal(t, "", refused.ErrorCode)
		mcpCheck.Contains(t, string(refused.Data), "fixture error")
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
	t.Run("C3 app undeclared core and plugin read records", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		view := []byte(`<!doctype html><html><body>ops</body></html>`)
		appDecl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"运维","en":"Ops"}}],"entry":"main","uses":["category:ops","kite:kite_get_ops_overview"],"nav":{"default":"shown"}},"requires":[]`
		thirdOrigin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "thirdops", prefix: "thirdops",
			category: "ops", tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`})
		installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, thirdOrigin, "app-record-third"))
		serveSignedAddonFixture(t, app, "builtin", "1.0.1", "", addonFixtureOptions{name: "ops", prefix: "ops", category: "ops",
			protocol: "1.1", servers: `{}`, tools: `{}`, app: appDecl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: "opsfixture", prefix: "opsfixture",
			category: "ops", tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`})
		official := installAddonFixture(t, app, router, "alice", func() addonInstallInput {
			preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "opsfixture"})
			mcpCheck.NoError(t, err)
			return addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
				RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "app-record-official"}
		}())
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "ops"})
		mcpCheck.NoError(t, err)
		builtin, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "app-record-builtin",
		})
		mcpCheck.NoError(t, err)
		appID := builtin.Plugin.InstallID
		awaitAddonActive(t, app, appID)
		web := relaytestHTTP(router, "alice")
		granted := web.Request(http.MethodPost, "/v1/plugins/"+appID+":set-permissions", gin.H{"choices": gin.H{"ops_view": "allow"}})
		mcpCheck.Equal(t, http.StatusOK, granted.Code, granted.Body.String())
		call := func(key, name string) wire.AppCallReply {
			t.Helper()
			res := web.Request(http.MethodPost, "/v1/apps/"+appID+"/calls", wire.AppCallRequest{
				View: "main", Name: name, Arguments: json.RawMessage(`{}`), IdempotencyKey: key,
			})
			mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
			var reply wire.AppCallReply
			mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &reply))
			return reply
		}
		countAppCalls := func() int {
			var n int
			mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM ops_calls WHERE app_install_id=?", appID).Scan(&n))
			return n
		}
		auditCount := func() int { return len(app.audit.Query(AuditQuery{Kind: "app.call_undeclared", Limit: 100})) }
		beforeCalls, beforeAudit := countAppCalls(), auditCount()
		undeclared := call("app:undeclared", "kite_set_ops_policy")
		mcpCheck.Equal(t, "failed", undeclared.Status)
		mcpCheck.Equal(t, wire.AppErrToolUndeclared, undeclared.Code)
		mcpCheck.Equal(t, beforeCalls, countAppCalls())
		mcpCheck.Equal(t, beforeAudit+1, auditCount())
		third := call("app:third", "thirdops_read")
		mcpCheck.Equal(t, wire.AppErrToolUndeclared, third.Code)
		mcpCheck.Equal(t, beforeCalls, countAppCalls())
		mcpCheck.Equal(t, beforeAudit+2, auditCount())
		coreRead := call("app:core-read", "kite_get_ops_overview")
		mcpCheck.Equal(t, "done", coreRead.Status, string(coreRead.Result))
		mcpCheck.Equal(t, beforeCalls, countAppCalls(), "core tool must not enter ops_calls")
		pluginRead := call("app:plugin-read", "opsfixture_read")
		mcpCheck.Equal(t, "done", pluginRead.Status, string(pluginRead.Result))
		mcpCheck.Equal(t, beforeCalls+1, countAppCalls())
		var via, install, status string
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), `SELECT via, app_install_id, status FROM ops_calls WHERE app_install_id=? ORDER BY created_at_ms DESC, id DESC LIMIT 1`, appID).
			Scan(&via, &install, &status))
		mcpCheck.Equal(t, "app", via)
		mcpCheck.Equal(t, appID, install)
		mcpCheck.Equal(t, "succeeded", status)
		page := web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+official.ServiceID, nil)
		var calls wire.OpsCallsPage
		mcpCheck.NoError(t, json.Unmarshal(page.Body.Bytes(), &calls))
		found := false
		for _, row := range calls.Calls {
			if row.Who.Kind == "app" {
				found = true
				mcpCheck.True(t, row.Who.AppName != "")
			}
		}
		mcpCheck.True(t, found)
	})

	t.Run("ops catalog keeps the core-compatible release", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		product := buildVersion
		t.Cleanup(func() { buildVersion = product })
		buildVersion = "v0.56.0"
		app.readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
		}
		creds := `,"credentials":{"type":"token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
			"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`
		tools := `{"read":{"risk":"read","label":{"en":"Read"}}}`
		servers := `{"main":{"type":"streamable-http","url":"https://opskeep.example/mcp"}}`
		serveSignedAddonFixture(t, app, "official", "1.0.0", creds, addonFixtureOptions{name: "opskeep", prefix: "opskeep",
			category: "ops", tools: tools, servers: servers, minCore: "0.56.0"})
		serveSignedAddonFixture(t, app, "official", "2.0.0", creds, addonFixtureOptions{name: "opskeep", prefix: "opskeep",
			category: "other", tools: tools, servers: servers, minCore: "0.57.0"})
		reply := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/ops/catalog", nil)
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		var view struct{ Entries []wire.OpsCatalogItem }
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &view))
		found := false
		for _, entry := range view.Entries {
			if entry.ID == "opskeep" {
				found = true
			}
		}
		mcpCheck.True(t, found, reply.Body.String())
	})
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
