package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// TestLocalSessionCapsGateTools 守 relay 的 canEnrollMachines：对话本地 MCP 只在
// 「有人在看的交互会话」里列出 start_machine_enrollment / get_machine_enrollment，调用原样转给 relay；
// identity 说不行时两件都不列，直接调用回「这个对话不能用」且不转给 relay。
type teamSurfaceDelegate struct{ *mockDelegate }

func (teamSurfaceDelegate) TeamSurfaceEnabled() bool { return true }

type serviceProfileDelegate struct {
	*mockDelegate
	calls, guides    int
	failList         atomic.Bool
	lists            atomic.Int32
	limitsManageable bool
	hubAddon         bool
	withdraw         atomic.Bool
}

func (*serviceProfileDelegate) MCPServicesOffered() bool { return true }

func (d *serviceProfileDelegate) ActionCall(_ context.Context, sid, method string, raw json.RawMessage) (wire.ActionToolResponse, error) {
	switch method {
	case wire.MethodMCPServicesList:
		d.lists.Add(1)
		if d.failList.Swap(false) {
			return wire.ActionToolResponse{Status: wire.ActionToolStatusDenied}, nil
		}
		tools := []wire.MCPServiceTool{
			{Name: "reports__read", Service: "reports", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true},
		}
		if sid == "s-interactive" || sid == "s-orchestrator" {
			tools = append(tools, wire.MCPServiceTool{Name: "reports__write", Service: "reports", InputSchema: json.RawMessage(`{"type":"object"}`)})
		}
		listing := wire.MCPServicesList{Rev: "one", Omitted: 1, LimitsManageable: d.limitsManageable, Tools: tools, Skills: []wire.MCPSkillIndex{{Name: "report-guide", Summary: "Guide"}}}
		if d.limitsManageable {
			listing.Rev = "limits"
		}
		if d.hubAddon {
			listing.AddonToolsComplete = true
			listing.AddonTools = []string{"robin_list_projects"}
			listing.Tools = append(listing.Tools, wire.MCPServiceTool{Name: "robin_list_projects", Plugin: "robin", InputSchema: json.RawMessage(`{"type":"object"}`)})
		}
		if d.withdraw.Load() {
			listing.Rev, listing.Tools = "withdrawn", listing.Tools[1:]
		}
		list, _ := json.Marshal(listing)
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: list}, nil
	case wire.MethodMCPServicesCall:
		d.calls++
		var call wire.MCPServicesCall
		_ = json.Unmarshal(raw, &call)
		if d.withdraw.Load() && call.Name == "reports__read" {
			return wire.ActionToolResponse{Status: wire.ActionToolStatusDenied, Message: "mcp_tool_not_found"}, nil
		}
		if sid != "s-interactive" && sid != "s-orchestrator" && call.Name == "reports__write" {
			return wire.ActionToolResponse{Status: wire.ActionToolStatusDenied, ErrorCode: "mcp_attended_required", Message: "mcp_attended_required",
				Detail: json.RawMessage(`{"code":"mcp_attended_required"}`)}, nil
		}
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"content":[{"type":"text","text":"service reply"}]}`)}, nil
	case sessiontools.ReadSkill:
		d.guides++
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"name":"report-guide"}`)}, nil
	default:
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{}`)}, nil
	}
}

func TestServiceToolsFollowSessionProfile(t *testing.T) {
	d := &serviceProfileDelegate{mockDelegate: &mockDelegate{}}
	server := newMCPServer(d, nil)
	call := func(ctx context.Context, name string, args any) string {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args}})
		if err != nil {
			t.Fatal(err)
		}
		reply, _ := server.handleMessage(ctx, raw)
		return string(reply)
	}
	cases := []struct {
		sid, profile string
		read, write  bool
	}{
		{"s-interactive", "", true, true},
		{"s-unattended", "", true, false},
		{"s-orchestrator", "", true, true},
		{"s-action-worker", "", true, false},
		{"s-worker", wire.ToolProfileWorker, true, false},
		{"s-lead", wire.ToolProfileLead, false, false},
		{"s-memory", wire.ToolProfileMemory, false, false},
	}
	verifyProfiles := func(t *testing.T, register func(context.Context, string) context.Context) {
		for _, test := range cases {
			t.Run(test.sid, func(t *testing.T) {
				ctx := register(withMCPToolProfile(withMCPSessionID(t.Context(), test.sid), test.profile), test.sid)
				tools := listedLocalTools(t, server, ctx)
				_, read := tools["reports__read"]
				_, write := tools["reports__write"]
				_, generic := tools[sessiontools.CallMCPTool]
				_, guide := tools[sessiontools.ReadSkill]
				_, registry := tools[sessiontools.ListPlugins]
				for _, ops := range sessiontools.OpsTools() {
					_, offered := tools[ops.Name]
					if offered != test.read {
						t.Fatalf("%s offered=%v for %s", ops.Name, offered, test.sid)
					}
				}
				if read != test.read || write != test.write || generic != test.read || guide != test.read || registry != test.read {
					t.Fatalf("unexpected tools for %s", test.sid)
				}
				for name := range tools {
					if mcpServiceToolPattern.MatchString(name) && len("mcp__lumenlan__"+name) > 64 {
						t.Fatalf("tool name too long: %s", name)
					}
				}
				direct := call(ctx, "reports__write", map[string]any{})
				viaGeneric := call(ctx, sessiontools.CallMCPTool, map[string]any{"name": "reports__write", "arguments": map[string]any{}})
				want := "mcp_attended_required"
				if !test.read {
					want = "mcp_tool_not_found"
				}
				if test.write {
					want = "service reply"
				}
				if !strings.Contains(direct, want) || !strings.Contains(viaGeneric, want) {
					t.Fatalf("want %s, direct %s, generic %s", want, direct, viaGeneric)
				}
			})
		}
	}
	t.Run("deployment administrator tools", func(t *testing.T) {
		ctx := withMCPSessionID(t.Context(), "s-interactive")
		for _, manageable := range []bool{false, true} {
			d.limitsManageable = manageable
			server.mcpServices.invalidate()
			normal := listedLocalTools(t, server, ctx)
			worker := listedLocalTools(t, server, withMCPToolProfile(ctx, wire.ToolProfileWorker))
			for _, name := range []string{sessiontools.GetMCPLimits, sessiontools.PreviewMCPLimitsChange} {
				if _, exists := normal[name]; exists != manageable {
					t.Fatalf("%s visibility = %v for limitsManageable=%v", name, exists, manageable)
				}
				if _, exists := worker[name]; exists {
					t.Fatalf("worker sees %s", name)
				}
			}
		}
		d.limitsManageable = false
		server.mcpServices.invalidate()
	})
	verifyProfiles(t, func(ctx context.Context, _ string) context.Context { return ctx })
	ctx := withMCPSessionID(t.Context(), "s-interactive")
	server.mcpServices.mu.Lock()
	entry := server.mcpServices.cache["s-interactive"]
	entry.expires = time.Now().Add(-time.Second)
	server.mcpServices.cache["s-interactive"] = entry
	server.mcpServices.mu.Unlock()
	before := d.calls
	if got := call(ctx, "reports__read", map[string]any{}); !strings.Contains(got, "service reply") || d.calls != before+1 {
		t.Fatalf("expired catalog prevented direct invocation: %s", got)
	}
	installEgressGuard(t, "s-interactive")
	before = d.calls
	got := call(ctx, "reports__read", map[string]any{"text": egressValue})
	if d.calls != before || !strings.Contains(got, secretArgsRejected) {
		t.Fatalf("session secret reached delegate: %s", got)
	}

	t.Run("ecosystem hub coexists", func(t *testing.T) {
		link := &RelayLink{}
		server.mcpServices = &link.mcpServices
		reread := server.prefetchRemoteCatalog
		link.mcpServices.reread.Store(&reread)
		d.hubAddon = true
		plugin := &stubSessionHubPlugin{}
		server.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{plugin})
		register := func(ctx context.Context, id string) context.Context {
			identity, _, err := server.identities.issue(id, false)
			if err != nil {
				t.Fatal(err)
			}
			ctx = withMCPIdentity(ctx, identity)
			t.Cleanup(server.plugins.registerSessionHub(ctx, id, &wire.AppMCPAccess{
				Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://example.invalid/mcp"},
			}, nil, "codex"))
			return ctx
		}
		verifyProfiles(t, register)
		ctx := register(withMCPSessionID(t.Context(), "s-interactive"), "s-interactive")
		hub, _ := plugin.SessionHub("s-interactive")
		stub := hub.(*stubSessionHub)

		server.mcpServices.mu.Lock()
		expired := server.mcpServices.cache["s-interactive"]
		expired.expires = time.Time{}
		server.mcpServices.cache["s-interactive"] = expired
		server.mcpServices.mu.Unlock()
		snapshot := server.withVisibleCatalog(ctx)
		if addonNames, ok := (hubLocal{server}).AddonToolNames(snapshot); !ok || !addonNames["robin_list_projects"] {
			t.Fatal("expired addon catalog was not available for hub deduplication")
		}
		if local, _ := json.Marshal(hubLocal{server}.Tools(ctx)); strings.Contains(string(local), "robin_list_projects") {
			t.Fatalf("expired addon tool leaked into the hub local tools: %s", local)
		}
		listReply, _ := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		var listed struct {
			Result struct{ Tools []struct{ Name string } }
		}
		if err := json.Unmarshal(listReply, &listed); err != nil {
			t.Fatal(err)
		}
		names := make(map[string]bool)
		for _, tool := range listed.Result.Tools {
			if names[tool.Name] {
				t.Fatalf("duplicate tool %s", tool.Name)
			}
			names[tool.Name] = true
			if mcpServiceToolPattern.MatchString(tool.Name) && daemonext.IsHubProductName(tool.Name) {
				t.Fatalf("third-party tool classified as ecosystem tool: %s", tool.Name)
			}
		}
		if !names["robin_list_projects"] || !names["reports__read"] || names["xx__yy"] ||
			daemonext.IsHubProductName("robin__x") || mcpServiceToolPattern.MatchString("robin_list_projects") {
			t.Fatalf("unexpected merged catalog: %s", listReply)
		}

		before = d.calls
		direct := call(ctx, "reports__write", map[string]any{})
		if d.calls != before+1 || stub.calls != 0 || !strings.Contains(direct, "service reply") {
			t.Fatalf("direct call did not route to relay: %s", direct)
		}
		via := call(ctx, "call_tool", map[string]any{"name": "reports__write", "arguments": map[string]any{}})
		if d.calls != before+2 || stub.calls != 1 || !strings.Contains(via, "service reply") {
			t.Fatalf("call_tool did not route to relay: %s", via)
		}
		via = call(ctx, "call_tool", map[string]any{"name": "reports__write", "arguments": map[string]any{"text": egressValue}})
		if d.calls != before+2 || !strings.Contains(via, secretArgsRejected) {
			t.Fatalf("call_tool bypassed the secret guard: %s", via)
		}
		guide := call(ctx, "call_tool", map[string]any{"name": sessiontools.ReadSkill, "arguments": map[string]any{"name": "report-guide"}})
		if d.guides != 1 || !strings.Contains(guide, "report-guide") {
			t.Fatalf("skill did not route to relay: %s", guide)
		}

		synctest.Test(t, func(t *testing.T) {
			ctx := withMCPIdentity(withMCPSessionID(t.Context(), "s-interactive"), mcpIdentityFrom(ctx))
			arrived := make(chan struct{}, 8)
			defer link.mcpServices.addEmitter("s-interactive", func() { arrived <- struct{}{} })()
			link.mcpServices.retryDelays = []time.Duration{time.Millisecond}
			server.mcpServices.invalidate()
			d.failList.Store(true)
			reads := d.lists.Load()
			warmRemoteCatalog(server, ctx)
			time.Sleep(2 * time.Millisecond) // poll-ok: synctest advances the retry timer
			synctest.Wait()
			if d.lists.Load() != reads+2 || len(arrived) != 0 {
				t.Fatalf("same-revision retry: reads=%d, notifications=%d", d.lists.Load()-reads, len(arrived))
			}
			localTools, _ := json.Marshal(hubLocal{server}.Tools(ctx))
			for _, name := range []string{sessiontools.ReadSkill, sessiontools.ListPlugins, sessiontools.CallMCPTool} {
				if !strings.Contains(string(localTools), name) {
					t.Fatalf("guide %s missing after catalog failure: %s", name, localTools)
				}
			}
			if strings.Contains(string(localTools), "reports__") {
				t.Fatalf("third-party tool in hub local catalog: %s", localTools)
			}
			initReply, _ := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))
			if !strings.Contains(string(initReply), "report-guide") || !strings.Contains(string(initReply), "call_tool") {
				t.Fatalf("hub initialize omitted skill index or call_tool guidance: %s", initReply)
			}
			d.withdraw.Store(true)
			frame, _ := wire.NewFrame(wire.TypeMCPServicesChanged, wire.MCPServicesChanged{SessionIDs: []string{"s-interactive"}})
			link.dispatch(frame)
			synctest.Wait()
			if len(arrived) != 1 {
				t.Fatalf("changed services catalog notifications = %d", len(arrived))
			}
			if got := call(ctx, "reports__read", map[string]any{}); !strings.Contains(got, "mcp_tool_not_found") {
				t.Fatalf("relay did not reject withdrawn service tool: %s", got)
			}
		})
	})
}

func TestLocalSessionCapsGateTools(t *testing.T) {
	t.Run("plugin error flag kept", func(t *testing.T) {
		server := newMCPServer(&mockDelegate{actionResp: wire.ActionToolResponse{
			Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{}`),
		}}, nil)
		server.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&stubPluginToolError{}})
		ctx := withMCPSessionID(t.Context(), "s-secret")
		reply, _ := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+sessiontools.RequestSecret+`","arguments":{"name":"fixture","purpose":"fixture","envVar":"FIXTURE_TOKEN"}}}`))
		var envelope struct{ Result toolResult }
		if err := json.Unmarshal(reply, &envelope); err != nil || !envelope.Result.IsError || !strings.Contains(string(reply), "not_offered") {
			t.Fatalf("plugin error flag was lost: %s", reply)
		}
	})
	t.Run("watch tools follow the relay capability", func(t *testing.T) {
		server := newMCPServer(&mockDelegate{}, nil)
		tools := listedLocalTools(t, server, withMCPSessionID(t.Context(), "s-watch"))
		for _, name := range []string{sessiontools.StartWatch, sessiontools.GetWatch, sessiontools.CancelWatch, sessiontools.ResumeWatch, sessiontools.SetTimer, sessiontools.CancelTimer} {
			if tools[name] != nil {
				t.Fatalf("旧 relay 不该列出 %s", name)
			}
		}
		link := &RelayLink{}
		if (&mcpServer{del: link}).watchOffered() {
			t.Fatal("未协商 session.watchlist.v1 时不应提供托管观察")
		}
		link.watchListCap.Store(true)
		if !(&mcpServer{del: link}).watchOffered() {
			t.Fatal("协商 session.watchlist.v1 后应提供托管观察")
		}
	})
	t.Run("session hub follows identity", func(t *testing.T) {
		delegate := &mockDelegate{actionResp: wire.ActionToolResponse{
			Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{}`),
		}}
		server := newMCPServer(delegate, nil)
		server.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&stubSessionHubPlugin{}})
		const id = "s-hub-fixture"
		identity, _, err := server.identities.issue(id, false)
		if err != nil {
			t.Fatal(err)
		}
		ctx := withMCPIdentity(withMCPSessionID(t.Context(), id), identity)
		if tools := listedLocalTools(t, server, ctx); tools[sessiontools.GetSkill] == nil {
			t.Fatal("local skill missing before hub registration")
		}
		if server.sessionHub(ctx) != nil {
			t.Fatal("unregistered session acquired a hub")
		}
		access := &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://example.invalid/mcp"}}
		defer server.plugins.registerSessionHub(ctx, id, access, map[string]string{"LUMENLAN_MCP_TOKEN": "fixture-hub"}, "codex")()
		if server.sessionHub(ctx) == nil || server.sessionHub(withMCPSessionID(t.Context(), id)) != nil {
			t.Fatal("hub was not bound to the issued identity")
		}
		if _, ok := appMCPCredentials.lookup(id, "lumenlan"); ok {
			t.Fatal("hub credential exported through subprocess bridge")
		}
		worker := withMCPToolProfile(ctx, wire.ToolProfileWorker)
		reply, _ := server.handleMessage(worker, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":"kite_run_remote_shell","arguments":{"target":"x","command":"true"}}}}`))
		var envelope struct{ Result toolResult }
		if err := json.Unmarshal(reply, &envelope); err != nil || !envelope.Result.IsError || delegate.gotTarget != "" {
			t.Fatalf("call_tool bypassed the local role gate: %s", reply)
		}
		if _, _, err := server.identities.issue(id, false); err != nil {
			t.Fatal(err)
		}
		if server.sessionHub(ctx) != nil {
			t.Fatal("old identity retained hub access")
		}
	})
	t.Run("team edition", func(t *testing.T) {
		delegate := teamSurfaceDelegate{&mockDelegate{actionResp: wire.ActionToolResponse{
			Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"canEnrollMachines":true}`),
		}}}
		server := newMCPServer(delegate, nil)
		ctx := withMCPSessionID(context.Background(), "s-team-caps")
		for name := range listedLocalTools(t, server, ctx) {
			if sessiontools.IsTeamHiddenTool(name) {
				t.Errorf("team local catalog exposed %s", name)
			}
		}
		for _, name := range []string{sessiontools.GetMachineEnrollment, sessiontools.StartMachineEnrollment} {
			request, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": name, "arguments": map[string]string{"requestId": "er_fixture"}}})
			reply, _ := server.handleMessage(ctx, request)
			if !strings.Contains(string(reply), "unknown_tool") || delegate.gotActionMethod == name {
				t.Fatalf("hidden call %s did not fail closed: %s", name, reply)
			}
		}
	})
	cases := []struct {
		name, identity, tool string
		wantEnroll           bool
		wantInstall          bool
	}{
		{"接入", `{"canEnrollMachines":true}`, sessiontools.GetMachineEnrollment, true, false},
		{"安装", `{"canInstallAgents":true}`, sessiontools.GetMachineEnrollment, false, true},
		{"都没有", `{}`, sessiontools.GetMachineEnrollment, false, false},
		{"读取对话文件", `{}`, sessiontools.ReadConversationFile, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			delegate := &mockDelegate{actionResp: wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(tc.identity)}}
			server := newMCPServer(delegate, nil)
			ctx := withMCPSessionID(context.Background(), "s-caps")
			listed := listedLocalTools(t, server, ctx)
			_, hasStart := listed[sessiontools.StartMachineEnrollment]
			_, hasGet := listed[sessiontools.GetMachineEnrollment]
			_, hasInstall := listed[sessiontools.ListAgentInstalls]
			want(t, hasStart == tc.wantEnroll && hasGet == tc.wantEnroll, "接入两件列出状态不对: start=%v get=%v", hasStart, hasGet)
			want(t, hasInstall == tc.wantInstall, "可安装工具列出状态不对: %v", hasInstall)

			delegate.gotActionMethod = ""
			arguments := map[string]any{"requestId": "er_x"}
			if tc.tool == sessiontools.ReadConversationFile {
				arguments = map[string]any{"sessionId": "s-caps", "path": "/w/file.docx"}
			}
			request, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tc.tool, "arguments": arguments}})
			reply, _ := server.handleMessage(ctx, request)
			var envelope struct {
				Result toolResult `json:"result"`
			}
			want(t, json.Unmarshal(reply, &envelope) == nil, "调用回执解析失败: %s", reply)
			text := ""
			for _, c := range envelope.Result.Content {
				text += c.Text
			}
			if tc.wantEnroll || tc.tool == sessiontools.ReadConversationFile {
				want(t, !envelope.Result.IsError && delegate.gotActionMethod == tc.tool, "为真时调用应转给 relay: %s", reply)
			} else {
				want(t, envelope.Result.IsError && strings.Contains(text, "只有有人在看的交互对话可以使用"), "为假时调用应被拒: %s", reply)
				want(t, delegate.gotActionMethod != tc.tool, "为假时不能转给 relay")
			}
		})
	}
}

type fixtureDaemonPlugin struct{}

func (fixtureDaemonPlugin) Frames() map[wire.Type]daemonext.FrameHandler      { return nil }
func (fixtureDaemonPlugin) LocalTools() []sessiontools.Tool                   { return nil }
func (fixtureDaemonPlugin) Start(context.Context, daemonext.DaemonHost) error { return nil }

type overlayDaemonPlugin struct {
	fixtureDaemonPlugin
	name    string
	overlay sessiontools.TextOverlay
	tools   []sessiontools.Tool
}

func (p overlayDaemonPlugin) Name() string                          { return p.name }
func (p overlayDaemonPlugin) TextOverlay() sessiontools.TextOverlay { return p.overlay }
func (p overlayDaemonPlugin) LocalTools() []sessiontools.Tool       { return p.tools }

func TestDaemonTextOverlayRewritesListedTools(t *testing.T) {
	const description, parameter, instruction = "fixture request description", "fixture multiline parameter", "robin_unavailable: fixture connection instruction"
	overlay, err := sessiontools.NewTextOverlay(map[string]string{
		"eco.secret.request_where":       description,
		"eco.secret.multiline_saved":     parameter,
		"eco.contract.robin_unavailable": instruction,
	})
	if err != nil {
		t.Fatal(err)
	}
	plugin := overlayDaemonPlugin{name: "overlay", overlay: overlay, tools: sessiontools.SecretTools(false)}
	server := newMCPServer(&mockDelegate{}, nil)
	server.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{plugin})
	reply, _ := server.handleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var listed struct {
		Result struct{ Tools []sessiontools.Tool }
	}
	if err := json.Unmarshal(reply, &listed); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range listed.Result.Tools {
		if tool.Name != sessiontools.RequestSecret {
			continue
		}
		found = true
		props := tool.InputSchema["properties"].(map[string]any)
		format := props["valueFormat"].(map[string]any)
		if !strings.Contains(tool.Description, description) || !strings.Contains(format["description"].(string), parameter) {
			t.Fatal("daemon did not overlay the tool description and valueFormat schema")
		}
	}
	if !found {
		t.Fatal("daemon did not list the fixture secret tool")
	}
	reply, _ = server.handleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if !strings.Contains(string(reply), instruction) {
		t.Fatal("daemon did not overlay the connection instructions")
	}
	if _, err := newDaemonPluginSet([]daemonext.DaemonPlugin{plugin, overlayDaemonPlugin{name: "second"}}); err == nil ||
		!strings.Contains(err.Error(), "second text overlay") {
		t.Fatalf("expected duplicate overlay rejection, got %v", err)
	}
}

func TestLocalSkillEnumFollowsRelay(t *testing.T) {
	link := &RelayLink{cfg: &Config{}, log: zap.NewNop(), sup: &ProcSupervisor{}, remote: newRemoteInitiator(), workspacePolicyRequired: true}
	server := newMCPServer(link, link.log)
	if !slices.Contains(link.caps(), wire.CapMenuApprovalV1) {
		t.Fatal("daemon did not declare approval marks")
	}
	for _, caps := range [][]string{{wire.CapMenuApprovalV1}, nil, {wire.CapTeamSurfaceV1}} {
		want := []string{"x-one", "x-two"}
		ack, err := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, Caps: caps, SkillSections: want})
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(ack)
		if link.sup.menuApprovalAck.Load() != wire.HasCap(caps, wire.CapMenuApprovalV1) {
			t.Fatalf("caps %v: approval marks acknowledged = %v", caps, link.sup.menuApprovalAck.Load())
		}
		reply, _ := server.handleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		var listed struct {
			Result struct {
				Tools []struct {
					Name        string
					InputSchema struct {
						Properties map[string]struct{ Enum []string }
					}
				}
			}
		}
		// Local MCP lists the negotiated enum with or without the team capability.
		if err := json.Unmarshal(reply, &listed); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range listed.Result.Tools {
			if tool.Name == sessiontools.GetSkill {
				got = tool.InputSchema.Properties["section"].Enum
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("caps %v: Skill sections = %v, want %v", caps, got, want)
		}
	}
}

type stubPluginToolError struct{ fixtureDaemonPlugin }

func (*stubPluginToolError) Name() string { return "tool-error-fixture" }
func (*stubPluginToolError) CallLocalTool(_ daemonext.LocalMCP, _ context.Context, name string, _ json.RawMessage) (daemonext.ToolText, bool) {
	return daemonext.ToolText{Text: "not_offered", IsError: true}, name == sessiontools.RequestSecret
}

type stubSessionHubPlugin struct {
	fixtureDaemonPlugin
	hubs sync.Map
}

func (*stubSessionHubPlugin) Name() string { return "session-hub-fixture" }

func (p *stubSessionHubPlugin) RegisterSessionHub(_ context.Context, id string, _ *wire.AppMCPAccess, _ map[string]string, _ string) func() {
	hub := &stubSessionHub{}
	p.hubs.Store(id, hub)
	return func() { p.hubs.CompareAndDelete(id, hub) }
}

func (p *stubSessionHubPlugin) SessionHub(id string) (daemonext.SessionToolHub, bool) {
	value, _ := p.hubs.Load(id)
	hub, ok := value.(*stubSessionHub)
	return hub, ok
}

type stubSessionHub struct {
	calls int
}

func (*stubSessionHub) InitializeMeta() map[string]any { return nil }

func (*stubSessionHub) Instructions(context.Context, daemonext.HubLocal, string) string { return "" }

func (*stubSessionHub) ToolsList(ctx context.Context, local daemonext.HubLocal) []json.RawMessage {
	return append(local.Tools(ctx),
		json.RawMessage(`{"name":"robin_list_projects","inputSchema":{"type":"object"}}`),
		json.RawMessage(`{"name":"xx__yy","inputSchema":{"type":"object"}}`))
}

func (h *stubSessionHub) ToolsCall(ctx context.Context, surface daemonext.HubLocal, _ string, args json.RawMessage) json.RawMessage {
	h.calls++
	var call sessiontools.ToolCallParams
	if json.Unmarshal(args, &call) != nil {
		return nil
	}
	return surface.Call(ctx, call.Name, call.Arguments)
}

type conversationFixtureDelegate struct {
	*mockDelegate
	offered      bool
	lists, calls atomic.Int32
	retryReady   chan struct{}
	catalog      atomic.Value // json.RawMessage
	failList     atomic.Bool
	failNextList atomic.Bool
}

func (d *conversationFixtureDelegate) ConversationToolsOffered() bool { return d.offered }
func (d *conversationFixtureDelegate) ActionCall(ctx context.Context, sid, name string, args json.RawMessage) (wire.ActionToolResponse, error) {
	data := json.RawMessage(`{}`)
	switch name {
	case wire.MethodConversationToolsList:
		if d.lists.Add(1) == 1 || d.failList.Load() || d.failNextList.Swap(false) {
			return wire.ActionToolResponse{Status: wire.ActionToolStatusDenied}, nil
		}
		select {
		case <-d.retryReady:
		case <-ctx.Done():
			return wire.ActionToolResponse{}, ctx.Err()
		}
		data = d.catalog.Load().(json.RawMessage)
	case actionMethodIdentity:
		if sid == "worker" {
			data = json.RawMessage(`{"role":"worker"}`)
		}
	case "kite_team_fixture_read", "kite_list_machines":
		d.calls.Add(1)
		data = args
		if strings.Contains(string(args), "quote-fixture") {
			return wire.ActionToolResponse{
				Status: wire.ActionToolStatusError, ErrorCode: "server_quote_expired", Message: "Obtain a fresh quote.",
				Detail: json.RawMessage(`{"field":"quoteId"}`), Meta: json.RawMessage(`{"idempotency":{"replayed":true}}`),
			}, nil
		}
	}
	return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: data}, nil
}
func TestConversationToolsListedAndForwarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := func(ok bool, message string) {
			t.Helper()
			if !ok {
				t.Fatal(message)
			}
		}
		const remote = "kite_team_fixture_read"
		catalog, err := json.Marshal(wire.ConversationTools{Rev: "fixture", Tools: []json.RawMessage{
			json.RawMessage(`{"name":"kite_team_fixture_read","description":"Relay fixture","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}`),
			json.RawMessage(`{"name":"kite_list_machines","description":"Relay fixture","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}`),
		}})
		assert(err == nil, "encode fixture list")
		d := &conversationFixtureDelegate{mockDelegate: &mockDelegate{listResp: wire.RemoteListResponse{Machines: []wire.RemoteMachineInfo{{MachineID: "m-local-fixture", Hostname: "local-fixture", Online: true}}}}, retryReady: make(chan struct{})}
		d.catalog.Store(json.RawMessage(catalog))
		s := newMCPServer(d, nil)
		s.conversationTools.retryDelays = []time.Duration{0}
		const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		noTools := func(ctx context.Context) {
			reply, _ := s.handleMessage(ctx, []byte(list))
			assert(!strings.Contains(string(reply), remote) && d.lists.Load() == 0, "unexpected conversation tool query")
		}
		noTools(withMCPSessionID(t.Context(), "no-cap"))
		d.offered = true
		for _, profile := range []string{"worker", "lead", "memory"} {
			noTools(withMCPToolProfile(withMCPSessionID(t.Context(), profile), profile))
		}
		noTools(withMCPSessionID(t.Context(), "worker"))
		_, key, err := s.identities.issue("ordinary", false)
		assert(err == nil, "issue local MCP identity")
		client, server := net.Pipe()
		defer client.Close()
		go serveMCPConn(t.Context(), server, s)
		send := func(line string) {
			t.Helper()
			_ = client.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_, err := client.Write([]byte(line))
			assert(err == nil, "write local MCP message")
		}
		receive := func() string {
			line, ok := readMCPReply(t, client)
			assert(ok, "read local MCP reply")
			return line
		}
		send(helloLine("ordinary", key))
		send(list + "\n")
		assert(!strings.Contains(receive(), remote), "first list included a failed catalog")
		close(d.retryReady)
		// 握手不读远端：首次列出之后补读，机群清单与对话工具各到一次、各通知一次。
		for range 2 {
			assert(strings.Contains(receive(), `"method":"notifications/tools/list_changed"`), "missing list notification")
		}
		sendCall := func(name, args string) {
			send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}` + "\n")
		}
		call := func(name, args string) string {
			sendCall(name, args)
			return receive()
		}
		got := call("kite_list_machines", `{}`)
		assert(strings.Contains(got, "local-fixture") && d.calls.Load() == 0, "local tool forwarded: "+got)
		send(list + "\n")
		got = receive()
		assert(strings.Contains(got, remote) && strings.Count(got, `"name":"kite_list_machines"`) == 1 && d.lists.Load() == 2, got)
		got = call(remote, `{"query":"成员"}`)
		assert(strings.Contains(got, "成员") && d.calls.Load() == 1, got)
		time.Sleep(61 * time.Second)
		got = call("kite_list_machines", `{}`)
		assert(strings.Contains(got, "local-fixture") && d.lists.Load() == 2 && d.calls.Load() == 1, "expired catalog affected local tool: "+got)
		got = call(remote, `{"query":"过期后调用"}`)
		assert(strings.Contains(got, "过期后调用") && d.lists.Load() == 3 && d.calls.Load() == 2, "expired catalog did not refresh and forward: "+got)
		synctest.Wait()
		got = call("kite_team_fixture_unknown", `{}`)
		assert(strings.Contains(got, "未知工具") && d.lists.Load() == 3 && d.calls.Load() == 2, got)

		time.Sleep(61 * time.Second)
		d.failList.Store(true)
		got = call(remote, `{}`)
		assert(strings.Contains(got, `"isError":true`) && strings.Contains(got, "请稍后重试") && !strings.Contains(got, "未知工具") && d.lists.Load() == 4 && d.calls.Load() == 2, got)
		d.failList.Store(false)
		d.catalog.Store(json.RawMessage(`{"rev":"updated","tools":[{"name":"kite_team_fixture_read","description":"Updated relay fixture","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}}]}`))
		sendCall(remote, `{"query":"恢复调用"}`)
		got = receive() + "\n" + receive()
		assert(strings.Contains(got, "恢复调用") && strings.Contains(got, `"method":"notifications/tools/list_changed"`) && d.lists.Load() == 5 && d.calls.Load() == 3, got)
		got = call(remote, `{"query":"quote-fixture"}`)
		for _, want := range []string{`"isError":true`, `"error":"server_quote_expired"`, `"field":"quoteId"`, `"replayed":true`, "Obtain a fresh quote."} {
			assert(strings.Contains(got, want), got)
		}
		for _, tc := range []struct {
			newRev, failFirst bool
			reads, notices    int
		}{{false, false, 1, 0}, {false, true, 2, 0}, {true, false, 1, 1}} {
			time.Sleep(61 * time.Second) // poll-ok: synctest expires both the catalog and fixed fleet facts
			reads := d.lists.Load()
			d.failNextList.Store(tc.failFirst)
			if tc.newRev {
				d.catalog.Store(json.RawMessage(`{"rev":"next","tools":[{"name":"kite_team_fixture_read","inputSchema":{"type":"object"}}]}`))
			}
			send(list + "\n")
			got = receive()
			assert(strings.Contains(got, remote) && strings.Contains(got, `"name":"kite_list_machines"`), "expired catalog lost tools: "+got)
			synctest.Wait()
			assert(d.lists.Load()-reads == int32(tc.reads), "unexpected number of catalog reads")
			for range tc.notices {
				assert(strings.Contains(receive(), `"method":"notifications/tools/list_changed"`), "changed revision notification missing")
			}
			send(list + "\n")
			got = receive()
			assert(strings.Contains(got, remote) && strings.Contains(got, `"name":"kite_list_machines"`), "unexpected directory notification or incomplete list: "+got)
		}

		// 同一身份一条连接先列出，目录在两次列出之间读到，另一条后列出：后列出的那条在自己的列出结果之后收到通知，
		// 不因同身份的另一条已列出而在列出前就收到（列出前的通知客户端不认）。
		_, key3, err := s.identities.issue("ordinary-3", false)
		assert(err == nil, "issue third local MCP identity")
		late, lateEnd := net.Pipe()
		defer late.Close()
		go serveMCPConn(t.Context(), lateEnd, s)
		_, err = late.Write([]byte(helloLine("ordinary-3", key3)))
		assert(err == nil, "write late hello")
		synctest.Wait()
		early, earlyEnd := net.Pipe()
		defer early.Close()
		go serveMCPConn(t.Context(), earlyEnd, s)
		_, err = early.Write([]byte(helloLine("ordinary-3", key3) + list + "\n"))
		assert(err == nil, "write early list")
		got, _ = readMCPReply(t, early)
		assert(strings.Contains(got, `"tools"`) && !strings.Contains(got, remote), "early list: "+got[:min(len(got), 200)])
		got, _ = readMCPReply(t, early) // 先列出的那条列出之后补读目录，读到即通知
		assert(strings.Contains(got, `"method":"notifications/tools/list_changed"`), "catalog was not read between the two lists: "+got)
		synctest.Wait()
		_, err = late.Write([]byte(list + "\n"))
		assert(err == nil, "write late list")
		lateFirst, _ := readMCPReply(t, late)
		lateNotice, _ := readMCPReply(t, late)
		assert(strings.Contains(lateFirst, `"tools"`) && strings.Contains(lateNotice, `"method":"notifications/tools/list_changed"`),
			"the later connection was not notified after its own first list: "+lateFirst[:min(len(lateFirst), 200)]+" | "+lateNotice[:min(len(lateNotice), 200)])

		// 同一身份的两条连接都在首次列出写出之前遇到目录变化：两条连接都要补发通知。
		_, key2, err := s.identities.issue("ordinary-2", false)
		assert(err == nil, "issue second local MCP identity")
		mcpToolsListDelayForTest.Store(int64(time.Minute))
		defer mcpToolsListDelayForTest.Store(0)
		peers := make([]net.Conn, 2)
		for i := range peers {
			peer, end := net.Pipe()
			defer peer.Close()
			go serveMCPConn(t.Context(), end, s)
			_, err := peer.Write([]byte(helloLine("ordinary-2", key2) + list + "\n"))
			assert(err == nil, "write second identity list")
			peers[i] = peer
		}
		synctest.Wait()
		_, err = peers[0].Write([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + remote + `","arguments":{"query":"列出前变化"}}}` + "\n"))
		assert(err == nil, "write call before first list")
		got, _ = readMCPReply(t, peers[0])
		assert(strings.Contains(got, "列出前变化"), got)
		time.Sleep(time.Minute) // poll-ok: synctest fake clock, releases the held first lists
		for _, peer := range peers {
			first, _ := readMCPReply(t, peer)
			notice, _ := readMCPReply(t, peer)
			assert(strings.Contains(first, `"tools"`) && strings.Contains(notice, `"method":"notifications/tools/list_changed"`),
				"a connection missed the change before its first list: "+first+" | "+notice)
		}
	})
	t.Run("directory deadline and connection replacement", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const sid, other = "catalog-fixture", "other-fixture"
			ctx := withMCPSessionID(t.Context(), sid)
			cfg := &Config{MachineID: "fixture"}
			log := zap.NewNop()
			link := &RelayLink{cfg: cfg, ctx: ctx, log: log, remote: newRemoteInitiator(),
				send: make(chan linkItem, 24), tunDone: make(chan struct{}), connectionGen: 1, workspacePolicyRequired: true}
			link.sup = NewProcSupervisor(ctx, cfg, func(wire.Frame) {}, nil, log)
			link.conversationToolsCap.Store(true)
			link.mcpServicesOffered.Store(true)
			link.mcpServices.retryDelays = []time.Duration{time.Second}
			var serviceReads atomic.Int32
			var failOnce atomic.Bool
			s := newMCPServer(link, log)
			startStub := func(send <-chan linkItem, closed <-chan struct{}, revision string) {
				go func() {
					for {
						select {
						case <-closed:
							return
						case frame := <-send:
							switch frame.Type {
							case wire.TypeRemoteListRequest:
								var request wire.RemoteListRequest
								_ = frame.Decode(&request)
								response, _ := wire.NewFrame(wire.TypeRemoteListResponse, wire.RemoteListResponse{ReqID: request.ReqID})
								link.dispatch(response)
							case wire.TypeActionToolRequest:
								var request wire.ActionToolRequest
								_ = frame.Decode(&request)
								go func() {
									data := json.RawMessage(`{}`)
									switch request.Method {
									case wire.MethodConversationToolsList:
										time.Sleep(5 * time.Second)
										data = json.RawMessage(`{"rev":"` + revision + `","tools":[{"name":"kite_team_fixture_read","inputSchema":{"type":"object"}}]}`)
									case wire.MethodMCPServicesList:
										serviceReads.Add(1)
										failed := request.SessionID == sid && failOnce.Swap(false)
										time.Sleep(5 * time.Second)
										if !failed {
											data = json.RawMessage(`{"rev":"` + revision + `","tools":[{"name":"reports__read","inputSchema":{"type":"object"}}]}`)
										}
									}
									response, _ := wire.NewFrame(wire.TypeActionToolResponse, wire.ActionToolResponse{ReqID: request.ReqID, SessionID: request.SessionID, Status: wire.ActionToolStatusOK, Data: data})
									link.dispatch(response)
								}()
							}
						}
					}
				}()
			}
			startStub(link.send, link.tunDone, "old")
			ident, _, err := s.identities.issue(sid, false)
			if err != nil {
				t.Fatal(err)
			}
			ctx = withMCPIdentity(ctx, ident)
			s.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&stubSessionHubPlugin{}})
			defer s.plugins.registerSessionHub(ctx, sid, &wire.AppMCPAccess{
				Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://example.invalid/mcp"},
			}, nil, "codex")()
			notices := make(chan struct{}, 32)
			startEmitter := func() func() { return s.mcpServices.addEmitter(sid, func() { notices <- struct{}{} }) }
			release := startEmitter()
			defer release()
			list := func() string {
				raw, _ := s.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
				return string(raw)
			}
			requireTools := func(stage string) {
				t.Helper()
				if got := list(); !strings.Contains(got, "kite_team_fixture_read") || !strings.Contains(got, "reports__read") {
					t.Fatalf("%s lost a catalog", stage)
				}
			}
			serviceRev := func() string {
				state := s.mcpServices
				state.mu.Lock()
				defer state.mu.Unlock()
				return state.cache[sid].list.Rev
			}
			drain := func() {
				for len(notices) > 0 {
					<-notices
				}
			}
			changed := func(id string) {
				frame, _ := wire.NewFrame(wire.TypeMCPServicesChanged, wire.MCPServicesChanged{SessionIDs: []string{id}})
				link.dispatch(frame)
			}
			ack := func(caps ...string) {
				frame, _ := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, MachineID: "fixture", Caps: caps})
				link.dispatch(frame)
			}
			at := time.Now()
			_ = list()
			if time.Since(at) > 500*time.Millisecond {
				t.Fatal("initial list waited for remote catalogs")
			}
			warmRemoteCatalog(s, ctx)
			requireTools("initial connection")
			link.mcpServices.invalidate()
			inFlight := s.startRemoteCatalog(sid, "")
			result := make(chan error, 1)
			go func() {
				_, err := link.ActionCall(ctx, sid, wire.MethodConversationToolsList, nil)
				result <- err
			}()
			synctest.Wait()
			link.mu.Lock()
			close(link.tunDone)
			link.connectionGen++
			link.tunDone = make(chan struct{})
			link.send = make(chan linkItem, 24)
			link.mu.Unlock()
			link.resetCatalogsForConnection()
			requireTools("before hello.ack")
			for _, done := range inFlight {
				<-done
			}
			if err := <-result; !errors.Is(err, errRelayConnectionReset) || serviceRev() != "old" {
				t.Fatalf("old connection read escaped reset: %v / %q", err, serviceRev())
			}
			startStub(link.send, link.tunDone, "current")
			defer close(link.tunDone)
			failOnce.Store(true)
			ack(wire.CapMCPServicesV1, wire.CapConversationToolsV1)
			synctest.Wait()
			s.prefetchRemoteCatalog(sid)
			time.Sleep(5*time.Second + time.Millisecond) // poll-ok: synctest delivers the failed read
			synctest.Wait()
			drain()
			requireTools("after a failed read")
			if serviceRev() != "old" || failOnce.Load() {
				t.Fatalf("failed read did not preserve the old revision: %q", serviceRev())
			}

			reads := serviceReads.Load()
			changed(sid)
			synctest.Wait()
			requireTools("after a directory change")
			changed(other) // B's change must leave A's in-flight read valid.
			otherCtx := withMCPSessionID(t.Context(), other)
			if _, found := s.visibleServices(otherCtx); found {
				t.Fatal("change for an unread session inserted an empty catalog")
			}
			for _, tool := range s.serviceTools(otherCtx, true) {
				if sessiontools.IsOps(tool.Name) {
					t.Fatalf("unread session listed gated tool %s", tool.Name)
				}
			}
			time.Sleep(5*time.Second + time.Millisecond) // poll-ok: synctest completes both catalog reads
			synctest.Wait()
			if serviceRev() != "current" || serviceReads.Load()-reads != 2 || len(notices) != 1 {
				t.Fatalf("targeted catalog refresh: revision=%q reads=%d notifications=%d", serviceRev(), serviceReads.Load()-reads, len(notices))
			}

			// An older retry wakes after a second change has installed its successor.
			// Hold the automatic reread so the retry marks can be observed independently.
			reread := s.mcpServices.reread.Swap(nil)
			state := s.mcpServices
			state.mu.Lock()
			ver, gen := state.version, state.gens[sid]
			state.mu.Unlock()
			s.retryMCPServices(sid, ver, gen)
			changed(sid)
			state.mu.Lock()
			state.retryDelays = []time.Duration{2 * time.Second}
			gen = state.gens[sid]
			state.mu.Unlock()
			s.retryMCPServices(sid, ver, gen)
			reads = serviceReads.Load()
			time.Sleep(time.Second + time.Millisecond) // poll-ok: the obsolete retry wakes first
			synctest.Wait()
			state.mu.Lock()
			retrying := state.retrying[sid]
			state.mu.Unlock()
			if !retrying || serviceReads.Load() != reads {
				t.Fatal("obsolete retry removed or duplicated its successor")
			}
			state.reread.Store(reread)

			// Same identity reconnects; the release racing a registration runs on the real clock below.
			key, _ := s.hubToolsKey(withMCPHandshake(ctx))
			s.storeHubTools(key, []json.RawMessage{json.RawMessage(`{"name":"old_tool"}`)})
			release()
			s.retryMCPServices(sid, ver, gen+1) // a read that failed before the first connection registers
			defer startEmitter()()
			state.mu.Lock()
			version, currentGen := state.version, state.gens[sid]
			state.mu.Unlock()
			reads = serviceReads.Load()
			s.retryMCPServices(sid, version, currentGen)
			time.Sleep(2*time.Second + time.Millisecond) // poll-ok: the retry after registration wakes
			synctest.Wait()
			if serviceReads.Load() == reads {
				t.Fatal("registration kept the earlier retry mark, so the catalog is never read again")
			}
			if _, _, saved := s.fetchMCPServices(ctx, sid, version, currentGen); !saved {
				t.Error("new connection could not write its services")
			}
			s.hubToolsMu.Lock()
			_, retained := s.hubTools[sid]
			s.hubToolsMu.Unlock()
			reconnected := list()
			if retained || strings.Contains(reconnected, "kite_team_fixture_read") || !strings.Contains(reconnected, "robin_list_projects") {
				t.Fatal("same identity reconnected with the released or incomplete tool surface")
			}
			if serviceRev() != "current" {
				t.Fatal("old release removed the service catalog written by the new connection")
			}
			warmRemoteCatalog(s, ctx)
			requireTools("new connection")
			drain()
			ack()
			synctest.Wait()
			if got := list(); strings.Contains(got, "reports__read") || strings.Contains(got, "kite_team_fixture_read") || len(notices) != 1 {
				t.Fatalf("hello.ack capability withdrawal did not remove both catalogs in one notification: %d", len(notices))
			}
		})
	})

	// A mutex wait is not durable in a bubble, so holding the lock across a read runs on the real clock.
	t.Run("last release while a new connection registers", func(t *testing.T) {
		const sid = "catalog-fixture"
		ctx := withMCPSessionID(t.Context(), sid)
		link := &RelayLink{cfg: &Config{MachineID: "fixture"}, ctx: ctx, log: zap.NewNop(), remote: newRemoteInitiator(),
			send: make(chan linkItem, 24), tunDone: make(chan struct{}), connectionGen: 1, workspacePolicyRequired: true}
		defer close(link.tunDone)
		link.sup = NewProcSupervisor(ctx, link.cfg, func(wire.Frame) {}, nil, link.log)
		link.mcpServicesOffered.Store(true)
		s := newMCPServer(link, link.log)
		go func() {
			for {
				select {
				case <-link.tunDone:
					return
				case frame := <-link.send:
					var request wire.ActionToolRequest
					if frame.Type != wire.TypeActionToolRequest || frame.Decode(&request) != nil {
						continue
					}
					time.Sleep(10 * time.Millisecond)
					response, _ := wire.NewFrame(wire.TypeActionToolResponse, wire.ActionToolResponse{ReqID: request.ReqID, SessionID: request.SessionID, Status: wire.ActionToolStatusOK,
						Data: json.RawMessage(`{"rev":"current","tools":[{"name":"reports__read","inputSchema":{"type":"object"}}]}`)})
					link.dispatch(response)
				}
			}
		}()
		ident, _, _ := s.identities.issue(sid, false)
		ctx = withMCPIdentity(ctx, ident)
		s.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&stubSessionHubPlugin{}})
		defer s.plugins.registerSessionHub(ctx, sid, &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://example.invalid/mcp"}}, nil, "codex")()
		startEmitter := func() func() { return s.mcpServices.addEmitter(sid, func() {}) }
		release := startEmitter()
		key, _ := s.hubToolsKey(withMCPHandshake(ctx))
		s.storeHubTools(key, []json.RawMessage{json.RawMessage(`{"name":"old_tool"}`)})
		// The last release waits for conversation tools without holding the service lock.
		s.conversationTools.mu.Lock()
		released := make(chan struct{})
		go func() { release(); close(released) }()
		time.Sleep(50 * time.Millisecond)
		s.hubToolsMu.Lock()
		_, kept := s.hubTools[sid]
		s.hubToolsMu.Unlock()
		select {
		case <-released:
			t.Error("the last release did not wait for the conversation catalog")
		default:
			if kept {
				t.Error("the last release did not reach the conversation catalog")
			}
		}
		registered := make(chan bool, 1)
		var closeNew func()
		go func() {
			closeNew = startEmitter()
			s.mcpServices.mu.Lock()
			version, gen := s.mcpServices.version, s.mcpServices.gens[sid]
			s.mcpServices.mu.Unlock()
			_, _, saved := s.fetchMCPServices(ctx, sid, version, gen)
			registered <- saved
		}()
		var saved bool
		select {
		case saved = <-registered:
		case <-time.After(3 * time.Second):
			s.conversationTools.mu.Unlock()
			t.Fatal("new connection blocked on the conversation catalog lock")
		}
		s.conversationTools.mu.Unlock()
		defer closeNew()
		if !saved {
			t.Error("new connection could not write services while the old one released")
		}
		select {
		case <-released:
		case <-time.After(3 * time.Second):
			t.Fatal("the last release did not finish once the conversation catalog was free")
		}
		if services, _ := s.visibleServices(withMCPHandshake(ctx)); services.list.Rev != "current" {
			t.Fatal("old release removed the service catalog written by the new connection")
		}
	})

}

// stalledRelayDelegate 是一个先不回话的 relay：open 关闭前每次请求都挂到 ctx 结束，并记下请求数。
type stalledRelayDelegate struct {
	*mockDelegate
	calls     atomic.Int32
	open      chan struct{}
	fleetOpen chan struct{}
}

const stalledRelayMachineName = "fixture-remote-catalog-machine"

func (*stalledRelayDelegate) MCPServicesOffered() bool       { return true }
func (*stalledRelayDelegate) ConversationToolsOffered() bool { return true }
func (d *stalledRelayDelegate) RemoteList(ctx context.Context) (wire.RemoteListResponse, error) {
	d.calls.Add(1)
	select {
	case <-d.fleetOpen:
	case <-ctx.Done():
		return wire.RemoteListResponse{}, ctx.Err()
	}
	return wire.RemoteListResponse{Machines: []wire.RemoteMachineInfo{{MachineID: "m-fmcp", DisplayName: stalledRelayMachineName, Online: true}}}, nil
}
func (d *stalledRelayDelegate) ActionCall(ctx context.Context, _, method string, _ json.RawMessage) (wire.ActionToolResponse, error) {
	d.calls.Add(1)
	select {
	case <-d.open:
	case <-ctx.Done():
		return wire.ActionToolResponse{}, ctx.Err()
	}
	data := map[string]string{wire.MethodMCPServicesList: `{"rev":"one","tools":[{"name":"reports__read","service":"reports","inputSchema":{"type":"object"}}]}`,
		wire.MethodConversationToolsList: `{"rev":"one","tools":[]}`}[method]
	return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(cmp.Or(data, `{}`))}, nil
}

// F-MCP-J1：relay 不回话时，core 与 hub 的 initialize + tools/list 合计不到 1 秒，且一次 relay 请求都不发。
// F-MCP-J2：目录到达后发 list_changed，下一次 tools/list 带上服务工具。
func TestMCPHandshakeNeverWaitsForRelay(t *testing.T) {
	const sid = "s-fmcp"
	for _, hub := range []bool{false, true} {
		d := &stalledRelayDelegate{mockDelegate: &mockDelegate{}, open: make(chan struct{}), fleetOpen: make(chan struct{})}
		s := newMCPServer(d, nil)
		ident, _, _ := s.identities.issue(sid, false)
		ident.markAgentLocale("en")
		ctx := withMCPIdentity(withMCPSessionID(t.Context(), sid), ident)
		if hub {
			s.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&stubSessionHubPlugin{}})
			t.Cleanup(s.plugins.registerSessionHub(ctx, sid, &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://example.invalid/mcp"}}, nil, "codex"))
		}
		list := func() string {
			reply, _ := s.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
			return string(reply)
		}
		at := time.Now()
		_, _ = s.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))
		if first := list(); time.Since(at) >= time.Second || d.calls.Load() != 0 || strings.Contains(first, "reports__read") {
			t.Fatalf("hub=%v: handshake took %v with %d relay requests", hub, time.Since(at), d.calls.Load())
		}
		changed := make(chan struct{}, 8)
		defer s.mcpServices.addEmitter(sid, func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})()
		close(d.open)
		timeout := time.NewTimer(2 * time.Second)
		defer timeout.Stop()
		pending := s.startRemoteCatalog(sid, "")
		if len(pending) < 2 {
			t.Fatalf("hub=%v: expected separate fleet and session catalog reads", hub)
		}
		for _, done := range pending[1:] {
			select {
			case <-done:
			case <-timeout.C:
				t.Fatalf("hub=%v: a session catalog did not refresh", hub)
			}
		}
		// The notification can trail the read it belongs to (a read joined from the
		// handshake, or its retry), so wait for it instead of sampling the channel.
		for notified, deadline := false, time.After(5*time.Second); !notified || !strings.Contains(list(), "reports__read"); {
			select {
			case <-changed:
				notified = true
			case <-deadline:
				t.Fatalf("hub=%v: service refresh did not change tools/list (list_changed seen: %v)", hub, notified)
			}
		}
		for len(changed) > 0 {
			<-changed
		}
		close(d.fleetOpen)
		select {
		case <-changed:
		case <-time.After(2 * time.Second):
			t.Fatalf("hub=%v: no list_changed after the fleet arrived", hub)
		}
		var reply struct {
			Result struct {
				Tools []struct{ Name, Description string }
			}
		}
		if err := json.Unmarshal([]byte(list()), &reply); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(reply.Result.Tools, func(tool struct{ Name, Description string }) bool {
			return tool.Name == "kite_run_remote_shell" && strings.Contains(tool.Description, stalledRelayMachineName)
		}) {
			t.Fatalf("hub=%v: tools/list did not include the refreshed fleet in kite_run_remote_shell", hub)
		}
	}
}
