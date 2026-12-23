package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// signInProvider plays the authorization server and the service behind it.
type signInProvider struct {
	mu                         sync.Mutex
	challenge, redirect        string
	account, scope             string
	ttl, issued                int
	exchanges, refreshes, lost int
	refuse, noRefresh          bool
	refuseCode                 string // a renewal is answered 401 with this error
	grantTTL                   int    // the refresh token's lifetime, unstated when 0
	revokeDown                 bool
	revoked                    []string
	sent                       string // the last Authorization the service saw
	hold, held                 chan struct{}
	// tools and serve replace what the service lists and how it answers a call.
	tools []string
	serve func(tool, token string) (*http.Response, error)
}

func (p *signInProvider) with(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// pause makes the next token request wait until the returned release is called.
func (p *signInProvider) pause() (held <-chan struct{}, release func()) {
	hold, reached := make(chan struct{}), make(chan struct{})
	p.with(func() { p.hold, p.held = hold, reached })
	return reached, func() { close(hold) }
}

func signInReply(status int, value any) (*http.Response, error) {
	body, err := json.Marshal(value)
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}}, err
}

func (p *signInProvider) RoundTrip(request *http.Request) (*http.Response, error) {
	switch {
	case request.URL.Path == "/token":
		return p.token(request)
	case request.URL.Path == "/revoke":
		if err := request.ParseForm(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.revokeDown {
			return nil, &net.OpError{Op: "dial", Err: io.EOF}
		}
		p.revoked = append(p.revoked, request.Form.Get("token"))
		return signInReply(http.StatusOK, gin.H{})
	case request.URL.Path == "/me":
		p.mu.Lock()
		defer p.mu.Unlock()
		return signInReply(http.StatusOK, gin.H{"login": p.account})
	}
	var in struct {
		Method string
		Params struct{ Name string }
	}
	if err := json.NewDecoder(request.Body).Decode(&in); err != nil {
		return nil, err
	}
	var result any
	switch in.Method {
	case "initialize":
		result = gin.H{"protocolVersion": mcpProtocolVersion, "capabilities": gin.H{"tools": gin.H{}}}
	case "notifications/initialized":
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
	case "tools/list":
		names := p.tools
		if names == nil {
			names = []string{"read"}
		}
		list := make([]gin.H, len(names))
		for i, name := range names {
			list[i] = gin.H{"name": name, "inputSchema": gin.H{"type": "object"}}
		}
		result = gin.H{"tools": list}
	default:
		p.with(func() { p.sent = request.Header.Get("Authorization") })
		if p.serve != nil {
			return p.serve(in.Params.Name, strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "))
		}
		result = gin.H{"content": []gin.H{{"type": "text", "text": "fixture result"}}}
	}
	return signInReply(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
}

func (p *signInProvider) token(request *http.Request) (*http.Response, error) {
	if err := request.ParseForm(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	hold, held := p.hold, p.held
	p.hold, p.held = nil, nil
	// What this code was issued for, whatever starts meanwhile.
	challenge, redirect := p.challenge, p.redirect
	refresh := request.Form.Get("grant_type") == "refresh_token"
	if refresh {
		p.refreshes++
	} else {
		p.exchanges++
	}
	p.mu.Unlock()
	if hold != nil {
		close(held)
		<-hold
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case request.Form.Get("client_id") != "app-client" || request.Form.Has("resource"),
		!refresh && (request.Form.Get("redirect_uri") != redirect || pkceChallenge(request.Form.Get("code_verifier")) != challenge),
		refresh && p.refuse:
		return signInReply(http.StatusBadRequest, gin.H{"error": "invalid_grant"})
	case refresh && p.refuseCode != "":
		return signInReply(http.StatusUnauthorized, gin.H{"error": p.refuseCode})
	case refresh && p.lost > 0:
		p.lost--
		return nil, io.ErrUnexpectedEOF
	}
	p.issued++
	n := strconv.Itoa(p.issued)
	grant := gin.H{"access_token": "signin-access-" + n, "refresh_token": "signin-refresh-" + n,
		"token_type": "Bearer", "expires_in": p.ttl, "scope": p.scope}
	if p.noRefresh {
		delete(grant, "refresh_token")
	}
	if p.grantTTL > 0 {
		grant["refresh_token_expires_in"] = p.grantTTL
	}
	return signInReply(http.StatusOK, grant)
}

// readBarrier holds the first reads of a grant until all of them have happened.
type readBarrier struct {
	connectVault
	mu      sync.Mutex
	waiting int
	open    chan struct{}
}

func (b *readBarrier) Use(ctx context.Context, binding mcpBinding) (heldSecret, error) {
	held, err := b.connectVault.Use(ctx, binding)
	b.mu.Lock()
	if b.waiting > 0 {
		if b.waiting--; b.waiting == 0 {
			close(b.open)
		}
	}
	b.mu.Unlock()
	<-b.open
	return held, err
}

// useHook runs then once, right after a stored authorization was read.
type useHook struct {
	connectVault
	ran  atomic.Bool
	then func()
}

func (h *useHook) Use(ctx context.Context, binding mcpBinding) (heldSecret, error) {
	held, err := h.connectVault.Use(ctx, binding)
	if h.ran.CompareAndSwap(false, true) {
		h.then()
	}
	return held, err
}

// signInOrKeyPlugin also takes a key.
var signInOrKeyPlugin = strings.TrimSuffix(signInPlugin, "]}") + `,{"id":"token","type":"secret","label":{"en":"Access token"},"credentialType":"api_token",
	"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
	"delivery":{"mode":"proxy","hosts":["signin.example"],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}]}`

const signInPlugin = `,"connect":{"site":{"id":"signin-site","name":{"en":"Sign-in"}},"methods":[{"id":"signin","type":"oauth","label":{"en":"Sign in"},
	"oauth":{"issuer":"https://auth.example","authorizationEndpoint":"https://auth.example/authorize","tokenEndpoint":"https://auth.example/token",
		"issParameter":true,"scopes":[{"name":"read","label":{"en":"Read"}},{"name":"write","label":{"en":"Write"}}],
		"revocation":{"type":"rfc7009","url":"https://auth.example/revoke"},"app":{"consoleUrl":"https://auth.example/apps"}},
	"delivery":{"mode":"proxy","hosts":["signin.example"]},"account":{"url":"https://signin.example/me","field":"login"}}]}`

type signInCase struct {
	t        *testing.T
	app      *App
	router   *gin.Engine
	provider *signInProvider
	plugins  []wire.PluginView
}

// J2, J3, J4 and J9: signing in, what a callback accepts, renewal, and ending
// a connection.
func testAccountSignIn(t *testing.T, app *App, router *gin.Engine) {
	t.Helper()
	s := &signInCase{t: t, app: app, router: router, provider: &signInProvider{account: "ann", scope: "read write", ttl: 3600}}
	t.Cleanup(func() {
		_, err := app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'")
		mcpCheck.NoError(t, err)
		_, err = app.addons.db.Exec("DELETE FROM oauth_client_apps WHERE client_id='app-client'")
		mcpCheck.NoError(t, err)
	})
	for i, name := range []string{"signin", "signintwo"} {
		origin := serveAddonFixture(t, app, "1.0.0", signInOrKeyPlugin, nil, addonFixtureOptions{name: name, prefix: name, protocol: "1.2",
			tools:   `{"read":{"risk":"read","label":{"en":"Read"}}}`,
			servers: `{"mosaic":{"type":"streamable-http","url":"https://signin.example/mcp"}}`})
		input := previewAddonFixture(t, router, origin, name)
		reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins", input)
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
		if result.Plugin == nil {
			t.Fatalf("plugin install: %s", reply.Body)
		}
		s.plugins = append(s.plugins, *result.Plugin)
		// Registering an app has no route yet.
		_, err := app.addons.db.Exec(`INSERT INTO oauth_client_apps (id,audience,issuer,client_id,token_endpoint,revocation_endpoint,
			generation,updated_by,created_at_ms,updated_at_ms) VALUES (?,?,'https://auth.example','app-client','https://auth.example/token',
			'https://auth.example/revoke',1,'user-alice',1,1)`, "ca_fixture"+strconv.Itoa(i), result.Plugin.InstallID)
		mcpCheck.NoError(t, err)
	}
	app.mcp.upstream.outbound.client.Transport = s.provider
	s.outcomes()
	s.refusedCallbacks()
	s.renewal()
	s.switching()
	s.ending()
	s.removing()
}

func (s *signInCase) do(who, method, path string, body any, status int) string {
	s.t.Helper()
	reply := relaytestHTTP(s.router, who).Request(method, path, body)
	mcpCheck.Equal(s.t, status, reply.Code, path, reply.Body.String())
	return reply.Body.String()
}

func (s *signInCase) path(plugin int, tail string) string {
	return "/v1/plugins/" + s.plugins[plugin].InstallID + tail
}

func (s *signInCase) connection(plugin int) wire.PluginConnection {
	s.t.Helper()
	var view wire.PluginView
	mcpCheck.NoError(s.t, json.Unmarshal([]byte(s.do("alice", http.MethodGet, s.path(plugin, ""), nil, http.StatusOK)), &view))
	if view.Connection == nil {
		s.t.Fatal("plugin has no connection view")
	}
	return *view.Connection
}

// start returns the callback the server would send the member back with.
func (s *signInCase) start(plugin int) MCPOAuthInput {
	s.t.Helper()
	var out struct{ AuthorizeURL string }
	body := s.do("alice", http.MethodPost, s.path(plugin, "/connection/start"), gin.H{"methodId": "signin"}, http.StatusOK)
	mcpCheck.NoError(s.t, json.Unmarshal([]byte(body), &out))
	address, err := url.Parse(out.AuthorizeURL)
	mcpCheck.NoError(s.t, err)
	query := address.Query()
	mcpCheck.Equal(s.t, "auth.example", address.Host)
	mcpCheck.Equal(s.t, "S256", query.Get("code_challenge_method"))
	mcpCheck.Equal(s.t, "read write", query.Get("scope"))
	mcpCheck.False(s.t, query.Has("resource"))
	key := issuerKey("https://auth.example")
	mcpCheck.Equal(s.t, "https://kite.example/mcp/oauth/callback/"+key, query.Get("redirect_uri"))
	s.provider.with(func() {
		s.provider.challenge, s.provider.redirect = query.Get("code_challenge"), query.Get("redirect_uri")
	})
	return MCPOAuthInput{State: query.Get("state"), Code: "fixture-code", Iss: "https://auth.example", IssuerKey: key}
}

func (s *signInCase) finish(in MCPOAuthInput, status int) string {
	s.t.Helper()
	return s.do("alice", http.MethodPost, "/v1/mcp/oauth/complete", in, status)
}

// finishHeld sends the callback while the exchange waits, runs meanwhile, and
// returns the reply.
func (s *signInCase) finishHeld(in MCPOAuthInput, meanwhile func()) string {
	s.t.Helper()
	held, release := s.provider.pause()
	done := make(chan string, 1)
	go func() {
		done <- relaytestHTTP(s.router, "alice").Request(http.MethodPost, "/v1/mcp/oauth/complete", in).Body.String()
	}()
	<-held
	meanwhile()
	release()
	return <-done
}

func (s *signInCase) connect(plugin int) {
	s.t.Helper()
	mcpCheck.Contains(s.t, s.finish(s.start(plugin), http.StatusOK), `"outcome":"done"`)
}

func (s *signInCase) disconnect(plugin int) string {
	s.t.Helper()
	var out struct{ RemoteRevoked string }
	body := s.do("alice", http.MethodDelete, s.path(plugin, "/connection"), nil, http.StatusOK)
	mcpCheck.NoError(s.t, json.Unmarshal([]byte(body), &out))
	return out.RemoteRevoked
}

// called runs the plugin's tool and returns the token the service received.
func (s *signInCase) called() string {
	s.t.Helper()
	s.provider.with(func() { s.provider.sent = "" })
	reply := s.do("alice", http.MethodPost, "/v1/ops/calls",
		gin.H{"serviceId": s.plugins[0].ServiceID, "tool": "read", "arguments": gin.H{}}, http.StatusOK)
	s.provider.mu.Lock()
	defer s.provider.mu.Unlock()
	mcpCheck.True(s.t, s.provider.sent != "", reply)
	return strings.TrimPrefix(s.provider.sent, "Bearer ")
}

func (s *signInCase) counts() (exchanges, refreshes, revoked int) {
	s.provider.mu.Lock()
	defer s.provider.mu.Unlock()
	return s.provider.exchanges, s.provider.refreshes, len(s.provider.revoked)
}

func (s *signInCase) grants() (count int) {
	s.t.Helper()
	mcpCheck.NoError(s.t, s.app.addons.db.QueryRow("SELECT COUNT(*) FROM vault_items WHERE scope_id='user-alice' AND kind='grant'").Scan(&count))
	return count
}

func (s *signInCase) outcomes() {
	t := s.t
	t.Helper()
	service := s.plugins[0].ServiceID
	first := s.start(0)
	_, err := s.app.mcp.store.getBinding(t.Context(), service, "user-alice")
	mcpCheck.True(t, err != nil, "starting writes no connection")
	waiting := s.connection(0)
	mcpCheck.Equal(t, "authorizing", waiting.Status)
	s.do("alice", http.MethodPost, s.path(0, "/connection/cancel"), gin.H{"flowId": waiting.FlowID}, http.StatusOK)
	mcpCheck.Equal(t, "canceled", s.connection(0).LastOutcome)
	mcpCheck.Contains(t, s.finish(first, http.StatusOK), `"outcome":"canceled"`)

	second := s.start(0)
	s.do("alice", http.MethodPost, s.path(0, "/connection/cancel"), gin.H{"flowId": waiting.FlowID}, http.StatusOK)
	mcpCheck.Equal(t, "authorizing", s.connection(0).Status, "an old number cancels nothing")
	denied := second
	denied.Code, denied.Error = "", "access_denied"
	mcpCheck.Contains(t, s.finish(denied, http.StatusOK), `"outcome":"canceled"`)

	// An exchange still out is replaced by a new start and writes nothing.
	var next MCPOAuthInput
	reply := s.finishHeld(s.start(0), func() { next = s.start(0) })
	mcpCheck.Contains(t, reply, "mcp_oauth_flow_expired")
	mcpCheck.Equal(t, 0, s.grants())
	reply = s.finishHeld(next, func() { mcpCheck.Equal(t, "unsupported", s.disconnect(0)) })
	mcpCheck.NotContains(t, reply, `"outcome":"done"`)
	mcpCheck.Equal(t, "not_connected", s.connection(0).Status)
	mcpCheck.Equal(t, 0, s.grants())

	_, _, revoked := s.counts()
	s.provider.with(func() { s.provider.scope = "read" })
	mcpCheck.Contains(t, s.finish(s.start(0), http.StatusOK), `"outcome":"scope_short"`)
	_, _, after := s.counts()
	mcpCheck.Equal(t, revoked+1, after)
	mcpCheck.Equal(t, "scope_short", s.connection(0).LastOutcome)
	s.provider.with(func() { s.provider.scope = "read write" })

	// An attempt left past its time spends no code, says so, and can be started over.
	late := s.start(0)
	_, err = s.app.addons.db.Exec("UPDATE mcp_oauth_flows SET expires_at_ms=? WHERE state=?", mcpNow()-1, late.State)
	mcpCheck.NoError(t, err)
	spent, _, _ := s.counts()
	mcpCheck.Contains(t, s.finish(late, http.StatusGone), "mcp_oauth_flow_expired")
	unspent, _, _ := s.counts()
	mcpCheck.Equal(t, spent, unspent, "an expired callback exchanges nothing")
	mcpCheck.Equal(t, "timeout", s.connection(0).LastOutcome)

	done := s.start(0)
	exchanges, _, _ := s.counts()
	mcpCheck.Contains(t, s.finish(done, http.StatusOK), `"outcome":"done"`)
	mcpCheck.Contains(t, s.finish(done, http.StatusOK), `"outcome":"done"`)
	again, _, _ := s.counts()
	mcpCheck.Equal(t, exchanges+1, again, "a repeated callback exchanges nothing")
	binding, err := s.app.mcp.store.getBinding(t.Context(), service, "user-alice")
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, binding.SecretCT, 0)
	mcpCheck.Equal(t, 1, s.grants())
	mcpCheck.Equal(t, "ann", s.connection(0).Account)
	awaitAddonActive(t, s.app, s.plugins[0].InstallID)
	token := s.called()

	s.start(0)
	s.do("alice", http.MethodPost, s.path(0, "/connection/cancel"), gin.H{"flowId": s.connection(0).FlowID}, http.StatusOK)
	mcpCheck.Equal(t, token, s.called(), "a canceled reconnect leaves the connection")
	_, _, revoked = s.counts()
	s.provider.with(func() { s.provider.scope = "read" })
	mcpCheck.Contains(t, s.finish(s.start(0), http.StatusOK), `"outcome":"scope_short"`)
	_, _, after = s.counts()
	mcpCheck.Equal(t, revoked, after, "the same account may share the authorization")
	s.provider.with(func() { s.provider.scope = "read write" })
	mcpCheck.Equal(t, token, s.called())
}

func (s *signInCase) refusedCallbacks() {
	t := s.t
	t.Helper()
	exchanges, _, _ := s.counts()
	in := s.start(0)
	wrongPath, wrongIss, noIss := in, in, in
	wrongPath.IssuerKey = issuerKey("https://other.example")
	wrongIss.Iss = "https://other.example"
	noIss.Iss = ""
	for _, bad := range []MCPOAuthInput{wrongPath, wrongIss, noIss} {
		mcpCheck.Contains(t, s.finish(bad, http.StatusForbidden), "connect_issuer_mismatch")
	}
	s.do("bob", http.MethodPost, "/v1/mcp/oauth/complete", in, http.StatusGone)
	s.finishRaw(`{"state":"`+in.State+`","code":"a","code":"b"}`, http.StatusBadRequest)
	// The app now points at another endpoint of the same server.
	move := func(endpoint string) {
		_, err := s.app.addons.db.Exec("UPDATE oauth_client_apps SET token_endpoint=?,generation=generation+1 WHERE audience=?",
			endpoint, s.plugins[0].InstallID)
		mcpCheck.NoError(t, err)
	}
	move("https://auth.example/elsewhere")
	mcpCheck.Contains(t, s.finish(in, http.StatusOK), `"outcome":"failed"`)
	move("https://auth.example/token")
	after, _, _ := s.counts()
	mcpCheck.Equal(t, exchanges, after, "no refused callback spends the code")
	s.connect(0)
	after, _, _ = s.counts()
	mcpCheck.Equal(t, exchanges+1, after)
}

func (s *signInCase) finishRaw(body string, status int) {
	s.t.Helper()
	s.do("alice", http.MethodPost, "/v1/mcp/oauth/complete", json.RawMessage(body), status)
}

// signedInFor connects plugin one with a token living ttl seconds.
func (s *signInCase) signedInFor(ttl int) mcpService {
	s.t.Helper()
	s.provider.with(func() { s.provider.ttl, s.provider.refuse, s.provider.lost = ttl, false, 0 })
	s.connect(0)
	s.provider.with(func() { s.provider.ttl = 3600 })
	service, err := s.app.mcp.store.getService(s.t.Context(), s.plugins[0].ServiceID)
	mcpCheck.NoError(s.t, err)
	return service
}

func (s *signInCase) token(ctx context.Context, service mcpService) (string, error) {
	c, _, err := s.app.credentialFor(ctx, service, "user-alice", 0)
	return c.AccessToken, err
}

// settled waits for the renewal in progress to finish.
func (s *signInCase) settled(service mcpService) {
	s.t.Helper()
	release, err := s.app.mcp.renewLocks.LockCtx(s.t.Context(), service.ID+"|user-alice")
	mcpCheck.NoError(s.t, err)
	release()
}

func (s *signInCase) renewal() {
	t := s.t
	t.Helper()
	ctx := t.Context()
	// Eight calls read the ended token before any of them renews.
	service := s.signedInFor(0)
	_, before, _ := s.counts()
	vault := s.app.mcp.vault
	s.app.mcp.vault = &readBarrier{connectVault: vault, waiting: 8, open: make(chan struct{})}
	tokens := make(chan string, 8)
	for range 8 {
		go func() {
			token, err := s.token(ctx, service)
			mcpCheck.NoError(t, err)
			tokens <- token
		}()
	}
	var seen []string
	for range 8 {
		seen = append(seen, <-tokens)
	}
	s.app.mcp.vault = vault
	mcpCheck.Len(t, slices.Compact(seen), 1)
	_, after, _ := s.counts()
	mcpCheck.Equal(t, before+1, after, "one renewal for all")

	// Lost answer with a token still good: keep using it.
	service = s.signedInFor(40)
	s.provider.with(func() { s.provider.lost = 1 })
	token, err := s.token(ctx, service)
	mcpCheck.NoError(t, err)
	mcpCheck.NotEmpty(t, token)
	mcpCheck.Equal(t, "connected", s.connection(0).Status)
	// Lost answer with an ended token: one retry, then sign in again.
	service = s.signedInFor(0)
	_, before, _ = s.counts()
	s.provider.with(func() { s.provider.lost = 2 })
	for range 3 {
		_, err = s.token(ctx, service)
		mcpCheck.True(t, err != nil)
	}
	_, after, _ = s.counts()
	mcpCheck.Equal(t, before+2, after)
	mcpCheck.Equal(t, "renew_unknown", s.connection(0).LastOutcome)
	// The app's own credentials being refused leaves the member's grant alone.
	service = s.signedInFor(0)
	s.provider.with(func() { s.provider.refuseCode = "invalid_client" })
	_, err = s.token(ctx, service)
	mcpCheck.Equal(t, "connect_refresh_unavailable", mcpFailureCode(err))
	mcpCheck.Equal(t, "connected", s.connection(0).Status)
	service = s.signedInFor(40)
	token, err = s.token(ctx, service)
	mcpCheck.NoError(t, err)
	mcpCheck.NotEmpty(t, token) // the old token keeps serving
	s.settled(service)
	mcpCheck.Equal(t, "connected", s.connection(0).Status)
	s.provider.with(func() { s.provider.refuseCode = "" })

	service = s.signedInFor(0)
	s.provider.with(func() { s.provider.refuse = true })
	_, err = s.token(ctx, service)
	mcpCheck.Equal(t, "mcp_binding_expired", mcpFailureCode(err))
	mcpCheck.Equal(t, "expired", s.connection(0).Status)
	mcpCheck.Equal(t, "rejected", s.connection(0).LastOutcome)
	s.renewalInterrupted()
}

func (s *signInCase) renewalInterrupted() {
	t := s.t
	t.Helper()
	// A token that still covers the call is used without waiting.
	service := s.signedInFor(200)
	held, release := s.provider.pause()
	old, err := s.token(t.Context(), service)
	mcpCheck.NoError(t, err)
	<-held
	// Neither a change to the service nor the caller leaving stops the write.
	name := "Renamed"
	mcpCheck.NoError(t, s.app.mcp.store.updateService(t.Context(), service, MCPServicePatch{DisplayName: &name}))
	release()
	s.settled(service)
	renewed, err := s.token(t.Context(), service)
	mcpCheck.NoError(t, err)
	mcpCheck.NotEqual(t, old, renewed)

	service = s.signedInFor(0)
	ctx, cancel := context.WithCancel(t.Context())
	held, release = s.provider.pause()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.token(ctx, service)
	}()
	<-held
	cancel()
	release()
	<-done
	s.settled(service)
	_, before, _ := s.counts()
	_, err = s.token(t.Context(), service)
	mcpCheck.NoError(t, err)
	_, after, _ := s.counts()
	mcpCheck.Equal(t, before, after, "the canceled renewal was written")

	service = s.signedInFor(0)
	held, release = s.provider.pause()
	done = make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.token(t.Context(), service)
	}()
	<-held
	s.disconnect(0)
	release()
	<-done
	mcpCheck.Equal(t, "not_connected", s.connection(0).Status)
	mcpCheck.Equal(t, 0, s.grants())
}

// switching fills in a key while signing in is under way or done.
func (s *signInCase) switching() {
	t := s.t
	t.Helper()
	useKey := func(name, key string) {
		t.Helper()
		s.do("alice", http.MethodPost, s.path(0, "/connection/secret"),
			gin.H{"methodId": "token", "name": name, "fields": gin.H{"token": key}}, http.StatusOK)
	}
	_, _, before := s.counts()
	reply := s.finishHeld(s.start(0), func() { useKey("First", "own-key-one") })
	mcpCheck.NotContains(t, reply, `"outcome":"done"`)
	mcpCheck.Equal(t, "own-key-one", s.called())
	_, _, after := s.counts()
	mcpCheck.Equal(t, before+1, after, "the authorization that lost is given up")
	mcpCheck.Equal(t, 0, s.grants())
	mcpCheck.Equal(t, "", s.connection(0).LastOutcome)

	s.disconnect(0)
	s.start(0)
	s.do("alice", http.MethodPost, s.path(0, "/connection/cancel"), gin.H{"flowId": s.connection(0).FlowID}, http.StatusOK)
	mcpCheck.Equal(t, "canceled", s.connection(0).LastOutcome)
	useKey("Second", "own-key-two")
	mcpCheck.Equal(t, "", s.connection(0).LastOutcome, "an attempt from before the key is over")

	s.connect(0)
	_, _, before = s.counts()
	useKey("Third", "own-key-three")
	_, _, after = s.counts()
	mcpCheck.Equal(t, before+1, after, "the account the key replaces is given up")
	mcpCheck.Equal(t, 0, s.grants())
	s.disconnect(0)
}

// removing uninstalls a plugin while its member signs in again, and clears an
// authorization nothing refers to.
func (s *signInCase) removing() {
	t := s.t
	t.Helper()
	s.provider.with(func() { s.provider.revokeDown = false })
	s.connect(1)
	var last string
	vault := s.app.mcp.vault
	s.app.mcp.vault = &useHook{connectVault: vault, then: func() {
		s.connect(1)
		s.provider.with(func() { last = "signin-refresh-" + strconv.Itoa(s.provider.issued) })
	}}
	s.do("alice", http.MethodDelete, s.path(1, ""), nil, http.StatusOK)
	s.app.mcp.vault = vault
	mcpCheck.Equal(t, 0, s.grants())
	s.provider.with(func() {
		mcpCheck.True(t, last != "" && slices.Contains(s.provider.revoked, last), last, s.provider.revoked)
	})

	// The previous release removes the connection alone.
	s.connect(0)
	_, err := s.app.addons.db.Exec("DELETE FROM mcp_bindings WHERE service_id=?", s.plugins[0].ServiceID)
	mcpCheck.NoError(t, err)
	s.start(0)
	s.app.sweepConnectOrphans(t.Context())
	mcpCheck.Equal(t, 1, s.grants(), "signing in may still use it")
	_, err = s.app.addons.db.Exec("UPDATE mcp_oauth_flows SET expires_at_ms=? WHERE service_id=?", mcpNow()-1, s.plugins[0].ServiceID)
	mcpCheck.NoError(t, err)
	s.app.sweepConnectOrphans(t.Context())
	mcpCheck.Equal(t, 0, s.grants())
}

func (s *signInCase) ending() {
	t := s.t
	t.Helper()
	revokes := func(run func() string, want string, count int) {
		t.Helper()
		_, _, before := s.counts()
		mcpCheck.Equal(t, want, run())
		_, _, after := s.counts()
		mcpCheck.Equal(t, before+count, after, want)
	}
	one := func() string { return s.disconnect(0) }
	two := func() string { return s.disconnect(1) }
	s.connect(0)
	revokes(one, "done", 1)
	mcpCheck.Equal(t, 0, s.grants())
	s.connect(0)
	s.provider.with(func() { s.provider.account = "bo" })
	s.connect(1)
	revokes(two, "done", 1)
	s.provider.with(func() { s.provider.account = "ann" })
	s.connect(1)
	revokes(two, "kept", 0)
	mcpCheck.NotEmpty(t, s.called())
	s.provider.with(func() { s.provider.revokeDown = true })
	revokes(one, "failed", 0)
	mcpCheck.Equal(t, "not_connected", s.connection(0).Status)
	mcpCheck.Equal(t, 0, s.grants())
}
