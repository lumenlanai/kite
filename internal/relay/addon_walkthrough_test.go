package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type walkthroughCredentialVault struct{ frameTestPlugin }

func (walkthroughCredentialVault) UseMCPCredential(_ context.Context, member, ref, service string) ([]byte, error) {
	if member != "user-alice" || ref != "keytail:mb_fixture" || service != addonServiceID(member, "walkthrough") {
		return nil, ext.ErrMCPCredentialGone
	}
	return []byte(`{"v":2,"fields":{"token":"mosaic-vault-fixture"}}`), nil
}

func (walkthroughCredentialVault) VerifyOpsBinding(_ context.Context, _, _, id string, _ ext.OpsCredentialSpec, _ *ext.OpsServerKey) (int64, error) {
	if id != "mb_fixture" {
		return 0, ext.ErrMCPCredentialGone
	}
	return 0, nil
}

func (walkthroughCredentialVault) UnbindOps(context.Context, string, string, *ext.OpsServerKey) error {
	return nil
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
	badBind := web.Request(http.MethodPost, bind, MCPBindingTokenInput{CredentialRef: "mb_other"})
	mcpCheck.Contains(t, badBind.Body.String(), "mcp_credential_not_found")
	bound := web.Request(http.MethodPost, bind, MCPBindingTokenInput{CredentialRef: "mb_fixture"})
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
		mcpCheck.True(t, len(found.Items) == 1 && found.Items[0].App, found.Items)
		reads := countAddonReads(lapp)
		var looked wire.PluginInstallPreview
		call(sessiontools.GetPlugin, gin.H{"name": "loopagent"}, &looked)
		mcpCheck.Equal(t, "davit", looked.Dependencies[0].Plugin)
		mcpCheck.Equal(t, [4]int32{0, 2, 0, 0}, reads.counts(), "the app and what it depends on")
		var dependency wire.PluginInstallPreview
		call(sessiontools.GetPlugin, gin.H{"name": "davit"}, &dependency)
		mcpCheck.True(t, len(dependency.Permissions.Connect) == 1 && dependency.Permissions.Connect[0].ID == "default", dependency.Permissions)
		var pending wire.PluginInstallResult
		call(sessiontools.InstallPlugin, gin.H{"name": "loopagent", "reason": "Set up the loop", "idempotencyKey": "loop-agent"}, &pending)
		mcpCheck.Equal(t, "needs_confirmation", pending.Status)
		mcpCheck.Equal(t, [4]int32{0, 2, 0, 0}, reads.counts(), "the card downloads nothing")
		person := relaytestHTTP(lrouter, "alice")
		approved := person.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
		mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
		mcpCheck.Equal(t, [4]int32{0, 2, 0, 2}, reads.counts(), "one package each, once agreed")
		// Which accounts to connect comes from the plan alone.
		connected := 0
		for _, step := range pending.Plan {
			if step.Action != "connect" {
				continue
			}
			connectLoopPlugin(t, lapp, person, "user", "user-alice", step.Plugin)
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
		authorizing := signIn.start(0)
		result, err := capp.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.ListPlugins, json.RawMessage(`{}`))
		mcpCheck.NoError(t, err)
		listed, err := json.Marshal(result)
		mcpCheck.NoError(t, err)
		seen.Write(listed)
		mcpCheck.Contains(t, string(listed), `"authorizing"`)
		mcpCheck.NotContains(t, string(listed), `"permissions"`)
		// An app lists the same plugins with everything it draws from.
		signInService := capp.mcp.upstream.outbound.client.Transport // the fixture below replaces it
		serveSignedAddonFixture(t, capp, "builtin", "1.0.1", "", addonFixtureOptions{name: "lister", prefix: "lister", category: "ops",
			protocol: "1.1", servers: `{}`, tools: `{}`, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte(`<!doctype html><p>ops</p>`)},
			app: `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"运维","en":"Ops"}}],"entry":"main","uses":["category:ops","kite:kite_get_ops_overview"],"nav":{"default":"shown"}},"requires":[]`})
		lister, err := installByName(t, capp, "lister", "j11-lister")
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, capp, lister.Plugin.InstallID)
		granted := client.Request(http.MethodPost, "/v1/plugins/"+lister.Plugin.InstallID+":set-permissions", gin.H{"choices": gin.H{"ops_view": "allow"}})
		mcpCheck.Equal(t, http.StatusOK, granted.Code, granted.Body.String())
		asApp := client.Request(http.MethodPost, "/v1/apps/"+lister.Plugin.InstallID+"/calls", gin.H{"view": "main",
			"name": sessiontools.ListPlugins, "arguments": gin.H{}, "idempotencyKey": ""})
		var appReply struct {
			Result struct{ Content []struct{ Text string } }
		}
		mcpCheck.NoError(t, json.Unmarshal(asApp.Body.Bytes(), &appReply))
		mcpCheck.True(t, len(appReply.Result.Content) == 1, asApp.Body.String())
		fromApp := appReply.Result.Content[0].Text
		for _, part := range []string{`"cards":`, `"toolPrefix":`, `"permissions":{"tools":[{`, `"toolCount":`, `"authorizing"`} {
			mcpCheck.Contains(t, fromApp, part)
		}
		mcpCheck.NotContains(t, fromApp, "flowId")
		capp.mcp.upstream.outbound.client.Transport = signInService
		mcpCheck.Contains(t, signIn.finish(authorizing, http.StatusOK), `"outcome":"done"`)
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
				Params struct {
					Name      string
					Arguments map[string]string
				}
			}
			_ = json.Unmarshal(body, &in)
			if in.Method == "tools/call" && (in.Params.Name == "list_resources" || in.Params.Name == "preview_start") {
				detail := `{"status":"ok","rows":[{"id":"i-1","name":"web-1","region":"cn-h","kind":"server","actions":["start"]}]}`
				switch {
				case in.Params.Arguments["kind"] == "region":
					detail = `{"status":"ok","rows":[],"regions":[{"id":"cn-h"},{"id":"reg-b"}]}`
				case in.Params.Arguments["region"] == "reg-b":
					detail = `{"status":"ok","rows":[{"id":"i-2","name":"web-2","region":"reg-b","kind":"server","actions":["start"]}]}`
				}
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
		_, err = wapp.mcp.store.db.ExecContext(t.Context(), `UPDATE mcp_service_tools SET input_schema=? WHERE service_id=? AND tool_name='list_resources'`,
			[]byte(`{"type":"object","properties":{"region":{"default":"cn-h"},"kind":{"enum":["server","region"]}}}`), official.Plugin.ServiceID)
		mcpCheck.NoError(t, err)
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
		// C10: the agent reaches the second region with the tool alone, and the web
		// reads the same from the same cursor.
		more := call(sessiontools.ListOpsResources, gin.H{"serviceId": official.Plugin.ServiceID, "otherRegions": rs.OtherRegions})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, more.Status, more.Message)
		var agent, web wire.OpsResources
		mcpCheck.NoError(t, json.Unmarshal(more.Data, &agent))
		reply := relaytestHTTP(wrouter, "alice").Request(http.MethodGet,
			"/v1/ops/connections/"+official.Plugin.ServiceID+"/resources?otherRegions="+rs.OtherRegions, nil)
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &web))
		mcpCheck.True(t, len(agent.Rows) == 1 && len(agent.Rows[0].ActionCalls) == 1, string(more.Data))
		mcpCheck.JSONEq(t, `{"instanceId":"i-2","region":"reg-b"}`, string(agent.Rows[0].ActionCalls[0].Arguments))
		mcpCheck.Equal(t, agent.Rows, web.Rows)
		mcpCheck.Equal(t, agent.Regions, web.Regions)
	})
	t.Run("agent delivers a version", testDeliveryWalkthrough)
	t.Run("agent runs a flow written from the release Skill", testFlowWalkthrough)
}

type deliveryItem struct {
	ItemID        string `json:"itemId"`
	CriterionID   string `json:"criterionId"`
	Status        string `json:"status"`
	EvidenceCount int    `json:"evidenceCount"`
}

type deliveryRound struct {
	RunID        string         `json:"runId"`
	BuildDigest  string         `json:"buildDigest"`
	SourceCommit string         `json:"sourceCommit"`
	Outstanding  int            `json:"outstanding"`
	Verdict      map[string]any `json:"verdict,omitempty"`
	Items        []deliveryItem `json:"items"`
}

type deliveryMilestone struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Status   string           `json:"status"`
	Goal     string           `json:"goal"`
	Criteria []map[string]any `json:"closeCriteria"`
	Plan     []map[string]any `json:"-"`
}

// deliveryFakes is what the two plugins remember.
type deliveryFakes struct {
	milestones []*deliveryMilestone
	version    string
	criteria   []any
	plan       string // "", draft, pending_confirmation, effective
	rounds     []*deliveryRound
	contract   map[string]struct{ Risk, Params string }
}

func (f *deliveryFakes) milestone(id any) *deliveryMilestone {
	return f.milestones[slices.IndexFunc(f.milestones, func(m *deliveryMilestone) bool { return m.ID == id })]
}

func (f *deliveryFakes) answer(tool string, in map[string]any) any {
	switch tool {
	case "robin_list_milestones":
		items := []*deliveryMilestone{}
		for _, m := range f.milestones {
			if query, _ := in["query"].(string); strings.Contains(m.Name+m.Goal, query) {
				items = append(items, m)
			}
		}
		return gin.H{"items": items}
	case "robin_get_milestone":
		return f.milestone(in["milestoneId"])
	case "robin_draft_milestone":
		m := &deliveryMilestone{ID: fmt.Sprint("ms-", len(f.milestones)+1), Name: in["name"].(string), Status: "planned"}
		m.Goal, _ = in["goal"].(string)
		for _, c := range in["closeCriteria"].([]any) {
			m.Criteria = append(m.Criteria, c.(map[string]any))
		}
		f.milestones = append(f.milestones, m)
		return m
	case "robin_confirm_criterion":
		for _, c := range f.milestone(in["milestoneId"]).Criteria {
			if c["code"] == in["code"] {
				c["met"], c["evidenceRef"] = true, in["evidenceRef"]
			}
		}
	case "robin_list_plan_items":
		return gin.H{"items": append([]map[string]any{}, f.milestone(in["milestoneId"]).Plan...)}
	case "robin_draft_plan_item":
		m := f.milestone(in["milestoneId"])
		in["status"] = "planned"
		m.Plan = append(m.Plan, in)
	case "flicker_get_briefing":
		out, plans := gin.H{"version": f.version}, gin.H{}
		if f.plan == "effective" {
			plans["effective"] = gin.H{"versionId": "v1", "state": f.plan, "digest": "d1"}
		} else if f.plan != "" {
			plans["draft"] = gin.H{"planId": "p1", "state": f.plan, "digest": "d1"}
		}
		if out["plans"] = plans; len(f.rounds) > 0 {
			out["round"] = f.rounds[len(f.rounds)-1]
		}
		return out
	case "flicker_open_version":
		f.version = in["version"].(string)
	case "flicker_draft_plan":
		f.criteria, f.plan = in["criteria"].([]any), "draft"
		return gin.H{"planId": "p1", "digest": "d1"}
	case "flicker_request_plan_confirmation":
		f.plan = "pending_confirmation"
	case "flicker_start_round":
		r := &deliveryRound{RunID: fmt.Sprint("run-", len(f.rounds)+1), BuildDigest: in["buildDigest"].(string), SourceCommit: in["sourceCommit"].(string)}
		for _, c := range f.criteria {
			id := c.(map[string]any)["id"].(string)
			r.Items = append(r.Items, deliveryItem{ItemID: "i-" + id, CriterionID: id, Status: "pending"})
		}
		r.Outstanding, f.rounds = len(r.Items), append(f.rounds, r)
		return r
	case "flicker_get_checklist":
		return f.rounds[len(f.rounds)-1]
	case "flicker_submit_evidence":
		r := f.rounds[len(f.rounds)-1]
		at := slices.IndexFunc(r.Items, func(i deliveryItem) bool { return i.ItemID == in["itemId"] })
		r.Items[at].EvidenceCount++
		r.Outstanding--
	case "flicker_get_round":
		return f.rounds[slices.IndexFunc(f.rounds, func(r *deliveryRound) bool { return r.RunID == in["runId"] })]
	}
	return gin.H{}
}

// serve answers as the two remote servers, holding calls to the contract.
func (f *deliveryFakes) serve(req *http.Request) (*http.Response, error) {
	var in struct {
		ID     any
		Method string
		Params struct {
			Name      string
			Arguments map[string]any
		}
	}
	if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
		return nil, err
	}
	prefix, _, _ := strings.Cut(req.URL.Host, ".")
	result := any(gin.H{"protocolVersion": mcpProtocolVersion, "capabilities": gin.H{"tools": gin.H{}}})
	switch in.Method {
	case "notifications/initialized":
		return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
	case "tools/list":
		list := []gin.H{}
		for name := range f.contract {
			if short, ok := strings.CutPrefix(name, prefix+"_"); ok {
				list = append(list, gin.H{"name": short, "inputSchema": gin.H{"type": "object"}})
			}
		}
		result = gin.H{"tools": list}
	case "tools/call":
		tool := prefix + "_" + in.Params.Name
		params := strings.Fields(f.contract[tool].Params)
		bad := false
		for key := range in.Params.Arguments {
			bad = bad || !slices.Contains(params, key) && !slices.Contains(params, key+"!")
		}
		for _, param := range params {
			key, required := strings.CutSuffix(param, "!")
			bad = bad || required && in.Params.Arguments[key] == nil
		}
		if bad {
			result = gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": "invalid_params " + tool}}}
		} else {
			result = gin.H{"content": []gin.H{}, "structuredContent": f.answer(tool, in.Params.Arguments)}
		}
	}
	body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": in.ID, "result": result})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
		Header: http.Header{"Content-Type": {"application/json"}}}, err
}

// testDeliveryWalkthrough takes a version from nothing to released and on to
// its fix version, choosing every step from the table in the shipped Skill.
func testDeliveryWalkthrough(t *testing.T) {
	app, router, daemon := setupMCP(t)
	pg := &MySQLStore{db: app.storage.db, log: zap.NewNop(), ctx: context.Background()}
	app.tasks, app.dossier = NewMysqlAgentTaskStore(pg), NewMysqlActionDossierStore(pg)
	shipped := func(name string) []byte {
		body, err := os.ReadFile("../../web/apps/delivery/" + name)
		mcpCheck.NoError(t, err)
		return body
	}
	fakes := &deliveryFakes{}
	snapshot, err := os.ReadFile("testdata/delivery_contract.json")
	mcpCheck.NoError(t, errors.Join(err, json.Unmarshal(snapshot, &fakes.contract)))
	for name, version := range map[string]string{"robin": "1.0.1", "flicker": "1.0.2"} {
		tools := map[string]any{}
		for tool, declared := range fakes.contract {
			if short, ok := strings.CutPrefix(tool, name+"_"); ok {
				tools[short] = gin.H{"risk": declared.Risk, "label": gin.H{"en": "Tool", "zh": "工具"}}
			}
		}
		raw, err := json.Marshal(tools)
		mcpCheck.NoError(t, err)
		serveSignedAddonFixture(t, app, "official", version, "", addonFixtureOptions{name: name, prefix: name,
			tools: string(raw), servers: `{"main":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`})
	}
	manifest := shipped("plugin/plugin.json")
	parsed, err := addon.Parse(manifest, shipped("plugin/mcp.json"))
	mcpCheck.NoError(t, err)
	serveSignedAddonFixture(t, app, "official", parsed.Version, "", addonFixtureOptions{name: "delivery", protocol: parsed.Protocol,
		views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>app</p>")},
		assets: map[string][]byte{"plugin.json": manifest, "mcp.json": shipped("plugin/mcp.json"),
			"skills/delivery/SKILL.md": shipped("plugin/skills/delivery/SKILL.md")}})
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(fakes.serve)
	for _, name := range []string{"robin", "flicker", "delivery"} {
		_, err = installByName(t, app, name, "deliver-"+name)
		mcpCheck.NoError(t, err)
		awaitNamedAddon(t, app, "user-alice", name)
	}

	// A plugin that is not installed goes by its name, whether the directory
	// does not list it or cannot be read.
	delivery, err := app.addonInstallNamed(t.Context(), "user", "user-alice", "delivery")
	mcpCheck.NoError(t, err)
	shows := func(state string) {
		t.Helper()
		reply := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/plugins/"+delivery.ID, nil)
		var view wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &view))
		mcpCheck.True(t, len(view.Dependencies) == 3, reply.Body.String())
		mcpCheck.Equal(t, state, view.Dependencies[2].State)
		mcpCheck.Equal(t, wire.LocalText{ZH: "GitHub", EN: "GitHub"}, view.Dependencies[2].Name)
	}
	shows("not_in_catalog")
	index, indexURL := app.addons.catalog.index, app.cfg.addonIndexURL
	app.addons.catalog.index, app.cfg.addonIndexURL = nil, "https://directory.invalid/index.json"
	shows("missing")
	app.addons.catalog.index, app.cfg.addonIndexURL = index, indexURL

	sid := "s-mcp-fixture"
	start := func(id string) {
		t.Helper()
		mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: id, MachineID: "m-mcp-fixture", Agent: "claude", StartedBy: "user-alice", TUI: true}))
	}
	call := func(method string, args, out any) {
		t.Helper()
		response := mcpTestCall(t, app, daemon, sid, method, args)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, response.Status, method, response.Message)
		if out != nil {
			mcpCheck.NoError(t, json.Unmarshal(response.Data, out))
		}
	}
	use := func(tool string, args gin.H, out any) {
		t.Helper()
		raw, err := json.Marshal(args)
		mcpCheck.NoError(t, err)
		var reply struct {
			IsError           bool
			StructuredContent json.RawMessage
		}
		call(wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: tool, Arguments: raw}, &reply)
		mcpCheck.True(t, !reply.IsError, tool, args)
		if out != nil {
			mcpCheck.NoError(t, json.Unmarshal(reply.StructuredContent, out))
		}
	}

	var skill struct{ Body string }
	call(sessiontools.ReadSkill, gin.H{"name": "delivery"}, &skill)
	for _, tool := range regexp.MustCompile(`\b(kite|robin|flicker|github)_[a-z_]+`).FindAllString(skill.Body, -1) {
		_, known := fakes.contract[tool]
		if short, ok := strings.CutPrefix(tool, "github_"); ok {
			known = bytes.Contains(manifest, []byte(`"`+short+`"`))
		} else if strings.HasPrefix(tool, "kite_") {
			known = app.mcpManagementAllowed(Identity{Actor: "user-alice"}, nil, tool) ||
				slices.ContainsFunc(slices.Concat(app.userSessionTools(), sessiontools.DossierTools(), sessiontools.LoopTools(true)), func(s sessiontools.Tool) bool { return s.Name == tool })
		}
		mcpCheck.True(t, known, tool)
	}
	type row struct{ Step, Key string }
	var rows, declared []row
	for _, match := range regexp.MustCompile("(?m)^\\| \\d+ \\| `(\\w+)` \\| `(\\w+)` \\|").FindAllStringSubmatch(skill.Body, -1) {
		rows = append(rows, row{match[1], match[2]})
	}
	mcpCheck.NoError(t, json.Unmarshal(shipped("steps.json"), &declared))
	mcpCheck.True(t, len(rows) > 0 && slices.Equal(rows, declared), rows)

	put := func(key string, value any) {
		t.Helper()
		var data wire.AppData
		call(sessiontools.GetAppData, gin.H{"app": "delivery"}, &data)
		call(sessiontools.SetAppData, gin.H{"app": "delivery", "key": key, "value": value, "expectedVersion": data.Version}, nil)
	}
	const key, page = "links:web:v0.3.0", "https://flickerapp.lumenlan.com/projects/web/runs/"
	link := func(add wire.AppLinks) {
		t.Helper()
		call(sessiontools.SetAppData, gin.H{"app": "delivery", "links": wire.AppLinksChange{Key: key, Add: add}}, nil)
	}
	product := map[string]string{"id": "web", "name": "Web", "robinProjectId": "prj", "flickerProject": "web"}

	// facts reads one version as the Skill says to and tells which rows hold.
	facts := func(version string) (func(string) bool, *deliveryMilestone, *deliveryRound, []string) {
		t.Helper()
		var data wire.AppData
		call(sessiontools.GetAppData, gin.H{"app": "delivery"}, &data)
		var products []map[string]string
		if raw, ok := data.Values["products"]; ok {
			mcpCheck.NoError(t, json.Unmarshal(raw, &products))
		}
		var candidate struct{ Commit, Build string }
		if raw, ok := data.Values["round:web:"+version]; ok {
			mcpCheck.NoError(t, json.Unmarshal(raw, &candidate))
		}
		var list struct{ Items []deliveryMilestone }
		var briefing struct {
			Version string
			Plans   map[string]struct{ State string }
			Round   *deliveryRound
		}
		var m *deliveryMilestone
		var last, now *deliveryRound
		var pending []string
		if len(products) > 0 {
			use("robin_list_milestones", gin.H{"projectId": "prj", "view": "summary"}, &list)
			use("flicker_get_briefing", gin.H{"project": "web"}, &briefing)
		}
		for _, item := range list.Items {
			if strings.HasPrefix(item.Name, version+" ") {
				use("robin_get_milestone", gin.H{"projectId": "prj", "milestoneId": item.ID}, &m)
			}
		}
		if briefing.Version == version && briefing.Round != nil {
			use("flicker_get_round", gin.H{"project": "web", "runId": briefing.Round.RunID}, &last)
		}
		if last != nil && last.BuildDigest == candidate.Build {
			now = last
		}
		verdict := func(r *deliveryRound) (result string, redline bool) {
			if r != nil && r.Verdict != nil {
				result, redline = r.Verdict["verdict"].(string), r.Verdict["redlineBreached"].(bool)
			}
			return result, redline
		}
		if result, _ := verdict(last); result == "failed" {
			var noted struct {
				Items []struct{ Origin struct{ Ref string } }
			}
			var repairs struct{ Items []deliveryMilestone }
			use("robin_list_plan_items", gin.H{"projectId": "prj", "milestoneId": m.ID}, &noted)
			use("robin_list_milestones", gin.H{"projectId": "prj", "query": last.RunID}, &repairs)
			for _, id := range last.Verdict["failedItems"].([]any) {
				recorded := len(repairs.Items) > 0
				for _, item := range noted.Items {
					recorded = recorded || item.Origin.Ref == page+last.RunID+" "+id.(string)
				}
				if !recorded {
					pending = append(pending, id.(string))
				}
			}
		}
		met := 0
		if m != nil {
			for _, c := range m.Criteria {
				if c["met"] == true {
					met++
				}
			}
		}
		out := m != nil && m.Status == "closed"
		result, redline := verdict(now)
		plan := ""
		if briefing.Version == version {
			if briefing.Plans["draft"].State == "pending_confirmation" {
				plan = "waiting"
			} else if briefing.Plans["effective"].State != "" {
				plan = "effective"
			}
		}
		blocks := result == "failed" && redline
		return func(step string) bool {
			switch step {
			case "setup":
				return len(products) == 0
			case "mismatch":
				return !out && now != nil && now.SourceCommit != candidate.Commit
			case "reflow":
				return out && len(pending) > 0
			case "blocked":
				return !out && blocks && len(pending) > 0
			case "done":
				return out
			case "plan":
				return m == nil || len(m.Criteria) == 0
			case "candidate":
				return candidate.Build == "" && met == len(m.Criteria)
			case "develop":
				return candidate.Build == ""
			case "draft":
				return plan == ""
			case "confirm":
				return plan == "waiting"
			case "fix":
				return blocks
			case "releasable":
				return result == "failed"
			case "review":
				return now != nil && now.Outstanding == 0
			case "environment":
				return products[0]["environmentUrl"] == ""
			case "verify":
				return true
			}
			// Nothing on this walk makes the other rows hold.
			return false
		}, m, last, pending
	}
	judge := func(hit func(string) bool) string {
		return rows[slices.IndexFunc(rows, func(r row) bool { return hit(r.Key) })].Key
	}

	commits := []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}
	candidate := func(n int) {
		t.Helper()
		put("round:web:v0.3.0", gin.H{"candidate": fmt.Sprint("v0.3.0-rc", n+1), "commit": commits[n], "build": fmt.Sprint("build-", n+1)})
	}
	// takeOver answers, in a new conversation, who does each requirement, what
	// it produced and how acceptance went, from public tools alone.
	takeOver := func(m *deliveryMilestone, runID string) {
		t.Helper()
		sid = "s-next"
		start(sid)
		var round deliveryRound
		use("flicker_get_round", gin.H{"project": "web", "runId": runID}, &round)
		var said []string
		for _, c := range m.Criteria {
			var work wire.LinkedWork
			call(sessiontools.GetLinkedWork, gin.H{"app": "delivery", "key": key, "view": "cover", "cover": c["code"], "milestoneId": m.ID}, &work)
			line := fmt.Sprint(c["code"])
			for _, s := range work.Sessions {
				line += " by " + s.SessionID
			}
			for _, p := range work.Pulls {
				line += fmt.Sprint(" pull ", p.Number)
			}
			line += fmt.Sprint(" evidence ", c["evidenceRef"])
			for _, item := range round.Items {
				if item.CriterionID == c["code"] || strings.HasPrefix(item.CriterionID, fmt.Sprint(c["code"], ".")) {
					line += fmt.Sprint(" item ", item.CriterionID, " materials ", item.EvidenceCount)
				}
			}
			said = append(said, line)
		}
		mcpCheck.Equal(t, []string{
			"C1 by s-dev pull 7 evidence pr/7 item C1 materials 1",
			"C2 by s-member evidence pr/8 item C2.1 materials 1",
		}, said)
	}

	var walked []string
	version := "v0.3.0"
	for range 30 {
		hit, m, last, pending := facts(version)
		step := judge(hit)
		if step == "done" {
			// Released and settled: the smallest open version is next.
			version = "v0.3.1"
			hit, m, last, pending = facts(version)
			step = judge(hit)
		}
		walked = append(walked, step)
		if version != "v0.3.0" {
			break
		}
		switch step {
		case "setup": // the user chooses the projects
			put("products", []any{product})
		case "plan":
			use("robin_draft_milestone", gin.H{"projectId": "prj", "name": "v0.3.0 · First", "closeCriteria": []gin.H{{"code": "C1", "text": "Sign in works"}, {"code": "C2", "text": "Export works"}}}, nil)
		case "develop":
			start("s-dev")
			head, err := app.createActionDraft(t.Context(), "user-alice", userActor, createDraftInput{Codename: "Delivery", Brief: "work", Goal: "# goal\nship"})
			mcpCheck.NoError(t, err)
			app.sessions.NoteDispatch("s-member", sessionDispatch{BySession: sid, Goal: "build", TaskID: head.ID, TaskRole: taskRoleMember, TaskLane: "B"})
			start("s-member")
			_, err = app.dossier.UpsertLane(t.Context(), ActionLane{TaskID: head.ID, Owner: "user-alice", LaneKey: "B", Title: "Export", Status: laneStatusRunning, SessionID: "s-member", UpdatedAt: time.Now()})
			mcpCheck.NoError(t, err)
			link(wire.AppLinks{Sessions: []wire.AppLinkedSession{{ID: "s-dev", Roles: []string{"dev"}, Covers: []string{"C1"}}},
				Actions: []wire.AppLinkedAction{{ID: head.ID, Lanes: map[string][]string{"B": {"C2"}}}},
				Pulls:   []wire.AppLinkedPull{{Repo: "acme/web", Number: 7, Covers: []string{"C1"}}}})
			for code, evidence := range map[string]string{"C1": "pr/7", "C2": "pr/8"} {
				use("robin_confirm_criterion", gin.H{"projectId": "prj", "milestoneId": m.ID, "expectedVersion": 1, "code": code, "evidenceRef": evidence}, nil)
			}
		case "candidate":
			candidate(0)
		case "draft":
			start("s-accept")
			link(wire.AppLinks{Sessions: []wire.AppLinkedSession{{ID: "s-accept", Roles: []string{"accept"}}}})
			sid = "s-accept"
			use("flicker_open_version", gin.H{"project": "web", "version": version}, nil)
			use("flicker_draft_plan", gin.H{"project": "web", "criteria": []gin.H{{"id": "C1", "statement": "A person can sign in"}, {"id": "C2.1", "statement": "The export opens"}}}, nil)
			use("flicker_request_plan_confirmation", gin.H{"project": "web", "planId": "p1", "expectedDigest": "d1"}, nil)
		case "confirm": // the user confirms on the web
			fakes.plan = "effective"
		case "environment":
			product["environmentUrl"] = "https://test.example"
			put("products", []any{product})
		case "verify":
			use("flicker_start_round", gin.H{"project": "web", "buildDigest": fmt.Sprint("build-", len(fakes.rounds)+1), "sourceCommit": commits[len(fakes.rounds)]}, nil)
			var list deliveryRound
			use("flicker_get_checklist", gin.H{"project": "web"}, &list)
			for _, item := range list.Items {
				use("flicker_submit_evidence", gin.H{"project": "web", "itemId": item.ItemID, "artifactIds": []string{"art"}}, nil)
			}
		case "review": // the user reviews on the web: the first round breaks a red line
			first := len(fakes.rounds) == 1
			fakes.rounds[len(fakes.rounds)-1].Verdict = map[string]any{"verdict": "failed", "redlineBreached": first, "failedItems": []string{"i-C2.1"}}
			if first {
				takeOver(m, fakes.rounds[0].RunID)
			}
		case "blocked": // the user agrees to the preview
			for _, id := range pending {
				use("robin_draft_plan_item", gin.H{"projectId": "prj", "milestoneId": m.ID, "title": "Fix the export",
					"origin": gin.H{"kind": "xunzhi", "ref": page + last.RunID + " " + id}}, nil)
			}
		case "fix":
			candidate(1)
		case "releasable": // the user releases
			fakes.milestone(m.ID).Status = "closed"
		case "reflow": // the user agrees to the preview
			use("robin_draft_milestone", gin.H{"projectId": "prj", "name": "v0.3.1 · Fixes", "goal": page + last.RunID,
				"closeCriteria": []gin.H{{"code": "C1", "text": "The export opens, covered by a test"}}}, nil)
		}
	}
	mcpCheck.Equal(t, []string{"setup", "plan", "develop", "candidate", "draft", "confirm", "environment", "verify", "review",
		"blocked", "fix", "verify", "review", "releasable", "reflow", "develop"}, walked)
	mcpCheck.Equal(t, "s-next", sid)
}

// testFlowWalkthrough saves the flows the release Skill shows, exactly as read
// from it, and takes the test environment one from a blocked preview to a run
// that works, breaks and works again.
func testFlowWalkthrough(t *testing.T) {
	app, router, daemon := setupMCP(t)
	ctx := t.Context()
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	clock := &flowTestClock{}
	clock.use(app)
	session, _ := app.sessions.Get("s-mcp-fixture") // saved, as a conversation that can be told things is
	mcpCheck.NoError(t, NewMysqlSessionRepo(app.db.(*MySQLStore)).SaveSession(session))
	shipped := map[string][]byte{}
	for _, name := range []string{"plugin.json", "mcp.json", "skills/release/SKILL.md"} {
		body, err := os.ReadFile("../../web/apps/release/plugin/" + name)
		mcpCheck.NoError(t, err)
		shipped[name] = body
	}
	// The same manifest under another name is an application that did not ask
	// to see other applications' runs.
	peek := map[string][]byte{"plugin.json": bytes.ReplaceAll(shipped["plugin.json"], []byte(`"release"`), []byte(`"peek"`)),
		"mcp.json": shipped["mcp.json"], "skills/peek/SKILL.md": []byte("# Peek\n")}
	views := map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>app</p>")}
	manifest, err := addon.Parse(shipped["plugin.json"], shipped["mcp.json"])
	mcpCheck.NoError(t, err)
	for name, assets := range map[string]map[string][]byte{"release": shipped, "peek": peek} {
		serveSignedAddonFixture(t, app, "official", manifest.Version, "", addonFixtureOptions{name: name, protocol: manifest.Protocol, views: views, assets: assets})
		_, err := installByName(t, app, name, "walk-"+name)
		mcpCheck.NoError(t, err)
		awaitNamedAddon(t, app, "user-alice", name)
	}
	serveSignedAddonFixture(t, app, "official", "1.0.0", strings.ReplaceAll(flowDefinitionConnect, "mosaic", "example"), addonFixtureOptions{
		name: "example", prefix: "example", category: "ops", protocol: "1.3", assets: map[string][]byte{"skills/example/SKILL.md": []byte("# Example\n")},
		tools: `{"create_server":{"risk":"cost","role":"create_server","previewTool":"plan","creates":["server"],"label":{"en":"Create"}},
		"release_server":{"risk":"delete","role":"release_server","previewTool":"plan_release","label":{"en":"Delete"}},
		"set_record":{"risk":"write","label":{"en":"Point"}},"get_status":{"risk":"read","label":{"en":"Status"}},
		"get_record":{"risk":"read","label":{"en":"Record"}},
		"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}},"plan_release":{"risk":"read","internal":true,"label":{"en":"Plan delete"}}}`})
	web := relaytestHTTP(router, "alice")
	added := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "example",
		Scope: "user", IdempotencyKey: "walk", Fields: map[string]string{"token": "flow-fixture"}}))
	mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
	awaitAddonActive(t, app, awaitNamedAddon(t, app, "user-alice", "example").ID)
	state, unit, down, lag := "ready", int64(200), false, false
	var booted gin.H
	record, points := "", []any{}
	flowTestVendor(app, func(tool string, args gin.H, _ []byte) any {
		switch tool {
		case "plan":
			quote := flowTestQuote(200, "0.097", time.UnixMilli(app.flowNow())) // ¥2 an hour
			quote["quote"].(*wire.OpsQuote).Unit = wire.Money{AmountMinor: unit, Currency: "CNY"}
			return quote
		case "plan_release":
			return gin.H{"summary": wire.LocalText{EN: "Release"}, "deletes": []gin.H{{"kind": "server", "name": "new", "id": "i-1"}}}
		case "set_record":
			points = append(points, args["value"])
			if down && args["value"] == "192.0.2.9" {
				return flowTestReply{data: gin.H{}, isError: true}
			}
			record, _ = args["value"].(string)
		case "get_record":
			if lag {
				return gin.H{"value": ""} // the change has not spread yet
			}
			return gin.H{"value": record}
		case "create_server":
			booted = args
			return gin.H{"id": "i-1", "publicIp": "192.0.2.9", "releaseAt": args["autoReleaseAt"], "created": []flowCreated{{"server", "i-1"}}}
		case "get_status":
			return gin.H{"published": true, "version": args["version"], "state": state}
		}
		return gin.H{}
	})

	use := func(method string, args, out any) wire.ActionToolResponse {
		t.Helper()
		response := mcpTestCall(t, app, daemon, "s-mcp-fixture", method, args)
		if out != nil {
			mcpCheck.Equal(t, wire.ActionToolStatusOK, response.Status, method, response.Message)
			mcpCheck.NoError(t, json.Unmarshal(response.Data, out))
		}
		return response
	}
	var skill struct{ Body string }
	use(sessiontools.ReadSkill, gin.H{"name": "release"}, &skill)
	examples := map[string]wire.FlowDefinition{}
	for _, block := range regexp.MustCompile("(?s)```json\n(.*?)\n```").FindAllStringSubmatch(skill.Body, -1) {
		var def wire.FlowDefinition
		mcpCheck.NoError(t, json.Unmarshal([]byte(block[1]), &def)) // as written
		examples[def.Kind] = def
	}
	mcpCheck.Len(t, examples, 2) // the rest has nothing to work with without them
	staging, publish := examples[wire.FlowKindEnvironment], examples[wire.FlowKindRelease]
	// The release example saves once its computer and script are filled in.
	script := "#!/bin/sh\n"
	deploy := publish.Steps[1].Entry
	deploy.Machine, deploy.Script.SHA256 = "m-mcp-fixture", sha256Hex([]byte(script))
	var other wire.FlowDetail
	use(sessiontools.SaveFlow, wire.SaveFlow{App: "delivery", Name: "publish", Definition: publish,
		Scripts: map[string]string{deploy.Script.Path: script}}, &other)
	// Who is asking comes from the credential: nothing in the arguments says it.
	for _, forged := range []gin.H{{"owner": "user-bob"}, {"author": gin.H{"kind": "user"}}} {
		args := gin.H{"app": "release", "name": "staging", "definition": staging}
		maps.Copy(args, forged)
		mcpCheck.Equal(t, wire.FlowErrInvalid, use(sessiontools.SaveFlow, args, nil).ErrorCode)
	}
	var saved wire.FlowDetail
	use(sessiontools.SaveFlow, wire.SaveFlow{App: "release", Name: "staging", Definition: staging}, &saved)
	mcpCheck.Equal(t, "agent s-mcp-fixture", saved.Current.Author.Kind+" "+saved.Current.Author.SessionID)
	flow, inputs := saved.Flow.FlowID, map[string]string{"version": "1.2.0-rc1"}
	edit := func(change func(*wire.FlowDefinition)) {
		t.Helper()
		definition := saved.Current.Definition
		change(&definition)
		use(sessiontools.SaveFlow, wire.SaveFlow{FlowID: flow, BaseVersion: saved.Flow.Version, App: "release", Name: "staging", Definition: definition}, &saved)
	}
	preview := func() (plan wire.FlowPlan) {
		use(sessiontools.PreviewFlowRun, wire.RunInput{FlowID: flow, Inputs: inputs}, &plan)
		return plan
	}
	// Three hours of this server is more than the flow allows.
	blocked := preview()
	mcpCheck.Len(t, blocked.Blockers, 2) // the step, and the run as a whole
	mcpCheck.Equal(t, "boot over_budget change_spec", blocked.Blockers[0].StepID+" "+blocked.Blockers[0].Code+" "+blocked.Blockers[0].Next.Kind)
	edit(func(d *wire.FlowDefinition) { d.Steps[0].Tool.MaxMinutes = 90 })
	// An address may be filled in whole when the run is asked for; it is judged then.
	entered, hold := saved.Current.Definition, *saved.Current.Definition.Steps[3].Hold
	hold.Address = json.RawMessage(`{"$input":"url"}`)
	entered.Steps, entered.Inputs = slices.Clone(entered.Steps), append(slices.Clone(entered.Inputs), wire.FlowInput{ID: "url", Label: entered.Inputs[0].Label})
	entered.Steps[3].Hold = &hold
	var typed wire.FlowDetail
	use(sessiontools.SaveFlow, wire.SaveFlow{App: "release", Name: "typed", Definition: entered}, &typed)
	var private wire.FlowPlan
	use(sessiontools.PreviewFlowRun, wire.RunInput{FlowID: typed.Flow.FlowID, Inputs: map[string]string{"version": "1.2.0-rc1", "url": "https://10.0.0.8/"}}, &private)
	mcpCheck.True(t, slices.ContainsFunc(private.Blockers, func(b wire.FlowBlocker) bool { return b.StepID == "use" && b.Code == "address_invalid" }), private.Blockers)

	// request asks twice with one key, and the user confirms twice on the web.
	request := func(key string) (run wire.FlowRun, card wire.FlowRunCard) {
		t.Helper()
		plan := preview()
		mcpCheck.True(t, len(plan.Blockers) == 0, plan.Blockers)
		in := wire.RequestRun{FlowID: flow, Version: plan.Version, Inputs: inputs, PlanDigest: plan.PlanDigest, IdempotencyKey: key}
		use(sessiontools.RequestFlowRun, in, &run)
		mcpCheck.Equal(t, wire.FlowRunAwaitingApproval, run.State)
		var again wire.FlowRun
		use(sessiontools.RequestFlowRun, in, &again)
		mcpCheck.Equal(t, run.RunID, again.RunID)
		mcpCheck.NoError(t, json.Unmarshal([]byte(flowTestCard(t, app, run.RunID, wire.FlowCardRun).Context), &card))
		for range 2 {
			reply := web.Request(http.MethodPost, "/v1/flow-runs/"+run.RunID+"/decide", wire.FlowDecision{PlanDigest: plan.PlanDigest, Approve: true})
			mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		}
		return run, card
	}
	advance := func(id string, until func(wire.FlowRun) bool) wire.FlowRun {
		t.Helper()
		var got struct{ Run wire.FlowRun }
		for range 20 {
			flowTickOnce(t, app)
			got.Run = wire.FlowRun{}
			use(sessiontools.GetFlowRun, gin.H{"runId": id}, &got)
			if until(got.Run) {
				return got.Run
			}
			clock.pass(21 * time.Second)
		}
		t.Fatalf("run stayed %s %s", got.Run.State, got.Run.Code)
		return got.Run
	}
	ended := func(state string) func(wire.FlowRun) bool {
		return func(run wire.FlowRun) bool { return run.State == state }
	}
	// succeed waits for the environment to be usable and closes it early.
	read := func(id string) wire.FlowRun {
		t.Helper()
		var got struct{ Run wire.FlowRun }
		use(sessiontools.GetFlowRun, gin.H{"runId": id}, &got)
		return got.Run
	}
	// succeed waits for the environment to be usable, lets it be used for a while
	// and closes it early. While it is open it hands out its address.
	succeed := func(id string, used time.Duration) (spent int64) {
		t.Helper()
		held := advance(id, func(run wire.FlowRun) bool {
			return run.Current != nil && run.Current.StepID == "use" && run.Current.State == wire.FlowStepRunning
		})
		mcpCheck.Equal(t, []string{"https://staging.example.com", "https://staging.example.com"}, []string{held.Address, held.Current.Address})
		clock.pass(used)
		spent = read(id).SpentEstimate.AmountMinor
		var ending wire.FlowRun
		use(sessiontools.ControlFlowRun, gin.H{"runId": id, "action": wire.FlowActionEndHold, "expectedRev": held.Rev}, &ending)
		mcpCheck.Equal(t, []string{"", ""}, []string{ending.Address, ending.Current.Address})
		lag = true // held in the cleanup, where it can be read
		flowTickOnce(t, app)
		closing := read(id)
		mcpCheck.Equal(t, []string{wire.FlowRunFinishing, "", ""}, []string{closing.State, closing.Address, closing.Current.Address})
		lag = false
		done := advance(id, ended(wire.FlowRunSucceeded))
		clock.pass(time.Hour)
		mcpCheck.Equal(t, done.SpentEstimate, read(id).SpentEstimate, "a released server costs no more")
		return spent
	}

	first, card := request("first")
	mcpCheck.True(t, card.Changes == nil, "nothing has succeeded yet")
	spent := succeed(first.RunID, 30*time.Minute)
	mcpCheck.True(t, spent >= 100 && spent <= 110, "half an hour and a little at ¥2 an hour", spent)
	// The machine is asked for with the time the vendor takes it back and a bid ceiling.
	mcpCheck.Equal(t, read(first.RunID).ReleaseAt, booted["autoReleaseAt"])
	mcpCheck.Equal(t, map[string]any{"strategy": "SpotWithPriceLimit", "priceLimit": 0.6, "durationHours": float64(0), "interruption": "Terminate"}, booted["spot"])

	state = "failed"
	broken, _ := request("broken")
	failed := advance(broken.RunID, ended(wire.FlowRunFailed))
	mcpCheck.Equal(t, wire.FlowReasonCheckMismatch, failed.Code)
	cleaned := func(run wire.FlowRun) {
		t.Helper()
		done := []string{}
		for _, step := range run.Steps {
			if step.State == wire.FlowStepDone {
				done = append(done, step.StepID)
			}
		}
		for _, step := range []string{"restore", "restored", "release"} {
			mcpCheck.True(t, slices.Contains(done, step), "the domain goes back and the server is deleted after a failure", step, done)
		}
		mcpCheck.Equal(t, "192.0.2.1", record)
	}
	cleaned(failed)
	var told string
	mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(ctx, "SELECT text FROM session_hold_wakes WHERE kind='flow' AND ref_id=?", broken.RunID).Scan(&told))
	mcpCheck.Contains(t, told, staging.Steps[2].Label.ZH)
	ready := failed.Steps[slices.IndexFunc(failed.Steps, func(s wire.FlowStepView) bool { return s.StepID == "ready" })]
	mcpCheck.True(t, ready.Reason != nil && strings.Contains(told, ready.Reason.ZH), "what is told says why in the words that are read", told)

	state, down, points = "ready", true, nil
	unpointed, _ := request("unpointed")
	cleaned(advance(unpointed.RunID, ended(wire.FlowRunFailed)))
	mcpCheck.Equal(t, []any{"192.0.2.9", "192.0.2.1"}, points)

	down, unit = false, 1000
	edit(func(d *wire.FlowDefinition) { d.Steps[2].TimeoutSec = 1200 })
	mcpCheck.Equal(t, "ready", saved.Diff.Steps[0].StepID)
	fixed, card := request("fixed")
	mcpCheck.True(t, card.Changes != nil && *card.Changes == 1, "the card counts what changed since the run that worked")
	mcpCheck.Equal(t, card.Cap.Total.AmountMinor, succeed(fixed.RunID, time.Hour), "never more than what was agreed to")
	// An application sees its own flows and runs, and no other application's.
	appCall := func(name, tool string, args gin.H) string {
		t.Helper()
		install, err := app.addonInstallNamed(ctx, "user", "user-alice", name)
		mcpCheck.NoError(t, err)
		return web.Request(http.MethodPost, "/v1/apps/"+install.ID+"/calls", gin.H{"view": "main", "name": tool, "arguments": args, "idempotencyKey": name + tool}).Body.String()
	}
	mcpCheck.Contains(t, appCall("release", sessiontools.GetFlowRun, gin.H{"runId": fixed.RunID}), `"status":"done"`)
	mcpCheck.Contains(t, appCall("release", sessiontools.GetFlow, gin.H{"flowId": other.Flow.FlowID}), wire.FlowErrNotFound)
	mcpCheck.Contains(t, appCall("peek", sessiontools.GetFlowRun, gin.H{"runId": fixed.RunID}), wire.FlowErrNotFound)
	mcpCheck.NotContains(t, appCall("peek", sessiontools.ListFlowRuns, gin.H{}), fixed.RunID)

	app.opPassword.Grant("user-alice")
	granted := web.Request(http.MethodPost, "/v1/flow-grants", wire.FlowGrantRequest{RunID: fixed.RunID, Versions: "1.2.*",
		MaxRuns: 2, Cap: wire.Money{AmountMinor: 500, Currency: "CNY"}, Days: 7})
	var grant wire.FlowGrant
	mcpCheck.NoError(t, json.Unmarshal(granted.Body.Bytes(), &grant))
	mcpCheck.True(t, grant.GrantID != "", granted.Body.String())
	mcpCheck.Contains(t, string(use(sessiontools.ListFlowGrants, gin.H{"flowId": flow}, nil).Data), grant.GrantID)
	for range 2 {
		web.Request(http.MethodDelete, "/v1/flow-grants?grantId="+grant.GrantID, nil)
	}
	// An application saves no flow, and may not ask to.
	save := gin.H{"app": "release", "name": "refused", "definition": staging}
	mcpCheck.NotContains(t, appCall("release", sessiontools.SaveFlow, save), `"status":"done"`)
	greedy := bytes.ReplaceAll(shipped["plugin.json"], []byte(`"release"`), []byte(`"greedy"`))
	greedy = bytes.Replace(greedy, []byte(`"kite:kite_list_flows",`), []byte(`"kite:kite_list_flows","kite:kite_save_flow",`), 1)
	serveSignedAddonFixture(t, app, "official", manifest.Version, "", addonFixtureOptions{name: "greedy", protocol: manifest.Protocol, views: views,
		assets: map[string][]byte{"plugin.json": greedy, "mcp.json": shipped["mcp.json"], "skills/greedy/SKILL.md": []byte("# Greedy\n")}})
	_, err = installByName(t, app, "greedy", "walk-greedy")
	mcpCheck.True(t, err != nil && strings.Contains(err.Error(), "plugin_app_uses_forbidden"), err)

	// A worker saves none either, by either way in.
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-worker", MachineID: "m-mcp-fixture", Agent: "codex",
		StartedBy: "user-alice", TUI: true, ActionRole: wire.ActionRoleWorker}))
	worker := relaytestHTTP(router, seedManagementCredential(t, app, agentCredential{ID: "session:s-worker", Owner: "user-alice", Scopes: agentScopes}))
	remote := func(client relaytest.Client, args any) string {
		return client.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": gin.H{"name": sessiontools.SaveFlow, "arguments": args}}).Body.String()
	}
	mcpCheck.Equal(t, "unknown_tool", mcpTestCall(t, app, daemon, "s-worker", sessiontools.SaveFlow, save).ErrorCode)
	mcpCheck.Contains(t, remote(worker, save), "unknown_tool")
	// A flow with a script longer than an ordinary call still saves from outside.
	long := strings.Repeat("# step\n", 16<<10)
	deploy.Script.SHA256 = sha256Hex([]byte(long))
	mcpCheck.Contains(t, remote(web, gin.H{"name": "long", "app": "delivery", "definition": publish,
		"scripts": map[string]string{deploy.Script.Path: long}}), `flowId`)

	// Each thing that happened is written down once, without the values given.
	for _, want := range []struct {
		kind   AuditKind
		target string
		times  int
	}{
		{"flow.saved", flow, 3},
		{"flow.run_requested", first.RunID, 1},
		{"flow.run_approved", first.RunID, 1},
		{"flow.run_ended", first.RunID, 1},
		{"flow.grant_changed", grant.GrantID, 2},
	} {
		rows := app.audit.Query(AuditQuery{Kind: want.kind, Target: want.target, Limit: 10})
		mcpCheck.Len(t, rows, want.times)
		for _, row := range rows {
			mcpCheck.NotContains(t, row.Detail, inputs["version"])
		}
	}
}
