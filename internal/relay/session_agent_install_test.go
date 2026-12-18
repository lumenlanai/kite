package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/contracts"
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func TestSessionAgentInstallTools(t *testing.T) {
	a := NewApp(&Config{}, zap.NewNop())
	useTestWebAuthn(a, stubWebAuthn{})
	a.agentInstallSchedule = func(time.Duration, func()) {}
	dc := seedOwnedMachine(a, "owner", "m1", "")
	seedOwnedMachine(a, "another-owner", "m2", "")
	dc.agentInstallCap, dc.agentRuntimeCap, dc.agentInstallV2Cap = true, true, true
	mcpCheck.NoError(t, a.sessions.Start(wire.SessionStarted{SessionID: "s-attended", MachineID: "m1", Agent: "codex", StartedBy: "owner", TUI: true}))
	a.registry.ApplyReportedAgents("m1", agentInfosFromWire([]wire.AgentInfo{{Name: "qoder", Vendor: "qoder", SelfInstall: true, InstallState: wire.AgentInstallStateAbsent, InstallVersion: "1.1.85", InstallPlan: &wire.AgentInstallPlan{DownloadBytes: 100, DiskBytes: 200}}, {Name: "agy", Vendor: "antigravity", Installed: true, Version: "1.5.23"}, {Name: "grok", Vendor: "grok"}}, false), MachineScope{})
	call := func(sid, method string, args map[string]any) wire.ActionToolResponse {
		t.Helper()
		raw, _ := json.Marshal(args)
		req := wire.ActionToolRequest{ReqID: "req-" + method, SessionID: sid, Method: method, Arguments: raw}
		a.handleActionToolRequest("m1", mustFrame(t, wire.TypeActionToolRequest, req))
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeActionToolResponse {
				var out wire.ActionToolResponse
				mcpCheck.NoError(t, f.Decode(&out))
				return out
			}
		}
		t.Fatalf("no action response for %s", method)
		return wire.ActionToolResponse{}
	}
	identity := call("s-attended", actionMethodIdentity, nil)
	var id map[string]any
	mcpCheck.True(t, json.Unmarshal(identity.Data, &id) == nil && id["canInstallAgents"] == true, "identity", identity)
	a.registerPluginTool("fixture", installedMCPTool{Tool: sessiontools.Tool{Name: "kite_plugin_probe"}, call: func(context.Context, ext.ToolCall) (ext.ToolResult, error) {
		t.Fatal("bare plugin name was dispatched")
		return nil, nil
	}})
	for _, tc := range []struct{ name, message, detail string }{
		{"identity", "unknown_tool", ""}, {"no_such_probe", "unknown_tool", ""}, {"plugin_probe", "unknown_tool", ""},
		{"confirm_storage_cleanup", "unknown_tool", ""},
		{"kite_confirm_storage_cleanup", "storage_confirm_requires_user", `{"error":"storage_confirm_requires_user"}`},
		{"memory_write", "mcp.tool_renamed: use kite_write_memory", ""},
		{"lumenlan.kite.confirm_storage_cleanup", "mcp.tool_renamed: use kite_confirm_storage_cleanup", ""},
	} {
		code, _, _ := strings.Cut(tc.message, ":")
		reply := call("s-attended", tc.name, nil)
		if reply.Status != wire.ActionToolStatusError || reply.ErrorCode != code || reply.Message != tc.message || string(reply.Detail) != tc.detail || reply.SessionID != "s-attended" || reply.ReqID != "req-"+tc.name {
			t.Errorf("%s: %+v", tc.name, reply)
		}
	}
	list := call("s-attended", sessiontools.ListAgentInstalls, map[string]any{"machineId": "m1"})
	mcpCheck.Equal(t, wire.ActionToolStatusOK, list.Status, "list", list)
	type installItem struct {
		Agent, State, Source, InstalledVersion string
		Installable                            bool
	}
	listed := func(args map[string]any) []installItem {
		t.Helper()
		resp := call("s-attended", sessiontools.ListAgentInstalls, args)
		var out struct{ Agents []installItem }
		if resp.Status != wire.ActionToolStatusOK || json.Unmarshal(resp.Data, &out) != nil {
			t.Fatalf("list %v: %+v", args, resp)
		}
		return out.Agents
	}
	// 安装表条目 installable:true；已装的非安装表家在末尾，只读；没装的非安装表家不列。
	all := listed(map[string]any{"machineId": "m1"})
	if last := all[len(all)-1]; last != (installItem{Agent: "antigravity", State: "installed", Source: "self", InstalledVersion: "1.5.23"}) || !all[0].Installable {
		t.Fatalf("read-only entry: %+v", all)
	}
	for _, it := range all {
		if it.Agent == "grok" || (it.Agent != "antigravity" && !it.Installable) {
			t.Fatalf("unexpected entry: %+v", it)
		}
	}
	if one := listed(map[string]any{"machineId": "m1", "agent": "agy"}); len(one) != 1 || one[0].Agent != "antigravity" || one[0].Installable {
		t.Fatalf("filter to read-only agent: %+v", one)
	}
	if notListed := call("s-attended", sessiontools.ListAgentInstalls, map[string]any{"machineId": "m1", "agent": "grok"}); notListed.Message != "not_installable" {
		t.Fatalf("filter to uninstalled agent: %+v", notListed)
	}
	other := call("s-attended", sessiontools.InstallAgent, map[string]any{"machineId": "m2", "agent": "qoder"})
	if other.Status != wire.ActionToolStatusError || other.Message != "not_found" {
		t.Fatalf("other owner's machine: %+v", other)
	}
	missing := call("s-attended", sessiontools.InstallAgent, map[string]any{"machineId": "m-missing", "agent": "qoder"})
	if missing.Status != other.Status || missing.Message != other.Message || missing.ErrorCode != other.ErrorCode {
		t.Fatalf("missing and other owner's machines differ: %+v / %+v", missing, other)
	}
	preview := call("s-attended", sessiontools.InstallAgent, map[string]any{"machineId": "m1", "agent": "qoder"})
	if preview.Status != wire.ActionToolStatusOK {
		t.Fatalf("preview: %+v", preview)
	}
	var body map[string]any
	if err := json.Unmarshal(preview.Data, &body); err != nil {
		t.Fatal(err)
	}
	card, ok := body["decisionId"].(string)
	if !ok || body["status"] != "user_decision_required" || body["confirmationToken"] != nil {
		t.Fatalf("install did not produce a card: %s", preview.Data)
	}
	if _, _, err := a.finishDecision(context.Background(), "owner", card, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if ap, _ := a.approvalOf(card); ap.Outcome == nil || ap.Outcome.Status != "started" {
		t.Fatalf("install outcome: %+v", ap.Outcome)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: "s-shell", MachineID: "m1", Agent: "shell", Kind: wire.SessionKindShell, StartedBy: "owner", TUI: true}); err != nil {
		t.Fatal(err)
	}
	denied := call("s-shell", sessiontools.ListAgentInstalls, map[string]any{"machineId": "m1"})
	if denied.ErrorCode != "attended_session_required" {
		t.Fatalf("shell: %+v", denied)
	}
	for _, role := range []wire.ActionRole{wire.ActionRoleOrchestrator, wire.ActionRoleWorker} {
		sid := "s-" + string(role)
		if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m1", Agent: "codex", StartedBy: "owner", TUI: true, ActionRole: role}); err != nil {
			t.Fatal(err)
		}
		response := call(sid, sessiontools.ListAgentInstalls, map[string]any{"machineId": "m1"})
		if response.ErrorCode != "session_identity_denied" {
			t.Fatalf("%s: %+v", role, response)
		}
		group := call(sid, "kite_group_create", map[string]any{})
		if group.ErrorCode != "session_identity_denied" {
			t.Fatalf("%s group create: %+v", role, group)
		}
	}
	// An action's main conversation asking to create a group with new
	// members goes to the user, like any attended conversation, even under a
	// standing dispatch grant; it can never confirm on its own.
	if err := a.sessions.Start(wire.SessionStarted{SessionID: "s-host", MachineID: "m1", Agent: "codex", StartedBy: "owner", TUI: true}); err != nil {
		t.Fatal(err)
	}
	head, err := a.createActionDraft(t.Context(), "owner", dossierActor{Kind: dossierActorUser}, createDraftInput{Codename: "群聊主持", Brief: "建群", Goal: "# 目标\n讨论"})
	if err != nil {
		t.Fatal(err)
	}
	empty := ""
	active, changed, err := a.tasks.TransitionTask(t.Context(), "owner", head.ID, TaskTransition{From: []string{actionStateDraft}, To: actionStateActive,
		ExpectedMain: &empty, NextMain: ptrStr("s-host"), At: time.Now().Add(-time.Hour)})
	if err != nil || !changed {
		t.Fatalf("draft to active: %v changed=%v", err, changed)
	}
	a.cacheTask(active)
	sessionMutationOK(a.sessions.SetTask("s-host", head.ID, taskRoleMain))
	groupArgs := func(key string, members map[string]any) map[string]any {
		return map[string]any{"name": "主持建群", "topic": "讨论", "idempotencyKey": key, "members": members}
	}
	both := map[string]any{"new": []map[string]any{{"machineId": "m1", "agent": "codex"}}, "pick": []string{"s-attended"}}
	groupCount := func() int {
		t.Helper()
		rows, err := a.groups.store.list(t.Context(), "owner", "", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	pendingDecision := func(sid, key string) actionApproval {
		t.Helper()
		response := call(sid, "kite_group_create", groupArgs(key, both))
		var out struct{ Status, DecisionID, Hint string }
		if response.Status != wire.ActionToolStatusOK || json.Unmarshal(response.Data, &out) != nil ||
			out.Status != "user_decision_required" || !strings.HasPrefix(out.DecisionID, "ap_") || out.Hint == "" {
			t.Fatalf("%s group create: %+v", sid, response)
		}
		approval, found := a.approvalOf(out.DecisionID)
		if !found || groupCount() != 0 {
			t.Fatalf("%s group create left approval %v and %d groups", sid, found, groupCount())
		}
		return approval
	}
	// A plain conversation's card follows the conversation's own action, never the host's.
	approval := pendingDecision("s-attended", "plain")
	if plain, _ := a.sessions.Get("s-attended"); approval.TaskID != plain.TaskID || approval.TaskID == head.ID {
		t.Fatalf("plain conversation's card = %+v, conversation action %q", approval, plain.TaskID)
	}
	if approval := pendingDecision("s-host", "host"); approval.TaskID != head.ID || approval.Payload.Host != "s-host" {
		t.Fatalf("main conversation's card = %+v", approval)
	}
	if err := a.actionGrants.insert(t.Context(), actionDispatchGrant{ID: "ag_group_host", TaskID: head.ID, Owner: "owner", GrantedBy: "owner", Via: "test", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	pendingDecision("s-host", "host-granted")
	if confirm := call("s-host", "kite_group_create", map[string]any{"confirmationToken": "self-confirmed"}); confirm.ErrorCode != "confirmation_moved" {
		t.Fatalf("main conversation confirmed its own request: %+v", confirm)
	}
	for _, tc := range []struct {
		members map[string]any
		code    string
	}{
		{map[string]any{"new": []map[string]any{{"machineId": "m1", "agent": "codex", "tier": "no-such-tier"}}, "pick": []string{"s-attended"}}, "tier_not_found"},
		{map[string]any{"new": []map[string]any{{"machineId": "m1", "agent": "codex"}}}, "group_members_too_few"},
	} {
		if response := call("s-host", "kite_group_create", groupArgs("host-"+tc.code, tc.members)); response.ErrorCode != tc.code || strings.Contains(string(response.Data), "decisionId") {
			t.Fatalf("invalid request %s: %+v", tc.code, response)
		}
	}
	sections := map[string]string{}
	var daemonCatalog struct{ Tools []sessiontools.Tool }
	raw, err := contracts.Snapshots.ReadFile("mcp-tools-daemon.json")
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, json.Unmarshal(raw, &daemonCatalog))
	skillSections := map[string]string{"criticalRules": strings.Join(sessiontools.KiteSkill().CriticalRules, "\n")}
	for _, section := range sessiontools.KiteSkill().Sections {
		sections[section.ID] = section.Body
		if section.ID != "team-edition" && section.ID != "team-edition-install" {
			skillSections[section.ID] = section.Title + "\n" + section.Body
		}
	}
	t.Run("skill tools per entry", func(t *testing.T) {
		mcpCheck.NotEmpty(t, skillSections["mcp-services"])
		mcpCheck.NotEmpty(t, skillSections["automation"])
		app, router, _ := setupMCP(t)
		token := seedManagementCredential(t, app, agentCredential{ID: "ac_fixture_skill", Owner: "user-alice", Scopes: agentScopes})
		names := func(tools []sessiontools.Tool) map[string]bool {
			out := map[string]bool{}
			for _, tool := range tools {
				out[tool.Name] = true
			}
			return out
		}
		entries := map[relaytest.SkillEntry]map[string]bool{"conversation": names(daemonCatalog.Tools)}
		const attachmentSection = "attachments"
		attachmentArgs := map[string]any{"section": attachmentSection}
		checkAttachment := func(entry relaytest.SkillEntry, skill sessiontools.ProductSkill, want string, available map[string]bool) {
			mcpCheck.Equal(t, []sessiontools.SkillSection{{ID: attachmentSection, Title: "附件", Body: want}}, skill.Sections, entry)
			relaytest.CheckSkillToolsPerEntry(t, map[string]string{attachmentSection: skill.Sections[0].Title + "\n" + skill.Sections[0].Body},
				map[relaytest.SkillEntry]map[string]bool{entry: available}, nil, nil, nil)
		}
		local := call("s-attended", sessiontools.GetSkill, attachmentArgs)
		var skill sessiontools.ProductSkill
		mcpCheck.True(t, local.Status == wire.ActionToolStatusOK && json.Unmarshal(local.Data, &skill) == nil, local)
		checkAttachment("conversation", skill, sections[attachmentSection], entries["conversation"])
		hostArgs := map[string]any{"section": "host"}
		localHost := call("s-attended", sessiontools.GetSkill, hostArgs)
		mcpCheck.True(t, localHost.Status == wire.ActionToolStatusOK && strings.Contains(string(localHost.Data), "kite_diagnose_daemon"), localHost)

		team, teamRouter := newEnrollApp()
		team.caps.TeamPolicy = true
		for entry, client := range map[relaytest.SkillEntry]relaytest.Client{"user": relaytestHTTP(teamRouter, "alice"), "agent": relaytestHTTP(router, token)} {
			mcpCheck.True(t, client.Tool(t, sessiontools.GetSkill, attachmentArgs, &skill), entry)
			tools, _ := relaytest.ListMCPTools(t, client, func(*http.Request) {})
			checkAttachment(entry, skill, agenttext.T(agenttext.ZH, "runtime.skill.attachments_http", nil), names(tools))
			mcpCheck.True(t, client.Tool(t, sessiontools.GetSkill, hostArgs, &skill), entry)
			mcpCheck.True(t, len(skill.Sections) == 1 && !strings.Contains(skill.Sections[0].Body, "kite_diagnose_daemon"), entry)
		}
		delete(skillSections, attachmentSection)
		for entry, bearer := range map[relaytest.SkillEntry]string{"user": "alice", "agent": token} {
			tools, _ := relaytest.ListMCPTools(t, router, func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+bearer) })
			entries[entry] = names(tools)
			for _, tool := range sessiontools.BotTools() {
				mcpCheck.True(t, entries[entry][tool.Name], entry, "omits", tool.Name)
			}
			mcpCheck.ElementsMatch(t, []string{"kite_get_mcp_binding_link", "kite_get_mcp_limits", "kite_preview_mcp_limits_change"},
				relaytest.SkillToolEntryExceptions[entry]["mcp-services"])
		}
		relaytest.CheckSkillToolsPerEntry(t, skillSections, entries, relaytest.SkillSectionGaps, relaytest.SkillSectionsAtV0433, nil)
		// C23
		record := &skillGapErrors{TB: t}
		relaytest.CheckToolDescriptionsPerEntry(record,
			map[relaytest.SkillEntry][]sessiontools.Tool{"conversation": {{Name: "kite_fixture_read", Description: "Use kite_fixture_missing or kite_fixture_available."}}},
			map[relaytest.SkillEntry]map[string]bool{"conversation": {"kite_fixture_available": true}},
			map[relaytest.SkillEntry]map[string][]string{"conversation": {"kite_fixture_read": {"kite_fixture_available"}}})
		mcpCheck.ElementsMatch(t, []string{
			"conversation: kite_fixture_read description names unavailable tool kite_fixture_missing",
			"conversation: kite_fixture_read description names available tool kite_fixture_available; remove its exception",
		}, record.messages)
		for _, tc := range []struct{ section, reason string }{{"mcp-services", "remove its gap"}, {"new-skill-section", "cannot declare an entry gap"}} {
			t.Run(tc.reason, func(t *testing.T) {
				record := &skillGapErrors{TB: t}
				relaytest.CheckSkillToolsPerEntry(record, map[string]string{tc.section: "kite_fixture_read"},
					map[relaytest.SkillEntry]map[string]bool{"conversation": {"kite_fixture_read": true}},
					map[string][]relaytest.SkillEntry{tc.section: {"conversation"}}, relaytest.SkillSectionsAtV0433, nil)
				mcpCheck.Contains(t, strings.Join(record.messages, "\n"), tc.reason)
			})
		}
	})
	for _, check := range []struct{ id, text string }{
		{"machine-update", "lastDownload"}, {"machine-update", "未上报"},
		{"agent-install", "download"}, {"agent-install", "未上报"}, {"agent-install", "kite_list_agent_installs"},
		{"ops", "kite_get_ops_call"}, {"ops", "healthCode"}, {"ops", "先读后写"}, {"ops", "credential_unusable"},
	} {
		if !strings.Contains(sections[check.id], check.text) {
			t.Fatalf("skill %s missing %s", check.id, check.text)
		}
	}
}

type skillGapErrors struct {
	testing.TB
	messages []string
}

func (r *skillGapErrors) Errorf(format string, args ...any) {
	r.messages = append(r.messages, fmt.Sprintf(format, args...))
}
