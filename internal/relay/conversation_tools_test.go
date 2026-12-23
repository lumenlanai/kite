package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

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

// expectToolResponse skips the viewer state the relay resends for sid after a
// daemon hello; that resend runs on its own goroutine and can land at any point.
func expectToolResponse(t *testing.T, peer *relaytest.Peer, sid string) wire.Frame {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		frame, err := peer.ReadUntil(deadline)
		var viewers wire.SessionViewers
		if err == nil && frame.Type == wire.TypeSessionViewers && frame.Decode(&viewers) == nil && viewers.SessionID == sid {
			continue
		}
		if err != nil || frame.Type != wire.TypeActionToolResponse {
			t.Fatalf("want frame %s, got %s: %v", wire.TypeActionToolResponse, frame.Type, err)
		}
		return frame
	}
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
	// C23
	const scopeName = "kite_scope_fixture_write"
	scopeWrite := tool(scopeName, true)
	scopeWrite.Gate, scopeWrite.Def.Annotations = ext.ToolGateScope, sessiontools.Mutating()
	scopeWrite.Scope.AgentScope = "remote.exec"
	var failures atomic.Int32
	scopeSuccess := scopeWrite.Handle
	scopeWrite.Handle = func(ctx context.Context, call ext.ToolCall) (any, error) {
		var args map[string]string
		_ = json.Unmarshal(call.Arguments, &args)
		switch args["sample"] {
		case "bare":
			failures.Add(1)
			return nil, errors.New("server_quote_expired")
		case "dotted":
			failures.Add(1)
			return nil, errors.New("team_pov.forbidden")
		case "typed":
			failures.Add(1)
			return nil, ext.NewHintedError("server_quote_expired", "Obtain a fresh quote.")
		case "sentence":
			failures.Add(1)
			return nil, errors.New("The provider declined this request.")
		}
		return scopeSuccess(ctx, call)
	}
	plugin := &conversationFixturePlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "conversation-fixture",
		DeclaredTools: []ext.Tool{tool(read, true), tool(denied, true), tool(unmarked, false), proposal, scopeWrite}}}
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
	useTestWebAuthn(app, stubWebAuthn{})
	const machine = "m-conversation-fixture"
	dc := seedOwnedMachine(app, "user-alice", machine, "")
	for _, s := range []wire.SessionStarted{{SessionID: "ordinary", TUI: true}, {SessionID: "headless"}, {SessionID: "worker", ActionRole: wire.ActionRoleWorker}, {SessionID: "shell", Kind: wire.SessionKindShell}} {
		s.MachineID, s.StartedBy, s.Agent = machine, "user-alice", "codex"
		mcpCheck.NoError(t, app.sessions.Start(s))
	}
	call := func(sid, name string) wire.ActionToolResponse {
		return mcpTestCall(t, app, dc, sid, name, gin.H{})
	}
	list := func(sid string) []json.RawMessage {
		response := call(sid, wire.MethodConversationToolsList)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, response.Status, response.ErrorCode)
		var catalog wire.ConversationTools
		mcpCheck.NoError(t, json.Unmarshal(response.Data, &catalog))
		return catalog.Tools
	}
	tools := list("ordinary")
	mcpCheck.Len(t, tools, 2)
	mcpCheck.Contains(t, string(tools[0]), `"name":"kite_team_fixture_read"`)
	mcpCheck.Contains(t, string(tools[0]), `"description":"fixture declaration"`)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call("ordinary", read).Status)
	mcpCheck.Len(t, calls, 1)
	mcpCheck.Equal(t, []string{"ordinary", "session"}, []string{calls[0].SessionID, calls[0].Credential.Source})
	// C23
	mcpCheck.Contains(t, string(tools[1]), `"name":"`+scopeName+`"`)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, call("ordinary", scopeName).Status)
	mcpCheck.Len(t, calls, 2)
	mcpCheck.Equal(t, []string{"ordinary", "session"}, []string{calls[1].SessionID, calls[1].Credential.Source})
	for _, tool := range list("headless") {
		mcpCheck.NotContains(t, string(tool), scopeName)
	}
	mcpCheck.Equal(t, "attended_session_required", call("headless", scopeName).ErrorCode)
	mcpCheck.Equal(t, "session_identity_denied", call("worker", scopeName).ErrorCode)
	for _, name := range []string{denied, unmarked} {
		mcpCheck.Equal(t, "unknown_tool", call("ordinary", name).ErrorCode)
	}
	legacy := call("ordinary", sessiontools.TeamProposeMemory)
	mcpCheck.JSONEq(t, `{"sessionId":"ordinary","via":"unattended"}`, string(legacy.Data))
	plugin.hidden = true
	mcpCheck.Len(t, list("ordinary"), 1)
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

	// C23
	scopeWrite.Def.InputSchema = map[string]any{"type": "object", "properties": map[string]any{
		"sample": map[string]any{"type": "string"}, "idempotencyKey": map[string]any{"type": "string"},
	}}
	scopePlugin := &relaytest.MCPPlugin{PluginName: "scope-conversation-fixture", DeclaredTools: []ext.Tool{scopeWrite}}
	scopeApp := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{scopePlugin}})
	useTestWebAuthn(scopeApp, stubWebAuthn{})
	scopeRouter := gin.New()
	scopeApp.RegisterRoutes(scopeRouter)
	const scopeMachine = "m-scope-conversation-fixture"
	scopePeer := relaytestHTTP(scopeRouter, relaytestHTTP(scopeRouter, "alice").SeedMachine(t, scopeMachine)).Daemon(t)
	scopePeer.Send(t, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: scopeMachine, Version: "v0.47.9", Caps: []string{wire.CapConversationToolsV1}}))
	var scopeAck wire.HelloAck
	mcpCheck.NoError(t, scopePeer.Expect(t, wire.TypeHelloAck).Decode(&scopeAck))
	mcpCheck.True(t, wire.HasCap(scopeAck.Caps, wire.CapConversationToolsV1))
	mcpCheck.NoError(t, scopeApp.sessions.Start(wire.SessionStarted{
		SessionID: "errors", MachineID: scopeMachine, StartedBy: "user-alice", Agent: "codex", TUI: true,
	}))
	bearer := relaytestHTTP(scopeRouter, "alice").AgentBearer(t, "Plugin errors", "remote.exec")
	external := relaytestHTTP(scopeRouter, bearer)
	for _, sample := range []struct{ name, code, text string }{
		{"bare", "server_quote_expired", "server_quote_expired"},
		{"dotted", "team_pov.forbidden", "team_pov.forbidden"},
		{"typed", "server_quote_expired", "Obtain a fresh quote."},
		{"sentence", "action_failed", "The provider declined this request."},
	} {
		before := failures.Load()
		args := gin.H{"sample": sample.name}
		raw, _ := json.Marshal(args)
		for attempt := 0; attempt < 2; attempt++ {
			scopePeer.Send(t, mustFrame(t, wire.TypeActionToolRequest, wire.ActionToolRequest{
				ReqID: fmt.Sprintf("%s-%d", sample.name, attempt), SessionID: "errors", Method: scopeName, Arguments: raw,
			}))
			var response wire.ActionToolResponse
			mcpCheck.NoError(t, expectToolResponse(t, scopePeer, "errors").Decode(&response))
			mcpCheck.Equal(t, sample.code, response.ErrorCode)
			mcpCheck.Contains(t, response.Message, sample.text)
			mcpCheck.Contains(t, string(response.Meta), fmt.Sprintf("%q:%t", "replayed", attempt != 0))
			reply := external.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": gin.H{"name": scopeName, "arguments": args}})
			mcpCheck.Equal(t, http.StatusOK, reply.Code)
			mcpCheck.Contains(t, reply.Body.String(), fmt.Sprintf("%q:%q", "error", sample.code))
			mcpCheck.Contains(t, reply.Body.String(), sample.text)
		}
		mcpCheck.Equal(t, before+2, failures.Load(), "once per caller, including both replays")
	}
}

func TestSkillSectionEnumFollowsEditionSkill(t *testing.T) {
	plugin := &conversationFixturePlugin{MCPPlugin: relaytest.MCPPlugin{PluginName: "skill-fixture"}}
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
	useTestWebAuthn(app, stubWebAuthn{})
	fixtures := []string{"fixture-alpha", "fixture-beta"}
	(hostRuntime{app}).InstallTeamRuntime(nil, func(skill sessiontools.ProductSkill) sessiontools.ProductSkill {
		for _, id := range fixtures {
			skill.Sections = append(skill.Sections, sessiontools.SkillSection{ID: id, Title: id, Body: id})
		}
		return skill
	})
	router := gin.New()
	app.RegisterRoutes(router)
	web := relaytestHTTP(router, "alice")
	token := web.AgentBearer(t, "Skill fixture", "machines.read")
	agent := relaytestHTTP(router, token)

	ids := func(skill sessiontools.ProductSkill) []string {
		out := make([]string, 0, len(skill.Sections))
		for _, section := range skill.Sections {
			out = append(out, section.ID)
		}
		return out
	}
	var full sessiontools.ProductSkill
	// Read the edition's complete Skill through the external MCP endpoint.
	mcpCheck.True(t, agent.Tool(t, sessiontools.GetSkill, gin.H{}, &full))
	want := ids(full)
	for _, fixture := range fixtures {
		// The injected sections are part of the readable Skill.
		mcpCheck.True(t, slices.Contains(want, fixture), fixture)
	}
	tools := listedMCPTools(t, router, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	})
	var published []any
	for _, tool := range tools {
		if tool.Name == sessiontools.GetSkill {
			props := tool.InputSchema["properties"].(map[string]any)
			published = props["section"].(map[string]any)["enum"].([]any)
			break
		}
	}
	// The published enum preserves the order of the readable section IDs.
	mcpCheck.Equal(t, len(want), len(published))
	for i, id := range want {
		mcpCheck.Equal(t, id, published[i])
	}
	for _, id := range fixtures {
		var section sessiontools.ProductSkill
		// Each newly declared section can be requested by name.
		mcpCheck.True(t, agent.Tool(t, sessiontools.GetSkill, gin.H{"section": id}, &section))
		mcpCheck.Equal(t, []string{id}, ids(section))
	}

	const machine, sid = "m-skill-fixture", "s-skill-fixture"
	peer := relaytestHTTP(router, web.SeedMachine(t, machine)).Daemon(t)
	peer.Send(t, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine}))
	var ack wire.HelloAck
	// The daemon handshake receives the same ordered section IDs.
	mcpCheck.NoError(t, peer.Expect(t, wire.TypeHelloAck).Decode(&ack))
	mcpCheck.Equal(t, want, ack.SkillSections)
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{
		SessionID: sid, MachineID: machine, StartedBy: "user-alice", Agent: "codex", TUI: true,
	}))
	for _, id := range fixtures {
		args, _ := json.Marshal(gin.H{"section": id})
		peer.Send(t, mustFrame(t, wire.TypeActionToolRequest, wire.ActionToolRequest{
			ReqID: id, SessionID: sid, Method: sessiontools.GetSkill, Arguments: args,
		}))
		var reply wire.ActionToolResponse
		var section sessiontools.ProductSkill
		// The relay also accepts each ID on the daemon's tool-call channel.
		mcpCheck.NoError(t, expectToolResponse(t, peer, sid).Decode(&reply))
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.ErrorCode, reply.Message)
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &section))
		mcpCheck.Equal(t, []string{id}, ids(section))
	}
}
