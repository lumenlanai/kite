package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 本地 MCP 工具清单快照，用于核对 Skill 与工具注册表。
// 取各角色（有人在看的会话 / 领队 / 执行体）工具集的并集；哪些属内部用途由 scripts/guards/skill-tools-exempt.json 登记。
const mcpToolRegistryPath = "../../contracts/mcp-tools-daemon.json"

type mcpToolRegistryEntry struct {
	Name string `json:"name"`
}

type mcpToolRegistry struct {
	Note  string                 `json:"_说明"`
	Tools []mcpToolRegistryEntry `json:"tools"`
}

func currentMCPToolRegistry() mcpToolRegistry {
	server := newMCPServer(nil, nil)
	seen := map[string]bool{}
	add := func(name string) {
		seen[name] = true
	}
	for _, tool := range append(server.tools(), atMCPTools()...) {
		add(tool.Name)
	}
	for _, tool := range append(sessiontools.GroupTools(), sessiontools.PlanTools()...) {
		add(tool.Name)
	}
	// Profiles also register host probes that do not belong to the default
	// attended surface. The inventory is the union of all actual profiles.
	for _, tool := range sessiontools.BotTools() {
		add(tool.Name)
	}
	for _, tools := range [][]mcpTool{server.leadProfileTools(), server.workerProfileTools(), server.botProfileTools()} {
		for _, tool := range tools {
			add(tool.Name)
		}
	}
	for _, tool := range memoryLayerTools() {
		add(tool.Name)
	}
	for _, tool := range append(sessiontools.AgentTools(), sessiontools.SSHServerTools()...) {
		add(tool.Name)
	}
	for _, tool := range sessiontools.MCPServiceTools() {
		add(tool.Name)
	}
	for _, tool := range append(localLoopTools(), sessiontools.RestartTools()...) {
		add(tool.Name)
	}
	// 发布工具只在 relay 说这个账号接入了发布时才列（toolsListResult），但属于有人在看的会话的工具集。
	for _, tool := range append(sessiontools.AgentInstallTools(), sessiontools.AdminRunTools()...) {
		add(tool.Name)
	}
	for _, tool := range sessiontools.MachineUpdateTools() {
		add(tool.Name)
	}
	// 接入新电脑的两件：relay 认这个对话有人在看时才列，属于有人在看的会话的工具集。
	for _, tool := range sessiontools.MachineEnrollTools() {
		add(tool.Name)
	}
	for _, tool := range sessiontools.ReleaseTools() {
		add(tool.Name)
	}
	for _, role := range []wire.ActionRole{wire.ActionRoleOrchestrator, wire.ActionRoleWorker} {
		for _, tool := range actionToolsForRole(role, nil) {
			add(tool.Name)
		}
	}
	reg := mcpToolRegistry{
		Note: "daemon 本地 MCP 暴露的工具（各角色并集）。由 mcp_tool_registry_snapshot_test.go 生成：" +
			"UPDATE_MCP_TOOLS=1 go test ./apps/kite-daemon -run TestMCPToolRegistrySnapshot。" +
			"公开 Skill 须点名其中面向用户智能体的工具，内部工具登记在 scripts/guards/skill-tools-exempt.json（G-S1）。",
	}
	for name := range seen {
		reg.Tools = append(reg.Tools, mcpToolRegistryEntry{Name: name})
	}
	sort.Slice(reg.Tools, func(i, j int) bool { return reg.Tools[i].Name < reg.Tools[j].Name })
	return reg
}

type registryFixtureDelegate struct {
	*RelayLink
	actions mockDelegate
}

func (d *registryFixtureDelegate) ActionCall(ctx context.Context, session, method string, args json.RawMessage) (wire.ActionToolResponse, error) {
	return d.actions.ActionCall(ctx, session, method, args)
}

func TestMCPToolRegistrySnapshot(t *testing.T) {
	link := &RelayLink{cfg: &Config{}, log: zap.NewNop(), sup: &ProcSupervisor{}, remote: newRemoteInitiator(), workspacePolicyRequired: true}
	server := newMCPServer(link, link.log)
	if !server.relayHidesTool(sessiontools.ListAccountDeletionFailures) {
		t.Fatal("relay-optional tool was offered before hello.ack")
	}
	first, err := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true})
	if err != nil {
		t.Fatal(err)
	}
	link.dispatch(first)
	for _, tc := range []struct{ profile, hide string }{
		{"", sessiontools.ListAccountDeletionFailures},
		{wire.ToolProfileLead, toolListMachines},
	} {
		ctx := withMCPToolProfile(context.Background(), tc.profile)
		listNames := func() []string {
			var names []string
			for _, tool := range server.toolsListResult(ctx)["tools"].([]mcpTool) {
				names = append(names, tool.Name)
			}
			return names
		}
		baseline := listNames()
		if !slices.Contains(baseline, tc.hide) {
			t.Fatalf("profile %q lacks baseline tool %s", tc.profile, tc.hide)
		}
		for _, hidden := range [][]string{{tc.hide}, nil} {
			ack, err := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, UnavailableTools: hidden})
			if err != nil {
				t.Fatal(err)
			}
			link.dispatch(ack)
			want := slices.DeleteFunc(slices.Clone(baseline), func(name string) bool { return slices.Contains(hidden, name) })
			if got := listNames(); !slices.Equal(got, want) {
				t.Fatalf("profile %q, hello.ack unavailableTools=%v: got %v, want %v", tc.profile, hidden, got, want)
			}
		}
	}
	// C25: capability updates hide SSH tools and invalidate discovery only on change.
	t.Run("SSH capability", func(t *testing.T) {
		var names []string
		for _, tool := range sessiontools.SSHServerTools() {
			names = append(names, tool.Name)
		}
		delegate := &registryFixtureDelegate{RelayLink: link}
		server := newMCPServer(delegate, link.log)
		ctx := withMCPSessionID(t.Context(), "ssh-list")
		notices := make(chan struct{}, 4)
		defer link.mcpServices.addEmitter("ssh-list", func() { notices <- struct{}{} })()
		for _, hidden := range [][]string{names, nil} {
			ack, err := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, UnavailableTools: hidden})
			if err != nil {
				t.Fatal(err)
			}
			link.dispatch(ack)
			select {
			case <-notices:
			case <-time.After(time.Second):
				t.Fatal("missing tools/list_changed")
			}
			before := link.mcpServices.changes.Load()
			link.dispatch(ack)
			if link.mcpServices.changes.Load() != before {
				t.Fatal("duplicate hello.ack emitted tools/list_changed")
			}
			list := server.toolsListResult(ctx)["tools"].([]mcpTool)
			for _, name := range names {
				if found := slices.ContainsFunc(list, func(tool mcpTool) bool { return tool.Name == name }); found != (hidden == nil) {
					t.Fatalf("SSH tool %s listed=%v with unavailableTools=%v", name, found, hidden)
				}
			}
			if hidden != nil {
				params, _ := json.Marshal(toolCallParams{Name: sessiontools.ListSSHServers, Arguments: json.RawMessage(`{}`)})
				reply, _ := server.handleCheckedToolsCall(ctx, rpcRequest{ID: json.RawMessage("1"), Params: params})
				if delegate.actions.actionCalls != 0 || !strings.Contains(string(reply), "unknown_tool") {
					t.Fatalf("disabled SSH tool reached ActionCall: %s", reply)
				}
			}
		}
	})
	ack, err := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, Caps: []string{wire.CapGroupsV1, wire.CapBotsV1}})
	if err != nil {
		t.Fatal(err)
	}
	link.dispatch(ack)
	registered := make(map[string]bool)
	for _, tool := range server.toolsListResult(t.Context())["tools"].([]mcpTool) {
		registered[tool.Name] = true
	}
	for _, tool := range append(sessiontools.GroupTools(), sessiontools.PlanTools()...) {
		if !registered[tool.Name] {
			t.Errorf("groups capability did not register %s", tool.Name)
		}
	}
	for _, tool := range sessiontools.BotTools() {
		if !registered[tool.Name] {
			t.Errorf("automations capability did not register %s", tool.Name)
		}
	}
	if registered[sessiontools.BotPost] {
		t.Fatal("automation posting appeared in the ordinary tool catalog")
	}
	botCtx := withMCPToolProfile(t.Context(), wire.ToolProfileBot)
	allowed := make(map[string]bool)
	for _, tool := range server.toolsListResult(botCtx)["tools"].([]mcpTool) {
		allowed[tool.Name] = true
		if !sessiontools.BotToolAllowlist[tool.Name] {
			t.Errorf("unexpected tool on automation profile: %s", tool.Name)
		}
	}
	for _, name := range []string{sessiontools.BotPost, sessiontools.List, sessiontools.ReadConversation, sessiontools.MemorySearch} {
		if !allowed[name] {
			t.Errorf("automation profile is missing %s", name)
		}
	}
	t.Run("review_shots_contract", func(t *testing.T) {
		until := time.Now().Add(time.Hour)
		d := &mockDelegate{askRes: wire.DebugTunnelRequestResult{Status: wire.DebugAskStored, Outcome: wire.DebugAskOutcomeCreated, DecisionID: "vw_shots", DecisionExpiresAt: &until, Delivery: wire.DebugAskDeliveryStored, Shots: &wire.ReviewShotsAccepted{State: "awaiting_open", Items: 1, Planned: 2}}}
		server := newMCPServer(d, nil)
		res := server.callAskToShow(context.Background(), json.RawMessage(`{"port":5173,"shots":{"viewports":["mobile","desktop"],"full_page":false,"wait_for":"#ready"}}`))
		if res.IsError || d.askReq.Shots == nil || d.askReq.Shots.FullPage == nil || *d.askReq.Shots.FullPage || d.askReq.Shots.WaitFor != "#ready" {
			t.Fatalf("shots not forwarded: %+v %+v", res, d.askReq)
		}
		structured := res.StructuredContent.(map[string]any)
		if structured["shots"] == nil {
			t.Fatal("shots acceptance missing")
		}
		for _, viewport := range []string{`[]`, `["mobile","mobile"]`, `["tablet"]`, `["mobile","desktop","mobile"]`} {
			result := server.callAskToShow(context.Background(), json.RawMessage(`{"port":5173,"shots":{"viewports":`+viewport+`}}`))
			if !result.IsError {
				t.Fatalf("accepted invalid viewports %s", viewport)
			}
		}
		for _, wait := range []string{strings.Repeat("x", 201), "bad\nselector"} {
			_, _, ok := wire.CleanReviewShots(&wire.ReviewShotsSpec{Viewports: []string{"mobile"}, WaitFor: wait})
			if ok {
				t.Fatal("accepted invalid selector")
			}
		}
		d.askRes.Shots = nil
		legacy := server.callAskToShow(context.Background(), json.RawMessage(`{"port":5173,"shots":{"viewports":["mobile"]}}`))
		if len(legacy.Content) == 0 || !strings.Contains(legacy.Content[0].Text, "还不支持截图") {
			t.Fatalf("legacy support claim %+v", legacy)
		}
	})

	want, err := json.MarshalIndent(currentMCPToolRegistry(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("UPDATE_MCP_TOOLS") == "1" {
		if err := os.MkdirAll(filepath.Dir(mcpToolRegistryPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mcpToolRegistryPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(mcpToolRegistryPath)
	if err == nil && string(got) == string(want) {
		return
	}
	var previous, current mcpToolRegistry
	if json.Unmarshal(got, &previous) == nil && json.Unmarshal(want, &current) == nil {
		for _, entry := range current.Tools {
			if !slices.Contains(previous.Tools, entry) {
				t.Logf("snapshot missing tool %q", entry.Name)
			}
		}
		for _, entry := range previous.Tools {
			if !slices.Contains(current.Tools, entry) {
				t.Logf("snapshot contains retired tool %q", entry.Name)
			}
		}
	}
	msg := "contracts/mcp-tools-daemon.json 与代码里的工具清单不一致；运行 UPDATE_MCP_TOOLS=1 go test ./apps/kite-daemon -run TestMCPToolRegistrySnapshot 重新生成，并按 G-S1 补 Skill"
	// 快照漂移一律失败。门禁的报告或阻断模式只控制 Skill 对工具的覆盖检查，
	// 快照若过期，覆盖检查就会漏掉新工具。
	t.Fatal(msg)
}
