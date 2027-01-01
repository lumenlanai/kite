package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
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
	preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopcalls"})
	mcpCheck.NoError(t, err)
	// A dependency that cannot be had stops the install before anything.
	refused := web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		PlanHash: preview.PlanHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "calls-first"})
	mcpCheck.Contains(t, refused.Body.String(), "plugin_dependency_unavailable")
	without := false
	result, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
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
	read := call("barge_read", "read")
	mcpCheck.Equal(t, "done", read.Status, read.Code)
	mcpCheck.Equal(t, wire.AppErrToolUndeclared, call("barge_unrated", "undeclared").Code)
	drop := call("barge_drop", "drop")
	mcpCheck.Equal(t, "needs_confirmation", drop.Status, drop.Code)
	record, err := app.opsCalls().get(t.Context(), drop.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, id, record.AppInstallID)
	// A name an earlier dependency holds is not taken over by a later one.
	serveSignedAddonFixture(t, app, "official", "7.0.0", "", addonFixtureOptions{name: "tug", prefix: "skiff",
		tools: strings.Replace(loopToolsFixture, `{"read"`, `{"reject":{"risk":"read","label":{"en":"Reject"}},"missing":{"risk":"read","label":{"en":"Missing"}},"read"`, 1)})
	publishLoopApp(t, app, "looptug", "7.1.0", strings.Replace(loopDependency("tug", "1.0.0", false), `"drop"`, `"drop","reject","missing"`, 1), loopDependency("skiff", "1.0.0", true))
	_, result = installLoopApp(t, web, "looptug", "tug-first", "", "")
	awaitNamedAddon(t, app, "user-alice", "tug")
	id = result.Plugin.InstallID
	awaitAddonActive(t, app, id)
	first := call("skiff_read", "first")
	mcpCheck.Equal(t, "done", first.Status, first.Code)
	mcpCheck.True(t, first.Detail == nil)
	// A refusal reaches the application in the plugin's own words, whether or
	// not its code is one of ours, and without the secret in them.
	for tool, code := range map[string]string{"skiff_reject": "fixture_private_code", "skiff_missing": "not_found"} {
		refused := call(tool, tool)
		mcpCheck.Equal(t, code, refused.Code)
		mcpCheck.Equal(t, &wire.AppCallDetail{Source: "plugin", Message: "fixture error with [REDACTED:api-key]", Field: "items[2].text"}, refused.Detail)
	}
}

// An application's settings are one document that it and agents share: writes
// are conditional on the version, bounded, never hold secrets, and belong to
// the application alone.
func TestAppDataConflict(t *testing.T) {
	app, router, daemon := setupMCP(t)
	var ids []string
	for _, name := range []string{"notes", "journal"} {
		decl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main",
			"uses":["kite:kite_get_app_data","kite:kite_set_app_data","kite:kite_get_plugin"]},"requires":[]`
		origin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: name, prefix: name, protocol: "1.1", app: decl,
			views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>app</p>")}})
		ids = append(ids, installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, name)).InstallID)
	}
	call := func(name string, args gin.H) wire.AppCallReply {
		reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/apps/"+ids[0]+"/calls",
			gin.H{"view": "main", "name": name, "arguments": args, "idempotencyKey": ""})
		var out wire.AppCallReply
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		return out
	}
	write := func(key string, value any, version int) wire.AppCallReply {
		return call("kite_set_app_data", gin.H{"key": key, "value": value, "expectedVersion": version})
	}
	agent := func(method string, args gin.H) wire.ActionToolResponse {
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", method, args)
	}
	set := func(name, key string, value any, version int) string {
		return agent(sessiontools.SetAppData, gin.H{"app": name, "key": key, "value": value, "expectedVersion": version}).ErrorCode
	}
	stored := func(name string) string { return string(agent(sessiontools.GetAppData, gin.H{"app": name}).Data) }
	first := make(chan wire.AppCallReply, 4)
	for i := range cap(first) {
		go func() { first <- write("first"+strconv.Itoa(i), i, 0) }()
	}
	codes := map[string]int{}
	for range cap(first) {
		codes[(<-first).Code]++
	}
	mcpCheck.Equal(t, map[string]int{"": 1, wire.AppErrDataConflict: 3}, codes)
	mcpCheck.Contains(t, stored("notes"), `"version":1`)
	mcpCheck.Contains(t, string(write("late", 1, 0).Result), `"currentVersion":1`)

	mcpCheck.Equal(t, "", set("notes", "site", "from-agent", 1))
	mcpCheck.Contains(t, string(call("kite_get_app_data", gin.H{}).Result), "from-agent")
	stale := agent(sessiontools.SetAppData, gin.H{"app": "notes", "key": "site", "value": "x", "expectedVersion": 1})
	mcpCheck.Equal(t, wire.AppErrDataConflict, stale.ErrorCode)
	mcpCheck.Contains(t, string(stale.Detail), `"currentVersion":2`)

	// Secrets, reserved keys and oversize values leave the document as it was.
	secret := "sk-proj-" + strings.Repeat("a1", 12)
	for key, value := range map[string]any{"note": gin.H{"text": "line\n" + secret}, "login": gin.H{"password": "x"}, secret: 1} {
		refused := write(key, value, 2)
		mcpCheck.Equal(t, wire.AppErrSecretContent, refused.Code)
		mcpCheck.NotContains(t, string(refused.Result), secret)
	}
	mcpCheck.Equal(t, wire.AppErrDataReserved, write("links:one", 1, 2).Code)
	mcpCheck.Equal(t, wire.AppErrDataReserved, set("notes", "links:one", 1, 2))
	mcpCheck.Equal(t, wire.AppErrDataTooLarge, write("big", strings.Repeat("a", appDataKeyBytes), 2).Code)
	version := 2
	for ; version < 2+appDataMaxBytes/appDataKeyBytes-1; version++ {
		mcpCheck.Equal(t, "", write("big"+strconv.Itoa(version), strings.Repeat("a", appDataKeyBytes-8), version).Code)
	}
	full := stored("notes")
	mcpCheck.Equal(t, wire.AppErrDataTooLarge, write("over", strings.Repeat("a", appDataKeyBytes-8), version).Code)
	mcpCheck.Equal(t, full, stored("notes"))
	mcpCheck.Equal(t, "", write("site", nil, version).Code)
	mcpCheck.NotContains(t, stored("notes"), "from-agent")

	// One application cannot reach another; an agent can reach either.
	mcpCheck.Equal(t, "mcp_input_invalid", call("kite_get_app_data", gin.H{"app": "journal"}).Code)
	mcpCheck.Equal(t, "not_found", call("kite_get_plugin", gin.H{"installId": ids[1]}).Code)
	mcpCheck.Contains(t, string(call("kite_get_plugin", gin.H{}).Result), ids[0])
	mcpCheck.Contains(t, stored("journal"), `"values":{},"version":0`)
	mcpCheck.Equal(t, "", set("journal", "site", "other", 0))
	// A repeated field name cannot carry a secret past the checks: what is kept
	// is what was checked, with numbers as written.
	mcpCheck.Equal(t, wire.AppErrSecretContent, set("journal", "dup", json.RawMessage(`{"a":1,"a":{"password":"x"}}`), 1))
	// The database folds repeated names by itself; the write's own reply would not.
	dup := agent(sessiontools.SetAppData, gin.H{"app": "journal", "key": "dup", "expectedVersion": 1,
		"value": json.RawMessage(`{"a":{"password":"x"},"a":9007199254740993}`)})
	mcpCheck.Equal(t, "", dup.ErrorCode)
	mcpCheck.NotContains(t, string(dup.Data), "password")
	mcpCheck.Contains(t, stored("journal"), `"dup":{"a":9007199254740993}`)

	audit, err := json.Marshal(app.audit.Query(AuditQuery{Actor: "user-alice", MaxRows: 200}))
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(audit), "app.data_set")
	for _, content := range []string{secret, "from-agent", "aaaaaaaa"} {
		mcpCheck.NotContains(t, string(audit), content)
	}
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", ids[0], "web"))
	var left int
	mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM addon_app_state WHERE install_id=?", ids[0]).Scan(&left))
	mcpCheck.Equal(t, 0, left)
}
