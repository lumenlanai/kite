package relay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/wire"
)

// C17 checks the authenticated runner entry before any package is prepared.
func TestRunnerRefusesThirdParty(t *testing.T) {
	if slices.Contains(os.Args, runnerFetchFixture) {
		serveRunnerFetchFixture()
	}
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
	health := serve(http.MethodGet, "/healthz", "")
	mcpCheck.Equal(t, http.StatusNoContent, health.Code)
	mcpCheck.Equal(t, "fetch.v1,file.v1", health.Header().Get("X-Kite-Runner-Caps"))
	// A call whose budget is shorter than its timeout is answered without preparing or running.
	digest := strings.Repeat("ab", 32)
	reply := serve(http.MethodPost, "/v1/run", `{"source":"official","prepare":{"signed":true,"installId":"ad_fixture","prepareId":"p1",
		"name":"mosaic","version":"1.0.0","manifestSha256":"`+digest+`","artifact":{"url":"https://plugins.lumenlan.com/m.zip","sha256":"`+digest+`"}},
		"invoke":{"reqId":"r1","installId":"ad_fixture","version":"1.0.0","packageSha256":"`+digest+`","server":"mosaic","tool":"read","timeoutMs":3000,"budgetMs":2999}}`)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	mcpCheck.JSONEq(t, `{"result":{"reqId":"r1","code":"plugin_unavailable","retryAfterSec":1}}`, reply.Body.String())
	mcpCheck.Len(t, runner.packages, 0)
	mcpCheck.NoError(t, os.MkdirAll(filepath.Join(dir, "data", "ad_fixture"), 0o700))
	reply = serve(http.MethodGet, "/v1/inventory", "")
	mcpCheck.JSONEq(t, `{"held":[],"data":["ad_fixture"]}`, reply.Body.String())
	checkRunnerFetch(t, runner, serve)
	// One package stuck preparing holds up neither another package's call nor its own stop.
	entered := make(chan struct{})
	runner.app.addons.download = &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/stuck.zip") {
			close(entered)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
	})}
	runBody := func(install string) string {
		return `{"source":"official","prepare":{"signed":true,"installId":"` + install + `","prepareId":"p-` + install + `","name":"mosaic",
			"version":"1.0.0","manifestSha256":"` + digest + `","artifact":{"url":"https://plugins.lumenlan.com/` + install + `.zip","sha256":"` + digest + `"}},
			"invoke":{"reqId":"r-` + install + `","installId":"` + install + `","version":"1.0.0","packageSha256":"` + digest + `","server":"mosaic","tool":"read","timeoutMs":3000,"budgetMs":60000}}`
	}
	within := func(what string, do func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- do() }()
		select {
		case reply := <-done:
			return reply
		case <-time.After(10 * time.Second):
			t.Fatalf("%s is held up by another package's preparation", what)
			return nil
		}
	}
	stuck := make(chan *httptest.ResponseRecorder, 1)
	go func() { stuck <- serve(http.MethodPost, "/v1/run", runBody("stuck")) }()
	<-entered
	reply = within("another package's call", func() *httptest.ResponseRecorder { return serve(http.MethodPost, "/v1/run", runBody("other")) })
	mcpCheck.JSONEq(t, `{"result":{"reqId":"r-other","code":"package_missing"}}`, reply.Body.String())
	reply = within("stop", func() *httptest.ResponseRecorder { return serve(http.MethodPost, "/v1/stop", `{"installId":"stuck"}`) })
	mcpCheck.True(t, reply.Code < 300, reply.Code)
	within("the stopped preparation", func() *httptest.ResponseRecorder { return <-stuck })
	mcpCheck.Len(t, runner.packages, 0)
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
	t.Run("a cloud plugin's token stays with the runner", testRunnerFetch)
}

const runnerFetchFixture = "runner-fetch-fixture"

// serveRunnerFetchFixture asks its host for one loopback address and returns the
// host's answer as the tool result.
func serveRunnerFetchFixture() {
	input := bufio.NewScanner(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	for input.Scan() {
		var in struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Meta map[string]json.RawMessage `json:"_meta"`
			}
		}
		if json.Unmarshal(input.Bytes(), &in) != nil {
			os.Exit(2)
		}
		if in.ID == nil {
			continue
		}
		var result any = map[string]any{"protocolVersion": "2025-06-18"}
		if in.Method == "tools/call" {
			var ticket struct{ Ticket string }
			_ = json.Unmarshal(in.Params.Meta["com.lumenlan.kite/fetch"], &ticket)
			_ = output.Encode(map[string]any{"jsonrpc": "2.0", "id": "ask", "method": "com.lumenlan.kite/fetch",
				"params": map[string]any{"ticket": ticket.Ticket, "method": "GET", "url": "https://localhost/"}})
			if !input.Scan() {
				os.Exit(2)
			}
			result = map[string]any{"answer": json.RawMessage(input.Bytes())}
		}
		_ = output.Encode(map[string]any{"jsonrpc": "2.0", "id": in.ID, "result": result})
	}
	os.Exit(0)
}

// checkRunnerFetch: a cloud plugin's requests may not reach this deployment's
// own addresses, and the token is cleared after the call.
func checkRunnerFetch(t *testing.T, runner *pluginRunner, serve func(method, endpoint, body string) *httptest.ResponseRecorder) {
	t.Helper()
	root := t.TempDir()
	exe, err := os.Executable()
	mcpCheck.NoError(t, err)
	name := "fixture-plugin"
	if err := os.Link(exe, filepath.Join(root, name)); err != nil {
		program, err := os.ReadFile(exe)
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, os.WriteFile(filepath.Join(root, name), program, 0o700))
	}
	digest := strings.Repeat("cd", 32)
	key := addonhost.Key{InstallID: "ad_fetch", Version: "1.0.0", PackageSHA256: digest}
	pkg := runnerPackage{root: root, digest: digest, manifestSHA: digest, specs: map[string]addonhost.Spec{"mosaic": {
		Root: root, Data: root, Command: "./" + name, Proxy: true,
		Args: []string{"-test.run=^TestRunnerRefusesThirdParty$", "--", runnerFetchFixture},
	}}}
	runner.mu.Lock()
	runner.packages[key] = pkg
	runner.mu.Unlock()
	defer func() {
		runner.mu.Lock()
		delete(runner.packages, key)
		runner.mu.Unlock()
		runner.host.Stop(key)
	}()
	body := func(extra string) string {
		return `{"source":"official","prepare":{"signed":true,"installId":"ad_fetch","prepareId":"p","name":"mosaic","version":"1.0.0",
			"manifestSha256":"` + digest + `","artifact":{"url":"https://plugins.lumenlan.com/f.zip","sha256":"` + digest + `"}},
			"invoke":{"reqId":"r","installId":"ad_fetch","version":"1.0.0","packageSha256":"` + digest + `","server":"mosaic","tool":"read",
			"arguments":{},"meta":{},"timeoutMs":20000,"budgetMs":60000},
			"fetchCredentials":{"hosts":["localhost"],"header":"Authorization","prefix":"Bearer ","value":"runner-fixture-token"}` + extra + `}`
	}
	reply := serve(http.MethodPost, "/v1/run", body(""))
	mcpCheck.Contains(t, reply.Body.String(), `"code":"fetch_host_denied"`)
	reply = serve(http.MethodPost, "/v1/run", body(`,"credentials":{"apiKey":"delivered"}`))
	mcpCheck.JSONEq(t, `{"result":{"reqId":"r","code":"mcp_input_invalid"}}`, reply.Body.String())
	fetch := &addonRunnerFetch{Hosts: []string{"localhost"}, Header: "Authorization", Value: json.RawMessage(`"runner-fixture-token"`)}
	result := runner.invoke(t.Context(), key, pkg, wire.AddonInvoke{ReqID: "direct", InstallID: key.InstallID, Version: key.Version,
		Server: "mosaic", Tool: "read", Arguments: json.RawMessage(`{}`), Meta: json.RawMessage(`{}`), TimeoutMs: 20000}, nil, fetch)
	mcpCheck.Equal(t, "", result.Code)
	mcpCheck.Equal(t, make(json.RawMessage, len(fetch.Value)), fetch.Value)
}
