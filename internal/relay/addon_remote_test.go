package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type addonTicketFixture struct {
	member, audience string
	revoked          atomic.Bool
}

func (*addonTicketFixture) Get(context.Context, string, string, string, []string) (ext.FirstPartyTicket, error) {
	panic("unexpected foreground ticket")
}

func (*addonTicketFixture) GetOnce(context.Context, string, string, string, []string) (ext.FirstPartyTicket, error) {
	panic("unexpected one-shot ticket")
}

func (f *addonTicketFixture) GetBackground(_ context.Context, member, audience string, _ []string) (ext.FirstPartyTicket, error) {
	if f.revoked.Load() {
		return ext.FirstPartyTicket{}, mcpFailure("mcp_access_revoked", "")
	}
	f.member, f.audience = member, audience
	return ext.FirstPartyTicket{AccessToken: "fixture-background-ticket"}, nil
}

type addonEditionFixture struct{ ext.RelayPlugin }

func (addonEditionFixture) DefaultAddons() []string   { return []string{"mosaic"} }
func (addonEditionFixture) FirstPartyHosts() []string { return []string{"mosaic.example"} }

// C15 checks the edition host boundary and the background-ticket credential.
func TestRemoteAddonUsesFirstPartyTicket(t *testing.T) {
	tickets := &addonTicketFixture{}
	app := &App{firstParty: tickets, plugins: []ext.RelayPlugin{addonEditionFixture{
		RelayPlugin: frameTestPlugin{name: "addon-edition-fixture"},
	}}}
	app.installAddonCapabilities()
	manifest := &addon.Manifest{Extension: addon.Extension{Hosts: []string{"mosaic.example", "other.example"},
		Credentials: &addon.Credentials{FirstParty: &addon.FirstParty{Audience: "mosaic", Scopes: []string{"mosaic.read"}}}}}
	install := addonInstall{Source: "builtin"}
	_, _, err := app.addonRemoteService(t.Context(), install, mcpService{}, manifest,
		addon.Server{URL: "https://other.example/mcp"}, "user-alice", mcpCredential{AccessToken: "fixture-agent-token"})
	mcpCheck.Equal(t, "ops_permission_denied", mcpFailureCode(err))
	mcpCheck.Equal(t, "", tickets.member)
	service, credential, err := app.addonRemoteService(t.Context(), install, mcpService{}, manifest,
		addon.Server{URL: "https://mosaic.example/mcp"}, "user-alice", mcpCredential{AccessToken: "fixture-agent-token"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "user-alice", tickets.member)
	mcpCheck.Equal(t, "mosaic", tickets.audience)
	mcpCheck.Equal(t, "fixture-background-ticket", credential.AccessToken)
	mcpCheck.Equal(t, "Authorization", service.Auth.TokenHeader)

	app, router, daemon := setupMCP(t, addonEditionFixture{RelayPlugin: frameTestPlugin{name: "mosaic-ticket-fixture"}},
		sharedClientFixture{frameTestPlugin{name: "shared-client-fixture"}})
	app.firstParty = tickets
	serveSignedAddonFixture(t, app, "builtin", "1.0.0", `,"credentials":{"firstParty":{"audience":"mosaic","scopes":["mosaic.read"]}}`)
	client := app.mcp.upstream.outbound.client
	fixture := client.Transport
	client.Transport = opsTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer fixture-background-ticket" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		return fixture.RoundTrip(request)
	})
	input := addonInstallInput{Name: "mosaic", RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "ticket"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.PreviewHash = preview.PreviewHash
	result, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	if err != nil || result.Plugin == nil {
		t.Fatalf("first-party plugin installation failed: %v", err)
	}
	awaitAddonActive(t, app, result.Plugin.InstallID)
	call := wire.MCPServicesCall{Name: "mosaic_read"}
	mcpCheck.Contains(t, string(mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, call).Data), "fixture result")
	tickets.revoked.Store(true)
	mcpCheck.Equal(t, "mcp_access_revoked", mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, call).ErrorCode)
	testForwardedPlugin(t, app, router)
	testSeparateSignIns(t, app, router)
	testForwardedAnswers(t, app, router, daemon)
}

// installOfficialFixture previews a signed fixture by name, as the catalog does.
func installOfficialFixture(t *testing.T, router *gin.Engine, name string) wire.PluginView {
	t.Helper()
	reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": name})
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
	return installUnconnected(t, router, addonInstallInput{InspectID: preview.InspectID,
		PreviewHash: preview.PreviewHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: name})
}

// A product with only one entry tool: people see the manifest's tools, and only
// the request that is sent carries the product's own names.
func testForwardedPlugin(t *testing.T, app *App, router *gin.Engine) {
	t.Helper()
	const declared = `,"description":{"zh":"总入口","en":"One entry"},"forwards":{"main":{"tool":"call_tool","nameField":"name","argumentsField":"arguments"}}`
	options := addonFixtureOptions{name: "hubone", prefix: "hubone", protocol: "1.3",
		tools: `{"get_round":{"server":"main","risk":"read","upstream":"vendor_get_round","inputSchema":{"type":"object"},"label":{"en":"Round"}},
			"add_note":{"server":"main","risk":"write","upstream":"vendor_add_note","inputSchema":{"type":"object"},"label":{"en":"Note"}}}`,
		servers: `{"main":{"type":"streamable-http","url":"https://hub.example/mcp"}}`,
		assets:  map[string][]byte{"skills/hubone/SKILL.md": []byte("# Hub\n")}}
	serveSignedAddonFixture(t, app, "official", "1.1.0", declared, options)
	var sent []string
	// The product's own listing names none of the declared tools.
	listing := &signInProvider{tools: []string{"call_tool", "search_tools"}}
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		mcpCheck.NoError(t, err)
		request.Body = io.NopCloser(bytes.NewReader(body))
		var in struct {
			Method string
			Params map[string]json.RawMessage
		}
		mcpCheck.NoError(t, json.Unmarshal(body, &in))
		if in.Method != "tools/call" {
			return listing.RoundTrip(request)
		}
		arguments := string(in.Params["arguments"])
		sent = append(sent, string(in.Params["name"])+" "+arguments)
		var result any = gin.H{"isError": strings.Contains(arguments, "gone"), "content": []gin.H{{"type": "text", "text": "fixture round"}}}
		if strings.Contains(arguments, "weird") {
			result = "not a result"
		}
		return signInReply(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
	})
	hub := installOfficialFixture(t, router, "hubone")
	awaitAddonActive(t, app, hub.InstallID)
	rows, err := app.mcp.store.listTools(t.Context(), hub.ServiceID)
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, rows, 2)
	for _, row := range rows {
		mcpCheck.Equal(t, map[string]string{"get_round": "read", "add_note": "write"}[row.Name], row.Risk, row.Name)
	}
	run := func(tool string, args any) string {
		return relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls",
			gin.H{"serviceId": hub.ServiceID, "tool": tool, "arguments": args}).Body.String()
	}
	mcpCheck.Contains(t, run("get_round", gin.H{"name": "call_tool", "round": 1}), "fixture round")
	for _, name := range []string{"call_tool", "search_tools", "vendor_get_round"} {
		mcpCheck.Contains(t, run(name, gin.H{}), "mcp_tool_unknown")
	}
	mcpCheck.Contains(t, run("get_round", []int{1}), "mcp_input_invalid")
	mcpCheck.Equal(t, []string{`"call_tool" {"arguments":{"name":"call_tool","round":1},"name":"vendor_get_round"}`}, sent)
	mcpCheck.Contains(t, run("get_round", gin.H{"id": "gone"}), "ops_upstream_rejected")
	mcpCheck.NotContains(t, run("get_round", gin.H{"id": "weird"}), "fixture round")

	options.tools = strings.Replace(options.tools, "vendor_get_round", "vendor_delete_round", 1)
	serveSignedAddonFixture(t, app, "official", "1.2.0", declared, options)
	_, err = app.upgradeAddon(t.Context(), "user-alice", hub.InstallID, "1.2.0", "", false)
	mcpCheck.Equal(t, "plugin_preview_stale", mcpFailureCode(err))
}

// What an agent gets back through a forwarding plugin: the product's own words
// when it refuses, and a card that says what is about to change.
func testForwardedAnswers(t *testing.T, app *App, router *gin.Engine, daemon *wsConn) {
	t.Helper()
	const board = `"boardId":{"type":"string"}`
	serveSignedAddonFixture(t, app, "official", "2.0.0", `,"description":{"zh":"总入口","en":"One entry"},"forwards":{"main":{"tool":"call_tool","nameField":"name","argumentsField":"arguments"}},
			"connect":{"site":{"id":"hubsite","name":{"en":"Hub"}},"methods":[{"id":"token","type":"secret","label":{"en":"Token"},"credentialType":"api_token",
			"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
			"delivery":{"mode":"proxy","hosts":["hubtwo.example"],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}]}`,
		addonFixtureOptions{name: "hubtwo", prefix: "hubtwo", protocol: "1.3",
			servers: `{"main":{"type":"streamable-http","url":"https://hubtwo.example/mcp"}}`,
			assets:  map[string][]byte{"skills/hubtwo/SKILL.md": []byte("# Hub\n")},
			tools: `{"ping":{"server":"main","risk":"read","role":"health","upstream":"v_ping","inputSchema":{"type":"object"},"label":{"en":"Ping"}},
				"get_board":{"server":"main","risk":"read","upstream":"v_get","inputSchema":{"type":"object","properties":{` + board + `},"required":["boardId"]},"label":{"en":"Board"}},
				"remove_rule":{"server":"main","risk":"write","confirmWrite":true,"upstream":"v_remove","subject":{"tool":"get_board","path":"rules[code={code}].text"},
					"inputSchema":{"type":"object","properties":{` + board + `,"code":{"type":"string"},"reason":{"type":"string","title":"Reason"},"same":{"type":"string","title":"Same"}}},
					"argumentNames":{"boardId":{"zh":"看板","en":"Board"},"reason":{"zh":"理由","en":"Why"}},"label":{"en":"Remove a rule"}},
				"retitle":{"server":"main","risk":"write","confirmWrite":true,"upstream":"v_retitle","label":{"en":"Retitle"},
					"inputSchema":{"type":"object","properties":{` + board + `,"title":{"type":"string","title":"New title"},"note":{"type":"string","description":"Why. More."},"force":{"type":"boolean","title":"Force"},"password":{"type":"string","title":"Password"}}}},
				"refresh_cache":{"server":"main","risk":"write","confirmWrite":true,"upstream":"v_refresh","label":{"en":"Refresh"},"inputSchema":{"type":"object"}},
				"reset_rule":{"server":"main","risk":"write","confirmWrite":true,"upstream":"v_reset","subject":{"tool":"get_board","path":"rules.text"},"label":{"en":"Reset"},"inputSchema":{"type":"object"}}}`})
	rule := "Ship only\nafter review"
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		mcpCheck.NoError(t, err)
		request.Body = io.NopCloser(bytes.NewReader(body))
		var in struct {
			Method string
			Params struct {
				Arguments struct {
					Name      string
					Arguments struct{ BoardID string }
				}
			}
		}
		mcpCheck.NoError(t, json.Unmarshal(body, &in))
		if in.Method != "tools/call" {
			// A forwarded tool is missing unless the product lists its entry tool.
			return (&signInProvider{tools: []string{"call_tool"}}).RoundTrip(request)
		}
		name, id := in.Params.Arguments.Name, in.Params.Arguments.Arguments.BoardID
		if id == "lapsed" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		result := gin.H{"content": []gin.H{{"type": "text", "text": "done"}}, "structuredContent": gin.H{"rules": []gin.H{{"code": "R1", "text": rule}}}}
		code := map[string]string{"v_get archived": "board_archived", "v_get gone": "not_found", "v_remove locked": "rule_locked"}[name+" "+id]
		if code != "" {
			result = gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": "refused: " + code}}, "structuredContent": gin.H{"code": code, "hint": "ask an owner"}}
		}
		return signInReply(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
	})
	hub := installOfficialFixture(t, router, "hubtwo")
	connected := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/"+hub.InstallID+"/connection/secret",
		gin.H{"methodId": "token", "name": "hub", "fields": gin.H{"token": "hub-key-fixture"}})
	mcpCheck.Equal(t, http.StatusOK, connected.Code, connected.Body.String())
	awaitAddonActive(t, app, hub.InstallID)
	app.audit = NewMemAudit(64)
	agent := func(method string, args any) string {
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", method, args)
		if call, ok := args.(wire.MCPServicesCall); ok {
			args = call.Name + " " + string(call.Arguments)
		}
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, method, args, string(reply.Detail))
		return string(reply.Data)
	}
	call := func(tool, args string) string {
		return agent(wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "hubtwo_" + tool, Arguments: json.RawMessage(args)})
	}
	recorded := func(want string) {
		var code string
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(),
			"SELECT code FROM ops_calls WHERE service_id=? AND status='failed' AND code=? LIMIT 1", hub.ServiceID, want).Scan(&code))
	}
	call("get_board", `{"boardId":"b1"}`)
	for id, code := range map[string]string{"archived": "board_archived", "gone": "not_found"} {
		answer := call("get_board", `{"boardId":"`+id+`"}`)
		for _, part := range []string{`"isError":true`, "refused: " + code, "ask an owner", "以下内容来自第三方服务"} {
			mcpCheck.Contains(t, answer, part)
		}
	}
	recorded("ops_upstream_rejected")
	recorded("not_found")
	var audited []string
	for _, event := range app.audit.Query(AuditQuery{Kind: "mcp.tool.call", Target: hub.ServiceID, Limit: 8}) {
		var detail struct{ Code string }
		mcpCheck.NoError(t, json.Unmarshal([]byte(event.Detail), &detail))
		audited = append(audited, event.Result+" "+detail.Code)
	}
	mcpCheck.ElementsMatch(t, []string{"ok ok", "denied ops_upstream_rejected", "denied not_found"}, audited)

	card := func(tool, args string) wire.OpsNeedsConfirmation {
		var out struct {
			Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
		}
		mcpCheck.NoError(t, json.Unmarshal([]byte(call(tool, args)), &out))
		mcpCheck.True(t, out.Structured.Preview != nil, tool, args)
		return out.Structured
	}
	unknown := []wire.LocalText{opsPolicyText("ops.card.unknown", nil)}
	// The read fails and nothing else in the call means anything to a person.
	mcpCheck.Equal(t, unknown, card("remove_rule", `{"boardId":"archived","code":"R1"}`).Preview.Lines)
	mcpCheck.Equal(t, unknown, card("retitle", `{"boardId":"b1","force":true}`).Preview.Lines)
	noInputs := []wire.LocalText{opsPolicyText("ops.card.no_inputs", nil)}
	emptyInputs := card("refresh_cache", `{}`)
	mcpCheck.Equal(t, noInputs, emptyInputs.Preview.Lines)
	// A declared subject that could not be read still says so, even without inputs.
	unreadSubject := card("reset_rule", `{}`)
	mcpCheck.Equal(t, unknown, unreadSubject.Preview.Lines)
	for _, opened := range []wire.OpsNeedsConfirmation{emptyInputs, unreadSubject} {
		relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+opened.CallID+"/reject", gin.H{})
	}
	mcpCheck.Equal(t, []wire.LocalText{{ZH: "Why：tidy", EN: "Why: tidy"}, {ZH: "New title：Next up", EN: "New title: Next up"}},
		card("retitle", `{"boardId":"b1","title":"Next\nup","note":"tidy","force":true}`).Preview.Lines)

	// Nothing shaped like a key reaches a card or its record, wherever it came from.
	leak, was := "ghp_"+strings.Repeat("a1B2", 9), rule
	rule = "Rotate " + leak
	for _, opened := range []wire.OpsNeedsConfirmation{card("retitle", `{"boardId":"b1","title":"use `+leak+`","password":"open sesame"}`),
		card("remove_rule", `{"boardId":"b1","code":"R1"}`)} {
		stored, err := app.opsCalls().get(t.Context(), opened.CallID)
		mcpCheck.NoError(t, err)
		shown, err := json.Marshal(opened.Preview.Lines)
		mcpCheck.NoError(t, err)
		for _, text := range []string{string(shown), string(stored.Preview)} {
			mcpCheck.NotContains(t, text, "ghp_a1B2")
			mcpCheck.NotContains(t, text, "sesame")
		}
		// Only so many cards may wait at once.
		relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+opened.CallID+"/reject", gin.H{})
	}
	// Texts that only differ past what a card shows are not the same words.
	rule = strings.Repeat("长", opsSubjectRunes) + "一"
	longer := card("remove_rule", `{"boardId":"b1","code":"R1","same":"`+strings.Repeat("长", opsSubjectRunes)+`二"}`)
	mcpCheck.Len(t, longer.Preview.Lines, 2)
	relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+longer.CallID+"/reject", gin.H{})
	rule = was

	about := []wire.LocalText{{ZH: "要处理的是：「Ship only after review」", EN: `This is about: "Ship only after review"`}}
	// What was read comes first, then what else there is to judge, each name in its
	// card's language; a named identifier and a repeat of the subject stay off.
	pending := card("remove_rule", `{"boardId":"locked","code":"R1","reason":"stale","same":"Ship only after review"}`)
	mcpCheck.Equal(t, append(about, wire.LocalText{ZH: "理由：stale", EN: "Why: stale"}), pending.Preview.Lines)
	// The card keeps its words when the product's change before the answer.
	rule = "Reworded"
	answered := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
	mcpCheck.Contains(t, answered.Body.String(), "ops_upstream_rejected")
	later := agent(sessiontools.GetOpsCall, gin.H{"callId": pending.CallID})
	for _, part := range []string{"refused: rule_locked", "ask an owner", "Ship only after review", `"status":"failed"`} {
		mcpCheck.Contains(t, later, part)
	}
	// A connection that ends during the read leaves no card nobody could carry out.
	lapsed := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
		wire.MCPServicesCall{Name: "hubtwo_remove_rule", Arguments: json.RawMessage(`{"boardId":"lapsed","code":"R1"}`)})
	mcpCheck.Equal(t, "mcp_binding_expired", lapsed.ErrorCode, string(lapsed.Data))
}

// sharedClientFixture is a deployment that registered one client with the
// account service for everyone.
type sharedClientFixture struct{ frameTestPlugin }

func (sharedClientFixture) OAuthClientApp(_ context.Context, issuer string) (ext.OAuthClientApp, bool, error) {
	return ext.OAuthClientApp{ClientID: "shared-client", TokenEndpoint: "https://account.example/token"},
		issuer == "https://account.example", nil
}

// accountServiceFixture is one authorization server in front of the services. It
// keeps one grant per client, so a shared client ends the earlier sign-in.
type accountServiceFixture struct {
	mu      sync.Mutex
	clients int
	grants  map[string]string // client → live access token
}

func (f *accountServiceFixture) RoundTrip(request *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const issuer = "https://account.example"
	switch request.URL.Path {
	case "/.well-known/oauth-protected-resource/mcp":
		return signInReply(http.StatusOK, gin.H{"resource": "https://" + request.URL.Host + "/mcp", "authorization_servers": []string{issuer}})
	case "/.well-known/oauth-authorization-server":
		return signInReply(http.StatusOK, gin.H{"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "registration_endpoint": issuer + "/register",
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
	case "/register":
		f.clients++
		return signInReply(http.StatusCreated, gin.H{"client_id": "client-" + strconv.Itoa(f.clients)})
	case "/token":
		client := request.FormValue("client_id")
		f.grants[client] = "account-access-" + request.FormValue("code")
		return signInReply(http.StatusOK, gin.H{"access_token": f.grants[client], "token_type": "Bearer", "expires_in": 3600, "scope": "read"})
	}
	if !slices.Contains(slices.Collect(maps.Values(f.grants)), strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")) {
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
	}
	return (&signInProvider{}).RoundTrip(request)
}

// Two plugins signing in at one account service each get their own client, and a
// method that names its endpoints still uses the shared one.
func testSeparateSignIns(t *testing.T, app *App, router *gin.Engine) {
	t.Helper()
	forgetSignIns(t, app)
	declared := `"issuer":"https://account.example","authorizationEndpoint":"https://account.example/authorize",
		"tokenEndpoint":"https://account.example/token","app":{"consoleUrl":"https://account.example/apps"}`
	var plugins []wire.PluginView
	for i, oauth := range []string{`"discover":true`, `"discover":true`, declared} {
		name := "acct" + strconv.Itoa(i)
		serveSignedAddonFixture(t, app, "official", "1."+strconv.Itoa(i+3)+".0", `,"connect":{"site":{"id":"account","name":{"en":"Account"}},
			"methods":[{"id":"signin","type":"oauth","label":{"en":"Sign in"},"oauth":{`+oauth+`,"scopes":[{"name":"read","label":{"en":"Read"}}]},
			"delivery":{"mode":"proxy","hosts":["`+name+`.example"]}}]}`, addonFixtureOptions{name: name, prefix: name, protocol: "1.2",
			tools:   `{"read":{"risk":"read","label":{"en":"Read"}}}`,
			servers: `{"mosaic":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`})
		plugins = append(plugins, installOfficialFixture(t, router, name))
	}
	app.mcp.upstream.outbound.client.Transport = &accountServiceFixture{grants: map[string]string{}}
	web := relaytestHTTP(router, "alice")
	start := func(plugin int) url.Values {
		reply := web.Request(http.MethodPost, "/v1/plugins/"+plugins[plugin].InstallID+"/connection/start", gin.H{"methodId": "signin"})
		var out struct{ AuthorizeURL string }
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		address, err := url.Parse(out.AuthorizeURL)
		mcpCheck.NoError(t, err)
		return address.Query()
	}
	for i := range 2 {
		query := start(i)
		mcpCheck.Equal(t, "client-"+strconv.Itoa(i+1), query.Get("client_id"))
		done := web.Request(http.MethodPost, "/v1/mcp/oauth/complete",
			MCPOAuthInput{State: query.Get("state"), Code: plugins[i].Name, IssuerKey: issuerKey("https://account.example")})
		mcpCheck.Contains(t, done.Body.String(), `"outcome":"done"`)
		awaitAddonActive(t, app, plugins[i].InstallID)
	}
	for _, plugin := range plugins[:2] {
		called := web.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": plugin.ServiceID, "tool": "read", "arguments": gin.H{}})
		mcpCheck.Contains(t, called.Body.String(), "fixture result")
	}
	mcpCheck.Equal(t, "shared-client", start(2).Get("client_id"))
}
