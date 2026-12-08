package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/namingtest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

// tools/list 的命名契约：本地 MCP 各族工具并集，每个名字都必须是正名。
func TestMCPToolNamesContract(t *testing.T) {
	server := newMCPServer(nil, nil)
	tools := append(server.tools(), atMCPTools()...)
	tools = append(tools, server.leadProfileTools()...)
	tools = append(tools, server.workerProfileTools()...)
	tools = append(tools, server.memoryProfileTools()...)
	tools = append(tools, memoryLayerTools()...)
	for _, tool := range sessiontools.AgentTools() {
		tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	for _, tool := range localLoopTools() {
		tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	for _, tool := range append(append(append(append(append(sessiontools.RestartTools(), sessiontools.MachineUpdateTools()...), sessiontools.ReleaseTools()...), sessiontools.AgentInstallTools()...), sessiontools.MachineEnrollTools()...), sessiontools.AdminRunTools()...) {
		tools = append(tools, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	for _, role := range []wire.ActionRole{wire.ActionRoleOrchestrator, wire.ActionRoleWorker} {
		tools = append(tools, actionToolsForRole(role, nil)...)
	}
	seen := map[string]bool{}
	var unique []mcpTool
	for _, tool := range tools {
		if seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		unique = append(unique, tool)
	}
	raw, err := json.Marshal(map[string]any{"tools": unique})
	if err != nil {
		t.Fatal(err)
	}
	namingtest.CheckToolNames(t, raw, sessiontools.ServerName, "kite", 100)
}

// Discovery must be tested through the serialized tools/list response; checking
// source case labels alone misses an advertised tool omitted by dispatch.
func TestEveryListedToolIsDispatched(t *testing.T) {
	delegate := &mockDelegate{actionResp: wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"canRestartMachine":true,"canInstallAgents":true,"canEnrollMachines":true}`)}}
	server := newMCPServer(delegate, nil)
	ctx := withMCPSessionID(context.Background(), "s-registry")
	data, respond := server.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	var listed struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
	}
	if !respond || json.Unmarshal(data, &listed) != nil || len(listed.Result.Tools) == 0 {
		t.Fatalf("no listed tools: %s", data)
	}
	withdrew := false
	installSeen := map[string]bool{}
	adminSeen := map[string]bool{}
	for _, tool := range listed.Result.Tools {
		t.Run(tool.Name, func(t *testing.T) {
			schema := tool.InputSchema // Already canonicalized by the real tools/list serialization.
			args, _ := json.Marshal(argcheck.Example(argcheck.Tool{Name: tool.Name, InputSchema: schema}))
			params, _ := json.Marshal(toolCallParams{Name: tool.Name, Arguments: args})
			req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": json.RawMessage(params)})
			reply, ok := server.handleMessage(ctx, req)
			if !ok || strings.Contains(string(reply), "未知工具") || strings.Contains(string(reply), `"code":-32601`) {
				t.Fatalf("listed tool reached unknown dispatch: %s", reply)
			}
			if method := sessiontools.AgentInstallToolForMethod(tool.Name); method != "" {
				installSeen[method] = true
				if delegate.gotActionMethod != method {
					t.Fatalf("install method not delegated: method=%s reply=%s", delegate.gotActionMethod, reply)
				}
			}
			if method := sessiontools.AdminRunToolForMethod(tool.Name); method != "" {
				adminSeen[method] = true
				if delegate.gotActionMethod != method {
					t.Fatalf("administrator method not delegated: method=%s reply=%s", delegate.gotActionMethod, reply)
				}
			}
			if tool.Name == sessiontools.Canonical(sessiontools.Withdraw) {
				withdrew = true
				if delegate.gotActionMethod != sessiontools.Withdraw {
					t.Fatalf("withdraw not delegated: method=%s reply=%s", delegate.gotActionMethod, reply)
				}
			}
		})
	}
	if !withdrew {
		t.Fatal("withdraw missing from discovery")
	}
	for _, name := range []string{sessiontools.RequestAdminRun, sessiontools.GetAdminRun, sessiontools.CancelAdminRun} {
		if !adminSeen[name] {
			t.Fatalf("administrator tool missing from discovery: %s", name)
		}
	}
	for _, name := range []string{sessiontools.ListAgentInstalls, sessiontools.InstallAgent, sessiontools.GetMachineSettings} {
		if !installSeen[name] {
			t.Fatalf("install tool missing from discovery: %s", name)
		}
	}
}
