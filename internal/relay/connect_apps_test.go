package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

const appSecretMark = "app-secret-marker"

var signInPostPlugin = strings.Replace(signInPlugin, `"issParameter":true`, `"issParameter":true,"clientAuth":"post"`, 1)

func signInFixture(name string) addonFixtureOptions {
	return addonFixtureOptions{name: name, prefix: name, protocol: "1.2", category: "ops",
		tools:   `{"read":{"risk":"read","label":{"en":"Read"}}}`,
		servers: `{"mosaic":{"type":"streamable-http","url":"https://signin.example/mcp"}}`}
}

// installUnconnected installs a plugin that stays installing until its account
// is connected, so there is nothing to wait for yet.
func installUnconnected(t *testing.T, router *gin.Engine, input addonInstallInput) wire.PluginView {
	t.Helper()
	reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins", input)
	var result wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
	mcpCheck.True(t, result.Plugin != nil, reply.Body.String())
	return *result.Plugin
}

// forgetSignIns removes what signing in stored, which later cases count.
func forgetSignIns(t *testing.T, app *App) {
	t.Cleanup(func() {
		_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'")
		mcpCheck.NoError(t, err)
		_, err = app.addons.db.Exec("DELETE FROM oauth_client_apps WHERE client_id IN ('app-client','app-next')")
		mcpCheck.NoError(t, err)
	})
}

func installThirdPartySignIn(t *testing.T, app *App, router *gin.Engine, name, manifest string) wire.PluginView {
	t.Helper()
	origin := serveAddonFixture(t, app, "1.0.0", manifest, nil, signInFixture(name))
	return installUnconnected(t, router, previewAddonFixture(t, router, origin, name))
}

// keyLookupVault is a custody application that can say which key is bound.
type keyLookupVault struct{ *mcpTestCredentialVault }

func (v keyLookupVault) BoundMCPCredential(_ context.Context, member, _ string) (ext.MCPBoundCredential, bool, error) {
	return ext.MCPBoundCredential{ID: "cred-fixture", Name: "Deploy key"}, member == "user-alice", nil
}

// J8: registering the app a plugin signs in with, and finding the key it uses.
func TestConnectAppRegistration(t *testing.T) {
	app, router, _ := setupMCP(t)
	forgetSignIns(t, app)
	serveSignedAddonFixture(t, app, "official", "1.0.0", signInPostPlugin, signInFixture("appofficial"))
	official := installOfficialFixture(t, router, "appofficial")
	other := installThirdPartySignIn(t, app, router, "appother", signInPostPlugin)
	provider := &signInProvider{account: "ann", scope: "read write", ttl: 3600}
	app.mcp.upstream.outbound.client.Transport = provider
	s := &signInCase{t: t, app: app, router: router, provider: provider, plugins: []wire.PluginView{official, other}}

	var replies []string
	put := func(plugin int, client string, confirm bool, status int) string {
		t.Helper()
		body := s.do("alice", http.MethodPut, s.path(plugin, "/connection/app"),
			gin.H{"methodId": "signin", "clientId": client, "clientSecret": appSecretMark, "confirm": confirm}, status)
		replies = append(replies, body)
		return body
	}
	required := func(plugin int) {
		t.Helper()
		before, _, _ := s.counts()
		mcpCheck.Contains(t, s.do("alice", http.MethodPost, s.path(plugin, "/connection/start"),
			gin.H{"methodId": "signin"}, http.StatusConflict), "connect_app_required")
		after, _, _ := s.counts()
		mcpCheck.Equal(t, before, after)
	}
	mcpCheck.Contains(t, put(0, "app-client", false, http.StatusForbidden), "connect_app_forbidden")
	app.cfg.SystemAdmins = []string{"user-alice"}
	mcpCheck.Contains(t, put(0, "app-client", false, http.StatusOK), `"ready":true`)
	// Same authorization server and token address, someone else's plugin.
	required(1)

	s.connect(0)
	awaitAddonActive(t, app, official.InstallID)
	mcpCheck.Contains(t, put(0, "app-next", false, http.StatusConflict), `"affected":1`)
	mcpCheck.Equal(t, "connected", s.connection(0).Status)
	pending := s.start(0)
	put(0, "app-next", true, http.StatusOK)
	mcpCheck.Equal(t, "expired", s.connection(0).Status)
	exchanges, _, _ := s.counts()
	mcpCheck.Contains(t, relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/mcp/oauth/complete", pending).Body.String(), `"outcome":"failed"`)
	after, _, _ := s.counts()
	mcpCheck.Equal(t, exchanges, after, "the old secret was not sent")

	// A plugin's own registration does not follow it to a new token address.
	put(1, "app-client", false, http.StatusOK)
	s.connect(1)
	awaitAddonActive(t, app, other.InstallID)
	moved := strings.Replace(signInPostPlugin, "https://auth.example/token", "https://auth.example/token2", 1)
	serveAddonFixture(t, app, "1.1.0", moved, nil, signInFixture("appother"))
	app.mcp.upstream.outbound.client.Transport = provider
	_, err := app.upgradeAddon(t.Context(), "user-alice", other.InstallID, "1.1.0", "", true)
	mcpCheck.NoError(t, err)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) { // poll-ok: the installed version
		install, err := app.addons.getInstall(t.Context(), other.InstallID)
		mcpCheck.NoError(t, err)
		if install.Version == "1.1.0" {
			break
		}
		mcpCheck.True(t, time.Now().Before(deadline), "upgrade did not finish")
	}
	required(1)
	mcpCheck.Contains(t, s.do("alice", http.MethodDelete, s.path(1, "/connection/app?methodId=signin"), nil, http.StatusConflict), "connect_app_in_use")
	replies = append(replies, s.do("alice", http.MethodDelete, s.path(1, "/connection/app?methodId=signin&confirm=true"), nil, http.StatusOK))
	mcpCheck.Contains(t, replies[len(replies)-1], `"ready":false`)

	audit, err := json.Marshal(app.audit.Query(AuditQuery{Actor: "user-alice", MaxRows: 200}))
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(audit), string(AuditMCPConnectAppSet))
	mcpCheck.Contains(t, string(audit), string(AuditMCPConnectAppDelete))
	for _, shown := range append(replies, string(audit)) {
		if strings.Contains(shown, appSecretMark) {
			t.Fatalf("the app secret was shown: %s", shown)
		}
	}
	// The interface from before accounts stores a vault item, not the old column.
	options := signInFixture("apptoken")
	options.category, options.servers = "", `{"mosaic":{"type":"streamable-http","url":"https://apptoken.example/mcp"}}`
	origin := serveAddonFixture(t, app, "1.0.0", vaultPluginExtra("apptoken.example"), nil, options)
	plugin := installUnconnected(t, router, previewAddonFixture(t, router, origin, "apptoken"))
	s.do("alice", http.MethodPost, "/v1/mcp/services/"+plugin.ServiceID+"/binding/token", MCPBindingTokenInput{Token: "fixture-token"}, http.StatusOK)
	var items int
	mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM mcp_bindings WHERE service_id=? AND secret_ct IS NULL AND vault_item_id IS NOT NULL",
		plugin.ServiceID).Scan(&items))
	mcpCheck.Equal(t, 1, items)
	testConnectionCredential(t)
}

// A plugin finishing its preparation while the sign-in app registration changes
// must not deadlock on the service row.
func TestConnectAppWhilePluginPrepares(t *testing.T) {
	app, router, _ := setupMCP(t)
	forgetSignIns(t, app)
	serveSignedAddonFixture(t, app, "official", "1.0.0", signInPostPlugin, signInFixture("appofficial"))
	official := installOfficialFixture(t, router, "appofficial")
	app.cfg.SystemAdmins = []string{"user-alice"}
	provider := &signInProvider{account: "ann", scope: "read write", ttl: 3600}
	app.mcp.upstream.outbound.client.Transport = provider
	s := &signInCase{t: t, app: app, router: router, provider: provider, plugins: []wire.PluginView{official}}
	putApp := func(client string, confirm bool) (int, string) {
		reply := relaytestHTTP(router, "alice").Request(http.MethodPut, s.path(0, "/connection/app"),
			gin.H{"methodId": "signin", "clientId": client, "clientSecret": appSecretMark, "confirm": confirm})
		return reply.Code, reply.Body.String()
	}
	if code, body := putApp("app-client", false); code != http.StatusOK {
		t.Fatalf("initial app registration = %d %s", code, body)
	}

	written, release := make(chan struct{}), make(chan struct{})
	released := false
	unblock := func() {
		if !released {
			released = true
			close(release)
		}
	}
	testHookAddonCatalogWritten = func() {
		close(written)
		<-release
	}
	t.Cleanup(func() {
		unblock()
		testHookAddonCatalogWritten = nil
	})

	s.connect(0)
	select {
	case <-written:
	case <-time.After(10 * time.Second):
		t.Fatal("plugin preparation never reached the catalog write")
	}

	done := make(chan struct{}, 1)
	var regCode int
	var regBody string
	go func() {
		regCode, regBody = putApp("app-next", true)
		done <- struct{}{}
	}()
	for waiting, deadline := 0, time.Now().Add(10*time.Second); waiting == 0; time.Sleep(20 * time.Millisecond) { // poll-ok: a lock wait has no event
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM performance_schema.data_lock_waits").Scan(&waiting))
		if time.Now().After(deadline) {
			t.Fatal("the app registration never waited on the service row")
		}
	}
	unblock()
	<-done
	mcpCheck.Equal(t, http.StatusOK, regCode, regBody)
	awaitAddonActive(t, app, official.InstallID)
}

// Which custody key a connection uses, still answered after it was refused.
func testConnectionCredential(t *testing.T) {
	t.Helper()
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "key-lookup-fixture"}, secret: `{"v":2,"fields":{"token":"vault-fixture-marker"}}`}
	app, router, _ := setupMCP(t, keyLookupVault{vault})
	options := signInFixture("vaultkey")
	options.category = "" // an ops plugin would expect another credential shape
	options.servers = `{"mosaic":{"type":"streamable-http","url":"https://vaultkey.example/mcp"}}`
	origin := serveAddonFixture(t, app, "1.0.0", vaultPluginExtra("vaultkey.example"), nil, options)
	plugin := installUnconnected(t, router, previewAddonFixture(t, router, origin, "vaultkey"))
	path := "/v1/plugins/" + plugin.InstallID + "/connection/"
	get := func(who string, status int) string {
		t.Helper()
		reply := relaytestHTTP(router, who).Request(http.MethodGet, path+"credential", nil)
		mcpCheck.Equal(t, status, reply.Code, reply.Body.String())
		return reply.Body.String()
	}
	get("alice", http.StatusNotFound) // nothing connected yet
	reply := relaytestHTTP(router, "alice").Request(http.MethodPost, path+"secret", gin.H{"methodId": "token", "credentialRef": "mb_fixture"})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	awaitAddonActive(t, app, plugin.InstallID)
	mcpCheck.JSONEq(t, `{"credentialId":"cred-fixture","name":"Deploy key","needsAllow":false}`, get("alice", http.StatusOK))
	get("bob", http.StatusNotFound)

	vault.err = ext.ErrMCPCredentialGone
	relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": plugin.ServiceID, "tool": "read", "arguments": gin.H{}})
	mcpCheck.Contains(t, get("alice", http.StatusOK), `"needsAllow":true`)

	_, plain, _ := setupMCP(t, &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "key-plain-fixture"}})
	reply = relaytestHTTP(plain, "alice").Request(http.MethodGet, path+"credential", nil)
	mcpCheck.Equal(t, http.StatusConflict, reply.Code, reply.Body.String())
	mcpCheck.Contains(t, reply.Body.String(), "connect_method_unavailable")
}
