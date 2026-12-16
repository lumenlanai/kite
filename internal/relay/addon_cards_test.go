package relay

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// C19 reads cards through HTTP after installing and upgrading two packages.
func TestCardsFollowPackageWithoutCoreChange(t *testing.T) {
	app, router, _ := setupMCP(t)
	const cards = `,"cards":[{"id":"stat","position":"plugin_detail","kind":"metric","title":{"en":"Usage"},"tool":"read"},
		{"id":"act","position":"plugin_detail","kind":"actions","title":{"en":"Actions"},"tool":"read"}]`
	origin := serveAddonFixture(t, app, "1.0.0", cards, json.RawMessage(`{"value":2,"extra":"fixture","buttons":[]}`))
	web := relaytestHTTP(router, "alice")
	response := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &preview))
	response = web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{
		InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "card-fixture",
	})
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	if result.Plugin == nil {
		t.Fatal("missing installed plugin")
	}
	id := result.Plugin.InstallID
	path := "/v1/plugins/" + id
	awaitAddonActive(t, app, id)
	response = web.Request(http.MethodGet, path+"/cards?position=plugin_detail", nil)
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	mcpCheck.Contains(t, response.Body.String(), `"value":2`)
	mcpCheck.NotContains(t, response.Body.String(), "extra")
	serveAddonFixture(t, app, "1.1.0", cards, json.RawMessage(`{"value":4,
		"buttons":[{"id":"bad","label":{"en":"Other"},"tool":"different_delete","args":{}}]}`))
	next, err := app.resolveAddonCandidate(t.Context(), addonInstallInput{URL: origin})
	mcpCheck.NoError(t, err)
	response = web.Request(http.MethodPost, path+":upgrade", gin.H{"version": "1.1.0", "previewHash": next.preview(addonInstallInput{}).PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	deadline := time.Now().Add(10 * time.Second)
	for {
		install, err := app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		if install.Version == "1.1.0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upgrade stuck at %s (%s)", install.Version, install.Code.String)
		}
		time.Sleep(20 * time.Millisecond)
	}
	response = web.Request(http.MethodGet, path+"/cards?position=plugin_detail", nil)
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	mcpCheck.Contains(t, response.Body.String(), `"value":4`)
	mcpCheck.Contains(t, response.Body.String(), `"status":"unsupported"`)
	mcpCheck.NotContains(t, response.Body.String(), "different_delete")
}
