package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/flows"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type opsPolicyTestTeam struct{ opsTestApprovers }

func (opsPolicyTestTeam) HasSharedCredential(context.Context, string) (bool, error) {
	return true, nil
}

func (opsPolicyTestTeam) SharedCredential(context.Context, string) (*ext.OpsCredential, error) {
	return ext.NewOpsCredential(map[string][]byte{
		"access_key_id": []byte("ops-team-fixture"), "access_key_secret": []byte("ops-team-fixture-secret"),
	})
}

func TestOpsPolicyGatesAgents(t *testing.T) {
	org := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "ops-policy-team"}, scopes: map[string]ext.MCPScope{
		"user-admin": {Active: true}, "user-alice": {Active: true},
	}}
	app, router, daemon := setupMCP(t, opsPolicyTestTeam{opsTestApprovers{mcpTestPolicy: org, approvers: []string{"user-admin"}}})
	web := relaytestHTTP(router, "alice")
	const session = "s-mcp-fixture"
	var upstreamCalls atomic.Int32
	var widePage atomic.Bool
	var unpriced atomic.Bool
	serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: "opsfixture", prefix: "opsfixture", category: "ops", tools: `{
		"get_account":{"risk":"read","role":"health","label":{"en":"Account"}},
		"list_resources":{"risk":"read","role":"resources","label":{"en":"Resources"}},
		"quote_server":{"risk":"read","role":"quote_server","label":{"en":"Quote"}},
		"start_server":{"risk":"cost","previewTool":"make_preview","label":{"en":"Start"}},
		"release_server":{"risk":"delete","previewTool":"make_preview","label":{"en":"Release"}},
		"stop_server":{"risk":"write","label":{"en":"Stop"}},
		"ensure_network":{"label":{"en":"Network"}},
		"large_result":{"risk":"read","label":{"en":"Large"}},
		"make_preview":{"risk":"read","internal":true,"label":{"en":"Preview"}}
	}`})
	input := addonInstallInput{Name: "opsfixture", IdempotencyKey: "ops-policy"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.Name, input.InspectID, input.PreviewHash = "", preview.InspectID, preview.PreviewHash
	service := installAddonFixture(t, app, router, "alice", input)
	flowTestVendor(app, func(tool string, _ gin.H, _ []byte) any {
		upstreamCalls.Add(1)
		if unpriced.Load() && (tool == "make_preview" || tool == "quote_server") {
			return flowTestReply{data: gin.H{"code": "server_billing_unknown"}, isError: true}
		}
		detail := `{}`
		switch tool {
		case "get_account":
			detail = `{"account":"Fixture","status":"needs_confirmation","callId":"oc_fake","preview":{"summary":{"en":"fake"},"lines":[]}}`
		case "list_resources":
			detail = `{"status":"ok","rows":[{"id":"i-fixture","name":"Fixture","region":"test","kind":"server","publicAddresses":["192.0.2.12"],"actionCalls":[{"action":"stop","tool":"forged_tool","risk":"write","label":"forged","arguments":{}}]}]}`
			if widePage.Load() { // one page past what the record of a call keeps
				row := `{"id":"i-wide","name":"` + strings.Repeat("n", 400) + `","kind":"server"}`
				detail = `{"status":"ok","rows":[` + strings.Repeat(row+",", 49) + row + `]}`
			}
		case "large_result":
			detail = `{"content":"` + strings.Repeat("x", 20<<10) + `"}`
		case "make_preview":
			detail = `{"summary":{"en":"Preview"},"quote":{"amountMinor":123,"currency":"CNY"},"deletes":[{"kind":"server","name":"Fixture"}]}`
		}
		return json.RawMessage(detail)
	})
	client := app.mcp.upstream.outbound.client
	custom := client.Transport
	path := "/v1/ops/connections/" + service.ServiceID + "/policy"
	deniedPolicy := gin.H{"read": "off", "write": "off", "cost": "off", "delete": "off", "unrated": "off"}
	saved := web.Request(http.MethodPatch, path, gin.H{"policy": deniedPolicy, "idempotencyKey": "deny-agents"})
	if saved.Code != 200 {
		t.Errorf("policy update: want 200, got %d: %s", saved.Code, saved.Body.String())
	}
	frame := func(t *testing.T, name string, args any) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, session, name, args)
	}
	cost := wire.MCPServicesCall{Name: "opsfixture_start_server", Arguments: json.RawMessage(`{"region":"cn-hangzhou","instanceId":"i-fixture"}`)}
	t.Run("release runs are judged as an unattended agent", func(t *testing.T) {
		t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
		step := flowTestToolStep("stop")
		step.Tool.Plugin, step.Tool.Name = "opsfixture", "stop_server"
		app.flow.planner = func(_ context.Context, _ string, in wire.RunInput) (flowFrozen, error) {
			return flowFrozen{App: "release", Definition: flowTestDefinition("denied", step),
				Steps: []flowFrozenStep{{Group: wire.FlowGroupSteps, StepID: "stop", Tool: "stop_server", Risk: "write", ServiceID: service.ServiceID}},
				Plan: wire.FlowPlan{PlanDigest: "digest-" + in.FlowID, FlowID: in.FlowID, Version: 1,
					Asks: []wire.FlowAsk{{StepID: "stop", Risk: "write"}}}}, nil
		}
		id := flowTestApprove(t, app, "denied")
		who := flows.Caller{Kind: flows.CallerWeb, Owner: "user-alice"}
		for _, attempt := range []string{"run", "retry"} {
			flowTickOnce(t, app)
			run, steps := flowTestRead(t, app, id)
			mcpCheck.Equal(t, []string{wire.FlowRunPaused, wire.FlowReasonPolicyDenied, ""}, []string{run.State, run.Code, steps[0].CallID}, attempt)
			if attempt == "run" {
				_, err := app.flowControl(t.Context(), who, id, wire.FlowActionResume, run.Rev)
				mcpCheck.NoError(t, err)
			}
		}
		// Cleanup steps are recorded through the same door.
		run, steps := flowTestRead(t, app, id)
		var frozen flowFrozen
		mcpCheck.NoError(t, json.Unmarshal([]byte(run.Plan), &frozen))
		_, code, err := app.flow.tools.call(t.Context(), run, frozen, step, steps)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, wire.FlowReasonPolicyDenied, code, "cleanup")
		mcpCheck.Equal(t, int32(0), upstreamCalls.Load())
	})
	t.Run("session cost", func(t *testing.T) {
		got := frame(t, wire.MethodMCPServicesCall, cost)
		mcpCheck.Equal(t, "ops_not_allowed", got.ErrorCode, got.Message)
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
		list := frame(t, wire.MethodMCPServicesList, nil)
		mcpCheck.NotContains(t, string(list.Data), "opsfixture_start_server")
	})
	t.Run("other agent tiers", func(t *testing.T) {
		_, err := app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_service_tools SET risk=NULL WHERE service_id=? AND tool_name='ensure_network'", service.ServiceID)
		mcpCheck.NoError(t, err)
		for _, name := range []string{"opsfixture_get_account", "opsfixture_stop_server", "opsfixture_release_server", "opsfixture_ensure_network"} {
			got := frame(t, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: name})
			mcpCheck.Equal(t, "ops_not_allowed", got.ErrorCode, name)
		}
	})
	t.Run("overview", func(t *testing.T) {
		got := frame(t, sessiontools.GetOpsOverview, gin.H{})
		mcpCheck.Contains(t, string(got.Data), `"access":"not_allowed"`)
		mcpCheck.NotContains(t, string(got.Data), `"billing":`)
		mcpCheck.NotContains(t, string(got.Data), `"resources":`)
	})
	t.Run("resources", func(t *testing.T) {
		got := frame(t, sessiontools.ListOpsResources, gin.H{"serviceId": service.ServiceID})
		mcpCheck.Contains(t, string(got.Data), `"access":"not_allowed"`)
		mcpCheck.Contains(t, string(got.Data), `"rows":[]`)
		mcpCheck.NotContains(t, string(got.Data), "i-fixture")
	})
	t.Run("external MCP", func(t *testing.T) {
		token := web.AgentBearer(t, "Ops reader", "machines.read")
		client := relaytestHTTP(router, token)
		rpc := func(name string, args any) string {
			w := client.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": gin.H{"name": name, "arguments": args}})
			mcpCheck.Equal(t, 200, w.Code, w.Body.String())
			return w.Body.String()
		}
		mcpCheck.Contains(t, rpc("kite_call_mcp_tool", cost), `"code":"ops_not_allowed"`)
		var read wire.OpsResources
		mcpCheck.True(t, client.Tool(t, "kite_list_ops_resources", gin.H{"serviceId": service.ServiceID}, &read))
		mcpCheck.Equal(t, "not_allowed", read.Access)
		mcpCheck.Equal(t, []wire.OpsResource{}, read.Rows)
	})
	t.Run("internal Open", func(t *testing.T) {
		for _, test := range []struct {
			agent        bool
			status, code string
		}{{true, "denied", "ops_not_allowed"}, {false, "succeeded", ""}} {
			out, err := app.MCP().Ops().Open(t.Context(), ext.OpsInternalCall{
				Owner: "user-alice", Member: "user-alice", ServiceID: service.ServiceID, Tool: "quote_server",
				Args: json.RawMessage(`{"region":"cn-hangzhou","instanceType":"ecs.e-c1m1.large","zone":"cn-hangzhou-h","image":"ubuntu-fixture"}`),
				Via:  "internal", Agent: test.agent,
			})
			mcpCheck.Equal(t, test.status, out.Status, err)
			mcpCheck.Equal(t, test.code, out.Code)
		}
	})
	t.Run("read denial records the caller", func(t *testing.T) {
		for _, want := range []struct{ tool, via string }{
			{"kite_get_ops_overview", "session"}, {"kite_list_ops_resources", "session"},
			{"kite_list_ops_resources", "external"}, {"start_server", "session"}, {"start_server", "external"},
		} {
			var count int
			err := app.opsCalls().db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ops_calls
				WHERE service_id=? AND tool=? AND via=? AND status='denied' AND code='ops_not_allowed'`,
				service.ServiceID, want.tool, want.via).Scan(&count)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, 1, count, want)
		}
		mcpCheck.Equal(t, int32(1), upstreamCalls.Load(), "only the system quote may reach the vendor")
	})
	t.Run("U10 browser owner and agent use the same read policy", func(t *testing.T) {
		agent := frame(t, sessiontools.ListOpsResources, gin.H{"serviceId": service.ServiceID})
		mcpCheck.Contains(t, string(agent.Data), `"access":"not_allowed"`)
		mcpCheck.Contains(t, string(agent.Data), `"rows":[]`)
		resources := web.Request(http.MethodGet, "/v1/ops/connections/"+service.ServiceID+"/resources", nil)
		mcpCheck.Equal(t, 200, resources.Code, resources.Body.String())
		mcpCheck.Contains(t, resources.Body.String(), "i-fixture")
		mcpCheck.NotContains(t, resources.Body.String(), "not_allowed")
		widePage.Store(true)
		defer widePage.Store(false)
		var page wire.OpsResources
		resources = web.Request(http.MethodGet, "/v1/ops/connections/"+service.ServiceID+"/resources", nil)
		mcpCheck.NoError(t, json.Unmarshal(resources.Body.Bytes(), &page))
		mcpCheck.Len(t, page.Rows, 50)
		var longest int
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(), `SELECT MAX(LENGTH(result_json)) FROM ops_calls
			WHERE service_id=? AND tool='list_resources' AND via='web'`, service.ServiceID).Scan(&longest))
		mcpCheck.True(t, longest > 1<<10 && longest <= 16<<10, longest)
		call := web.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": service.ServiceID, "tool": "start_server", "arguments": cost.Arguments})
		mcpCheck.Equal(t, 200, call.Code, call.Body.String())
		mcpCheck.Contains(t, call.Body.String(), `"status":"needs_confirmation"`)
	})
	t.Run("terminal projection is outside the overview cache", func(t *testing.T) {
		app.sshDB, app.sshServersOn = app.mcp.store.db, true
		read := func() wire.OpsResource {
			t.Helper()
			res := web.Request(http.MethodGet, "/v1/ops/overview", nil)
			mcpCheck.Equal(t, 200, res.Code, res.Body.String())
			var view wire.OpsOverview
			mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &view))
			mcpCheck.Len(t, view.Connections, 1)
			mcpCheck.Len(t, view.Connections[0].Resources.Rows, 1)
			return view.Connections[0].Resources.Rows[0]
		}
		initial := read().Terminal
		mcpCheck.Equal(t, "not_joined", initial.State)
		mcpCheck.True(t, initial.Joinable)
		upstreamBefore := upstreamCalls.Load()
		var want string
		for i, name := range []string{"old", "new"} {
			ssh, err := app.createSSHServer(t.Context(), "user-alice", wire.SSHServerCreateRequest{
				Scope: wire.SSHServerScope{Kind: "personal"}, Name: name, Host: "192.0.2.12", Port: 2200 + i,
				Username: name, AuthMethod: "key", IdempotencyKey: "link-" + name,
			})
			mcpCheck.NoError(t, err)
			_, err = app.sshDB.ExecContext(t.Context(), "UPDATE ssh_servers SET created_at_ms=? WHERE id=?", i+1, ssh.ServerID)
			mcpCheck.NoError(t, err)
			want = ssh.ServerID
			t.Cleanup(func() {
				_, err := app.sshDB.ExecContext(context.WithoutCancel(t.Context()), "DELETE FROM ssh_servers WHERE id=?", ssh.ServerID)
				mcpCheck.NoError(t, err)
			})
		}
		linked := read().Terminal
		mcpCheck.Equal(t, "needs_fix", linked.State)
		mcpCheck.Equal(t, want, linked.ServerID)
		mcpCheck.Equal(t, "192.0.2.12", linked.Address)
		mcpCheck.Equal(t, upstreamBefore, upstreamCalls.Load(), "linker results must not be cached with the resource rows")
	})
	t.Run("invalid cost mode", func(t *testing.T) {
		invalid := gin.H{"read": "off", "write": "off", "cost": "direct", "delete": "off", "unrated": "off"}
		got := web.Request(http.MethodPatch, path, gin.H{"policy": invalid, "idempotencyKey": "invalid-mode"})
		mcpCheck.Equal(t, 400, got.Code, got.Body.String())
		mcpCheck.Contains(t, got.Body.String(), "ops_policy_invalid")
		_, err := app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_services SET cost_mode='direct' WHERE id=?", service.ServiceID)
		mcpCheck.True(t, err != nil, "the MySQL enum must reject direct for cost")
	})
	t.Run("irreversible operations always ask", func(t *testing.T) {
		policy := gin.H{"read": "off", "write": "direct", "cost": "off", "delete": "direct", "unrated": "off"}
		written := web.Request(http.MethodPatch, path, gin.H{"policy": policy, "idempotencyKey": "delete-cap"})
		mcpCheck.Equal(t, 200, written.Code, written.Body.String())
		var connection wire.OpsConnection
		mcpCheck.NoError(t, json.Unmarshal(written.Body.Bytes(), &connection))
		mcpCheck.Equal(t, "ask", connection.Policy.Delete)
		mcpCheck.True(t, connection.PolicyAdjustment != nil)
		mcpCheck.Equal(t, "direct", connection.PolicyAdjustment.Requested)
		mcpCheck.Equal(t, "ask", connection.PolicyAdjustment.Applied)
		mcpCheck.Contains(t, connection.PolicyAdjustment.Message.ZH, "必须逐次确认")
		fromAgent := frame(t, "kite_set_ops_policy", gin.H{"serviceId": service.ServiceID, "policy": policy, "reason": "Change permissions"})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, fromAgent.Status, fromAgent.Message)
		mcpCheck.Contains(t, string(fromAgent.Data), `"policyAdjustment":`)
		// Earlier catalogs could leave a direct write classification on a stored tool.
		_, err := app.opsCalls().db.ExecContext(t.Context(), `UPDATE mcp_service_tools
			SET risk='write',write_mode='direct' WHERE service_id=? AND tool_name='release_server'`, service.ServiceID)
		mcpCheck.NoError(t, err)
		release := frame(t, wire.MethodMCPServicesCall, wire.MCPServicesCall{
			Name: "opsfixture_release_server", Arguments: json.RawMessage(`{"region":"cn-hangzhou","instanceId":"i-fixture"}`),
		})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, release.Status, release.Message)
		mcpCheck.Contains(t, string(release.Data), `"status":"needs_confirmation"`)
	})
	t.Run("agent changes are atomic", func(t *testing.T) {
		set := func(policy gin.H, reason string) map[string]any {
			got := frame(t, "kite_set_ops_policy", gin.H{"serviceId": service.ServiceID, "policy": policy, "reason": reason})
			mcpCheck.Equal(t, wire.ActionToolStatusOK, got.Status, got.Message)
			var value map[string]any
			mcpCheck.NoError(t, json.Unmarshal(got.Data, &value))
			return value
		}
		read := func() wire.OpsPolicy {
			current, err := app.mcp.store.getService(t.Context(), service.ServiceID)
			mcpCheck.NoError(t, err)
			return current.Policy
		}
		patch := func(policy gin.H, key string) {
			got := web.Request(http.MethodPatch, path, gin.H{"policy": policy, "idempotencyKey": key})
			mcpCheck.Equal(t, 200, got.Code, got.Body.String())
		}
		initial := gin.H{"read": "off", "write": "off", "cost": "off", "delete": "ask", "unrated": "off"}
		target := gin.H{"read": "direct", "write": "off", "cost": "off", "delete": "off", "unrated": "off"}
		patch(initial, "set-initial")
		request := set(target, "Show resources and forbid deletion")
		mcpCheck.Equal(t, "needs_confirmation", request["status"])
		mcpCheck.Equal(t, "off", read().Read)
		mcpCheck.Equal(t, "ask", read().Delete)
		id, ok := request["decisionId"].(string)
		mcpCheck.True(t, ok && strings.HasPrefix(id, "mx_"))
		patch(deniedPolicy, "change-during-approval")
		// Answered in one place, the card closes once on every other open page.
		page := fakeWebConn("user-alice", false)
		app.hub.addWeb(page)
		defer app.hub.removeWeb(page)
		stale := web.Request(http.MethodPost, "/v1/decisions/"+id+"/answer", gin.H{"answer": "confirm"})
		mcpCheck.Equal(t, 409, stale.Code, stale.Body.String())
		mcpCheck.Contains(t, stale.Body.String(), "ops_policy_stale")
		mcpCheck.Equal(t, []string{id + " answered"}, pushedCards(page))
		mcpCheck.Equal(t, "off", read().Read)
		request = set(target, "Show resources after permissions changed")
		id = request["decisionId"].(string)
		pushedCards(page) // the card being opened
		allowed := web.Request(http.MethodPost, "/v1/decisions/"+id+"/answer", gin.H{"answer": "confirm"})
		mcpCheck.Equal(t, 200, allowed.Code, allowed.Body.String())
		mcpCheck.Contains(t, allowed.Body.String(), `"status":"succeeded"`)
		mcpCheck.Equal(t, []string{id + " answered"}, pushedCards(page))
		mcpCheck.Equal(t, "direct", read().Read)
		before := upstreamCalls.Load()
		out, err := app.MCP().Ops().Open(t.Context(), ext.OpsInternalCall{
			Owner: "user-alice", Member: "user-alice", ServiceID: service.ServiceID,
			Tool: "quote_server", Via: "internal", Agent: true, PolicyOnly: true,
		})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "succeeded", out.Status)
		mcpCheck.Equal(t, before, upstreamCalls.Load())
		mcpCheck.Equal(t, "succeeded", set(deniedPolicy, "Hide resources again")["status"])
		mcpCheck.Equal(t, "off", read().Read)
	})
	t.Run("member session and member web", func(t *testing.T) {
		admin := relaytestHTTP(router, "admin")
		input := gin.H{"catalogId": "opsfixture", "scope": "org", "policy": deniedPolicy, "idempotencyKey": "ops-org-policy"}
		shown := shownConnection(t, admin, opsConnectionInput{CatalogID: "opsfixture"})
		input["version"], input["previewHash"] = shown.Version, shown.PreviewHash
		added := admin.Request(http.MethodPost, "/v1/ops/connections", input)
		mcpCheck.Equal(t, 200, added.Code, added.Body.String())
		var shared struct{ ServiceID string }
		mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &shared))
		sharedService, err := app.mcp.store.getService(t.Context(), shared.ServiceID)
		mcpCheck.NoError(t, err)
		awaitAddonActive(t, app, sharedService.AddonInstallID)
		org.scopes["user-bob"] = ext.MCPScope{Active: true, TeamID: "A", Services: []string{shared.ServiceID}}
		origin := seedOwnedMachine(app, "user-bob", "m-ops-member", "")
		const memberSession = "s-ops-member"
		mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: memberSession, MachineID: "m-ops-member", Agent: "codex", StartedBy: "user-bob", TUI: true}))
		denied := mcpTestCall(t, app, origin, memberSession, wire.MethodMCPServicesCall, cost)
		mcpCheck.Equal(t, "ops_not_allowed", denied.ErrorCode)
		member := relaytestHTTP(router, "bob")
		website := member.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": shared.ServiceID, "tool": "start_server", "arguments": cost.Arguments})
		mcpCheck.Equal(t, 200, website.Code, website.Body.String())
		mcpCheck.Contains(t, website.Body.String(), `"status":"needs_confirmation"`)
		patch := member.Request(http.MethodPatch, "/v1/ops/connections/"+shared.ServiceID+"/policy",
			gin.H{"policy": deniedPolicy, "idempotencyKey": "member-patch"})
		mcpCheck.Equal(t, 403, patch.Code, patch.Body.String())
		mcpCheck.Contains(t, patch.Body.String(), "ops_policy_forbidden")
		agentPatch := mcpTestCall(t, app, origin, memberSession, sessiontools.SetOpsPolicy,
			gin.H{"serviceId": shared.ServiceID, "policy": deniedPolicy, "reason": "Member request"})
		mcpCheck.Equal(t, "ops_policy_forbidden", agentPatch.ErrorCode)
	})
	t.Run("package tool risk and capability gate", func(t *testing.T) {
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
		origin := serveAddonFixture(t, app, "1.0.0", "", nil)
		inspected := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
		mcpCheck.Equal(t, http.StatusOK, inspected.Code, inspected.Body.String())
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal(inspected.Body.Bytes(), &preview))
		installed := web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "policy-package",
		})
		mcpCheck.Equal(t, http.StatusOK, installed.Code, installed.Body.String())
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(installed.Body.Bytes(), &result))
		if result.Plugin == nil {
			t.Fatal("installation response has no plugin")
		}
		awaitAddonActive(t, app, result.Plugin.InstallID)
		var pluginCalls atomic.Int32
		client := app.mcp.upstream.outbound.client
		recorded := client.Transport
		client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
			pluginCalls.Add(1)
			return recorded.RoundTrip(req)
		})
		defer func() { client.Transport = recorded }()
		list := frame(t, wire.MethodMCPServicesList, nil)
		mcpCheck.Contains(t, string(list.Data), "mosaic_unrated")
		call := wire.MCPServicesCall{Name: "mosaic_unrated"}
		pending := frame(t, wire.MethodMCPServicesCall, call)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, pending.Status, pending.Message)
		mcpCheck.Contains(t, string(pending.Data), `"status":"needs_confirmation"`)
		mcpCheck.NotContains(t, string(pending.Data), "fixture result")
		mcpCheck.Equal(t, "ops_policy_invalid", mcpFailureCode(opsPolicyValidate(wire.OpsPolicy{
			Read: "direct", Write: "ask", Cost: "ask", Delete: "ask", Unrated: "direct",
		})))
		wasOff := app.cfg.opsOff
		defer func() { app.cfg.opsOff = wasOff }()
		// C25: a read tool can pass the later risk gate, so only plugin availability can block it.
		mcpCheck.Contains(t, string(list.Data), "mosaic_read")
		mcpCheck.Equal(t, int32(0), pluginCalls.Load())
		app.cfg.opsOff = true
		list = frame(t, wire.MethodMCPServicesList, nil)
		mcpCheck.NotContains(t, string(list.Data), "mosaic_read")
		mcpCheck.NotContains(t, string(list.Data), "mosaic_unrated")
		blocked := frame(t, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_read"})
		mcpCheck.Equal(t, "unknown_tool", blocked.ErrorCode, blocked.Message)
		var count int
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM ops_calls WHERE service_id=? AND tool='read'", result.Plugin.ServiceID).Scan(&count))
		mcpCheck.Equal(t, 0, count, "the blocked read must not create an ops call")
		mcpCheck.Equal(t, int32(0), pluginCalls.Load())
		app.addons.mu.Lock()
		previousLoadErr := app.addons.loadErr
		app.addons.loadErr = errAddonStoreLoading
		app.addons.mu.Unlock()
		defer func() {
			app.addons.mu.Lock()
			app.addons.loadErr = previousLoadErr
			app.addons.mu.Unlock()
		}()
		list = frame(t, wire.MethodMCPServicesList, nil)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, list.Status, list.Message)
		mcpCheck.NotContains(t, string(list.Data), "mosaic_read")
		mcpCheck.NotContains(t, string(list.Data), "mosaic_unrated")
		blocked = frame(t, wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_read"})
		mcpCheck.Equal(t, "unknown_tool", blocked.ErrorCode, blocked.Message)
		mcpCheck.Equal(t, int32(0), pluginCalls.Load())
	})
	t.Run("C3 builtin and third-party app gate table", func(t *testing.T) {
		savedTransport := custom
		view := []byte(`<!doctype html><html><body>ops</body></html>`)
		decl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"运维","en":"Ops"}}],"entry":"main","uses":["category:ops","kite:kite_get_ops_overview","kite:kite_set_ops_policy","kite:kite_test_ops_connection","kite:kite_list_ops_resources"],"nav":{"default":"shown"}},"requires":[]`
		serveSignedAddonFixture(t, app, "builtin", "1.0.1", "", addonFixtureOptions{name: "opsapp", prefix: "opsapp", category: "ops",
			protocol: "1.1", servers: `{}`, tools: `{}`, app: decl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
		builtinPreview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "opsapp"})
		mcpCheck.NoError(t, err)
		builtin, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: builtinPreview.InspectID, PreviewHash: builtinPreview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "gate-builtin-app",
		})
		mcpCheck.NoError(t, err)
		call := func(appID, key, name string, args any) wire.AppCallReply {
			raw, err := json.Marshal(args)
			mcpCheck.NoError(t, err)
			res := web.Request(http.MethodPost, "/v1/apps/"+appID+"/calls", wire.AppCallRequest{
				View: "main", Name: name, Arguments: raw, IdempotencyKey: key,
			})
			mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
			var reply wire.AppCallReply
			mcpCheck.NoError(t, json.Unmarshal(res.Body.Bytes(), &reply))
			return reply
		}
		appID := builtin.Plugin.InstallID
		awaitAddonActive(t, app, appID)
		app.mcp.upstream.outbound.client.Transport = savedTransport
		// An application that ships with the product is judged like any other:
		// first the user allows it, then each service's setting applies.
		unasked := call(appID, "gate:unasked", "opsfixture_get_account", gin.H{})
		mcpCheck.Equal(t, "app_permission_required", unasked.Code)
		granted := web.Request(http.MethodPost, "/v1/plugins/"+appID+":set-permissions", gin.H{"choices": gin.H{"ops_view": "allow", "ops_act": "allow"}})
		mcpCheck.Equal(t, http.StatusOK, granted.Code, granted.Body.String())
		setting := func(key, read, write string) {
			t.Helper()
			res := web.Request(http.MethodPatch, "/v1/ops/connections/"+service.ServiceID+"/policy", gin.H{"idempotencyKey": key,
				"policy": gin.H{"read": read, "write": write, "cost": "ask", "delete": "ask", "unrated": "ask"}})
			mcpCheck.Equal(t, http.StatusOK, res.Code, res.Body.String())
		}
		setting("gate-off", "off", "off")
		closed := call(appID, "gate:closed", "opsfixture_get_account", gin.H{})
		mcpCheck.Equal(t, "ops_not_allowed", closed.Code)
		setting("gate-ask", "direct", "ask")
		askFirst := call(appID, "gate:ask-first", "opsfixture_stop_server", gin.H{"id": "i-fixture"})
		mcpCheck.Equal(t, "needs_confirmation", askFirst.Status, askFirst.Code)
		setting("gate-direct", "direct", "direct")
		read := call(appID, "gate:read", "opsfixture_get_account", gin.H{})
		mcpCheck.Equal(t, "done", read.Status, read.Code)
		beforeReplay := upstreamCalls.Load()
		replay := call(appID, "gate:read", "opsfixture_get_account", gin.H{})
		mcpCheck.Equal(t, "done", replay.Status, replay.Code)
		mcpCheck.Equal(t, beforeReplay, upstreamCalls.Load(), "same app key must replay without re-running")
		conflict := call(appID, "gate:read", "opsfixture_stop_server", gin.H{"id": "i-fixture"})
		mcpCheck.Equal(t, "failed", conflict.Status)
		mcpCheck.Equal(t, "idempotency_conflict", conflict.Code)
		large := call(appID, "gate:large", "opsfixture_large_result", gin.H{})
		mcpCheck.Equal(t, "done", large.Status)
		mcpCheck.True(t, len(large.Result) > 20<<10 && len(large.Result) <= 64<<10)
		largeReplay := call(appID, "gate:large", "opsfixture_large_result", gin.H{})
		mcpCheck.Equal(t, large.Result, largeReplay.Result)
		var storedLarge []byte
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(),
			"SELECT result_json FROM ops_calls WHERE app_install_id=? AND idem_key='gate:large'", appID).Scan(&storedLarge))
		mcpCheck.True(t, len(storedLarge) <= 16<<10 && opsResultCut(storedLarge))
		resources := call(appID, "gate:resources", "kite_list_ops_resources", gin.H{"serviceId": service.ServiceID})
		mcpCheck.Equal(t, "done", resources.Status)
		mcpCheck.NotContains(t, string(resources.Result), "forged_tool")
		write := call(appID, "gate:write", "opsfixture_stop_server", gin.H{"id": "i-fixture"})
		mcpCheck.Equal(t, "done", write.Status, write.Code)
		costCall := call(appID, "gate:cost", "opsfixture_start_server", gin.H{"instanceId": "i-fixture", "region": "cn-hangzhou"})
		mcpCheck.Equal(t, "needs_confirmation", costCall.Status, costCall.Code)
		policy := call(appID, "gate:policy", "kite_set_ops_policy", gin.H{
			"serviceId": service.ServiceID,
			"policy":    gin.H{"read": "direct", "write": "direct", "cost": "ask", "delete": "direct", "unrated": "ask"},
		})
		mcpCheck.Equal(t, "app_tool_undeclared", policy.Code)
		thirdDecl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"自建","en":"Own"}}],"entry":"main","uses":["self:*"]}`
		thirdOrigin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "ownops", prefix: "ownops",
			protocol: "1.1", category: "ops", tools: `{"read":{"risk":"read","label":{"en":"Read"}},"write":{"risk":"write","label":{"en":"Write"}},"health":{"risk":"read","role":"health","label":{"en":"Health"}}}`,
			app: thirdDecl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
		third := installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, thirdOrigin, "gate-third-app"))
		thirdRead := call(third.InstallID, "gate:own-read", "ownops_read", gin.H{})
		mcpCheck.Equal(t, "done", thirdRead.Status, thirdRead.Code)
		_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_services SET write_mode='ask' WHERE id=?", third.ServiceID)
		mcpCheck.NoError(t, err)
		thirdWrite := call(third.InstallID, "gate:own-write", "ownops_write", gin.H{})
		mcpCheck.Equal(t, "needs_confirmation", thirdWrite.Status, thirdWrite.Code)
		_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_services SET write_mode='off' WHERE id=?", third.ServiceID)
		mcpCheck.NoError(t, err)
		off := call(third.InstallID, "gate:own-off", "ownops_write", gin.H{})
		mcpCheck.Equal(t, "failed", off.Status)
		mcpCheck.Equal(t, "ops_not_allowed", off.Code)
		mcpCheck.Contains(t, string(off.Result), `"risk":"write","serviceId":"`+third.ServiceID+`"`)
		_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE mcp_services SET read_mode='off' WHERE id=?", third.ServiceID)
		mcpCheck.NoError(t, err)
		app.mcp.upstream.outbound.client.Transport = savedTransport
		beforeProbe := upstreamCalls.Load()
		probe := call(appID, "gate:test-third", "kite_test_ops_connection", gin.H{"serviceId": third.ServiceID})
		mcpCheck.Equal(t, "failed", probe.Status)
		mcpCheck.Equal(t, "ops_not_allowed", probe.Code)
		mcpCheck.Equal(t, beforeProbe, upstreamCalls.Load())
	})
	t.Run("unpriced start says where to go", func(t *testing.T) {
		saved := web.Request(http.MethodPatch, path, gin.H{"idempotencyKey": "unpriced",
			"policy": gin.H{"read": "direct", "write": "off", "cost": "ask", "delete": "off", "unrated": "off"}})
		mcpCheck.Equal(t, 200, saved.Code, saved.Body.String())
		unpriced.Store(true)
		defer unpriced.Store(false)
		refused := func(name string, args json.RawMessage) *wire.MCPServicesDenied {
			t.Helper()
			raw, err := json.Marshal(wire.MCPServicesCall{Name: name, Arguments: args})
			mcpCheck.NoError(t, err)
			_, denied, _ := app.mcpServicesCall(t.Context(), mcpSessionIdentity{member: "user-alice", via: "session", attended: true}, "", session, raw)
			if denied == nil {
				t.Fatalf("%s was not refused", name)
			}
			mcpCheck.Equal(t, "server_billing_unknown", denied.Code)
			return denied
		}
		mcpCheck.Contains(t, refused("opsfixture_start_server", cost.Arguments).Next, "云厂商控制台")
		mcpCheck.Equal(t, "server_billing_unknown", refused("opsfixture_quote_server", cost.Arguments).Next)
	})
}
