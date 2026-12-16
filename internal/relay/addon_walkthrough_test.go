package relay

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// C24 drives the package lifecycle through the session's MCP tools.
func TestAgentWalkthroughViaMCP(t *testing.T) {
	app, router, daemon := setupMCP(t)
	origin := serveAddonFixture(t, app, "1.0.0", "", nil)
	call := func(method string, input any) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", method, input)
	}
	result := call(sessiontools.InstallPlugin, gin.H{"url": origin, "reason": "Read fixture report",
		"runOn": gin.H{"kind": "remote"}, "idempotencyKey": "walkthrough"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, result.Status, result.Message)
	var pending wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(result.Data, &pending))
	mcpCheck.Equal(t, "needs_confirmation", pending.Status)
	if pending.Preview == nil {
		t.Fatal("installation approval has no preview")
	}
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
	awaitAddonActive(t, app, id)
	got := call(wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_read"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, got.Status, got.Message)
	mcpCheck.Contains(t, string(got.Data), "fixture result")
	history := call(sessiontools.ListOpsCalls, gin.H{"installId": id})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, history.Status, history.Message)
	mcpCheck.Contains(t, string(history.Data), `"status":"succeeded"`)
	removed := call(sessiontools.UninstallPlugin, gin.H{"installId": id, "reason": "Finished checking the report"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, removed.Status, removed.Message)
	if json.Unmarshal(removed.Data, &pending) == nil && pending.Status == "needs_confirmation" {
		approved = web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm",
			gin.H{"previewHash": pending.Preview.PreviewHash})
		mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	}
	readback := web.Request(http.MethodGet, "/v1/plugins/"+id, nil)
	mcpCheck.Equal(t, http.StatusNotFound, readback.Code, readback.Body.String())
}
