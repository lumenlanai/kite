package relay

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type conversationFixturePlugin struct {
	relaytest.MCPPlugin
	managementToolPolicy
	hidden bool
}
type managementToolPolicy struct{ singleUserPolicy }

func (managementToolPolicy) Caps() ext.Caps     { return ext.Caps{TeamPolicy: true} }
func (managementToolPolicy) Claims(string) bool { return true }
func (managementToolPolicy) Access(context.Context, ext.ToolRequest) func(string) bool {
	return func(name string) bool { return name != "kite_team_fixture_denied" }
}
func (managementToolPolicy) ToolSchema(tool sessiontools.Tool) sessiontools.Tool {
	if tool.Name == "kite_team_fixture_read" {
		tool.Description = "fixture declaration"
	}
	if tool.Name == "kite_preview_mcp_service_change" {
		props := tool.InputSchema["properties"].(map[string]any)
		props["scope"].(map[string]any)["enum"] = []string{"user", "team", "org"}
		props["op"].(map[string]any)["enum"] = []string{"create", "publish"}
	}
	return tool
}
func (managementToolPolicy) UserSessionTools(_ context.Context, _ ext.ToolRequest, tools []sessiontools.Tool) []sessiontools.Tool {
	return tools
}
func (p *conversationFixturePlugin) TeamToolHidden(name string) bool {
	return p.hidden && name == "kite_team_fixture_read"
}
func (*conversationFixturePlugin) CallTeamMemoryProposal(_ context.Context, _, session string, _ json.RawMessage, via string) (any, error) {
	return gin.H{"sessionId": session, "via": via}, nil
}
func TestConversationToolsFollowPluginDeclaration(t *testing.T) {
	const read, denied, unmarked = "kite_team_fixture_read", "kite_team_fixture_denied", "kite_team_fixture_unmarked"
	var calls []ext.ToolCall
	tool := func(name string, conversation bool) ext.Tool {
		return ext.Tool{Gate: ext.ToolGateMember, Scope: ext.ToolScope{Conversation: conversation},
			Def: sessiontools.Tool{Name: name, InputSchema: map[string]any{"type": "object"}, Annotations: sessiontools.ReadOnly()},
			Handle: func(_ context.Context, call ext.ToolCall) (any, error) {
				calls = append(calls, call)
				return gin.H{"handled": true}, nil
			}}
	}
	proposal := tool(sessiontools.TeamProposeMemory, false)
	proposal.Def.Annotations = sessiontools.Mutating()
	plugin := &conversationFixturePlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "conversation-fixture",
		DeclaredTools: []ext.Tool{tool(read, true), tool(denied, true), tool(unmarked, false), proposal}}}
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
	useTestWebAuthn(app, stubWebAuthn{})
	const machine = "m-conversation-fixture"
	dc := seedOwnedMachine(app, "user-alice", machine, "")
	for _, s := range []wire.SessionStarted{{SessionID: "ordinary", TUI: true}, {SessionID: "worker", ActionRole: wire.ActionRoleWorker}, {SessionID: "shell", Kind: wire.SessionKindShell}} {
		s.MachineID, s.StartedBy, s.Agent = machine, "user-alice", "codex"
		mcpCheck.NoError(t, app.sessions.Start(s))
	}
	call := func(sid, name string) wire.ActionToolResponse {
		return mcpTestCall(t, app, dc, sid, name, gin.H{})
	}
	list := func() []json.RawMessage {
		response := call("ordinary", wire.MethodConversationToolsList)
		var catalog wire.ConversationTools
		mcpCheck.NoError(t, json.Unmarshal(response.Data, &catalog))
		return catalog.Tools
	}
	tools := list()
	mcpCheck.Len(t, tools, 1)
	mcpCheck.Contains(t, string(tools[0]), `"name":"kite_team_fixture_read"`)
	mcpCheck.Contains(t, string(tools[0]), `"description":"fixture declaration"`)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call("ordinary", read).Status)
	mcpCheck.Len(t, calls, 1)
	mcpCheck.Equal(t, []string{"ordinary", "session"}, []string{calls[0].SessionID, calls[0].Credential.Source})
	for _, name := range []string{denied, unmarked} {
		mcpCheck.Equal(t, "unknown_tool", call("ordinary", name).ErrorCode)
	}
	legacy := call("ordinary", sessiontools.TeamProposeMemory)
	mcpCheck.JSONEq(t, `{"sessionId":"ordinary","via":"unattended"}`, string(legacy.Data))
	plugin.hidden = true
	mcpCheck.Len(t, list(), 0)
	mcpCheck.Equal(t, "unknown_tool", call("ordinary", read).ErrorCode)
	for sid, code := range map[string]string{"worker": "session_identity_denied", "shell": "mcp_tool_not_found"} {
		mcpCheck.Equal(t, code, call(sid, wire.MethodConversationToolsList).ErrorCode)
	}
	write, operator, collision := tool(read, true), tool(read, true), tool("kite_list_machines", true)
	write.Def.Annotations, operator.Gate = sessiontools.Mutating(), ext.ToolGateOperator
	for _, bad := range []ext.Tool{write, operator, collision} {
		func() {
			defer func() {
				mcpCheck.True(t, recover() != nil, bad.Def.Name)
			}()
			invalid := &conversationFixturePlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "invalid-conversation", DeclaredTools: []ext.Tool{bad}}}
			NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{invalid}})
		}()
	}
	router := gin.New()
	app.RegisterRoutes(router)
	const legacyMachine = "m-conversation-legacy"
	peer := relaytestHTTP(router, relaytestHTTP(router, "alice").SeedMachine(t, legacyMachine)).Daemon(t)
	peer.Send(t, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: legacyMachine, Version: "v0.43.3"}))
	var ack wire.HelloAck
	mcpCheck.NoError(t, peer.Expect(t, wire.TypeHelloAck).Decode(&ack))
	mcpCheck.False(t, wire.HasCap(ack.Caps, "conversation.tools.v1"))
}
