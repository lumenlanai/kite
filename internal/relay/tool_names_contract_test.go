package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
		{"no_such_probe", "", "unknown_tool", ""},
		{"confirm_storage_cleanup", "", "unknown_tool", ""},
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
		}
		for _, bearer := range []string{"alice", token} {
			req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(string(body)))
			req.Header.Set("X-Lumenlan-Called-Name", tc.called)
			reply := httptest.NewRecorder()
			relaytestHTTP(router, bearer).ServeHTTP(reply, req)
			var rpc struct{ Result sessiontools.ToolResult }
			mcpCheck.Equal(t, http.StatusOK, reply.Code, tc.name)
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &rpc))
			mcpCheck.False(t, strings.Contains(string(rpc.Result.Meta), "lumenlan/renamedTo"))
			if want.IsError {
				mcpCheck.Equal(t, want, rpc.Result, tc.name)
			} else {
				mcpCheck.True(t, !rpc.Result.IsError && len(rpc.Result.Content) > 0, tc.name)
			}
		}
		_, err := app.agentToolCall(t.Context(), caller, tc.name, json.RawMessage(`{}`))
		if tc.text == "" && err != nil || tc.text != "" && (err == nil || err.Error() != tc.text) {
			t.Errorf("agentToolCall(%s): %v", tc.name, err)
		}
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
