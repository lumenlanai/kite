package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type walkthroughCredentialVault struct{ frameTestPlugin }

func (walkthroughCredentialVault) UseMCPCredential(_ context.Context, member, ref, service string) ([]byte, error) {
	if member != "user-alice" || ref != "fixture-ref" || service != addonServiceID(member, "walkthrough") {
		return nil, ext.ErrMCPCredentialGone
	}
	return []byte(`{"v":2,"fields":{"token":"mosaic-vault-fixture"}}`), nil
}

// C24 drives the package lifecycle through the session's MCP tools.
func TestAgentWalkthroughViaMCP(t *testing.T) {
	app, router, daemon := setupMCP(t, newOpsChooserFixture(opsChooserVaultReply), walkthroughCredentialVault{frameTestPlugin{name: "walkthrough-vault"}})
	serveOfficialCredentialFixture(t, app)
	client := app.mcp.upstream.outbound.client
	fixture := client.Transport
	var requests atomic.Int32
	client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		if req.Header.Get("Authorization") != "Bearer mosaic-vault-fixture" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		return fixture.RoundTrip(req)
	})
	call := func(method string, input any) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", method, input)
	}
	mcpCheck.Contains(t, string(call(sessiontools.SearchPlugins, gin.H{"query": "Mosaic"}).Data), `"name":"mosaic"`)
	mcpCheck.Contains(t, string(call(sessiontools.GetPlugin, gin.H{"name": "mosaic"}).Data), `"version":"1.0.0"`)
	mcpCheck.Contains(t, string(call(sessiontools.ListOpsCredentials, gin.H{"plugin": "mosaic"}).Data), `"credentialId":"c_prod"`)
	input := gin.H{"name": "mosaic", "reason": "Read fixture report", "credentialId": "c_prod",
		"runOn": gin.H{"kind": "remote"}, "idempotencyKey": "walkthrough"}
	result := call(sessiontools.InstallPlugin, input)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, result.Status, result.Message)
	var pending wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(result.Data, &pending))
	mcpCheck.Equal(t, "needs_confirmation", pending.Status)
	if pending.Preview == nil {
		t.Fatal("installation approval has no preview")
	}
	mcpCheck.Contains(t, string(call(sessiontools.InstallPlugin, input).Data), pending.CallID)
	input["idempotencyKey"] = "walkthrough-other"
	var other wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(call(sessiontools.InstallPlugin, input).Data, &other))
	mcpCheck.True(t, other.CallID != "" && other.CallID != pending.CallID)
	serviceID := addonServiceID("user-alice", "walkthrough")
	var count int
	mcpCheck.NoError(t, app.mcp.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM mcp_services WHERE id=?", serviceID).Scan(&count))
	mcpCheck.Equal(t, 0, count)
	web := relaytestHTTP(router, "alice")
	approved := web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm",
		gin.H{"previewHash": pending.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	var receipt struct {
		Result wire.PluginInstallResult
	}
	mcpCheck.NoError(t, json.Unmarshal(approved.Body.Bytes(), &receipt))
	if receipt.Result.Plugin == nil {
		t.Fatal("confirmation did not install the plugin")
	}
	id := receipt.Result.Plugin.InstallID
	mcpCheck.Equal(t, serviceID, receipt.Result.Plugin.ServiceID)
	mcpCheck.Equal(t, "needs_binding", receipt.Result.Plugin.CredentialState)
	mcpCheck.NotEmpty(t, receipt.Result.ConnectCard)
	card, found, err := app.decisions.GetDecision(t.Context(), "user-alice", receipt.Result.ConnectCard)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Contains(t, card.Context, `"id":"c_prod"`)
	app.sweepAddonPreparations(t.Context(), time.Now().Add(61*time.Minute))
	mcpCheck.Equal(t, int32(0), requests.Load())
	bind := "/v1/mcp/services/" + serviceID + "/binding/token"
	badBind := web.Request(http.MethodPost, bind, MCPBindingTokenInput{CredentialRef: "c_prod"})
	mcpCheck.Contains(t, badBind.Body.String(), "mcp_credential_not_found")
	bound := web.Request(http.MethodPost, bind, MCPBindingTokenInput{CredentialRef: "fixture-ref"})
	mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String(), "fixture requests", requests.Load())
	mcpCheck.True(t, requests.Load() > 0, "binding did not probe the mock upstream")
	awaitAddonActive(t, app, id)
	mcpCheck.Contains(t, string(call(sessiontools.GetPlugin, gin.H{"installId": id}).Data), `"credentialState":"ready"`)
	got := call(wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_read"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, got.Status, got.Message)
	mcpCheck.Contains(t, string(got.Data), "fixture result")
	for range 2 {
		interference := newOpsCall("user-alice", "s-mcp-fixture", "", "session", json.RawMessage(`{}`))
		interference.setTool(mcpService{ID: addonServiceID("user-alice", "different-plugin"), Scope: "user", ScopeID: "user-alice"},
			mcpCatalogTool{Name: "other", Risk: "read"}, json.RawMessage(`{}`))
		interference.Status, interference.AddonVersion = "succeeded", "2.0.0"
		mcpCheck.NoError(t, insertOpsCall(t.Context(), app.opsCalls().db, interference))
	}
	history := call(sessiontools.ListOpsCalls, gin.H{"installId": id})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, history.Status, history.Message)
	var page wire.OpsCallsPage
	mcpCheck.NoError(t, json.Unmarshal(history.Data, &page))
	mcpCheck.Len(t, page.Calls, 2)
	for _, entry := range page.Calls {
		mcpCheck.Equal(t, serviceID, entry.ServiceID)
	}
	removed := call(sessiontools.UninstallPlugin, gin.H{"installId": id, "reason": "Finished checking the report"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, removed.Status, removed.Message)
	pending = wire.PluginInstallResult{}
	if json.Unmarshal(removed.Data, &pending) == nil && pending.Status == "needs_confirmation" {
		approved = web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm",
			gin.H{"previewHash": pending.Preview.PreviewHash})
		mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	}
	readback := web.Request(http.MethodGet, "/v1/plugins/"+id, nil)
	mcpCheck.Equal(t, http.StatusNotFound, readback.Code, readback.Body.String())
	mcpCheck.NotContains(t, string(call(wire.MethodMCPServicesList, nil).Data), "mosaic_read")
	external := relaytestHTTP(router, web.AgentBearer(t, "plugin lifecycle", "sessions.write", "review.request"))
	mcpCheck.True(t, external.Tool(t, sessiontools.InstallPlugin, gin.H{"name": "mosaic", "reason": "Verify the external entry", "idempotencyKey": "walkthrough-http"}, &pending))
	if pending.Preview == nil {
		t.Fatal("external install did not open an approval card")
	}
	mcpCheck.Equal(t, "needs_confirmation", pending.Status)
	approved = web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())

	names := regexp.MustCompile(`\bkite_[a-z][a-z0-9_]*\b`)
	tools := app.userSessionTools()
	for _, section := range sessiontools.KiteSkill().Sections {
		if section.ID != "plugins" {
			continue
		}
		for _, name := range names.FindAllString(section.Body, -1) {
			mcpCheck.True(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == name }) ||
				app.mcpManagementAllowed(Identity{Actor: "user-alice"}, nil, name), name)
		}
	}
}
