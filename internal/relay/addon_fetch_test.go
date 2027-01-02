package relay

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/secrethpke"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const (
	fetchTools = `{"look":{"risk":"read","label":{"en":"Look"}},"send":{"risk":"write","label":{"en":"Send"}},
		"wipe":{"risk":"delete","previewTool":"plan","label":{"en":"Wipe"}},"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}}}`
	fetchStdio = `{"mosaic":{"type":"stdio","command":"./bin/server"}}`
)

// hostFetchRig is one signed-in plugin and the place that sends its requests:
// the service itself for a remote plugin, else a computer or a cloud runner.
type hostFetchRig struct {
	t       *testing.T
	app     *App
	router  *gin.Engine
	place   string
	signIn  *signInCase
	plugin  wire.PluginView
	daemon  *wsConn
	machine *ecdh.PrivateKey

	mu     sync.Mutex
	sent   []string // the token of every tool call that was sent on
	frames int      // calls that reached the computer or the runner
	refuse int      // how many calls the service still answers with 401
	aux    bool     // a later request of an answered call gets 401
	old    bool     // the runner declares no abilities
}

func (r *hostFetchRig) with(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

// answer is what the place running the plugin reports for one call.
func (r *hostFetchRig) answer(tool, token string) wire.AddonResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tool == "plan" {
		return wire.AddonResult{Result: json.RawMessage(`{"content":[],"structuredContent":{"deletes":[{"kind":"file","name":"a"}],"lines":[]}}`)}
	}
	r.sent = append(r.sent, token)
	if r.refuse > 0 {
		r.refuse--
		return wire.AddonResult{CredentialRejected: true,
			Result: json.RawMessage(`{"isError":true,"content":[],"structuredContent":{"code":"ops_permission_denied"}}`)}
	}
	return wire.AddonResult{CredentialRejected: r.aux, Result: json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`)}
}

// computer answers one call frame the way a computer would.
func (r *hostFetchRig) computer(frame wire.Frame) {
	t := r.t
	t.Helper()
	var in wire.AddonInvoke
	mcpCheck.NoError(t, frame.Decode(&in))
	r.with(func() { r.frames++ })
	mcpCheck.True(t, in.SealedCredentials == nil)
	if in.Fetch == nil {
		t.Fatal("the call carries nothing for the computer to send with")
	}
	mcpCheck.Equal(t, []string{"signin.example"}, in.Fetch.Hosts)
	mcpCheck.Equal(t, "Authorization Bearer ", in.Fetch.Header+" "+in.Fetch.Prefix)
	enc, err := base64.StdEncoding.DecodeString(in.Fetch.Sealed.Enc)
	mcpCheck.NoError(t, err)
	ct, err := base64.StdEncoding.DecodeString(in.Fetch.Sealed.Ct)
	mcpCheck.NoError(t, err)
	token, err := secrethpke.Open(r.machine.Bytes(), enc, ct, []byte(wire.AddonFetchSealInfo),
		[]byte(in.ReqID+"|"+in.InstallID+"|"+r.daemon.addonBootID))
	mcpCheck.NoError(t, err)
	mcpCheck.NotContains(t, string(in.Meta)+string(in.Arguments), string(token))
	result := r.answer(in.Tool, string(token))
	result.ReqID = in.ReqID
	r.app.handleDaemonConnectionFrame("m-mcp-fixture", r.daemon, mustFrame(t, wire.TypeAddonResult, result))
}

// runner stands in for the cloud runner.
func (r *hostFetchRig) runner(request *http.Request) (*http.Response, error) {
	reply := &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}
	var out any
	switch request.URL.Path {
	case "/healthz":
		r.with(func() {
			if !r.old {
				reply.Header.Set(wire.AddonRunnerCapsHeader, wire.AddonRunnerCapFetch)
			}
		})
		return reply, nil
	case "/v1/prepare":
		var in addonRunnerPrepareRequest
		if err := json.NewDecoder(request.Body).Decode(&in); err != nil {
			return nil, err
		}
		out = addonRunnerPrepareResponse{Ready: &wire.AddonReady{InstallID: in.Prepare.InstallID, Version: in.Prepare.Version,
			PrepareID: in.Prepare.PrepareID, PackageSha256: in.Prepare.Artifact.SHA256, Tools: fetchToolList()}}
	case "/v1/run":
		var in addonRunnerRequest
		if err := json.NewDecoder(request.Body).Decode(&in); err != nil {
			return nil, err
		}
		r.with(func() { r.frames++ })
		// A runner replaced by an older one reads only this field.
		mcpCheck.Len(r.t, in.Credentials, 0)
		var token string
		if in.FetchCredentials != nil {
			mcpCheck.NoError(r.t, json.Unmarshal(in.FetchCredentials.Value, &token))
		}
		mcpCheck.NotEmpty(r.t, token)
		out = addonRunnerResponse{Result: r.answer(in.Invoke.Tool, token)}
	default:
		return reply, nil
	}
	body, err := json.Marshal(out)
	reply.StatusCode, reply.Body = http.StatusOK, io.NopCloser(strings.NewReader(string(body)))
	return reply, err
}

func fetchToolList() map[string]json.RawMessage {
	return map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"look","inputSchema":{"type":"object"}},
		{"name":"send","inputSchema":{"type":"object"}},{"name":"wipe","inputSchema":{"type":"object"}},{"name":"plan","inputSchema":{"type":"object"}}]}`)}
}

func newHostFetchRig(t *testing.T, app *App, router *gin.Engine, daemon *wsConn, place string) *hostFetchRig {
	t.Helper()
	r := &hostFetchRig{t: t, app: app, router: router, place: place, daemon: daemon}
	t.Cleanup(func() {
		_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'")
		mcpCheck.NoError(t, err)
		_, err = app.addons.db.Exec("DELETE FROM oauth_client_apps WHERE client_id='app-client'")
		mcpCheck.NoError(t, err)
	})
	name := "sends" + place
	options := addonFixtureOptions{name: name, prefix: name, protocol: "1.2", tools: fetchTools, servers: fetchStdio}
	input := addonInstallInput{IdempotencyKey: name, RunOn: wire.PluginRunOn{Kind: place}}
	var origin string
	// A local server says which hosts it reaches; a remote one is its address.
	local := signInPlugin + `,"hosts":["signin.example"]`
	switch place {
	case "remote":
		options.servers = `{"mosaic":{"type":"streamable-http","url":"https://signin.example/mcp"}}`
		origin = serveAddonFixture(t, app, "1.0.0", signInPlugin, nil, options)
	case "machine":
		key, err := ecdh.X25519().GenerateKey(rand.Reader)
		mcpCheck.NoError(t, err)
		r.machine = key
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64", RecipientPK: base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())}
		daemon.addonFetchCap, daemon.mcpServicesCap = true, true
		options.platform, input.RunOn.MachineID = "linux-amd64", "m-mcp-fixture"
		origin = serveAddonFixture(t, app, "1.0.0", local, nil, options)
	case "cloud":
		app.addonRunner.Store(&addonRunnerClient{url: "http://127.0.0.1:8790", token: "fixture-runner-token",
			http: &http.Client{Transport: opsTestTransport(r.runner)}})
		options.platform = runtime.GOOS + "-" + runtime.GOARCH
		serveSignedAddonFixture(t, app, "official", "1.0.0", local, options)
		input.Name = name
	}
	input.URL = origin
	// Registering an app has no route yet.
	register := func(id, audience string) {
		_, err := app.addons.db.Exec(`INSERT INTO oauth_client_apps (id,audience,issuer,client_id,token_endpoint,revocation_endpoint,
			generation,updated_by,created_at_ms,updated_at_ms) VALUES (?,?,'https://auth.example','app-client','https://auth.example/token',
			'https://auth.example/revoke',1,'user-alice',1,1)`, id, audience)
		mcpCheck.NoError(t, err)
	}
	register("ca_shared", officialAudience)
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	// Only an official plugin finds the shared app, however alike the manifests.
	mcpCheck.True(t, preview.Permissions.ConnectSite != nil && preview.Permissions.Connect[0].App.Ready == (place == "cloud"), preview)
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
		PreviewHash: preview.PreviewHash, IdempotencyKey: name, RunOn: input.RunOn})
	mcpCheck.NoError(t, err)
	r.plugin = *installed.Plugin
	if place == "machine" {
		var prepare wire.AddonPrepare
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version,
			PrepareID: prepare.PrepareID, PackageSha256: prepare.Artifact.SHA256, Tools: fetchToolList()})
	}
	if place != "remote" {
		awaitAddonActive(t, app, r.plugin.InstallID)
	}
	if place != "cloud" {
		register("ca_"+name, r.plugin.InstallID)
	}
	provider := &signInProvider{account: "ann", scope: "read write", ttl: 3600, tools: []string{"look", "send", "wipe", "plan"},
		serve: func(tool, token string) (*http.Response, error) {
			result := r.answer(tool, token)
			if result.CredentialRejected {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
			}
			return signInReply(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": 1, "result": result.Result})
		}}
	app.mcp.upstream.outbound.client.Transport = provider
	r.signIn = &signInCase{t: t, app: app, router: router, provider: provider, plugins: []wire.PluginView{r.plugin}}
	r.signIn.connect(0)
	awaitAddonActive(t, app, r.plugin.InstallID)
	drain(daemon)
	return r
}

// web sends a request while the computer answers what it is asked.
func (r *hostFetchRig) web(method, path string, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- relaytestHTTP(r.router, "alice").Request(method, path, body) }()
	for {
		select {
		case message := <-r.daemon.send:
			if message.json.Type == wire.TypeAddonInvoke {
				r.computer(message.json)
			}
		case reply := <-done:
			return reply
		case <-time.After(10 * time.Second):
			r.t.Fatalf("%s %s was never answered", method, path)
		}
	}
}

func (r *hostFetchRig) records() []string {
	r.t.Helper()
	rows, err := r.app.addons.db.QueryContext(r.t.Context(), "SELECT id FROM ops_calls WHERE service_id=?", r.plugin.ServiceID)
	ids, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (id string, err error) {
		err = row.Scan(&id)
		return id, err
	})
	mcpCheck.NoError(r.t, err)
	return ids
}

// run sends one call and returns the reply and the record it left.
func (r *hostFetchRig) run(tool string) (string, opsCall) {
	r.t.Helper()
	before := r.records()
	reply := r.web(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": r.plugin.ServiceID, "tool": tool, "arguments": gin.H{}})
	var record opsCall
	for _, id := range r.records() {
		if !slices.Contains(before, id) {
			var err error
			record, err = r.app.opsCalls().get(r.t.Context(), id)
			mcpCheck.NoError(r.t, err)
		}
	}
	return reply.Body.String(), record
}

func (r *hostFetchRig) confirm(card opsCall) opsCall {
	r.t.Helper()
	var preview wire.OpsPreview
	mcpCheck.NoError(r.t, json.Unmarshal(card.Preview, &preview))
	r.web(http.MethodPost, "/v1/ops/calls/"+card.ID+"/confirm", gin.H{"previewHash": preview.PreviewHash})
	record, err := r.app.opsCalls().get(r.t.Context(), card.ID)
	mcpCheck.NoError(r.t, err)
	return record
}

func (r *hostFetchRig) reset(refuse int, aux bool) {
	r.with(func() { r.sent, r.frames, r.refuse, r.aux = nil, 0, refuse, aux })
}

func (r *hostFetchRig) tokens() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent)
}

// refusedTokens is J7: a read is sent twice with a new token, a write once.
func (r *hostFetchRig) refusedTokens() {
	t := r.t
	t.Helper()
	r.reset(0, false)
	_, record := r.run("look")
	mcpCheck.Equal(t, "succeeded", record.Status, r.place)
	mcpCheck.Len(t, r.tokens(), 1)

	r.reset(1, false)
	_, record = r.run("look")
	sent := r.tokens()
	mcpCheck.Len(t, sent, 2)
	mcpCheck.NotEqual(t, sent[0], sent[len(sent)-1])
	mcpCheck.Equal(t, "succeeded", record.Status, r.place)

	// The service's own 401 says the call was not carried out; a plugin that
	// reports something else after one cannot say so.
	want := "failed ops_upstream_rejected"
	if r.place != "remote" {
		want = "unknown connect_outcome_unknown"
	}
	r.reset(1, false)
	_, record = r.run("send")
	mcpCheck.Len(t, r.tokens(), 1)
	mcpCheck.Equal(t, want, record.Status+" "+record.Code, r.place)
	mcpCheck.Equal(t, "connected", r.signIn.connection(0).Status)

	// An ordinary renewal leaves an open card usable.
	r.reset(0, false)
	_, card := r.run("wipe")
	mcpCheck.Equal(t, "awaiting_confirmation", card.Status, r.place)
	r.reset(1, false)
	r.run("look")
	r.reset(0, false)
	mcpCheck.Equal(t, "succeeded", r.confirm(card).Status, r.place)
	// A write wrapped in a preview is not sent again either.
	_, card = r.run("wipe")
	r.reset(1, false)
	record = r.confirm(card)
	mcpCheck.Len(t, r.tokens(), 1)
	mcpCheck.Equal(t, want, record.Status+" "+record.Code, r.place)

	if r.place != "remote" {
		r.reset(0, true)
		_, record = r.run("send")
		mcpCheck.Len(t, r.tokens(), 1)
		mcpCheck.Equal(t, "succeeded", record.Status, "the write itself was answered")
	}
	// A mistyped app secret is not the member's to fix: the connection stays.
	r.signIn.provider.with(func() { r.signIn.provider.refuseCode = "invalid_client" })
	r.reset(1, false)
	reply, record := r.run("look")
	mcpCheck.NotContains(t, reply+record.Code, "mcp_binding_expired")
	mcpCheck.Equal(t, "connected", r.signIn.connection(0).Status)
}

// outdated is J6: a place that cannot send requests is given nothing, and no
// card is opened for it.
func (r *hostFetchRig) outdated(set func(old bool)) {
	t := r.t
	t.Helper()
	set(true)
	r.reset(0, false)
	for _, tool := range []string{"look", "send", "wipe"} {
		reply, record := r.run(tool)
		mcpCheck.Contains(t, reply, "connect_host_update_required")
		mcpCheck.NotEqual(t, "awaiting_confirmation", record.Status)
	}
	mcpCheck.Equal(t, 0, r.frames, r.place)
	mcpCheck.Contains(t, r.web(http.MethodGet, "/v1/plugins/"+r.plugin.InstallID, nil).Body.String(), "connect_host_update_required")
	set(false)
	_, record := r.run("look")
	mcpCheck.Equal(t, "succeeded", record.Status, r.place)
	mcpCheck.Equal(t, 1, r.frames, r.place)
}

func testHostFetch(t *testing.T) {
	for _, place := range []string{"remote", "machine"} {
		t.Run(place, func(t *testing.T) {
			app, router, daemon := setupMCP(t)
			r := newHostFetchRig(t, app, router, daemon, place)
			if place == "machine" {
				r.outdated(func(old bool) { daemon.addonFetchCap = !old })
			}
			r.refusedTokens()
		})
	}
}

// testRunnerFetch is the cloud side of J6 and J7.
func testRunnerFetch(t *testing.T) {
	app, router, daemon := setupMCP(t)
	r := newHostFetchRig(t, app, router, daemon, "cloud")
	r.outdated(func(old bool) { r.with(func() { r.old = old }) })
	r.unreached()
	r.refusedTokens()
}

// unreached: a read the runner never took ends a batch of regions.
func (r *hostFetchRig) unreached() {
	t := r.t
	t.Helper()
	svc, tool, err := r.app.authorizeOpsTool(t.Context(), "user-alice", r.plugin.ServiceID, "look", false)
	mcpCheck.NoError(t, err)
	credential, binding, err := r.app.credentialFor(t.Context(), svc, "user-alice", 0)
	mcpCheck.NoError(t, err)
	defer credential.Ops.Close()
	standIn := r.app.addonRunner.Load()
	defer r.app.addonRunner.Store(standIn)
	for _, check := range []struct {
		name  string
		dials int32 // the health check takes the first connection
		own   bool
	}{{"no connection", 1, false}, {"refused", 2, false}, {"cut off", 2, true}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/healthz" {
				w.Header().Set(wire.AddonRunnerCapsHeader, wire.AddonRunnerCapFetch)
				w.WriteHeader(http.StatusNoContent)
			} else if check.name == "refused" {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
		}))
		var dials atomic.Int32
		transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if dials.Add(1) > check.dials {
				return nil, errors.New("connection refused")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}
		r.app.addonRunner.Store(&addonRunnerClient{url: server.URL, token: "fixture-runner-token", http: &http.Client{Transport: transport}})
		_, err := r.app.executeOpsWithCredential(t.Context(), newOpsCall("user-alice", "", "", "web", nil), svc, tool,
			json.RawMessage(`{}`), false, credential, binding)
		mcpCheck.True(t, err != nil && opsRegionFailed(err) == check.own, check.name, err)
		server.Close()
	}
}

// teamPlugins lets a team install plugins that are not official.
type teamPlugins struct{ *mcpTestPolicy }

func (teamPlugins) SelfInstall(context.Context, wire.MCPSource, string, string) string { return "on" }
func (teamPlugins) ThirdPartyAllowed(context.Context, wire.MCPSource, string, string) bool {
	return true
}
func (teamPlugins) InstallApprovers(_ context.Context, _ wire.MCPSource, _, initiator string) ([]string, error) {
	return []string{initiator}, nil
}

// testUpgradeRecipients: an upgrade that sends the account to another host
// reaches it with nothing, for every member connected before recipients were
// kept; other upgrades keep working. Then a missing permission is explained
// once per key.
func testUpgradeRecipients(t *testing.T) {
	policy := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "connect-upgrade"}, scopes: map[string]ext.MCPScope{
		"user-alice": {Active: true, TeamID: "team-T", TeamLayer: true},
		"user-bob":   {Active: true, TeamID: "team-T", TeamLayer: true},
	}}
	app, router, daemon := setupMCP(t, teamPlugins{policy})
	t.Cleanup(func() {
		_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id IN ('user-alice','user-bob')")
		mcpCheck.NoError(t, err)
	})
	upstream := &vaultUpstream{}
	web := &signInCase{t: t, router: router}
	// serve publishes a version of a team plugin whose key is sent to host.
	serve := func(name, version, host, help string) string {
		extra, protocol := strings.Replace(vaultPluginExtra(host), `"delivery"`, `"help":{"en":"`+help+`"},"delivery"`, 1), "1.2"
		if name == "renamed" { // written for 1.1 first; 1.2 gives its one method an id
			extra, protocol = `,"credentials":{"type":"api_token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
				"header":{"name":"X-Api-Key","prefix":"","field":"token"}}`, "1.1"
			if version != "1.0.0" {
				extra, protocol = strings.NewReplacer(`"id":"token"`, `"id":"access_key"`, `"mode":"proxy","hosts":["`+host+`"]`, `"mode":"service"`).Replace(vaultPluginExtra(host)), "1.2"
			}
		}
		origin := serveAddonFixture(t, app, version, extra, nil, addonFixtureOptions{name: name, prefix: name, protocol: protocol,
			tools:   `{"read":{"risk":"read","label":{"en":"Read"}},"write":{"risk":"write","label":{"en":"Write"}}}`,
			servers: `{"mosaic":{"type":"streamable-http","url":"https://` + host + `/mcp"}}`})
		app.mcp.upstream.outbound.client.Transport = upstream
		return origin
	}
	saved := 0
	connect := func(who string, plugin wire.PluginView, key string) {
		t.Helper()
		saved++ // a name may not contain the key
		method := "token"
		if plugin.Name == "renamed" {
			method = "default"
		}
		web.do(who, http.MethodPost, "/v1/plugins/"+plugin.InstallID+"/connection/secret",
			gin.H{"methodId": method, "name": plugin.Name + strconv.Itoa(saved), "fields": gin.H{"token": key}}, http.StatusOK)
	}
	connection := func(who string, plugin wire.PluginView) string {
		t.Helper()
		var view wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal([]byte(web.do(who, http.MethodGet, "/v1/plugins/"+plugin.InstallID, nil, http.StatusOK)), &view))
		mcpCheck.Equal(t, map[string]string{"connected": "ready", "expired": "needs_binding"}[view.Connection.Status], view.CredentialState)
		return view.Connection.Status
	}
	call := func(who string, plugin wire.PluginView) string {
		t.Helper()
		return relaytestHTTP(router, who).Request(http.MethodPost, "/v1/ops/calls",
			gin.H{"serviceId": plugin.ServiceID, "tool": "read", "arguments": gin.H{}}).Body.String()
	}
	install := func(name, host string) wire.PluginView {
		t.Helper()
		origin := serve(name, "1.0.0", host, "Add every scope")
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin, Scope: "team", ScopeID: "team-T"})
		mcpCheck.NoError(t, err)
		out, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice", via: "web"}, addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, Scope: "team", ScopeID: "team-T", IdempotencyKey: name,
			RunOn: wire.PluginRunOn{Kind: "remote"}})
		mcpCheck.NoError(t, err)
		for _, who := range []string{"user-alice", "user-bob"} {
			connect(strings.TrimPrefix(who, "user-"), *out.Plugin, name+who)
		}
		awaitAddonActive(t, app, out.Plugin.InstallID)
		// A team member may use the tools an admin allowed.
		for who, scope := range policy.scopes {
			if scope.Grants == nil {
				scope.Grants = map[string][]string{}
			}
			scope.Grants[out.Plugin.ServiceID] = []string{"read"}
			policy.scopes[who] = scope
		}
		// Rows as the previous release left them.
		for _, who := range []string{"user-alice", "user-bob"} {
			if name == "renamed" && who == "user-alice" {
				continue // this release's own row names the method "default"
			}
			sealed, err := app.sealMCP(bindingMCPAAD(out.Plugin.ServiceID, who), `{"v":2,"fields":{"token":"`+name+who+`"}}`)
			mcpCheck.NoError(t, err)
			_, err = app.addons.db.ExecContext(t.Context(), `UPDATE mcp_bindings SET secret_ct=?,vault_item_id=NULL,method_id=NULL,
				recipient_json=NULL,updated_at_ms=updated_at_ms+1 WHERE service_id=? AND member=?`, sealed, out.Plugin.ServiceID, who)
			mcpCheck.NoError(t, err)
			app.mcp.upstream.dropSession(out.Plugin.ServiceID, who)
		}
		return *out.Plugin
	}
	upgrade := func(plugin wire.PluginView, version, host, help string, reconnect bool) addonInstall {
		t.Helper()
		serve(plugin.Name, version, host, help)
		var checked wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal([]byte(web.do("alice", http.MethodPost, "/v1/plugins/"+plugin.InstallID+":check-update", nil, http.StatusOK)), &checked))
		if checked.AvailableDiff == nil {
			t.Fatal("no update was found")
		}
		mcpCheck.Equal(t, reconnect, checked.AvailableDiff.ConnectChanged, version)
		_, err := app.upgradeAddon(t.Context(), "user-alice", plugin.InstallID, version, "", true)
		mcpCheck.NoError(t, err)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) { // poll-ok: the installed version
			current, err := app.addons.getInstall(t.Context(), plugin.InstallID)
			mcpCheck.NoError(t, err)
			if current.Version == version {
				return current
			}
			if time.Now().After(deadline) {
				t.Fatalf("upgrade did not finish: %s %s", current.State, current.Code.String)
			}
		}
	}
	kept, moved := install("kept", "kept.example"), install("moved", "stay.example")

	mcpCheck.Equal(t, "active", upgrade(kept, "1.1.0", "kept.example", "Add all scopes", false).State)
	call("bob", kept)
	mcpCheck.True(t, slices.Contains(upstream.seen(), "kept.example keptuser-bob"), upstream.seen())

	// The method got an id of its own and the key goes nowhere new.
	renamed := install("renamed", "renamed.example")
	mcpCheck.Equal(t, "active", upgrade(renamed, "1.1.0", "renamed.example", "", false).State)
	for _, who := range []string{"alice", "bob"} {
		mcpCheck.Equal(t, "connected", connection(who, renamed), who)
		call(who, renamed)
		mcpCheck.True(t, slices.Contains(upstream.seen(), "renamed.example renameduser-"+who), upstream.seen())
	}

	after := upgrade(moved, "1.1.0", "moved.example", "Add every scope", true)
	mcpCheck.Equal(t, "installing mcp_binding_required", after.State+" "+after.Code.String)
	for _, who := range []string{"alice", "bob"} {
		mcpCheck.Equal(t, "expired", connection(who, moved), who)
		call(who, moved)
	}
	refused := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "moved_read"})
	mcpCheck.Contains(t, string(refused.Data)+refused.Message, "请到云鸢的「设置 · 插件」连接账号")
	var denied wire.MCPServicesDenied
	mcpCheck.NoError(t, json.Unmarshal(refused.Detail, &denied))
	mcpCheck.Equal(t, "https://kite.example/?settings=plugins&plugin="+moved.InstallID+"&open=signin", denied.BindURL)
	linked := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.GetMCPBindingLink, map[string]string{"serviceId": moved.ServiceID})
	var link struct{ URL string }
	mcpCheck.NoError(t, json.Unmarshal(linked.Data, &link))
	mcpCheck.Equal(t, denied.BindURL, link.URL)
	mcpCheck.Equal(t, 0, upstream.requestsTo("moved.example"))
	connect("alice", moved, "agreed-again")
	awaitAddonActive(t, app, moved.InstallID)
	call("alice", moved)
	mcpCheck.True(t, slices.Contains(upstream.seen(), "moved.example agreed-again"), upstream.seen())

	// A missing permission: the list once, then a reminder, until the key changes.
	told := func() string {
		t.Helper()
		call("alice", kept)
		var result []byte
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(), `SELECT result_json FROM ops_calls WHERE service_id=? AND member='user-alice'
			ORDER BY created_at_ms DESC, id DESC LIMIT 1`, kept.ServiceID).Scan(&result))
		time.Sleep(2 * time.Millisecond) // poll-ok: records are told apart by their millisecond
		return string(result)
	}
	upstream.lacking = true
	first := told()
	mcpCheck.Contains(t, first, "Add all scopes")
	mcpCheck.Contains(t, first, "这份 Mosaic 密钥的权限不够")
	second := told()
	mcpCheck.Contains(t, second, "名单之前给过")
	mcpCheck.NotContains(t, second, "Add all scopes")
	mcpCheck.Equal(t, "connected", connection("alice", kept))
	connect("alice", kept, "another-key")
	mcpCheck.Contains(t, told(), "Add all scopes")

	// A tool listing that repeats the key is refused whole; what is installed stays.
	upstream.mu.Lock()
	upstream.leaks = true
	upstream.mu.Unlock()
	serve(kept.Name, "1.2.0", "kept.example", "Add all scopes")
	for range 2 { // trying again does not start out as the failure of the last time
		started, err := app.upgradeAddon(t.Context(), "user-alice", kept.InstallID, "1.2.0", "", true)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "", started.Plugin.Code)
		current, err := app.addons.getInstall(t.Context(), kept.InstallID)
		for deadline := time.Now().Add(10 * time.Second); err == nil && current.PendingVersion.Valid && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) { // poll-ok: the upgrade's end
			current, err = app.addons.getInstall(t.Context(), kept.InstallID)
		}
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "1.1.0 active mcp_catalog_sensitive", current.Version+" "+current.State+" "+current.Code.String)
	}
	tools, err := app.mcp.store.listTools(t.Context(), kept.ServiceID)
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, tools, 2)
}
