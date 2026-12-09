package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func TestOpsCallConfirmRunsOnce(t *testing.T) {
	app, router, daemon := setupMCP(t)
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
	upstream.mu.Lock()
	before := upstream.callAttempts
	upstream.mu.Unlock()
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
	upstream.mu.Lock()
	after := upstream.callAttempts
	upstream.mu.Unlock()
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
}

func TestOpsCallsRecordEveryOutcome(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "ops-vault-fixture"}}
	app, router, daemon := setupMCP(t, vault)
	upstream := &mcpTestCatalog{publicCatalog: true}
	server := httptest.NewServer(http.HandlerFunc(upstream.serve))
	t.Cleanup(server.Close)
	svc := mcpTestService(t, router, "alice", MCPServiceInput{Scope: "user", Name: "opslog", DisplayName: "Reports", Endpoint: server.URL,
		Auth: MCPAuthInput{Kind: "token", TokenHeader: "X-Fixture-Token"}})
	web := relaytestHTTP(router, "alice")
	call := func(name, arg string) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
			wire.MCPServicesCall{Name: "opslog__" + name, Arguments: json.RawMessage(arg)})
	}
	mcpCheck.Equal(t, "mcp_binding_required", call("report_read", `{}`).ErrorCode)
	bound := web.Request(http.MethodPost, "/v1/mcp/services/"+svc.ID+"/binding/token", MCPBindingTokenInput{Token: "ops-record-fixture"})
	mcpCheck.Equal(t, http.StatusOK, bound.Code)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call("report_read", `{}`).Status)
	upstream.mu.Lock()
	upstream.nextCallStatus = http.StatusInternalServerError
	upstream.mu.Unlock()
	mcpCheck.NotEmpty(t, call("report_read", `{}`).ErrorCode)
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
		statuses = append(statuses, row.Status)
	}
	mcpCheck.ElementsMatch(t, []string{"denied", "succeeded", "failed", "rejected", "expired", "succeeded"}, statuses)
	mcpCheck.NotContains(t, response.Body.String(), "ops-record-fixture")
	other := web.Request(http.MethodGet, "/v1/ops/calls?serviceId="+svc.ID+"&sessionId=other-session", nil)
	mcpCheck.Contains(t, other.Body.String(), `"calls":[]`)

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
	_, err := app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_bindings SET credential_ref='fixture-ref' WHERE service_id=? AND member='user-alice'", service.ServiceID)
	mcpCheck.NoError(t, err)
	checkHealth("needs_you", "ops_needs_you")
	var probes int
	mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM ops_calls WHERE service_id=?", service.ServiceID).Scan(&probes))
	mcpCheck.Equal(t, 0, probes, "overview probes should not add operation rows")
}
