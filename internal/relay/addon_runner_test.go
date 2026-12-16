package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// C17 checks the authenticated runner entry before any package is prepared.
func TestRunnerRefusesThirdParty(t *testing.T) {
	const token = "fixture-runner-token"
	dir := t.TempDir()
	runner := newPluginRunner(token, dir)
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
	serve := func(method, endpoint, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, endpoint, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		reply := httptest.NewRecorder()
		runner.routes().ServeHTTP(reply, request)
		return reply
	}
	// A call whose budget is shorter than its timeout is answered without preparing or running.
	digest := strings.Repeat("ab", 32)
	reply := serve(http.MethodPost, "/v1/run", `{"source":"official","prepare":{"signed":true,"installId":"ad_fixture","prepareId":"p1",
		"name":"mosaic","version":"1.0.0","manifestSha256":"`+digest+`","artifact":{"url":"https://plugins.lumenlan.com/m.zip","sha256":"`+digest+`"}},
		"invoke":{"reqId":"r1","installId":"ad_fixture","version":"1.0.0","server":"mosaic","tool":"read","timeoutMs":3000,"budgetMs":2999}}`)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	mcpCheck.JSONEq(t, `{"result":{"reqId":"r1","code":"plugin_unavailable","retryAfterSec":1}}`, reply.Body.String())
	mcpCheck.Len(t, runner.packages, 0)
	mcpCheck.NoError(t, os.MkdirAll(filepath.Join(dir, "data", "ad_fixture"), 0o700))
	reply = serve(http.MethodGet, "/v1/inventory", "")
	mcpCheck.JSONEq(t, `{"held":[],"data":["ad_fixture"]}`, reply.Body.String())
	app, router, _ := setupMCP(t)
	origin := serveAddonFixture(t, app, "1.0.0", "", nil)
	web := relaytestHTTP(router, "alice")
	reply = web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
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
