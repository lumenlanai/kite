package relay

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/namingtest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
)

// tools/list 的命名契约：客户端收到的字节里每个名字都必须是正名。
func TestMCPToolNamesContract(t *testing.T) {
	_, renamed := sessiontools.NormalizeCall("kite_memory_write")
	result := mcpToolErrorResult(renamed)
	detail, ok := result["structuredContent"].(map[string]any)
	if !ok || detail["error"] != sessiontools.ErrToolRenamed || detail["use"] != sessiontools.MemoryWrite || result["isError"] != true {
		t.Fatalf("legacy call lost actionable rename: %+v", result)
	}

	sessionNames := map[string]bool{}
	for _, tool := range newTestApp().userSessionTools() {
		sessionNames[tool.Name] = true
	}
	for _, tool := range sessiontools.ContainerTools() {
		if !sessionNames[tool.Name] {
			t.Errorf("container tool missing from user session: %s", tool.Name)
		}
	}

	// 两个面各自的 tools/list 都只列不重复的正名；这里按名字并集，重复的只留一份。
	seen := map[string]bool{}
	var tools []sessiontools.Tool
	for _, tool := range append(newTestApp().agentMCPTools(agentCredential{Scopes: agentScopes}), newTestApp().userSessionTools()...) {
		if seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		tools = append(tools, tool)
	}
	raw, err := json.Marshal(map[string]any{"tools": tools})
	if err != nil {
		t.Fatal(err)
	}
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
