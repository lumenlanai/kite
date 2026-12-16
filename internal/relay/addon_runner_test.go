package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// C17 checks the authenticated runner entry before any package is prepared.
func TestRunnerRefusesThirdParty(t *testing.T) {
	const token = "fixture-runner-token"
	runner := newPluginRunner(token, t.TempDir())
	t.Cleanup(func() { _ = runner.host.Close() })
	for _, tc := range []struct {
		auth   string
		source string
		status int
	}{
		{"", "official", http.StatusUnauthorized},
		{token, "third_party", http.StatusForbidden},
		{token, "official", http.StatusBadRequest},
	} {
		body := []byte(`{"source":"` + tc.source + `","prepare":{"signed":true,"installId":"ad_fixture","version":"1.0.0","artifact":{"url":"https://invalid.example/plugin.zip"}}}`)
		for _, endpoint := range []string{"/v1/prepare", "/v1/run"} {
			request := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer "+tc.auth)
			reply := httptest.NewRecorder()
			runner.routes().ServeHTTP(reply, request)
			mcpCheck.Equal(t, tc.status, reply.Code, endpoint)
		}
		mcpCheck.Len(t, runner.packages, 0)
	}
	app, router, _ := setupMCP(t)
	origin := serveAddonFixture(t, app, "1.0.0", "", nil)
	web := relaytestHTTP(router, "alice")
	reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var input wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &input))
	reply = web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{
		InspectID: input.InspectID, PreviewHash: input.PreviewHash,
		RunOn: wire.PluginRunOn{Kind: "cloud"}, IdempotencyKey: "cloud-fixture",
	})
	mcpCheck.Equal(t, http.StatusUnprocessableEntity, reply.Code, reply.Body.String())
	mcpCheck.Contains(t, reply.Body.String(), "plugin_run_location_not_allowed")
	mcpCheck.False(t, addonRunnerURL("http://runner.example:8790"))
}
