package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/namingtest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
)

// tools/list 的命名契约：客户端收到的字节里每个名字都必须是正名。
func TestMCPToolNamesContract(t *testing.T) {
	app, router := newEnrollApp()
	caller := agentCredential{ID: "ac_names_fixture", Owner: "user-alice", Scopes: agentScopes}
	token := seedManagementCredential(t, app, caller)
	for _, tc := range []struct{ name, called, text, use string }{
		{"list_sessions", sessiontools.List, "unknown_tool", ""},
		{"no_such_probe", "", "unknown_tool", ""}, {"confirm_storage_cleanup", "", "unknown_tool", ""},
		{"lumenlan.kite.confirm_storage_cleanup", "", "mcp.tool_renamed: use kite_confirm_storage_cleanup", "kite_confirm_storage_cleanup"},
		{"kite_confirm_storage_cleanup", "", "storage_confirm_requires_user", ""},
		{"kite_memory_write", "", "mcp.tool_renamed: use kite_write_memory", sessiontools.MemoryWrite},
		{sessiontools.List, "list_sessions", "", ""},
	} {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": sessiontools.ToolCallParams{Name: tc.name, Arguments: json.RawMessage(`{}`)}})
		want := sessiontools.TextResult(tc.text, tc.text != "")
		if tc.use != "" {
			want.StructuredContent = map[string]any{"error": sessiontools.ErrToolRenamed, "use": tc.use}
		} else if tc.name == "kite_confirm_storage_cleanup" {
			want.StructuredContent = map[string]any{"error": "storage_confirm_requires_user"}
		}
		for _, bearer := range []string{"alice", token} {
			req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(string(body)))
			req.Header.Set("X-Lumenlan-Called-Name", tc.called)
			reply := httptest.NewRecorder()
			relaytestHTTP(router, bearer).ServeHTTP(reply, req)
			var rpc struct{ Result sessiontools.ToolResult }
			mcpCheck.True(t, reply.Code == http.StatusOK && json.Unmarshal(reply.Body.Bytes(), &rpc) == nil, tc.name, reply.Body.String())
			if !want.IsError {
				mcpCheck.True(t, !rpc.Result.IsError && len(rpc.Result.Content) > 0 && !strings.Contains(string(rpc.Result.Meta), "lumenlan/renamedTo"), tc.name)
				continue
			}
			mcpCheck.Equal(t, want, rpc.Result, tc.name)
		}
		_, err := app.agentToolCall(t.Context(), caller, tc.name, json.RawMessage(`{}`))
		mcpCheck.True(t, tc.text == "" && err == nil || tc.text != "" && err != nil && err.Error() == tc.text, "agentToolCall", tc.name, err)
	}

	retired := map[string]string{
		"kite_list_mcp_services":   sessiontools.ListPlugins,
		"kite_list_skills":         sessiontools.ListPlugins,
		"kite_list_ops_catalog":    sessiontools.SearchPlugins,
		"kite_connect_ops_service": sessiontools.InstallPlugin,
	}
	app.audit = NewMemAudit(100)
	rpc := func(bearer, method string, params any) json.RawMessage {
		t.Helper()
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		mcpCheck.NoError(t, err)
		reply := relaytestHTTP(router, bearer).Request(http.MethodPost, "/v1/mcp", json.RawMessage(request))
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		var out struct{ Result json.RawMessage }
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		return out.Result
	}
	for _, bearer := range []string{"alice", token} {
		var catalog struct{ Tools []sessiontools.Tool }
		mcpCheck.NoError(t, json.Unmarshal(rpc(bearer, "tools/list", nil), &catalog))
		for _, tool := range catalog.Tools {
			_, old := retired[tool.Name]
			mcpCheck.False(t, old)
		}
		for name, use := range retired {
			raw := rpc(bearer, "tools/call", sessiontools.ToolCallParams{Name: name, Arguments: json.RawMessage(`{"value":"compat-audit-canary"}`)})
			var result sessiontools.ToolResult
			mcpCheck.NoError(t, json.Unmarshal(raw, &result))
			mcpCheck.True(t, result.IsError)
			mcpCheck.Contains(t, string(raw), `"code":"mcp.tool_renamed"`)
			mcpCheck.Contains(t, string(raw), `"use":"`+use+`"`)
			mcpCheck.Contains(t, string(raw), `"retryable":false`)
		}
	}
	// #3、#31：用户通道、完整凭据、只有 sessions.write 的凭据都列出三件决定工具（等事件的工具已下线）；甲类工具的声明没有确认票分支，预览工具只读。
	writeOnly := seedManagementCredential(t, app, agentCredential{ID: "ac_names_write_only", Owner: "user-alice", Scopes: []string{"sessions.write"}})
	for _, bearer := range []string{"alice", token, writeOnly} {
		var catalog struct{ Tools []sessiontools.Tool }
		mcpCheck.NoError(t, json.Unmarshal(rpc(bearer, "tools/list", nil), &catalog))
		for _, name := range []string{sessiontools.GetDecision, sessiontools.WithdrawDecision, sessiontools.RetryDecision} {
			mcpCheck.True(t, slices.ContainsFunc(catalog.Tools, func(tool sessiontools.Tool) bool { return tool.Name == name }), "decision tool missing", name)
		}
		for _, tool := range catalog.Tools {
			if sessiontools.IsConsentTool(tool.Name) {
				for _, branch := range []string{"required", "oneOf", "anyOf", "x-oneOf"} {
					raw, _ := json.Marshal(tool.InputSchema[branch])
					mcpCheck.True(t, !strings.Contains(string(raw), "confirmationToken"), tool.Name, branch)
				}
			}
			if tool.Name == sessiontools.PreviewMachineRestart || tool.Name == sessiontools.PreviewMachineUpdate {
				raw, _ := json.Marshal(tool.InputSchema)
				mcpCheck.True(t, tool.Annotations != nil && tool.Annotations.ReadOnlyHint, tool.Name)
				mcpCheck.True(t, !strings.Contains(string(raw), "confirmationToken"), tool.Name)
			}
		}
	}
	audit := app.audit.Query(AuditQuery{Kind: "mcp.compat.hit", Limit: 100})
	mcpCheck.Len(t, audit, len(retired))
	for _, item := range audit {
		mcpCheck.JSONEq(t, `{"entry":"session","class":"renamed"}`, item.Detail)
		mcpCheck.NotContains(t, item.Detail, "compat-audit-canary")
	}
	for _, file := range []string{"../../kit/agenttext/catalog/zh.json", "../../kit/agenttext/catalog/en.json",
		"../../mcptools/kite_skill.json", "../../contracts/mcp-tools-daemon.json"} {
		raw, err := os.ReadFile(file)
		mcpCheck.NoError(t, err)
		var values any
		mcpCheck.NoError(t, json.Unmarshal(raw, &values))
		var inspect func(any)
		inspect = func(value any) {
			switch v := value.(type) {
			case string:
				for name := range retired {
					mcpCheck.NotContains(t, v, name)
				}
			case []any:
				for _, item := range v {
					inspect(item)
				}
			case map[string]any:
				for name, item := range v {
					inspect(name)
					inspect(item)
				}
			}
		}
		inspect(values)
	}

	userTools := app.userSessionTools()
	for _, tool := range sessiontools.ContainerTools() {
		mcpCheck.True(t, slices.ContainsFunc(userTools, func(user sessiontools.Tool) bool { return user.Name == tool.Name }), "container tool missing", tool.Name)
	}
	// 核对两张清单的并集。
	seen := map[string]bool{}
	tools := slices.DeleteFunc(append(app.agentMCPTools(caller), userTools...), func(tool sessiontools.Tool) bool {
		duplicate := seen[tool.Name]
		seen[tool.Name] = true
		return duplicate
	})
	raw, err := json.Marshal(map[string]any{"tools": tools})
	mcpCheck.NoError(t, err)
	namingtest.CheckToolNames(t, raw, sessiontools.ServerName, "kite", 150)
	for _, tool := range sessiontools.PluginTools() {
		wantGrant, wantScope := "kite:mcp.read", "machines.read"
		if sessiontools.IsPluginChange(tool.Name) {
			wantGrant, wantScope = "kite:mcp.operate", "sessions.write"
		}
		mcpCheck.True(t, sessiontools.IsMCPManagementSurface(tool.Name), tool.Name)
		mcpCheck.Equal(t, wantGrant, sessiontools.EcosystemOpsScope(tool.Name), tool.Name)
		mcpCheck.Equal(t, wantScope, app.catalog.scope(tool.Name), tool.Name)
	}
	// Reverse check: every tool named by the changed Skill sections is in tools/list or the daemon contract.
	known := map[string]bool{}
	for _, tool := range tools {
		known[tool.Name] = true
	}
	contractRaw, err := os.ReadFile("../../contracts/mcp-tools-daemon.json")
	mcpCheck.NoError(t, err)
	var contract struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	mcpCheck.NoError(t, json.Unmarshal(contractRaw, &contract))
	for _, item := range contract.Tools {
		known[item.Name] = true
	}
	namePattern := regexp.MustCompile(`\bkite_[a-z][a-z0-9_]*\b`)
	for _, section := range sessiontools.KiteSkill().Sections {
		if section.ID != "plugins" && section.ID != "ops" && section.ID != "naming" {
			continue
		}
		for _, name := range namePattern.FindAllString(section.Body, -1) {
			mcpCheck.True(t, known[name], section.ID, name)
		}
	}
}

func TestEditionToolDescriptionNames(t *testing.T) {
	const desktop, team = "kite_list_devices", "kite_team_get_device_settings"
	handle := func(context.Context, ext.ToolCall) (ext.ToolResult, error) { return nil, nil }
	for _, edition := range []string{"cloud", "team", "solo"} {
		plugin := relaytest.MCPPlugin{PluginName: edition + ".contract"}
		switch edition {
		case "cloud":
			plugin.DeclaredTools = []ext.Tool{{Def: sessiontools.Def{Name: desktop}, Handle: handle}}
		case "team":
			plugin.DeclaredTools = []ext.Tool{{Def: sessiontools.Def{Name: team}, Handle: handle}}
		}
		app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
		names := app.descriptionNames()
		if slices.Contains(names, desktop) != (edition == "cloud") || slices.Contains(names, team) != (edition == "team") {
			t.Fatalf("%s tool descriptions include the wrong edition catalog", edition)
		}
	}
}
