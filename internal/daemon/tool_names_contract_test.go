package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/daemon/daemontest/assertions"
	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/namingtest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

type namesContractHub struct {
	stubSessionHubPlugin
	stubSessionHub
}

func (h *namesContractHub) SessionHub(string) (daemonext.SessionToolHub, bool) { return h, true }
func (*namesContractHub) Instructions(context.Context, daemonext.HubLocal, string) string {
	return "get_skill"
}

type addonContractHub struct{ namesContractHub }

func (h *addonContractHub) SessionHub(string) (daemonext.SessionToolHub, bool) { return h, true }

func (*addonContractHub) ToolsList(ctx context.Context, local daemonext.HubLocal) []json.RawMessage {
	return append(local.Tools(ctx),
		json.RawMessage(`{"name":"robin_x","inputSchema":{"type":"object"}}`),
		json.RawMessage(`{"name":"robin_sample_read","inputSchema":{"type":"object"}}`))
}

func (h *addonContractHub) ToolsCall(context.Context, daemonext.HubLocal, string, json.RawMessage) json.RawMessage {
	h.calls++
	return json.RawMessage(`{"content":[{"type":"text","text":"hub reply"}]}`)
}

// tools/list 的命名契约：本地 MCP 各族工具并集，每个名字都必须是正名。
func TestMCPToolNamesContract(t *testing.T) {
	raw, err := json.Marshal(currentMCPToolRegistry())
	assertions.Want(t, err == nil, "marshal registry: %v", err)
	namingtest.CheckToolNames(t, raw, sessiontools.ServerName, "kite", 100)

	delegate := &mockDelegate{listResp: wire.RemoteListResponse{Machines: []wire.RemoteMachineInfo{{MachineID: "m1", DisplayName: "list_sessions"}}}}
	local := newMCPServer(&serviceProfileDelegate{mockDelegate: delegate}, nil)
	local.mcpServices.cache = map[string]mcpCachedServices{"s-names": {expires: time.Now().Add(time.Minute), list: wire.MCPServicesList{
		Tools: []wire.MCPServiceTool{{Name: "reports__read", Description: "list_sessions", InputSchema: json.RawMessage(`{"type":"object","properties":{"item":{"description":"list_sessions"}}}`)}},
	}}}
	ctx := withMCPSessionID(t.Context(), "s-names")
	warmRemoteCatalog(local, ctx)
	listed, _ := local.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	original, _ := json.Marshal(local.tools())
	catalog := string(listed)
	assertions.Want(t, strings.Contains(catalog, "@list_sessions（") && strings.Count(catalog, `"description":"list_sessions"`) == 2, "catalog changed machine or service text")
	assertions.Want(t, strings.Contains(catalog, "取自 kite_list_machines") && strings.Contains(catalog, "用 kite_list_machines 先确认目标") &&
		!strings.Contains(catalog, "kite_kite_") && strings.Contains(string(original), "取自 list_machines"), "core descriptions were not qualified in the output")
	bare := regexp.MustCompile(`\b(get_memory_overview|search_memory|write_memory|update_memory|forget_memory|list_machines|run_remote_shell|run_remote_agent)\b|kite_kite_`)
	for _, profile := range []string{"", wire.ToolProfileLead, wire.ToolProfileMemory} {
		text := mcpInstructionsText(t, local.initializeResult(withMCPToolProfile(ctx, profile)))
		assertions.Want(t, strings.Contains(text, "kite_get_memory_overview") && !bare.MatchString(text), "initialize %q uses incorrect tool names", profile)
	}
	local.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&namesContractHub{}})
	identity, _, err := local.identities.issue("s-names", false)
	assertions.Want(t, err == nil, "issue hub identity: %v", err)
	text := mcpInstructionsText(t, local.initializeResult(withMCPIdentity(ctx, identity)))
	assertions.Want(t, strings.TrimSpace(text) == "get_skill", "hub instructions were altered: %s", text)
}

// Discovery must be tested through the serialized tools/list response; checking
// source case labels alone misses an advertised tool omitted by dispatch.
func TestEveryListedToolIsDispatched(t *testing.T) {
	delegate := &mockDelegate{actionResp: wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"canRestartMachine":true,"canInstallAgents":true,"canEnrollMachines":true}`)}}
	server := newMCPServer(delegate, nil)
	ctx := withMCPSessionID(t.Context(), "s-registry")
	warmRemoteCatalog(server, ctx)
	data, respond := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	var listed struct{ Result struct{ Tools []mcpTool } }
	assertions.Want(t, respond && json.Unmarshal(data, &listed) == nil && len(listed.Result.Tools) > 0, "no listed tools: %s", data)
	call := func(name string, args json.RawMessage) ([]byte, bool) {
		params, _ := json.Marshal(toolCallParams{Name: name, Arguments: args})
		raw, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "tools/call", Params: params})
		return server.handleMessage(ctx, raw)
	}
	for _, tc := range []struct{ name, code, use string }{
		{"list_machines", "unknown_tool", ""}, {"no_such_probe", "unknown_tool", ""}, {"confirm_storage_cleanup", "unknown_tool", ""},
		{"kite_confirm_storage_cleanup", "storage_confirm_requires_user", ""}, {toolListMachines, "", ""},
		{"memory_write", sessiontools.ErrToolRenamed, sessiontools.MemoryWrite},
		{"lumenlan.kite.confirm_storage_cleanup", sessiontools.ErrToolRenamed, "kite_confirm_storage_cleanup"},
	} {
		args := json.RawMessage(`{}`)
		before := delegate.listCalls
		raw, _ := call(tc.name, args)
		var rpc struct{ Result toolResult }
		var hub toolResult
		hubRaw := (hubLocal{server}).Call(ctx, tc.name, args)
		assertions.Want(t, json.Unmarshal(raw, &rpc) == nil && json.Unmarshal(hubRaw, &hub) == nil, "%s: %s / %s", tc.name, raw, hubRaw)
		got := rpc.Result
		assertions.Want(t, reflect.DeepEqual(got, hub) && !strings.Contains(string(got.Meta), "lumenlan/renamedTo"), "%s: %s / %s", tc.name, raw, hubRaw)
		if tc.code == "" {
			assertions.Want(t, !got.IsError && len(got.Content) > 0, "%s: %s", tc.name, raw)
			continue
		}
		want := textResult(tc.code, true)
		if tc.use != "" {
			want = textResult((&sessiontools.RenamedToolError{Use: tc.use}).Error(), true)
			want.StructuredContent = map[string]any{"code": tc.code, "use": tc.use}
		}
		assertions.Want(t, reflect.DeepEqual(got, want) && delegate.listCalls == before, "%s: %s", tc.name, raw)
	}
	dispatched := map[string]bool{}
	for _, tool := range listed.Result.Tools {
		args, _ := json.Marshal(argcheck.Example(argcheck.Tool{Name: tool.Name, InputSchema: tool.InputSchema}))
		reply, ok := call(tool.Name, args)
		assertions.Want(t, ok && !strings.Contains(string(reply), "未知工具") && !strings.Contains(string(reply), `"code":-32601`), "listed tool %s reached unknown dispatch: %s", tool.Name, reply)
		if sessiontools.AgentInstallToolForMethod(tool.Name) != "" || sessiontools.AdminRunToolForMethod(tool.Name) != "" || tool.Name == sessiontools.Withdraw {
			dispatched[tool.Name] = true
			assertions.Want(t, delegate.gotActionMethod == tool.Name, "method %s not delegated: %s", tool.Name, reply)
		}
	}
	for _, name := range []string{sessiontools.Withdraw, sessiontools.RequestAdminRun, sessiontools.GetAdminRun, sessiontools.CancelAdminRun,
		sessiontools.ListAgentInstalls, sessiontools.InstallAgent, sessiontools.GetMachineSettings} {
		assertions.Want(t, dispatched[name], "%s missing from discovery", name)
	}
	// list_machines carries the relay's version facts; the payloads are the remote.list wire form.
	const url = "https://github.com/lumenlanai/kite/releases/tag/v0.49.18"
	for name, tc := range map[string]struct{ payload, args, want string }{
		"released core": {`{"machines":[{"machineId":"m1","online":true}],"kite":{"version":"v0.54.9","coreVersion":"v0.49.18","coreReleaseUrl":"` + url + `"}}`,
			`{}`, "云鸢版本：v0.54.9\n开源核心版本：v0.49.18\n发布页：" + url + "\n可委派的机器（1 台）"},
		"unknown core, no machines": {`{"kite":{"version":"v0.54.9","coreVersion":""}}`,
			`{}`, "云鸢版本：v0.54.9\n开源核心版本：查不到\n当前账号名下没有其他可委派的已接入机器。"},
		"purpose matches none": {`{"machines":[{"machineId":"m1","online":true}],"kite":{"version":"v0.54.9","coreVersion":""}}`,
			`{"purpose":"build"}`, "云鸢版本：v0.54.9\n开源核心版本：查不到\n当前账号名下没有其他可委派的已接入机器。"},
		"older relay": {`{}`, `{}`, "当前账号名下没有其他可委派的已接入机器。"},
	} {
		var reply wire.RemoteListResponse
		assertions.Want(t, json.Unmarshal([]byte(tc.payload), &reply) == nil, "%s: decode", name)
		listing := newMCPServer(&mockDelegate{listResp: reply}, nil)
		params, _ := json.Marshal(toolCallParams{Name: toolListMachines, Arguments: json.RawMessage(tc.args)})
		raw, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("3"), Method: "tools/call", Params: params})
		answer, _ := listing.handleMessage(ctx, raw)
		var out struct{ Result toolResult }
		assertions.Want(t, json.Unmarshal(answer, &out) == nil && len(out.Result.Content) == 1, "%s: %s", name, answer)
		assertions.Want(t, strings.HasPrefix(out.Result.Content[0].Text, tc.want), "%s: %q", name, out.Result.Content[0].Text)
	}
	t.Run("C20 worker plugin management", func(t *testing.T) {
		server = newMCPServer(&serviceProfileDelegate{mockDelegate: delegate}, nil)
		ctx = withMCPToolProfile(ctx, wire.ToolProfileWorker)
		warmRemoteCatalog(server, ctx)
		data, _ := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		for _, tool := range sessiontools.PluginTools() {
			assertions.Want(t, strings.Contains(string(data), `"name":"`+tool.Name+`"`), "%s missing for worker", tool.Name)
			reply, _ := call(tool.Name, json.RawMessage(`{}`))
			var response struct{ Result toolResult }
			assertions.Want(t, json.Unmarshal(reply, &response) == nil && !response.Result.IsError &&
				len(response.Result.Content) > 0, "%s denied for worker: %s", tool.Name, reply)
		}
	})
	t.Run("package tools and ecosystem hub", func(t *testing.T) {
		service := &serviceProfileDelegate{mockDelegate: &mockDelegate{}}
		server = newMCPServer(service, nil)
		const (
			session = "s-addon-registry"
			name    = "robin_sample_read"
		)
		hub := &addonContractHub{}
		server.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{hub})
		identity, _, err := server.identities.issue(session, false)
		assertions.Want(t, err == nil, "issue hub identity: %v", err)
		ctx = withMCPIdentity(withMCPSessionID(t.Context(), session), identity)
		warmRemoteCatalog(server, ctx)
		snapshot := mcpCachedServices{
			expires: time.Now().Add(time.Minute),
			addons:  map[string]bool{name: true, "sample_echo": true},
			list: wire.MCPServicesList{
				Rev: "addon", AddonTools: []string{name, "sample_echo"}, AddonToolsComplete: true,
				Tools: []wire.MCPServiceTool{
					{Name: name, Plugin: "robin", InputSchema: json.RawMessage(`{"type":"object"}`)},
					{Name: "sample_echo", Plugin: "sample", InputSchema: json.RawMessage(`{"type":"object"}`)},
				},
			},
		}
		server.mcpServices.mu.Lock()
		server.mcpServices.cache[session] = snapshot
		server.mcpServices.mu.Unlock()
		listed, _ := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		assertions.Want(t, strings.Count(string(listed), `"name":"robin_sample_read"`) == 1 &&
			strings.Contains(string(listed), `"name":"robin_x"`) && strings.Contains(string(listed), `"name":"sample_echo"`),
			"effective tool list: %s", listed)
		local, err := json.Marshal((hubLocal{server}).Tools(ctx))
		assertions.Want(t, err == nil && !strings.Contains(string(local), name), "hub local surface includes package tool: %s", local)

		plugin, _ := call(name, json.RawMessage(`{}`))
		assertions.Want(t, strings.Contains(string(plugin), "service reply") && service.calls == 1 && hub.calls == 0, "plugin dispatch: %s", plugin)
		eco, _ := call("robin_x", json.RawMessage(`{}`))
		assertions.Want(t, strings.Contains(string(eco), "hub reply") && service.calls == 1 && hub.calls == 1, "hub dispatch: %s", eco)
		echo, _ := call("sample_echo", json.RawMessage(`{}`))
		assertions.Want(t, strings.Contains(string(echo), "service reply") && service.calls == 2 && hub.calls == 1, "sample dispatch: %s", echo)
		// Lead and memory sessions list neither plugin nor hub tools, and calling them by name reaches neither.
		for _, profile := range []string{wire.ToolProfileLead, wire.ToolProfileMemory} {
			for _, tool := range []string{"sample_echo", "robin_x"} {
				params, _ := json.Marshal(toolCallParams{Name: tool, Arguments: json.RawMessage(`{}`)})
				raw, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("3"), Method: "tools/call", Params: params})
				denied, _ := server.handleMessage(withMCPToolProfile(ctx, profile), raw)
				assertions.Want(t, strings.Contains(string(denied), `"code":"mcp_tool_not_found"`) && service.calls == 2 && hub.calls == 1, "%s %s: %s", profile, tool, denied)
			}
		}

		installEgressGuard(t, session)
		args, _ := json.Marshal(map[string]string{"value": egressValue})
		blocked, _ := call("sample_echo", args)
		assertions.Want(t, !strings.Contains(string(blocked), "service reply") && service.calls == 2 && hub.calls == 1, "credential call reached a backend")

		snapshot.expires = time.Now().Add(-time.Minute)
		server.mcpServices.mu.Lock()
		server.mcpServices.cache[session] = snapshot
		server.mcpServices.mu.Unlock()
		service.failList.Store(true)
		unavailable, _ := call(name, json.RawMessage(`{}`))
		assertions.Want(t, strings.Contains(string(unavailable), "plugin_unavailable") &&
			strings.Contains(string(unavailable), "retryAfterSec") && service.calls == 2 && hub.calls == 1, "incomplete snapshot: %s", unavailable)
	})
}
