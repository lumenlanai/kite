package relay

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestAppViewSandbox(t *testing.T) {
	// First: it resets the database the rest of this case is built on.
	t.Run("dependency tools", testAppDependencyCalls)
	app, router, _ := setupMCP(t)
	view := []byte(`<!doctype html><html><head><style>body{color:red}</style></head><body><p>calendar</p></body></html>`)
	appDecl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"日历","en":"Calendar"}}],"entry":"main","uses":["self:*"],"nav":{"default":"shown"}},"requires":[]`
	origin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "calapp", prefix: "calapp",
		protocol: "1.1", app: appDecl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
	installed := installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, "app-http"))
	id := installed.InstallID
	defer func() { mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web")) }()
	alice, bob, guest := relaytestHTTP(router, "alice"), relaytestHTTP(router, "bob"), relaytestHTTP(router, "")
	openPath := "/v1/apps/" + id + "/views/main:open"
	opened := alice.Request(http.MethodPost, openPath, nil)
	mcpCheck.Equal(t, http.StatusOK, opened.Code, opened.Body.String())
	var ticket wire.AppViewTicket
	mcpCheck.NoError(t, json.Unmarshal(opened.Body.Bytes(), &ticket))
	mcpCheck.True(t, len(ticket.URL) > len("/v1/apps/views/") && ticket.Sha256 != "" && ticket.Version == "1.0.0")
	evil := httptest.NewRequest(http.MethodPost, openPath, nil)
	evil.Header.Set("Origin", "https://evil.example")
	denied := httptest.NewRecorder()
	alice.ServeHTTP(denied, evil)
	mcpCheck.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
	mcpCheck.Contains(t, denied.Body.String(), "user_identity_required")
	doc := guest.Request(http.MethodGet, ticket.URL, nil)
	mcpCheck.Equal(t, http.StatusOK, doc.Code)
	mcpCheck.Equal(t, string(view), doc.Body.String())
	for key, want := range map[string]string{
		"Content-Type": "text/html; charset=utf-8",
		"Content-Security-Policy": "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
			"img-src data: blob:; font-src data:; media-src data: blob:; connect-src 'none'; frame-src 'none'; worker-src 'none'; " +
			"object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors https://kite.example",
		"X-Content-Type-Options":       "nosniff",
		"Cache-Control":                "no-store",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Permissions-Policy":           "camera=(), microphone=(), geolocation=(), clipboard-read=(), payment=(), usb=()",
	} {
		mcpCheck.Equal(t, want, doc.Header().Get(key), key)
	}
	mcpCheck.Equal(t, "", doc.Header().Get("Set-Cookie"))
	mcpCheck.Equal(t, http.StatusNotFound, guest.Request(http.MethodGet, ticket.URL, nil).Code, "ticket reused")
	now := time.Now()
	app.appTickets.now = func() time.Time { return now }
	expired := alice.Request(http.MethodPost, openPath, nil)
	mcpCheck.NoError(t, json.Unmarshal(expired.Body.Bytes(), &ticket))
	now = now.Add(61 * time.Second)
	mcpCheck.Equal(t, http.StatusNotFound, guest.Request(http.MethodGet, ticket.URL, nil).Code)
	app.appTickets.now = nil
	uninstalled := alice.Request(http.MethodPost, openPath, nil)
	mcpCheck.NoError(t, json.Unmarshal(uninstalled.Body.Bytes(), &ticket))
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
	mcpCheck.Equal(t, http.StatusNotFound, guest.Request(http.MethodGet, ticket.URL, nil).Code)
	installed = installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, "app-http-2"))
	id = installed.InstallID
	changed := alice.Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
	mcpCheck.NoError(t, json.Unmarshal(changed.Body.Bytes(), &ticket))
	loaded, err := app.addons.getInstall(t.Context(), id)
	mcpCheck.NoError(t, err)
	views := loaded.appViews()
	validViews, _ := json.Marshal(views)
	views[0].Sha256 = strings.Repeat("a", 64)
	raw, _ := json.Marshal(views)
	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE addon_installs SET app_views_json=? WHERE id=?", raw, id)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, http.StatusNotFound, guest.Request(http.MethodGet, ticket.URL, nil).Code)
	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE addon_installs SET app_views_json=? WHERE id=?", validViews, id)
	mcpCheck.NoError(t, err)
	for _, req := range []struct{ user, method, path string }{
		{"bob", http.MethodPost, "/v1/apps/" + id + "/views/main:open"},
		{"bob", http.MethodPost, "/v1/apps/" + id + "/calls"},
		{"bob", http.MethodGet, "/v1/apps/" + id + "/state/main"},
		{"bob", http.MethodPut, "/v1/apps/" + id + "/state/main"},
	} {
		var body any
		if req.method == http.MethodPut {
			body = map[string]any{"state": map[string]any{"bob": true}}
		}
		caller := bob
		if req.user != "bob" {
			caller = alice
		}
		res := caller.Request(req.method, req.path, body)
		mcpCheck.Equal(t, http.StatusNotFound, res.Code, req.method+" "+req.path+" "+res.Body.String())
	}
	statePath := "/v1/apps/" + id + "/state/main"
	mcpCheck.Equal(t, http.StatusOK, alice.Request(http.MethodPut, statePath, map[string]any{"state": map[string]any{"kept": true}}).Code)
	again := bob.Request(http.MethodPut, statePath, map[string]any{"state": map[string]any{"bob": true}})
	mcpCheck.Equal(t, http.StatusNotFound, again.Code)
	var stored wire.AppStateView
	read := alice.Request(http.MethodGet, statePath, nil)
	mcpCheck.NoError(t, json.Unmarshal(read.Body.Bytes(), &stored))
	mcpCheck.Contains(t, string(stored.State), `"kept":true`)
	ticketReq := alice.Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
	mcpCheck.Equal(t, http.StatusOK, ticketReq.Code, ticketReq.Body.String())
	mcpCheck.NoError(t, json.Unmarshal(ticketReq.Body.Bytes(), &ticket))
	mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "calapp", Version: "1.0.0", Reason: json.RawMessage(`null`), SeenAtMS: mcpNow()}))
	defer func() {
		_, _ = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='calapp' AND version='1.0.0'")
	}()
	mcpCheck.Equal(t, http.StatusNotFound, guest.Request(http.MethodGet, ticket.URL, nil).Code, "revoked ticket")
	revokedOpen := alice.Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
	mcpCheck.Equal(t, http.StatusConflict, revokedOpen.Code)
	mcpCheck.Contains(t, revokedOpen.Body.String(), wire.AppErrDisabled)
	revokedCall := alice.Request(http.MethodPost, "/v1/apps/"+id+"/calls", wire.AppCallRequest{View: "main", Name: "calapp_read", Arguments: json.RawMessage(`{}`), IdempotencyKey: "revoked-call"})
	var revokedReply wire.AppCallReply
	mcpCheck.NoError(t, json.Unmarshal(revokedCall.Body.Bytes(), &revokedReply))
	mcpCheck.Equal(t, "failed", revokedReply.Status)
	mcpCheck.Equal(t, wire.AppErrUnavailable, revokedReply.Code)
	if err := app.addons.putAppState(t.Context(), "user-alice", "ad_missing", "main", json.RawMessage(`{}`), time.Now()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("state write after uninstall: %v", err)
	}
}

// testAppDependencyCalls: an app reaches the tools it declared on the trusted
// plugin only, under that plugin's own confirmation rules.
func testAppDependencyCalls(t *testing.T) {
	app, router, _ := setupMCP(t)
	web := relaytestHTTP(router, "alice")
	// A plugin of the same name from an address, installed before the directory had one.
	impostor := installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router,
		serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "barge", prefix: "barge", tools: loopToolsFixture}), "impostor"))
	publishLoopPlugin(t, app, "barge", "1.4.0", "")
	publishLoopApp(t, app, "loopcalls", "2.5.0", loopDependency("barge", "1.0.0", false))
	_, result := installLoopApp(t, web, "loopcalls", "calls-first", "", "")
	mcpCheck.Equal(t, "incomplete barge:failed loopcalls:pending", stepStatuses(result))
	result.Plugin = nil
	preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopcalls"})
	mcpCheck.NoError(t, err)
	without := false
	result, err = app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
		PreviewHash: preview.PreviewHash, IdempotencyKey: "calls-alone", RunOn: wire.PluginRunOn{Kind: "remote"}, WithDependencies: &without})
	mcpCheck.NoError(t, err)
	id := result.Plugin.InstallID
	awaitAddonActive(t, app, id)
	call := func(tool, key string) wire.AppCallReply {
		t.Helper()
		reply := web.Request(http.MethodPost, "/v1/apps/"+id+"/calls", wire.AppCallRequest{View: "main", Name: tool, Arguments: json.RawMessage(`{}`), IdempotencyKey: key})
		var out wire.AppCallReply
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		return out
	}
	mcpCheck.Equal(t, "plugin_dependency_unavailable", call("barge_read", "impostor").Code)
	mcpCheck.Len(t, app.audit.Query(AuditQuery{Kind: "plugin.dependency_blocked", Limit: 10}), 1)
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", impostor.InstallID, "web"))
	_, result = installLoopApp(t, web, "barge", "calls-barge", "", "")
	mcpCheck.Equal(t, "installed", stepStatuses(result))
	awaitNamedAddon(t, app, "user-alice", "barge")
	// A deletion is previewed before it is confirmed.
	upstream := app.mcp.upstream.outbound.client.Transport
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if !bytes.Contains(body, []byte(`"name":"peek"`)) {
			return upstream.RoundTrip(req)
		}
		reply := `{"jsonrpc":"2.0","id":1,"result":{"content":[],"structuredContent":{"deletes":[{"kind":"file","name":"a"}],"lines":[]}}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply)),
			Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})
	read := call("barge_read", "read")
	mcpCheck.Equal(t, "done", read.Status, read.Code)
	mcpCheck.Equal(t, wire.AppErrToolUndeclared, call("barge_unrated", "undeclared").Code)
	drop := call("barge_drop", "drop")
	mcpCheck.Equal(t, "needs_confirmation", drop.Status, drop.Code)
	record, err := app.opsCalls().get(t.Context(), drop.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, id, record.AppInstallID)
}
