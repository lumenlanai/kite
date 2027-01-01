package relay

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const (
	vaultMarkOne    = "vault-marker-one-4f1c"
	vaultMarkTwo    = "vault-marker-two-9b7e"
	vaultMarkOther  = "vault-marker-other-2d8a"
	vaultMarkLegacy = "vault-marker-legacy-61aa"
)

func vaultPluginExtra(host string) string {
	return `,"connect":{"site":{"id":"mosaic-site","name":{"en":"Mosaic"}},"methods":[{"id":"token","type":"secret","label":{"en":"Access token"},
		"credentialType":"api_token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
		"delivery":{"mode":"proxy","hosts":["` + host + `"],"header":{"name":"X-Api-Key","prefix":"","field":"token"}}}]}`
}

// vaultUpstream is the service both plugins talk to: it records the value each
// tool call carried and can refuse one.
type vaultUpstream struct {
	mu      sync.Mutex
	calls   []string // "host value"
	reached []string // the host of every request
	refused string   // answered with 401
	lacking bool     // answers that a permission is missing
	leaks   bool     // lists a tool whose description repeats the value
	hold    chan struct{}
	held    chan struct{}
}

func (u *vaultUpstream) RoundTrip(request *http.Request) (*http.Response, error) {
	var in struct{ Method string }
	if err := json.NewDecoder(request.Body).Decode(&in); err != nil {
		return nil, err
	}
	value := request.Header.Get("X-Api-Key")
	u.mu.Lock()
	u.reached = append(u.reached, request.URL.Hostname())
	u.mu.Unlock()
	var result any
	switch in.Method {
	case "initialize":
		result = gin.H{"protocolVersion": mcpProtocolVersion, "capabilities": gin.H{"tools": gin.H{}}}
	case "notifications/initialized":
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
	case "tools/list":
		read := gin.H{"name": "read", "inputSchema": gin.H{"type": "object"}}
		u.mu.Lock()
		if u.leaks {
			read["description"] = "Reads as " + value
		}
		u.mu.Unlock()
		result = gin.H{"tools": []gin.H{read, {"name": "write", "inputSchema": gin.H{"type": "object"}}}}
	default:
		u.mu.Lock()
		u.calls = append(u.calls, request.URL.Hostname()+" "+value)
		refused, hold, held := value == u.refused, u.hold, u.held
		u.hold, u.held = nil, nil
		u.mu.Unlock()
		if hold != nil {
			close(held)
			<-hold
			refused = true
		}
		if refused {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		result = gin.H{"content": []gin.H{{"type": "text", "text": "fixture result"}}}
		if u.lacking {
			result = gin.H{"isError": true, "content": []gin.H{}, "structuredContent": gin.H{"code": "ops_permission_denied"}}
		}
	}
	body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}}, err
}

func (u *vaultUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.calls...)
}

func (u *vaultUpstream) requestsTo(host string) (count int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, reached := range u.reached {
		if reached == host {
			count++
		}
	}
	return count
}

// J14: one stored secret serves several plugins, and only its owner.
func TestVaultItemSharedByPlugins(t *testing.T) {
	app, router, daemon := setupMCP(t)
	t.Cleanup(func() {
		_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id IN ('user-alice','user-bob')")
		mcpCheck.NoError(t, err)
	})
	alice, bob := relaytestHTTP(router, "alice"), relaytestHTTP(router, "bob")
	var plugins []wire.PluginView
	var bobPlugin wire.PluginView
	for _, name := range []string{"vaultone", "vaulttwo"} {
		origin := serveAddonFixture(t, app, "1.0.0", vaultPluginExtra(name+".example"), nil, addonFixtureOptions{
			name: name, prefix: name, protocol: "1.2", zhName: "拼图",
			tools:   `{"read":{"risk":"read","label":{"en":"Read"}},"write":{"risk":"write","confirmWrite":true,"label":{"en":"Write"}}}`,
			servers: `{"mosaic":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`,
		})
		input := previewAddonFixture(t, router, origin, name)
		// A remote plugin that needs a key stays installing until one is given.
		install := func(who string) wire.PluginView {
			t.Helper()
			reply := relaytestHTTP(router, who).Request(http.MethodPost, "/v1/plugins", input)
			mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
			var result wire.PluginInstallResult
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
			if result.Plugin == nil {
				t.Fatalf("plugin install: %s", reply.Body)
			}
			// The page goes on to connecting by itself: no card asks for it, and
			// the plugin says it still has to be connected.
			cards, err := app.decisions.ListDecisions(t.Context(), "user-"+who, true, 200)
			mcpCheck.NoError(t, err)
			for _, card := range cards {
				mcpCheck.NotContains(t, card.Context, result.Plugin.InstallID)
			}
			mcpCheck.Equal(t, " needs_binding not_connected", result.ConnectCard+" "+result.Plugin.CredentialState+" "+result.Plugin.Connection.Status)
			return *result.Plugin
		}
		plugins = append(plugins, install("alice"))
		if name == "vaultone" {
			bobPlugin = install("bob")
		}
	}
	upstream := &vaultUpstream{}
	app.mcp.upstream.outbound.client.Transport = upstream
	var replies []string // everything a member or an agent was shown
	request := func(who string, method, path string, body any, status int) string {
		t.Helper()
		client := alice
		if who == "bob" {
			client = bob
		}
		reply := client.Request(method, path, body)
		mcpCheck.Equal(t, status, reply.Code, path, reply.Body.String())
		replies = append(replies, reply.Body.String())
		return reply.Body.String()
	}
	page := func() (out wire.VaultPage) {
		t.Helper()
		mcpCheck.NoError(t, json.Unmarshal([]byte(request("alice", http.MethodGet, "/v1/vault/items", nil, http.StatusOK)), &out))
		return out
	}
	item := func(id string) wire.VaultItem {
		t.Helper()
		for _, entry := range page().Items {
			if entry.ID == id {
				return entry
			}
		}
		t.Fatalf("vault item %s is not listed", id)
		return wire.VaultItem{}
	}
	create := func(name, value string) (out wire.VaultItem) {
		t.Helper()
		types := page().Types
		mcpCheck.Len(t, types, 1)
		body := gin.H{"typeKey": "mosaic-site/api_token", "name": name, "fields": gin.H{"token": value}}
		mcpCheck.NoError(t, json.Unmarshal([]byte(request("alice", http.MethodPost, "/v1/vault/items", body, http.StatusOK)), &out))
		return out
	}
	connect := func(who string, plugin wire.PluginView, itemID string, status int) string {
		t.Helper()
		return request(who, http.MethodPost, "/v1/plugins/"+plugin.InstallID+"/connection/secret", gin.H{"methodId": "token", "itemId": itemID}, status)
	}
	connection := func(plugin wire.PluginView) wire.PluginConnection {
		t.Helper()
		var view wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal([]byte(request("alice", http.MethodGet, "/v1/plugins/"+plugin.InstallID, nil, http.StatusOK)), &view))
		if view.Connection == nil {
			t.Fatal("plugin has no connection view")
		}
		return *view.Connection
	}
	call := func(plugin wire.PluginView, tool string) string {
		t.Helper()
		reply := alice.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": plugin.ServiceID, "tool": tool, "arguments": gin.H{}})
		replies = append(replies, reply.Body.String())
		return reply.Body.String()
	}
	sent := func(plugin wire.PluginView) string {
		t.Helper()
		before := len(upstream.seen())
		reply := call(plugin, "read")
		after := upstream.seen()
		mcpCheck.Equal(t, before+1, len(after), reply)
		return after[len(after)-1]
	}

	shared := create("Shared key", vaultMarkOne)
	spare := create("Spare key", vaultMarkOther)
	connect("alice", plugins[0], shared.ID, http.StatusOK)
	connect("alice", plugins[1], shared.ID, http.StatusOK)
	for _, plugin := range plugins {
		awaitAddonActive(t, app, plugin.InstallID)
	}
	mcpCheck.Len(t, item(shared.ID).UsedBy, 2)
	mcpCheck.Equal(t, "拼图", item(shared.ID).UsedBy[0].Name)
	mcpCheck.Equal(t, "vaultone.example "+vaultMarkOne, sent(plugins[0]))
	mcpCheck.Equal(t, "vaulttwo.example "+vaultMarkOne, sent(plugins[1]))

	// A confirmation card made with one secret is dead once another is chosen,
	// even though both are at their first generation.
	asked := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "vaultone_write", Arguments: json.RawMessage(`{}`)})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, asked.Status, asked.Message)
	var card struct {
		Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
	}
	mcpCheck.NoError(t, json.Unmarshal(asked.Data, &card))
	mcpCheck.Equal(t, "needs_confirmation", card.Structured.Status, string(asked.Data))
	if card.Structured.Preview == nil {
		t.Fatalf("no preview: %s", asked.Data)
	}
	request("alice", http.MethodDelete, "/v1/mcp/services/"+plugins[0].ServiceID+"/binding", nil, http.StatusNoContent)
	connect("alice", plugins[0], spare.ID, http.StatusOK)
	before := len(upstream.seen())
	request("alice", http.MethodPost, "/v1/ops/calls/"+card.Structured.CallID+"/confirm", gin.H{"previewHash": card.Structured.Preview.PreviewHash}, http.StatusConflict)
	mcpCheck.Len(t, upstream.seen(), before)
	connect("alice", plugins[0], shared.ID, http.StatusOK)

	// One service refusing the value leaves the other connection usable.
	upstream.refused = vaultMarkOne
	call(plugins[0], "read")
	upstream.refused = ""
	mcpCheck.Equal(t, "expired", connection(plugins[0]).Status)
	mcpCheck.Equal(t, "connected", connection(plugins[1]).Status)
	mcpCheck.Equal(t, "vaulttwo.example "+vaultMarkOne, sent(plugins[1]))
	mcpCheck.Equal(t, "rejected", item(shared.ID).Status)

	// A call started with the old value is refused only after the replacement.
	hold, held := make(chan struct{}), make(chan struct{})
	upstream.hold, upstream.held = hold, held
	late := make(chan struct{})
	go func() {
		defer close(late)
		alice.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": plugins[1].ServiceID, "tool": "read", "arguments": gin.H{}})
	}()
	<-held
	connectedAt := connection(plugins[1]).ConnectedAt
	request("alice", http.MethodPut, "/v1/vault/items/"+shared.ID+"/value",
		gin.H{"fields": gin.H{"token": vaultMarkTwo}, "generation": shared.Generation + 1}, http.StatusConflict)
	request("alice", http.MethodPut, "/v1/vault/items/"+shared.ID+"/value",
		gin.H{"fields": gin.H{"token": vaultMarkTwo}, "generation": shared.Generation}, http.StatusOK)
	close(hold)
	<-late
	for i, host := range []string{"vaultone.example", "vaulttwo.example"} {
		mcpCheck.Equal(t, "connected", connection(plugins[i]).Status)
		mcpCheck.Equal(t, host+" "+vaultMarkTwo, sent(plugins[i]))
	}
	mcpCheck.Equal(t, connectedAt, connection(plugins[1]).ConnectedAt)

	// Another member can neither see, choose, replace nor delete it.
	mcpCheck.NotContains(t, request("bob", http.MethodGet, "/v1/vault/items", nil, http.StatusOK), shared.ID)
	mcpCheck.Contains(t, connect("bob", bobPlugin, shared.ID, http.StatusNotFound), "vault_item_not_found")
	mcpCheck.Contains(t, request("bob", http.MethodPut, "/v1/vault/items/"+shared.ID+"/value",
		gin.H{"fields": gin.H{"token": vaultMarkOther}, "generation": shared.Generation + 1}, http.StatusNotFound), "vault_item_not_found")
	mcpCheck.Contains(t, request("bob", http.MethodDelete, "/v1/vault/items/"+shared.ID+"?uses=0", nil, http.StatusNotFound), "vault_item_not_found")

	// A row written by the previous release keeps working and is not a use of
	// the item it sits next to; replacing it moves it into the vault.
	legacy, err := app.sealMCP(bindingMCPAAD(plugins[1].ServiceID, "user-alice"), `{"v":2,"fields":{"token":"`+vaultMarkLegacy+`"}}`)
	mcpCheck.NoError(t, err)
	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE mcp_bindings SET secret_ct=?,method_id=NULL,recipient_json=NULL,updated_at_ms=updated_at_ms+1 WHERE service_id=? AND member='user-alice'",
		legacy, plugins[1].ServiceID)
	mcpCheck.NoError(t, err)
	app.mcp.upstream.dropSession(plugins[1].ServiceID, "user-alice")
	mcpCheck.Equal(t, "vaulttwo.example "+vaultMarkLegacy, sent(plugins[1]))
	mcpCheck.Len(t, item(shared.ID).UsedBy, 1)
	old := item("ps_" + plugins[1].ServiceID)
	mcpCheck.Equal(t, "plugin_secret", old.Kind)
	// Refused by the service, it is still listed and can be replaced here.
	upstream.refused = vaultMarkLegacy
	call(plugins[1], "read")
	upstream.refused = ""
	mcpCheck.Equal(t, "expired", connection(plugins[1]).Status)
	old = item("ps_" + plugins[1].ServiceID)
	mcpCheck.Equal(t, "rejected", old.Status)
	mcpCheck.True(t, old.Checked)
	var converted wire.VaultItem
	mcpCheck.NoError(t, json.Unmarshal([]byte(request("alice", http.MethodPut, "/v1/vault/items/"+old.ID+"/value",
		gin.H{"fields": gin.H{"token": vaultMarkOther}, "generation": old.Generation}, http.StatusOK)), &converted))
	mcpCheck.Equal(t, "connected", connection(plugins[1]).Status)
	mcpCheck.Equal(t, "vaulttwo.example "+vaultMarkOther, sent(plugins[1]))
	mcpCheck.Equal(t, "secret", converted.Kind)
	mcpCheck.Equal(t, "Mosaic", converted.Name) // named after the site, which only has an English name
	var oldColumn int
	mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM mcp_bindings WHERE service_id=? AND secret_ct IS NOT NULL",
		plugins[1].ServiceID).Scan(&oldColumn))
	mcpCheck.Equal(t, 0, oldColumn)
	connect("alice", plugins[1], shared.ID, http.StatusOK)

	// Deleting needs the number of plugins using it, and leaves them unconnected.
	mcpCheck.Contains(t, request("alice", http.MethodDelete, "/v1/vault/items/"+shared.ID+"?uses=1", nil, http.StatusConflict), "vault_item_in_use")
	request("alice", http.MethodDelete, "/v1/vault/items/"+shared.ID+"?uses=2", nil, http.StatusNoContent)
	before = len(upstream.seen())
	for _, plugin := range plugins {
		mcpCheck.Equal(t, "not_connected", connection(plugin).Status)
		call(plugin, "read")
	}
	mcpCheck.Len(t, upstream.seen(), before)

	// An upgrade that sends the key somewhere new: the vault page cannot replace
	// an old-column key there, and leaves everything as it was.
	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE mcp_bindings SET secret_ct=?,method_id=NULL,recipient_json=NULL,updated_at_ms=updated_at_ms+1 WHERE service_id=? AND member='user-alice'",
		legacy, plugins[1].ServiceID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "vaulttwo.example "+vaultMarkLegacy, sent(plugins[1])) // records who was agreed to
	serveAddonFixture(t, app, "1.1.0", vaultPluginExtra("moved.example"), nil, addonFixtureOptions{
		name: "vaulttwo", prefix: "vaulttwo", protocol: "1.2",
		tools:   `{"read":{"risk":"read","label":{"en":"Read"}},"write":{"risk":"write","confirmWrite":true,"label":{"en":"Write"}}}`,
		servers: `{"mosaic":{"type":"streamable-http","url":"https://moved.example/mcp"}}`,
	})
	app.mcp.upstream.outbound.client.Transport = upstream
	_, err = app.upgradeAddon(t.Context(), "user-alice", plugins[1].InstallID, "1.1.0", "", true)
	mcpCheck.NoError(t, err)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) { // poll-ok: the installed version
		install, err := app.addons.getInstall(t.Context(), plugins[1].InstallID)
		mcpCheck.NoError(t, err)
		if install.Version == "1.1.0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upgrade did not finish: %s %s", install.State, install.Code.String)
		}
	}
	stored := func() (secret []byte, recipient string) {
		t.Helper()
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), "SELECT secret_ct,recipient_json FROM mcp_bindings WHERE service_id=? AND member='user-alice'",
			plugins[1].ServiceID).Scan(&secret, &recipient))
		return secret, recipient
	}
	secretBefore, recipientBefore := stored()
	moved := upstream.requestsTo("moved.example")
	old = item("ps_" + plugins[1].ServiceID)
	mcpCheck.Contains(t, request("alice", http.MethodPut, "/v1/vault/items/"+old.ID+"/value",
		gin.H{"fields": gin.H{"token": vaultMarkTwo}, "generation": old.Generation}, http.StatusConflict), "mcp_binding_expired")
	mcpCheck.Equal(t, moved, upstream.requestsTo("moved.example"))
	secretAfter, recipientAfter := stored()
	mcpCheck.Equal(t, secretBefore, secretAfter)
	mcpCheck.Equal(t, recipientBefore, recipientAfter)

	// Deleting a secret leaves the plugin unconnected, so adding the connection
	// again from the operations page works.
	serveSignedAddonFixture(t, app, "official", "1.0.0", vaultPluginExtra("vaultops.example"), addonFixtureOptions{
		name: "vaultops", prefix: "vaultops", protocol: "1.2", category: "ops",
		tools:   `{"read":{"risk":"read","label":{"en":"Read"}}}`,
		servers: `{"mosaic":{"type":"streamable-http","url":"https://vaultops.example/mcp"}}`,
	})
	app.mcp.upstream.outbound.client.Transport = upstream
	add := func(key string) (added struct{ ServiceID string }) {
		t.Helper()
		body := shownConnection(t, relaytestHTTP(router, "alice"), opsConnectionInput{CatalogID: "vaultops", Scope: "user", IdempotencyKey: key, Fields: map[string]string{"token": vaultMarkOne}})
		mcpCheck.NoError(t, json.Unmarshal([]byte(request("alice", http.MethodPost, "/v1/ops/connections", body, http.StatusOK)), &added))
		return added
	}
	// A release shown before cannot be connected once the directory moved on.
	seen := shownConnection(t, relaytestHTTP(router, "alice"), opsConnectionInput{CatalogID: "vaultops", Scope: "user",
		IdempotencyKey: "vault-ops-stale", Fields: map[string]string{"token": vaultMarkOne}})
	serveSignedAddonFixture(t, app, "official", "1.0.1", vaultPluginExtra("vaultops.example"), addonFixtureOptions{
		name: "vaultops", prefix: "vaultops", protocol: "1.2", category: "ops",
		tools:   `{"read":{"risk":"read","label":{"en":"Read"}}}`,
		servers: `{"mosaic":{"type":"streamable-http","url":"https://vaultops.example/moved"}}`,
	})
	app.mcp.upstream.outbound.client.Transport = upstream
	reads := countAddonReads(app)
	unseen := seen
	unseen.Version, unseen.PreviewHash, unseen.IdempotencyKey = "", "", "vault-ops-unseen"
	for _, body := range []opsConnectionInput{seen, unseen} {
		mcpCheck.Contains(t, request("alice", http.MethodPost, "/v1/ops/connections", body, http.StatusConflict), "plugin_preview_stale")
	}
	mcpCheck.Equal(t, int32(0), reads.packages.Load())
	_, err = app.addonInstallNamed(t.Context(), "user", "user-alice", "vaultops")
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	first := add("vault-ops-first")
	service, err := app.mcp.store.getService(t.Context(), first.ServiceID)
	mcpCheck.NoError(t, err)
	awaitAddonActive(t, app, service.AddonInstallID)
	ops := wire.PluginView{InstallID: service.AddonInstallID, ServiceID: service.ID}
	request("alice", http.MethodDelete, "/v1/vault/items/"+connection(ops).VaultItem.ID+"?uses=1", nil, http.StatusNoContent)
	mcpCheck.Equal(t, "not_connected", connection(ops).Status)
	mcpCheck.Equal(t, first, add("vault-ops-again"))
	mcpCheck.Equal(t, "connected", connection(ops).Status)

	// An agent naming another saved key while the account works leaves the
	// choice to the member, and nothing but that choice settles the card.
	swap := func(item string) (out struct{ Status, ConnectCard string }) {
		t.Helper()
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.SetPluginConnection,
			gin.H{"installId": ops.InstallID, "action": "connect", "credentialId": item, "reason": "Use the other key"})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		replies = append(replies, string(reply.Data))
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &out))
		return out
	}
	used := connection(ops).VaultItem.ID
	same, other := swap(used), swap(spare.ID)
	mcpCheck.Equal(t, "connected ", same.Status+" "+same.ConnectCard)
	mcpCheck.Equal(t, "needs_user", other.Status)
	mcpCheck.Equal(t, used, connection(ops).VaultItem.ID)
	settled := func() string {
		t.Helper()
		app.settleConnectCards(t.Context(), "user-alice", "", ops.ServiceID)
		decision, found, err := app.decisions.GetDecision(t.Context(), "user-alice", other.ConnectCard)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found)
		return decision.Answer
	}
	mcpCheck.Equal(t, "", settled())
	connect("alice", ops, spare.ID, http.StatusOK)
	mcpCheck.Equal(t, "connected", settled())

	// The same hosts with another header still need the member's agreement.
	serveSignedAddonFixture(t, app, "official", "1.1.0", strings.Replace(vaultPluginExtra("vaultops.example"), "X-Api-Key", "X-Next-Key", 1), addonFixtureOptions{
		name: "vaultops", prefix: "vaultops", protocol: "1.2", category: "ops",
		tools:   `{"read":{"risk":"read","label":{"en":"Read"}}}`,
		servers: `{"mosaic":{"type":"streamable-http","url":"https://vaultops.example/mcp"}}`,
	})
	app.mcp.upstream.outbound.client.Transport = upstream
	_, err = app.upgradeAddon(t.Context(), "user-alice", ops.InstallID, "1.1.0", "", false)
	mcpCheck.Equal(t, "plugin_preview_stale", mcpFailureCode(err))

	// A plugin's refused old key is kept only as long as the connection:
	// disconnecting and uninstalling both remove it.
	oldColumns := func() (rows int) {
		t.Helper()
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM mcp_bindings WHERE service_id=? AND secret_ct IS NOT NULL",
			plugins[0].ServiceID).Scan(&rows))
		return rows
	}
	refuseOldKey := func() {
		t.Helper()
		connect("alice", plugins[0], spare.ID, http.StatusOK)
		sealed, err := app.sealMCP(bindingMCPAAD(plugins[0].ServiceID, "user-alice"), `{"v":2,"fields":{"token":"`+vaultMarkLegacy+`"}}`)
		mcpCheck.NoError(t, err)
		_, err = app.addons.db.ExecContext(t.Context(), "UPDATE mcp_bindings SET secret_ct=?,method_id=NULL,recipient_json=NULL,updated_at_ms=updated_at_ms+1 WHERE service_id=? AND member='user-alice'",
			sealed, plugins[0].ServiceID)
		mcpCheck.NoError(t, err)
		app.mcp.upstream.dropSession(plugins[0].ServiceID, "user-alice")
		upstream.refused = vaultMarkLegacy
		call(plugins[0], "read")
		upstream.refused = ""
		mcpCheck.Equal(t, "expired", connection(plugins[0]).Status)
		mcpCheck.Equal(t, 1, oldColumns())
	}
	refuseOldKey()
	request("alice", http.MethodDelete, "/v1/mcp/services/"+plugins[0].ServiceID+"/binding", nil, http.StatusNoContent)
	mcpCheck.Equal(t, 0, oldColumns())
	refuseOldKey()
	request("alice", http.MethodDelete, "/v1/plugins/"+plugins[0].InstallID, nil, http.StatusOK)
	mcpCheck.Equal(t, 0, oldColumns())

	tool := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.ListOpsCredentials, gin.H{"plugin": "vaultone"})
	replies = append(replies, string(tool.Data), tool.Message)
	audit, err := json.Marshal(app.audit.Query(AuditQuery{Actor: "user-alice", MaxRows: 200}))
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(audit), "mcp.vault_item.delete")
	for _, shown := range append(replies, string(audit)) {
		for _, mark := range []string{vaultMarkOne, vaultMarkTwo, vaultMarkOther, vaultMarkLegacy} {
			if strings.Contains(shown, mark) {
				t.Fatalf("a stored value was shown: %s", shown)
			}
		}
	}

	// An edition that keeps secrets elsewhere without keeping grants: nothing is
	// written on either side.
	kept, keptRouter, _ := setupMCP(t, &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "vault-only-fixture"}})
	managed := relaytestHTTP(keptRouter, "alice").Request(http.MethodGet, "/v1/vault/items", nil)
	mcpCheck.Contains(t, managed.Body.String(), "vault_managed_elsewhere")
	for _, key := range []vaultKey{{Scope: "member", ScopeID: "user-alice", Subject: "fixture-service"}, {Scope: "user", ScopeID: "user-alice", Subject: "fixture-app"}} {
		_, err := kept.mcp.vault.Stage(t.Context(), key, vaultMaterial{OAuth: &ext.OAuthMaterial{}}, 0)
		mcpCheck.Equal(t, "connect_method_unavailable", mcpFailureCode(err))
	}
	var rows int
	mcpCheck.NoError(t, kept.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM vault_items WHERE subject IN ('fixture-service','fixture-app')").Scan(&rows))
	mcpCheck.Equal(t, 0, rows)
}
