package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

// An application sees the user's work only after asking for it and being
// allowed by the user, whatever it came from; an agent cannot allow anything.
func TestAppPermissions(t *testing.T) {
	team := ext.MCPScope{Active: true, TeamID: "team-P", TeamLayer: true}
	app, router, daemon := setupMCP(t, bobApproves{teamPlugins{&mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "peek-team"},
		scopes: map[string]ext.MCPScope{"user-alice": team, "user-bob": team}}}})
	alice, bob := relaytestHTTP(router, "alice"), relaytestHTTP(router, "bob")
	// Queuing a notice locks the conversation's row; the fixture's lives in memory.
	_, err := app.addons.db.Exec("INSERT INTO sessions (id,machine_id,workspace,running,phase,started_at,updated_at) VALUES ('s-mcp-fixture','m-mcp-fixture','',1,'idle',?,?)", time.Now(), time.Now())
	mcpCheck.NoError(t, err)
	t.Cleanup(func() {
		_, _ = app.addons.db.Exec("DELETE FROM session_deliveries WHERE session_id='s-mcp-fixture'")
		_, _ = app.addons.db.Exec("DELETE FROM sessions WHERE id='s-mcp-fixture'")
	})
	views := map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>peek</p>")}
	decl := func(uses, permissions string) string {
		return `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main",
			"uses":` + uses + `,"permissions":` + permissions + `}`
	}

	// The manifest: known permissions once each, from 1.3, never through uses.
	inspect := func(protocol, extra, block string) (int, string) {
		origin := serveAddonFixture(t, app, "1.0.0", extra, nil, addonFixtureOptions{name: "odd", prefix: "odd", protocol: protocol,
			app: block, views: views, assets: map[string][]byte{"skills/odd/SKILL.md": []byte("# Odd")}})
		reply := alice.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
		return reply.Code, reply.Body.String()
	}
	described := `,"description":{"en":"Odd","zh":"怪"}`
	for block, want := range map[string]string{
		decl(`["self:*"]`, `["secrets"]`):                            "app.permissions",
		decl(`["self:*"]`, `["action_files","action_files"]`):        "app.permissions",
		decl(`["kite:kite_list_action_files"]`, `["action_files"]`):  "plugin_app_uses_forbidden",
		decl(`["kite:kite_read_conversation"]`, `["conversations"]`): "plugin_app_uses_forbidden",
	} {
		_, body := inspect("1.3", described, block)
		mcpCheck.True(t, strings.Contains(body, want), block, body)
	}
	code, body := inspect("1.2", `,"requires":[]`, decl(`["self:*"]`, `["secrets"]`))
	mcpCheck.Equal(t, http.StatusOK, code, body)
	mcpCheck.NotContains(t, body, "secrets")

	for protocol, block := range map[string]string{"1.3": decl(`["self:*"]`, `["ops_view"]`), "1.4": decl(`["self:*"]`, `["ops_act"]`)} {
		_, body := inspect(protocol, described, block)
		mcpCheck.True(t, strings.Contains(body, "app.permissions"), block, body)
	}

	// No permission opens a tool that changes plugins, permissions or
	// authorization. Write tools live under the manage permissions and must be
	// registered in appWriteTable with a confirmation class.
	opened := map[string][]string{}
	for _, permission := range appPermissionTable {
		for _, tool := range permission.tools {
			for _, never := range []string{"kite_install_plugin", "kite_upgrade_plugin", "kite_set_plugin_state",
				"kite_uninstall_plugin", "kite_set_plugin_connection", "kite_set_ops_policy"} {
				mcpCheck.True(t, tool != never, permission.id, tool)
			}
		}
		if permission.id != "ops_view" && permission.id != "ops_act" {
			opened[permission.id] = permission.tools
		}
	}
	mcpCheck.Equal(t, map[string][]string{"conversations": {"kite_get_linked_work", "kite_read_conversation"},
		"action_files": {"kite_list_action_files"}, "action_insights": {"kite_list_action_insights", "kite_find_action", "kite_get_action_retro_facts",
			"kite_get_usage_report", "kite_read_action_doc", "kite_list_action_files", "kite_list_action_log"}, "flow_runs": nil,
		"debug_manage": {"kite_list_debug_pages", "kite_list_listening_ports", "kite_check_debug_page", "kite_list_machines",
			"kite_renew_debug_page", "kite_close_debug_page", "kite_dismiss_debug_request"},
		"container_manage": {"kite_list_containers", "kite_get_container", "kite_list_machines",
			"kite_rename_container", "kite_export_container", "kite_restore_container",
			"kite_create_container", "kite_start_container", "kite_stop_container", "kite_restart_container", "kite_remove_container"},
		"dispatch_policy_manage": {"kite_get_dispatch_policy", "kite_update_dispatch_policy"},
		"rules_manage": {"kite_list_rules", "kite_find_action", "kite_write_rule", "kite_update_rule", "kite_merge_rules",
			"kite_retire_rule", "kite_restore_rule"},
		"action_manage": {"kite_find_action", "kite_get_action_digest", "kite_list_action_todos", "kite_list_action_dependencies",
			"kite_list_action_projects", "kite_list_action_options", "kite_get_action_defaults", "kite_get_decision",
			"kite_list_decisions", "kite_list_machines", "kite_create_action_draft", "kite_rename_action", "kite_set_action_todo_state",
			"kite_reply_action_todo", "kite_add_action_dependency", "kite_remove_action_dependency", "kite_launch_action",
			"kite_resume_action", "kite_end_action", "kite_update_action_dossier", "kite_set_action_concurrency",
			"kite_set_action_defaults", "kite_propose_action_criteria_change", "kite_request_action_criterion_drop",
			"kite_request_action_force_end"},
		"action_files_manage": {"kite_list_action_files", "kite_read_action_doc", "kite_list_storage_trash",
			"kite_get_storage_cleanup", "kite_list_action_doc_versions", "kite_restore_storage_items", "kite_put_action_doc",
			"kite_preview_storage_cleanup", "kite_request_dossier_expansion"}}, opened)

	publish := func(source, name, version, permissions string) {
		serveSignedAddonFixture(t, app, source, version, `,"description":{"en":"Peek","zh":"看看"}`,
			addonFixtureOptions{name: name, prefix: name, protocol: "1.3", servers: `{}`, tools: `{}`, views: views,
				app: decl(`["kite:kite_get_plugin"]`, permissions), assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# Peek")}})
	}
	// Nothing is linked: the session and action named are out of reach, and the
	// linked work of an empty key is empty.
	unlinked := map[string]gin.H{"kite_get_linked_work": {"key": "links:none"},
		"kite_read_conversation": {"sessionId": "s-mcp-fixture"}, "kite_list_action_files": {"actionId": "tk_none"},
		"kite_get_ops_overview": {"scope": "user"}, "kite_test_ops_connection": {"serviceId": "svc_none"},
		"kite_set_ops_policy": {"serviceId": "svc_none"}}
	call := func(web relaytest.Client, id, tool string) wire.AppCallReply {
		reply := web.Request(http.MethodPost, "/v1/apps/"+id+"/calls", gin.H{"view": "main", "name": tool, "arguments": unlinked[tool], "idempotencyKey": ""})
		var out wire.AppCallReply
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		return out
	}
	// An allowed call passes the check and finds only what is linked.
	const allowed, refused, undeclared = "not_found", "app_permission_required", "app_tool_undeclared"
	sees := func(web relaytest.Client, id, conversations, files string) {
		t.Helper()
		for tool, want := range map[string]string{"kite_get_linked_work": conversations,
			"kite_read_conversation": conversations, "kite_list_action_files": files} {
			if tool == "kite_get_linked_work" && want == allowed {
				want = ""
			}
			mcpCheck.Equal(t, want, call(web, id, tool).Code, tool)
		}
	}
	choose := func(web relaytest.Client, id string, choices gin.H) {
		t.Helper()
		reply := web.Request(http.MethodPost, "/v1/plugins/"+id+":set-permissions", gin.H{"choices": choices})
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	}
	view := func(web relaytest.Client, id string) (out wire.PluginView) {
		mcpCheck.NoError(t, json.Unmarshal(web.Request(http.MethodGet, "/v1/plugins/"+id, nil).Body.Bytes(), &out))
		return out
	}
	states := func(web relaytest.Client, id string) string {
		out := ""
		for _, permission := range view(web, id).Permissions.App {
			out += permission.ID + ":" + permission.State + " "
		}
		return out
	}
	cardOf := func(id string) AgentDecision {
		card, found, err := app.decisions.GetDecision(t.Context(), "user-alice", id)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, found, id)
		return card
	}
	confirmations := 0
	agentInstall := func(args gin.H) wire.PluginInstallResult {
		t.Helper()
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin, args)
		mcpCheck.Equal(t, "", reply.ErrorCode, string(reply.Detail))
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
		if result.Status == "needs_confirmation" {
			confirmations++
			confirmed := alice.Request(http.MethodPost, "/v1/ops/calls/"+result.CallID+"/confirm", gin.H{"previewHash": result.Preview.PreviewHash})
			mcpCheck.Equal(t, http.StatusOK, confirmed.Code, confirmed.Body.String())
			done, err := app.opsCalls().get(t.Context(), result.CallID)
			mcpCheck.NoError(t, err)
			result = wire.PluginInstallResult{}
			mcpCheck.NoError(t, json.Unmarshal(done.Result, &result))
		}
		return result
	}

	// Connected services are asked for the same way by an application that ships
	// with the product and by anyone else's.
	ops := func(id, sight, change string) {
		t.Helper()
		mcpCheck.Equal(t, sight, call(alice, id, "kite_get_ops_overview").Code, "view")
		got := call(alice, id, "kite_test_ops_connection").Code
		if change == refused {
			mcpCheck.Equal(t, refused, got, "operate")
		} else {
			mcpCheck.True(t, got != refused && got != undeclared, "operate", got)
		}
		mcpCheck.Equal(t, undeclared, call(alice, id, "kite_set_ops_policy").Code, "permissions are never an app's to change")
	}
	installed := func(name string) string {
		reply := alice.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": name})
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
		mcpCheck.Equal(t, http.StatusOK, reply.Code, name, reply.Body.String())
		return installAddonFixture(t, app, router, "alice", addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: name}).InstallID
	}
	opsApp := addonFixtureOptions{name: "opsown", prefix: "opsown", protocol: "1.4", servers: `{}`, tools: `{}`, views: views,
		app: decl(`["kite:kite_get_plugin"]`, `["ops_view","ops_act"]`), assets: map[string][]byte{"skills/opsown/SKILL.md": []byte("# Ops")}}
	for _, source := range []string{"builtin", "third_party"} {
		var id string
		if source == "builtin" {
			// The signed fixture names its key after the version, so each needs its own.
			serveSignedAddonFixture(t, app, source, "1.5.0", described, opsApp)
			id = installed(opsApp.name)
		} else {
			opsApp.name, opsApp.prefix = "opsother", "opsother"
			opsApp.assets = map[string][]byte{"skills/opsother/SKILL.md": []byte("# Ops")}
			origin := serveAddonFixture(t, app, "1.0.0", described, nil, opsApp)
			id = installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, opsApp.name)).InstallID
		}
		ops(id, refused, refused)
		choose(alice, id, gin.H{"ops_act": "allow"})
		ops(id, refused, refused)
		choose(alice, id, gin.H{"ops_view": "allow", "ops_act": "deny"})
		ops(id, "", refused)
		choose(alice, id, gin.H{"ops_act": "allow"})
		ops(id, "", "allowed")
		// Operating goes with viewing, and stays off until chosen again.
		choose(alice, id, gin.H{"ops_view": "deny"})
		mcpCheck.Equal(t, "ops_view:denied ops_act:denied ", states(alice, id))
		choose(alice, id, gin.H{"ops_view": "allow"})
		ops(id, "", refused)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
	}
	// An operations app installed before these permissions keeps what it could
	// do once upgraded, and the user can take it back.
	serveSignedAddonFixture(t, app, "builtin", "1.0.2", "", addonFixtureOptions{name: "ops", prefix: "ops", protocol: "1.1",
		servers: `{}`, tools: `{}`, views: views, app: `,"requires":[],"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"运维","en":"Ops"}}],"entry":"main",
			"uses":["category:ops","kite:kite_get_ops_overview","kite:kite_set_ops_policy","kite:kite_test_ops_connection"]}`})
	old := installed("ops")
	mcpCheck.Equal(t, "ops_view:pending ops_act:pending ", states(alice, old))
	ops(old, refused, refused)
	migration, err := migrationFS.ReadFile("migrations/0374_ops_app_permissions.sql")
	mcpCheck.NoError(t, err)
	for _, statement := range splitSQLStatements(string(migration)) {
		_, err := app.addons.db.Exec(statement)
		mcpCheck.NoError(t, err)
	}
	mcpCheck.Equal(t, "ops_view:allowed ops_act:allowed ", states(alice, old))
	kept := view(alice, old).Permissions.App
	mcpCheck.True(t, kept[0].FromUpgrade && kept[1].FromUpgrade, "not marked as coming from the upgrade")
	ops(old, "", "allowed")
	// The shipped application then replaces it by itself: nothing is asked again.
	shipped := map[string][]byte{}
	for _, name := range []string{"plugin.json", "mcp.json", "skills/ops/SKILL.md"} {
		shipped[name], err = os.ReadFile("../../web/apps/ops/plugin/" + name)
		mcpCheck.NoError(t, err)
	}
	var pack struct{ Version string }
	mcpCheck.NoError(t, json.Unmarshal(shipped["plugin.json"], &pack))
	serveSignedAddonFixture(t, app, "builtin", pack.Version, "", addonFixtureOptions{name: "ops", protocol: "1.4", views: views, assets: shipped})
	app.refreshOfficialAddonUpdates(t.Context(), app.addons.catalog.index)
	for deadline := time.Now().Add(10 * time.Second); view(alice, old).Version != pack.Version; time.Sleep(20 * time.Millisecond) {
		mcpCheck.True(t, time.Now().Before(deadline), "upgrade to "+pack.Version)
	}
	mcpCheck.Equal(t, kept, view(alice, old).Permissions.App, "the upgrade changed what was allowed")
	pending, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 200)
	again := slices.ContainsFunc(pending, func(card AgentDecision) bool { return strings.Contains(card.Context, old) })
	mcpCheck.True(t, err == nil && !again, "the upgrade asked again")
	ops(old, "", "allowed")
	t.Run("taking a permission back withdraws what waits for the user", func(t *testing.T) {
		serveSignedAddonFixture(t, app, "official", "1.7.0", "", addonFixtureOptions{name: "opsfix", prefix: "opsfix",
			category: "ops", tools: `{"ask":{"label":{"en":"Ask"}}}`})
		installed("opsfix")
		client := app.mcp.upstream.outbound.client
		upstream, sent := client.Transport, 0
		client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			sent++
			return upstream.RoundTrip(req)
		})
		defer func() { client.Transport = upstream }()
		waiting := func(key string) (out wire.AppCallReply) {
			reply := alice.Request(http.MethodPost, "/v1/apps/"+old+"/calls", gin.H{"view": "main", "name": "opsfix_ask", "arguments": gin.H{}, "idempotencyKey": key})
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
			mcpCheck.Equal(t, "needs_confirmation", out.Status, reply.Body.String())
			return out
		}
		first := waiting("revoked")
		sent = 0
		choose(alice, old, gin.H{"ops_view": "deny"})
		stale := alice.Request(http.MethodPost, "/v1/ops/calls/"+first.CallID+"/confirm", gin.H{"previewHash": first.Decision.Preview.PreviewHash})
		mcpCheck.True(t, strings.Contains(stale.Body.String(), "ops_call_settled"), stale.Body.String())
		mcpCheck.Equal(t, 0, sent, "a withdrawn call reached the service")
		var got wire.AppCallReply
		mcpCheck.NoError(t, json.Unmarshal(alice.Request(http.MethodGet, "/v1/apps/"+old+"/calls/"+first.CallID, nil).Body.Bytes(), &got))
		mcpCheck.Equal(t, wire.AppErrCallRejected, got.Code)
		mcpCheck.Equal(t, decisionWithdrawn, cardOf(first.Decision.DecisionIDs[0]).Status)
		choose(alice, old, gin.H{"ops_view": "allow", "ops_act": "allow"})
		mcpCheck.True(t, !view(alice, old).Permissions.App[1].FromUpgrade, "the user's own choice is marked as the upgrade's")
		second := waiting("disabled")
		_, err := app.setAddonState(t.Context(), "user-alice", old, "disabled", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, decisionWithdrawn, cardOf(second.Decision.DecisionIDs[0]).Status)
		_, err = app.setAddonState(t.Context(), "user-alice", old, "active", nil)
		mcpCheck.NoError(t, err)
		choose(alice, old, gin.H{"ops_view": "deny"})
	})
	ops(old, refused, refused)
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", old, "web"))

	// A computer packs the folder application.
	folder := seedOwnedMachine(app, "user-alice", "m-peek-folder", "")
	folder.addonHost, folder.addonLocalCap = &wire.AddonHostHello{Platform: "linux-amd64"}, true
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	page := views["com.lumenlan.kite/ui/main.html"]
	digest := sha256.Sum256(page)
	go func() {
		for {
			select {
			case <-done:
				return
			case msg := <-folder.send:
				var pack wire.AddonPack
				if msg.json.Type != wire.TypeAddonPack || msg.json.Decode(&pack) != nil {
					continue
				}
				app.handleDaemonConnectionFrame("m-peek-folder", folder, mustFrame(t, wire.TypeAddonPacked, wire.AddonPacked{
					ReqID: pack.ReqID, Sha256: hex.EncodeToString(digest[:]), Size: 1, Skill: "# Peek",
					MCPJSON: `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{}}`,
					PluginJSON: `{"name":"folio","version":"1.0.0","extensions":{"com.lumenlan.kite":{"protocol":"1.3","toolPrefix":"folio",
						"displayName":{"en":"Folio","zh":"夹"},"description":{"en":"Peek","zh":"看看"},"category":"other","tools":{}` +
						decl(`["kite:kite_get_plugin"]`, `["conversations","action_files"]`) + `}}}`,
					Views: []wire.AddonPackedView{{File: "com.lumenlan.kite/ui/main.html", Sha256: hex.EncodeToString(digest[:]), Bytes: len(page)}},
				}))
			}
		}
	}()

	publish("builtin", "seer", "1.0.0", `["conversations","action_files"]`)
	publish("official", "scout", "1.1.0", `["conversations","action_files"]`)
	// A request carrying an agent's credential or made on the user's behalf is
	// not the user's own web login, the only thing that may choose.
	notTheUser := func(key string, value any) relaytest.Client {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("identity", ext.Principal{Actor: "user-alice"})
			c.Set(key, value)
		})
		r.POST("/v1/plugins/:id", app.httpChangeAddon)
		return relaytestHTTP(r, "")
	}
	others := []relaytest.Client{notTheUser("agentCredential", true), notTheUser("authMode", "delegated")}
	for source, args := range map[string]gin.H{
		"builtin":  {"name": "seer"},
		"official": {"name": "scout"},
		"folder":   {"path": "/srv/folio", "machineId": "m-peek-folder"},
	} {
		args["reason"] = "Look at the work"
		forged := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin,
			gin.H{"name": "seer", "reason": "x", "choices": gin.H{"conversations": "allow"}})
		mcpCheck.Equal(t, "mcp_input_invalid", forged.ErrorCode, source)
		args["idempotencyKey"] = source + "-1"
		installed := agentInstall(args)
		mcpCheck.True(t, installed.Permissions != nil && installed.Permissions.Status == "needs_user", source)
		id, first := installed.Plugin.InstallID, installed.Permissions.DecisionID
		awaitAddonActive(t, app, id)
		mcpCheck.Contains(t, cardOf(first).Context, `"kind":"app_permission"`)
		sees(alice, id, refused, refused)
		mcpCheck.Contains(t, string(call(alice, id, "kite_list_action_files").Result), `"permission":"action_files"`)

		for _, other := range others {
			denied := other.Request(http.MethodPost, "/v1/plugins/"+id+":set-permissions", gin.H{"choices": gin.H{"conversations": "allow"}})
			mcpCheck.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
			mcpCheck.Contains(t, denied.Body.String(), "user_identity_required")
		}
		// Neither answering nor putting the card away allows anything.
		alice.Request(http.MethodPost, "/v1/decisions/"+first+"/answer", gin.H{"answer": "confirm"})
		dismissed := alice.Request(http.MethodPost, "/v1/decisions/"+first+"/dismiss", nil)
		mcpCheck.Equal(t, http.StatusOK, dismissed.Code, dismissed.Body.String())
		sees(alice, id, refused, refused)

		args["idempotencyKey"], confirmations = source+"-2", 0
		again := agentInstall(args)
		mcpCheck.Equal(t, "already_installed", again.Status, source)
		mcpCheck.Equal(t, 0, confirmations, source)
		second := again.Permissions.DecisionID
		mcpCheck.True(t, second != "" && second != first, source)
		if source == "folder" { // another folder's package under the same name
			taken := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin,
				gin.H{"path": "/srv/other", "machineId": "m-peek-folder", "reason": "Look"})
			mcpCheck.Equal(t, "plugin_prefix_taken", taken.ErrorCode)
		}
		choose(alice, id, gin.H{"conversations": "allow"})
		sees(alice, id, allowed, refused)
		mcpCheck.Equal(t, "pending", cardOf(second).Status, source)
		choose(alice, id, gin.H{"action_files": "deny"})
		mcpCheck.Equal(t, "decided", cardOf(second).Answer, source)
		notice, _ := app.deliveries.lookup(t.Context(), "user-alice", "s-mcp-fixture", "ops:"+second)
		mcpCheck.True(t, strings.Contains(notice.Text, "查看关联的对话：允许"), source, notice.Text)
		args["idempotencyKey"] = source + "-3"
		denied := agentInstall(args)
		mcpCheck.True(t, denied.Permissions != nil && denied.Permissions.Status == "denied" && denied.Permissions.DecisionID == "", source)
		// Taking it back counts from the very next call.
		choose(alice, id, gin.H{"conversations": "deny", "action_files": "allow"})
		sees(alice, id, refused, allowed)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
	}
	audit, err := json.Marshal(app.audit.Query(AuditQuery{Actor: "user-alice", MaxRows: 200}))
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(audit), "app.permission_set")

	// A team's install: each member chooses alone, the installer in the same
	// request as the install. Upgrades keep what was chosen and ask for the rest.
	publish("official", "crew", "2.0.0", `["conversations"]`)
	var preview wire.PluginInstallPreview
	inspected := alice.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": "crew", "scope": "team", "scopeId": "team-P"})
	mcpCheck.NoError(t, json.Unmarshal(inspected.Body.Bytes(), &preview))
	reply := alice.Request(http.MethodPost, "/v1/plugins", gin.H{"inspectId": preview.InspectID, "previewHash": preview.PreviewHash,
		"scope": "team", "scopeId": "team-P", "runOn": gin.H{"kind": "remote"}, "idempotencyKey": "crew", "choices": gin.H{"conversations": "allow"}})
	var result wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
	mcpCheck.True(t, result.Plugin != nil && result.Permissions == nil, reply.Body.String())
	id := result.Plugin.InstallID
	awaitAddonActive(t, app, id)
	sees(alice, id, allowed, undeclared)
	sees(bob, id, refused, undeclared)
	choose(bob, id, gin.H{"conversations": "allow"})
	upgrade := func(version, permissions string) {
		t.Helper()
		publish("official", view(alice, id).Name, version, permissions)
		reply := alice.Request(http.MethodPost, "/v1/plugins/"+id+":upgrade", gin.H{"version": version})
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			current, err := app.addons.getInstall(t.Context(), id)
			mcpCheck.NoError(t, err)
			if current.Version == version && !current.PendingVersion.Valid {
				return
			}
			mcpCheck.True(t, time.Now().Before(deadline), "upgrade to "+version)
		}
	}
	publish("official", "crew", "2.1.0", `["conversations","action_files"]`)
	var checked wire.PluginView
	mcpCheck.NoError(t, json.Unmarshal(alice.Request(http.MethodPost, "/v1/plugins/"+id+":check-update", gin.H{}).Body.Bytes(), &checked))
	mcpCheck.True(t, checked.AvailableDiff != nil && len(checked.AvailableDiff.PermissionsAdded) == 1 && !checked.AvailableDiff.Widens, "diff")
	upgrade("2.2.0", `["conversations","action_files"]`)
	mcpCheck.Equal(t, "conversations:allowed action_files:pending ", states(alice, id))
	sees(alice, id, allowed, refused)
	upgrade("2.3.0", `["action_files"]`)
	sees(bob, id, undeclared, refused)
	upgrade("2.4.0", `["conversations","action_files"]`)
	for _, member := range []relaytest.Client{alice, bob} {
		mcpCheck.Equal(t, "conversations:pending action_files:pending ", states(member, id))
	}

	// Another member confirms an agent's install: the card is theirs alone, and
	// the conversation that asked is told neither its number nor the choices.
	publish("official", "pool", "3.0.0", `["conversations"]`)
	asked := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin,
		gin.H{"name": "pool", "scope": "team", "scopeId": "team-P", "reason": "Share it"})
	var waiting wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(asked.Data, &waiting))
	mcpCheck.Equal(t, http.StatusOK, bob.Request(http.MethodPost, "/v1/ops/calls/"+waiting.CallID+"/confirm",
		gin.H{"previewHash": waiting.Preview.PreviewHash}).Code)
	call1, err := app.opsCalls().get(t.Context(), waiting.CallID)
	mcpCheck.NoError(t, err)
	var shared wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(call1.Result, &shared))
	mcpCheck.True(t, shared.Permissions != nil && shared.Permissions.Status == "needs_user" && shared.Permissions.DecisionID == "", string(call1.Result))
	cards, err := app.decisions.ListDecisions(t.Context(), "user-bob", true, 200)
	mcpCheck.NoError(t, err)
	for _, card := range cards {
		if strings.Contains(card.Context, shared.Plugin.InstallID) && strings.Contains(card.Context, `"kind":"app_permission"`) {
			mcpCheck.Equal(t, "", card.SessionID)
			shared.Permissions.DecisionID = card.ID
		}
	}
	mcpCheck.True(t, shared.Permissions.DecisionID != "", "the confirmer's card")

	// A card an upgrade leaves with nothing to choose closes without a notice.
	publish("official", "drop", "4.0.0", `["conversations"]`)
	dropped := agentInstall(gin.H{"name": "drop", "reason": "Try it"})
	id = dropped.Plugin.InstallID
	awaitAddonActive(t, app, id)
	upgrade("4.1.0", `[]`)
	mcpCheck.Equal(t, "decided", cardOf(dropped.Permissions.DecisionID).Answer)
	_, err = app.deliveries.lookup(t.Context(), "user-alice", "s-mcp-fixture", "ops:"+dropped.Permissions.DecisionID)
	mcpCheck.True(t, err != nil, "a notice was sent")
}

// bobApproves is a team whose installs another member confirms.
type bobApproves struct{ teamPlugins }

func (bobApproves) InstallApprovers(_ context.Context, scope wire.MCPSource, _, initiator string) ([]string, error) {
	if scope == "team" {
		return []string{"user-bob"}, nil
	}
	return []string{initiator}, nil
}
