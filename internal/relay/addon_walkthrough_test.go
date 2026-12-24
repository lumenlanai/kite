package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type walkthroughCredentialVault struct{ frameTestPlugin }

func (walkthroughCredentialVault) UseMCPCredential(_ context.Context, member, ref, service string) ([]byte, error) {
	if member != "user-alice" || ref != "fixture-ref" || service != addonServiceID(member, "walkthrough") {
		return nil, ext.ErrMCPCredentialGone
	}
	return []byte(`{"v":2,"fields":{"token":"mosaic-vault-fixture"}}`), nil
}

// C24 drives the package lifecycle through the session's MCP tools.
func TestAgentWalkthroughViaMCP(t *testing.T) {
	app, router, daemon := setupMCP(t, newOpsChooserFixture(opsChooserVaultReply), walkthroughCredentialVault{frameTestPlugin{name: "walkthrough-vault"}})
	serveOfficialCredentialFixture(t, app)
	client := app.mcp.upstream.outbound.client
	fixture := client.Transport
	var requests atomic.Int32
	client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		if req.Header.Get("Authorization") != "Bearer mosaic-vault-fixture" {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}
		return fixture.RoundTrip(req)
	})
	call := func(method string, input any) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", method, input)
	}
	mcpCheck.Contains(t, string(call(sessiontools.SearchPlugins, gin.H{"query": "Mosaic"}).Data), `"name":"mosaic"`)
	mcpCheck.Contains(t, string(call(sessiontools.GetPlugin, gin.H{"name": "mosaic"}).Data), `"version":"1.0.0"`)
	mcpCheck.Contains(t, string(call(sessiontools.ListOpsCredentials, gin.H{"plugin": "mosaic"}).Data), `"credentialId":"c_prod"`)
	input := gin.H{"name": "mosaic", "reason": "Read fixture report", "credentialId": "c_prod",
		"runOn": gin.H{"kind": "remote"}, "idempotencyKey": "walkthrough"}
	result := call(sessiontools.InstallPlugin, input)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, result.Status, result.Message)
	var pending wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(result.Data, &pending))
	mcpCheck.Equal(t, "needs_confirmation", pending.Status)
	if pending.Preview == nil {
		t.Fatal("installation approval has no preview")
	}
	mcpCheck.Contains(t, string(call(sessiontools.InstallPlugin, input).Data), pending.CallID)
	input["idempotencyKey"] = "walkthrough-other"
	var other wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(call(sessiontools.InstallPlugin, input).Data, &other))
	mcpCheck.True(t, other.CallID != "" && other.CallID != pending.CallID)
	serviceID := addonServiceID("user-alice", "walkthrough")
	var count int
	mcpCheck.NoError(t, app.mcp.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM mcp_services WHERE id=?", serviceID).Scan(&count))
	mcpCheck.Equal(t, 0, count)
	web := relaytestHTTP(router, "alice")
	approved := web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm",
		gin.H{"previewHash": pending.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	var receipt struct {
		Result wire.PluginInstallResult
	}
	mcpCheck.NoError(t, json.Unmarshal(approved.Body.Bytes(), &receipt))
	if receipt.Result.Plugin == nil {
		t.Fatal("confirmation did not install the plugin")
	}
	id := receipt.Result.Plugin.InstallID
	mcpCheck.Equal(t, serviceID, receipt.Result.Plugin.ServiceID)
	mcpCheck.Equal(t, "needs_binding", receipt.Result.Plugin.CredentialState)
	mcpCheck.NotEmpty(t, receipt.Result.ConnectCard)
	card, found, err := app.decisions.GetDecision(t.Context(), "user-alice", receipt.Result.ConnectCard)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Contains(t, card.Context, `"id":"c_prod"`)
	app.sweepAddonPreparations(t.Context(), time.Now().Add(61*time.Minute))
	mcpCheck.Equal(t, int32(0), requests.Load())
	bind := "/v1/mcp/services/" + serviceID + "/binding/token"
	badBind := web.Request(http.MethodPost, bind, MCPBindingTokenInput{CredentialRef: "c_prod"})
	mcpCheck.Contains(t, badBind.Body.String(), "mcp_credential_not_found")
	bound := web.Request(http.MethodPost, bind, MCPBindingTokenInput{CredentialRef: "fixture-ref"})
	mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String(), "fixture requests", requests.Load())
	mcpCheck.True(t, requests.Load() > 0, "binding did not probe the mock upstream")
	awaitAddonActive(t, app, id)
	mcpCheck.Contains(t, string(call(sessiontools.GetPlugin, gin.H{"installId": id}).Data), `"credentialState":"ready"`)
	got := call(wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_read"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, got.Status, got.Message)
	mcpCheck.Contains(t, string(got.Data), "fixture result")
	for range 2 {
		interference := newOpsCall("user-alice", "s-mcp-fixture", "", "session", json.RawMessage(`{}`))
		interference.setTool(mcpService{ID: addonServiceID("user-alice", "different-plugin"), Scope: "user", ScopeID: "user-alice"},
			mcpCatalogTool{Name: "other", Risk: "read"}, json.RawMessage(`{}`))
		interference.Status, interference.AddonVersion = "succeeded", "2.0.0"
		mcpCheck.NoError(t, insertOpsCall(t.Context(), app.opsCalls().db, interference))
	}
	history := call(sessiontools.ListOpsCalls, gin.H{"installId": id})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, history.Status, history.Message)
	var page wire.OpsCallsPage
	mcpCheck.NoError(t, json.Unmarshal(history.Data, &page))
	mcpCheck.Len(t, page.Calls, 2)
	for _, entry := range page.Calls {
		mcpCheck.Equal(t, serviceID, entry.ServiceID)
	}
	removed := call(sessiontools.UninstallPlugin, gin.H{"installId": id, "reason": "Finished checking the report"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, removed.Status, removed.Message)
	pending = wire.PluginInstallResult{}
	if json.Unmarshal(removed.Data, &pending) == nil && pending.Status == "needs_confirmation" {
		approved = web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm",
			gin.H{"previewHash": pending.Preview.PreviewHash})
		mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	}
	readback := web.Request(http.MethodGet, "/v1/plugins/"+id, nil)
	mcpCheck.Equal(t, http.StatusNotFound, readback.Code, readback.Body.String())
	mcpCheck.NotContains(t, string(call(wire.MethodMCPServicesList, nil).Data), "mosaic_read")
	external := relaytestHTTP(router, web.AgentBearer(t, "plugin lifecycle", "sessions.write", "review.request"))
	mcpCheck.True(t, external.Tool(t, sessiontools.InstallPlugin, gin.H{"name": "mosaic", "reason": "Verify the external entry", "idempotencyKey": "walkthrough-http"}, &pending))
	if pending.Preview == nil {
		t.Fatal("external install did not open an approval card")
	}
	mcpCheck.Equal(t, "needs_confirmation", pending.Status)
	approval, _, err := app.decisions.GetDecision(t.Context(), "user-alice", pending.DecisionIDs[0])
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "plugin lifecycle", approval.AskerName)
	mcpCheck.Contains(t, approval.Context, `"who":{"kind":"agent","name":"plugin lifecycle"`)
	browser := fakeWebConn("user-alice", false)
	app.hub.addWeb(browser)
	approved = web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	mcpCheck.NoError(t, json.Unmarshal(approved.Body.Bytes(), &receipt))
	// The agent that asked is the one told how connecting went, and the card names it.
	card, _, err = app.decisions.GetDecision(t.Context(), "user-alice", receipt.Result.ConnectCard)
	mcpCheck.NoError(t, err)
	mcpCheck.NotEmpty(t, card.AskerCredential)
	mcpCheck.Equal(t, approval.AskerCredential, card.AskerCredential)
	mcpCheck.Contains(t, card.Context, `"who":{"kind":"agent","name":"plugin lifecycle"`)
	mcpCheck.True(t, drainHasText(browser, receipt.Result.ConnectCard))

	names := regexp.MustCompile(`\bkite_[a-z][a-z0-9_]*\b`)
	tools := app.userSessionTools()
	for _, section := range sessiontools.KiteSkill().Sections {
		if section.ID != "plugins" {
			continue
		}
		for _, name := range names.FindAllString(section.Body, -1) {
			mcpCheck.True(t, slices.ContainsFunc(tools, func(tool sessiontools.Tool) bool { return tool.Name == name }) ||
				app.mcpManagementAllowed(Identity{Actor: "user-alice"}, nil, name), name)
		}
	}
	t.Run("an agent sets up a composed app", func(t *testing.T) {
		lapp, lrouter, ldaemon := setupMCP(t)
		publishLoopPlugin(t, lapp, "davit", "1.5.0", loopCredentialFixture)
		publishLoopApp(t, lapp, "loopagent", "2.6.0", loopDependency("davit", "1.0.0", false))
		call := func(method string, input, out any) {
			t.Helper()
			response := mcpTestCall(t, lapp, ldaemon, "s-mcp-fixture", method, input)
			mcpCheck.Equal(t, wire.ActionToolStatusOK, response.Status, response.Message)
			if out != nil {
				mcpCheck.NoError(t, json.Unmarshal(response.Data, out))
			}
		}
		var found wire.PluginCatalogPage
		call(sessiontools.SearchPlugins, gin.H{"query": "loop"}, &found)
		mcpCheck.True(t, len(found.Items) == 1 && found.Items[0].App && len(found.Items[0].Dependencies) == 1, found.Items)
		var pending wire.PluginInstallResult
		call(sessiontools.InstallPlugin, gin.H{"name": "loopagent", "reason": "Set up the loop", "idempotencyKey": "loop-agent"}, &pending)
		mcpCheck.Equal(t, "needs_confirmation", pending.Status)
		person := relaytestHTTP(lrouter, "alice")
		approved := person.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
		mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
		// Which accounts to connect comes from the plan alone.
		connected := 0
		for _, step := range pending.Plan {
			if step.Action != "connect" {
				continue
			}
			install, err := lapp.addonInstallNamed(t.Context(), "user", "user-alice", step.Plugin)
			mcpCheck.NoError(t, err)
			service, err := lapp.addonService(t.Context(), install.ID)
			mcpCheck.NoError(t, err)
			bound := person.Request(http.MethodPost, "/v1/mcp/services/"+service.ID+"/binding/token", MCPBindingTokenInput{Token: "pasted-fixture-token"})
			mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
			awaitAddonActive(t, lapp, install.ID)
			connected++
		}
		mcpCheck.Equal(t, 1, connected)
		installed := awaitNamedAddon(t, lapp, "user-alice", "loopagent")
		var view wire.PluginView
		call(sessiontools.GetPlugin, gin.H{"installId": installed.ID}, &view)
		mcpCheck.Equal(t, "ready", view.AppState)
		guide := mcpTestCall(t, lapp, ldaemon, "s-mcp-fixture", sessiontools.ReadSkill, gin.H{"name": "loopagent"})
		mcpCheck.Contains(t, string(guide.Data), "then open the app")
		var opened map[string]any
		call(sessiontools.OpenApp, gin.H{"name": "loopagent"}, &opened)
		mcpCheck.Equal(t, "/apps/loopagent", opened["url"])
		mcpCheck.True(t, opened["appState"] == nil, opened)
		var written, data wire.AppData
		call(sessiontools.SetAppData, gin.H{"app": "loopagent", "key": "board", "value": "main", "expectedVersion": 0}, &written)
		call(sessiontools.GetAppData, gin.H{"app": "loopagent"}, &data)
		mcpCheck.True(t, written.Version == 1 && data.Version == 1 && string(data.Values["board"]) == `"main"`, data)
	})
	t.Run("J11 agent connects an account", func(t *testing.T) {
		capp, crouter, cdaemon := setupMCP(t)
		t.Cleanup(func() {
			for _, query := range []string{"DELETE FROM vault_items WHERE scope_id='user-alice'", "DELETE FROM oauth_client_apps WHERE client_id='app-client'"} {
				_, err := capp.addons.db.Exec(query)
				mcpCheck.NoError(t, err)
			}
		})
		guided := strings.Replace(signInPlugin, `"type":"oauth",`, `"type":"oauth","guide":{"ways":[{"title":{"zh":"手动","en":"By hand"},"steps":[{"text":{"zh":"在账号页登记应用","en":"Register the app"}}]}]},`, 1)
		origin := serveAddonFixture(t, capp, "1.0.0", guided, nil, addonFixtureOptions{name: "signin", prefix: "signin", protocol: "1.2", zhName: "拼图",
			tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`, servers: `{"mosaic":{"type":"streamable-http","url":"https://signin.example/mcp"}}`})
		for _, sid := range []string{"s-connect-deny", "s-connect-done"} {
			mcpCheck.NoError(t, capp.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: "user-alice", TUI: true}))
		}
		// Queuing a message locks the conversation's row; the fixture's live only in memory.
		for _, sid := range []string{"s-mcp-fixture", "s-connect-deny", "s-connect-done"} {
			_, err := capp.addons.db.Exec("INSERT INTO sessions (id,machine_id,workspace,running,phase,started_at,updated_at) VALUES (?,'m-mcp-fixture','',1,'idle',?,?)", sid, time.Now(), time.Now())
			mcpCheck.NoError(t, err)
			t.Cleanup(func() {
				for _, query := range []string{"DELETE FROM session_deliveries WHERE session_id=?", "DELETE FROM sessions WHERE id=?"} {
					_, err := capp.addons.db.Exec(query, sid)
					mcpCheck.NoError(t, err)
				}
			})
		}
		skill := ""
		for _, section := range sessiontools.KiteSkill().Sections {
			if section.ID == "plugins" {
				skill = section.Body
			}
		}
		var seen strings.Builder
		call := func(sid, method string, input any) wire.ActionToolResponse {
			t.Helper()
			mcpCheck.True(t, capp.mcpManagementAllowed(Identity{Actor: "user-alice"}, nil, method), method)
			response := mcpTestCall(t, capp, cdaemon, sid, method, input)
			seen.WriteString(string(response.Data) + response.Message)
			return response
		}
		for _, name := range []string{sessiontools.GetPlugin, sessiontools.ListOpsCredentials, sessiontools.SetPluginConnection, sessiontools.GetOpsCall} {
			mcpCheck.Contains(t, skill, name)
		}
		client := relaytestHTTP(crouter, "alice")
		page := fakeWebConn("user-alice", false)
		capp.hub.addWeb(page)
		var pending wire.PluginInstallResult
		asked := call("s-mcp-fixture", sessiontools.InstallPlugin, gin.H{"url": origin, "reason": "Read the account", "runOn": gin.H{"kind": "remote"}, "idempotencyKey": "j11"})
		mcpCheck.NoError(t, json.Unmarshal(asked.Data, &pending))
		if pending.Preview == nil {
			t.Fatal("install opened no approval card", asked.Message)
		}
		// Each reader sees the plugin by its name in their own language.
		mcpCheck.Equal(t, "安装插件 拼图|Install plugin Mosaic", pending.Preview.Summary.ZH+"|"+pending.Preview.Summary.EN)
		// Both cards reach a page that is already open.
		mcpCheck.True(t, drainHasText(page, pending.DecisionIDs[0]))
		approved := client.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
		var receipt struct{ Result wire.PluginInstallResult }
		mcpCheck.NoError(t, json.Unmarshal(approved.Body.Bytes(), &receipt))
		if receipt.Result.Plugin == nil || receipt.Result.ConnectCard == "" {
			t.Fatal("install produced no connection card", approved.Body.String())
		}
		mcpCheck.True(t, drainHasText(page, receipt.Result.ConnectCard))
		id := receipt.Result.Plugin.InstallID
		provider := &signInProvider{account: "ann", scope: "read write", ttl: 3600}
		capp.mcp.upstream.outbound.client.Transport = provider
		registered := client.Request(http.MethodPut, "/v1/plugins/"+id+"/connection/app", gin.H{"methodId": "signin", "clientId": "app-client"})
		mcpCheck.Equal(t, http.StatusOK, registered.Code, registered.Body.String())

		notice := func(sid, card string) string {
			d, _ := capp.deliveries.lookup(t.Context(), "user-alice", sid, "ops:"+card)
			return d.Text
		}
		notices := func(sid string) (n int) {
			mcpCheck.NoError(t, capp.mcp.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM session_deliveries WHERE session_id=?", sid).Scan(&n))
			return n
		}
		said := func(sid, key, prefix, account string) string {
			loc := capp.agentLocaleOf(sid)
			return agenttext.T(loc, "connect.outcome."+key, agenttext.P{"prefix": agenttext.T(loc, "answer.prefix."+prefix, nil), "site": "Sign-in", "account": account, "name": "拼图"})
		}
		answer := func(sid, card string) string {
			var out struct{ Card struct{ Answer string } }
			mcpCheck.NoError(t, json.Unmarshal(call(sid, sessiontools.GetOpsCall, gin.H{"callId": card}).Data, &out))
			return out.Card.Answer
		}
		connect := func(sid string) (string, wire.ActionToolResponse) {
			response := call(sid, sessiontools.SetPluginConnection, gin.H{"installId": id, "action": "connect", "reason": "Read the account"})
			var out struct{ Status, ConnectCard string }
			_ = json.Unmarshal(response.Data, &out)
			return out.ConnectCard, response
		}

		// An unanswered card expires and says so once.
		expired := receipt.Result.ConnectCard
		_, _, err := capp.finishDecision(t.Context(), "user-alice", expired, decisionExpired, "", decisionByRelay, "deadline")
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, said("s-mcp-fixture", "timeout", "relay", ""), notice("s-mcp-fixture", expired))
		mcpCheck.Equal(t, "timeout", answer("s-mcp-fixture", expired))

		// A refusal is reported once and the conversation cannot ask again.
		denied, _ := connect("s-connect-deny")
		refused := client.Request(http.MethodPost, "/v1/ops/calls/"+denied+"/reject", gin.H{})
		mcpCheck.Equal(t, http.StatusOK, refused.Code, refused.Body.String())
		mcpCheck.Equal(t, said("s-connect-deny", "reject", "user", ""), notice("s-connect-deny", denied))
		again, response := connect("s-connect-deny")
		mcpCheck.Equal(t, "", again)
		mcpCheck.Equal(t, "ops_call_rejected", response.ErrorCode)
		mcpCheck.Equal(t, 1, notices("s-connect-deny"))

		card, _ := connect("s-connect-done")
		repeat, _ := connect("s-connect-done")
		mcpCheck.True(t, card != "")
		mcpCheck.Equal(t, card, repeat)
		other := call("s-mcp-fixture", sessiontools.SetPluginConnection, gin.H{"installId": id, "action": "cancel", "reason": "Not mine"})
		mcpCheck.Equal(t, "ops_not_requester", other.ErrorCode)
		described := call("s-connect-done", sessiontools.GetPlugin, gin.H{"installId": id})
		mcpCheck.Contains(t, string(described.Data), "Register the app")

		// The computer is away while the owner signs in: the result waits for it.
		capp.hub.removeDaemon("m-mcp-fixture", cdaemon)
		signIn := &signInCase{t: t, app: capp, router: crouter, provider: provider, plugins: []wire.PluginView{*receipt.Result.Plugin}}
		signIn.connect(0)
		awaitAddonActive(t, capp, id)
		for deadline := time.Now().Add(10 * time.Second); notices("s-connect-done") == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		}
		cdaemon = seedOwnedMachine(capp, "user-alice", "m-mcp-fixture", "")
		mcpCheck.Equal(t, said("s-connect-done", "connected", "relay", agenttext.T(capp.agentLocaleOf("s-connect-done"), "connect.outcome.account", agenttext.P{"account": "ann"})), notice("s-connect-done", card))
		mcpCheck.Equal(t, "connected", answer("s-connect-done", card))
		capp.settleConnectCards(t.Context(), "user-alice", "", receipt.Result.Plugin.ServiceID)
		mcpCheck.Equal(t, 1, notices("s-connect-done"))
		ready, _ := connect("s-connect-done")
		mcpCheck.Equal(t, "", ready)

		// Connected: the plugin's own tool answers, and a missing permission says what to do.
		use := func() string {
			response := mcpTestCall(t, capp, cdaemon, "s-connect-done", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "signin_read"})
			seen.WriteString(string(response.Data) + response.Message)
			return string(response.Data) + response.Message
		}
		answered := use()
		mcpCheck.Contains(t, answered, "fixture result")
		mcpCheck.Contains(t, answered, "拼图")
		mcpCheck.NotContains(t, answered, "Mosaic")
		records := client.Request(http.MethodGet, "/v1/ops/calls?serviceId="+receipt.Result.Plugin.ServiceID, nil).Body.String()
		mcpCheck.Contains(t, records, `"serviceName":"拼图"`)
		mcpCheck.NotContains(t, records, `"serviceName":"Mosaic"`)
		provider.with(func() {
			provider.serve = func(string, string) (*http.Response, error) {
				return signInReply(http.StatusOK, gin.H{"jsonrpc": "2.0", "id": 1,
					"result": gin.H{"isError": true, "content": []gin.H{}, "structuredContent": gin.H{"code": "ops_permission_denied"}}})
			}
		})
		mcpCheck.Contains(t, use(), agenttext.T(capp.agentLocaleOf("s-connect-done"), "connect.permission.account", agenttext.P{"site": "Sign-in"}))
		off := client.Request(http.MethodDelete, "/v1/plugins/"+id+"/connection", nil)
		mcpCheck.Equal(t, http.StatusOK, off.Code, off.Body.String())
		mcpCheck.Contains(t, use(), "请到云鸢的「设置 · 插件」连接账号")
		for _, secret := range []string{"auth.example/authorize", "authorizeUrl", "flowId", "fixture-code", "signin-access-", "signin-refresh-"} {
			mcpCheck.NotContains(t, seen.String(), secret)
		}
	})
	t.Run("C10 agent app walkthrough", func(t *testing.T) {
		wapp, wrouter, wdaemon := setupMCP(t)
		view := []byte(`<!doctype html><html><body>ops</body></html>`)
		appDecl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"运维","en":"Ops"}}],"entry":"main","uses":["category:ops","kite:kite_get_ops_overview"],"nav":{"default":"shown"}},"requires":[]`
		serveSignedAddonFixture(t, wapp, "official", "1.0.0", "", addonFixtureOptions{name: "opsfixture", prefix: "opsfixture", category: "ops", protocol: "1.1",
			tools: `{"read":{"risk":"read","role":"health","label":{"zh":"读","en":"Read"}},"list_resources":{"risk":"read","role":"resources","label":{"zh":"资源","en":"Resources"}},
				"preview_start":{"risk":"read","internal":true,"label":{"zh":"预览","en":"Preview"}},
				"start_server":{"risk":"cost","previewTool":"preview_start","label":{"zh":"开机","en":"Start"},"resourceAction":{"action":"start","kinds":["server"],"arguments":{"instanceId":"$id","region":"$region"}}}}`})
		officialPreview, err := wapp.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "opsfixture"})
		mcpCheck.NoError(t, err)
		official, err := wapp.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: officialPreview.InspectID, PreviewHash: officialPreview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "walk-app-official",
		})
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, wapp, official.Plugin.InstallID)
		serveSignedAddonFixture(t, wapp, "builtin", "1.0.1", "", addonFixtureOptions{name: "opsapp", prefix: "opsapp", category: "ops",
			protocol: "1.1", servers: `{}`, tools: `{}`, app: appDecl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
		appPreview, err := wapp.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "opsapp"})
		mcpCheck.NoError(t, err)
		installed, err := wapp.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: appPreview.InspectID, PreviewHash: appPreview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "walk-app-builtin",
		})
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, wapp, installed.Plugin.InstallID)
		prior := wapp.mcp.upstream.outbound.client.Transport
		wapp.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			var in struct {
				Method string
				Params struct{ Name string }
			}
			_ = json.Unmarshal(body, &in)
			if in.Method == "tools/call" && (in.Params.Name == "list_resources" || in.Params.Name == "preview_start") {
				detail := `{"status":"ok","rows":[{"id":"i-1","name":"web-1","region":"cn-h","kind":"server","actions":["start"]}]}`
				if in.Params.Name == "preview_start" {
					detail = `{"summary":{"zh":"开机","en":"Start"},"quote":{"amountMinor":100,"currency":"CNY"}}`
				}
				resp := `{"jsonrpc":"2.0","id":1,"result":{"content":[],"structuredContent":` + detail + `}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(resp)),
					Header: http.Header{"Content-Type": {"application/json"}}}, nil
			}
			return prior.RoundTrip(req)
		})
		call := func(method string, input any) wire.ActionToolResponse {
			t.Helper()
			return mcpTestCall(t, wapp, wdaemon, "s-mcp-fixture", method, input)
		}
		apps := call(sessiontools.ListPlugins, gin.H{"kind": "app"})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, apps.Status, apps.Message)
		mcpCheck.Contains(t, string(apps.Data), `"name":"opsapp"`)
		mcpCheck.Contains(t, string(apps.Data), `"app":{`)
		opened := call(sessiontools.OpenApp, gin.H{"name": "opsapp", "path": "/servers", "query": gin.H{"service": "svc_1"}})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, opened.Status, opened.Message)
		var link struct{ URL, Title string }
		mcpCheck.NoError(t, json.Unmarshal(opened.Data, &link))
		mcpCheck.Equal(t, "/apps/opsapp/servers?service=svc_1", link.URL)
		mcpCheck.True(t, link.Title != "")
		cur, err := wapp.uiPrefs.get(t.Context(), "user-alice")
		mcpCheck.NoError(t, err)
		rawNav, _ := json.Marshal(map[string]any{"appNav": map[string]any{"order": []string{"opsapp"}, "hidden": []string{}, "home": "opsapp"},
			"expectedRevision": cur.Revision, "idempotencyKey": "walk-app-nav"})
		_, err = wapp.agentSetUIPreferences(t.Context(), agentCredential{ID: "walk-app", Owner: "user-alice"}, rawNav)
		mcpCheck.NoError(t, err)
		nav, err := wapp.uiPrefs.get(t.Context(), "user-alice")
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, nav.AppNav != nil && nav.AppNav.Home == "opsapp" && slices.Equal(nav.AppNav.Order, []string{"opsapp"}))
		tested := call(sessiontools.TestOpsConnection, gin.H{"serviceId": official.Plugin.ServiceID})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, tested.Status, tested.Message)
		resources := call(sessiontools.ListOpsResources, gin.H{"serviceId": official.Plugin.ServiceID})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, resources.Status, resources.Message)
		var rs wire.OpsResources
		mcpCheck.NoError(t, json.Unmarshal(resources.Data, &rs))
		var actionCalls []wire.OpsResourceActionCall
		for _, row := range rs.Rows {
			actionCalls = append(actionCalls, row.ActionCalls...)
		}
		mcpCheck.Len(t, actionCalls, 1)
		mcpCheck.Equal(t, "start", actionCalls[0].Action)
		mcpCheck.Equal(t, "opsfixture_start_server", actionCalls[0].Tool)
		mcpCheck.JSONEq(t, `{"instanceId":"i-1","region":"cn-h"}`, string(actionCalls[0].Arguments))
		needs := call(wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: actionCalls[0].Tool, Arguments: actionCalls[0].Arguments})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, needs.Status, needs.Message)
		mcpCheck.Contains(t, string(needs.Data), `"status":"needs_confirmation"`)
		_ = wrouter
	})

}
