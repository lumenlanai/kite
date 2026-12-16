package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// The operator points this gate at an isolated relay with an approved read-only
// fixture in its directory. Only the fixture's lifecycle reaches the relay.
type realCLIAddonGate struct {
	client         *http.Client
	base, mcpToken string
	webToken       string
	name, tool     string
	installID      string
	steps          []string
}

func (g *realCLIAddonGate) request(ctx context.Context, method, path, token string, value, response any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, g.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	reply, err := g.client.Do(request)
	if err != nil {
		return err
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		return fmt.Errorf("fixture relay %s %s responded %d", method, path, reply.StatusCode)
	}
	return json.NewDecoder(reply.Body).Decode(response)
}

func (g *realCLIAddonGate) call(ctx context.Context, method string, args json.RawMessage) (wire.ActionToolResponse, error) {
	var request struct{ Name, InstallID string }
	_ = json.Unmarshal(args, &request)
	var forwarded = method
	switch method {
	case wire.MethodMCPServicesList:
		list := wire.MCPServicesList{Rev: "fixture:" + g.installID, AddonToolsComplete: true}
		if g.installID != "" {
			list.AddonTools = []string{g.tool}
			list.Tools = []wire.MCPServiceTool{{Name: g.tool, Plugin: g.name, ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)}}
		}
		data, _ := json.Marshal(list)
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: data}, nil
	case actionMethodIdentity:
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{}`)}, nil
	case wire.MethodMCPServicesCall, sessiontools.CallMCPTool:
		if request.Name != g.tool || g.installID == "" {
			return wire.ActionToolResponse{}, errors.New("tool outside the plugin fixture")
		}
		forwarded = sessiontools.CallMCPTool
	case sessiontools.SearchPlugins:
		args, _ = json.Marshal(map[string]string{"query": g.name})
	case sessiontools.GetPlugin:
		if request.Name != g.name && (g.installID == "" || request.InstallID != g.installID) {
			return wire.ActionToolResponse{}, errors.New("plugin outside the fixture")
		}
	case sessiontools.InstallPlugin:
		if request.Name != g.name || g.installID != "" {
			return wire.ActionToolResponse{}, errors.New("only the fixture plugin may be installed")
		}
		args, _ = json.Marshal(map[string]string{"name": g.name, "reason": "Verify the isolated CLI fixture", "idempotencyKey": uuid.NewString()})
	case sessiontools.ListOpsCalls:
		if request.InstallID != g.installID || g.installID == "" {
			return wire.ActionToolResponse{}, errors.New("history outside the fixture")
		}
	case sessiontools.UninstallPlugin:
		if request.InstallID != g.installID || g.installID == "" {
			return wire.ActionToolResponse{}, errors.New("installation outside the fixture")
		}
	default:
		return wire.ActionToolResponse{}, errors.New("tool outside the plugin lifecycle gate")
	}
	var rpc struct {
		Result json.RawMessage
		Error  json.RawMessage
	}
	err := g.request(ctx, http.MethodPost, "/v1/mcp", g.mcpToken, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": forwarded, "arguments": args},
	}, &rpc)
	if err != nil || len(rpc.Error) > 0 || len(rpc.Result) == 0 {
		return wire.ActionToolResponse{}, fmt.Errorf("fixture MCP request failed for %s: %v", forwarded, err)
	}
	var result struct {
		IsError           bool
		StructuredContent json.RawMessage
	}
	if json.Unmarshal(rpc.Result, &result) != nil || result.IsError {
		return wire.ActionToolResponse{}, fmt.Errorf("fixture MCP refused %s", forwarded)
	}
	data := result.StructuredContent
	if forwarded == sessiontools.CallMCPTool {
		data = rpc.Result
	}
	if method == sessiontools.InstallPlugin || method == sessiontools.UninstallPlugin {
		data, err = g.confirm(ctx, method, data)
		if err != nil {
			return wire.ActionToolResponse{}, err
		}
	}
	g.steps = append(g.steps, forwarded)
	return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: data}, nil
}

func (g *realCLIAddonGate) confirm(ctx context.Context, method string, data json.RawMessage) (json.RawMessage, error) {
	var pending wire.PluginInstallResult
	if json.Unmarshal(data, &pending) != nil || pending.Status != "needs_confirmation" || pending.CallID == "" || pending.Preview == nil {
		return nil, errors.New("fixture lifecycle did not return a pending approval")
	}
	var receipt struct{ Result json.RawMessage }
	if err := g.request(ctx, http.MethodPost, "/v1/ops/calls/"+url.PathEscape(pending.CallID)+"/confirm", g.webToken,
		map[string]string{"previewHash": pending.Preview.PreviewHash}, &receipt); err != nil {
		return nil, err
	}
	if method == sessiontools.UninstallPlugin {
		g.installID = ""
		return receipt.Result, nil
	}
	var installed wire.PluginInstallResult
	if json.Unmarshal(receipt.Result, &installed) != nil || installed.Plugin == nil ||
		installed.Plugin.Name != g.name || installed.Plugin.CredentialState != "none" {
		return nil, errors.New("fixture receipt did not install the credential-free plugin")
	}
	g.installID = installed.Plugin.InstallID
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			return nil, errors.New("fixture installation did not become ready")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			var view wire.PluginView
			err := g.request(ctx, http.MethodGet, "/v1/plugins/"+url.PathEscape(g.installID), g.webToken, nil, &view)
			if err == nil && view.State == "active" {
				installed.Plugin = &view
				return json.Marshal(installed)
			}
		}
	}
}

func runRealCLIAddonLifecycle(t *testing.T) {
	t.Helper()
	endpointURL, err := url.Parse(os.Getenv("KITE_REAL_CLI_ADDON_MCP_URL"))
	if err != nil || endpointURL.Path != "/v1/mcp" || endpointURL.User != nil || endpointURL.RawQuery != "" || endpointURL.Fragment != "" ||
		(endpointURL.Scheme != "http" && endpointURL.Scheme != "https") || !net.ParseIP(endpointURL.Hostname()).IsLoopback() {
		t.Fatal("the plugin gate requires an isolated loopback relay MCP URL ending in /v1/mcp")
	}
	gate := &realCLIAddonGate{
		client: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		base:   strings.TrimSuffix(endpointURL.String(), "/v1/mcp"),
		name:   os.Getenv("KITE_REAL_CLI_ADDON_NAME"), tool: os.Getenv("KITE_REAL_CLI_ADDON_TOOL"),
		mcpToken: os.Getenv("KITE_REAL_CLI_ADDON_MCP_TOKEN"), webToken: os.Getenv("KITE_REAL_CLI_ADDON_WEB_TOKEN"),
	}
	if gate.name == "" || gate.tool == "" || gate.mcpToken == "" || gate.webToken == "" || os.Getenv("DEEPSEEK_API_KEY") == "" {
		t.Fatal("the isolated relay credentials, fixture name and tool, and DeepSeek key are required")
	}
	home, work, _, _ := dshRealDirs(t)
	t.Setenv("HERMES_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("model:\n  provider: deepseek\n  default: deepseek-v4-flash\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	session := "s_" + uuid.NewString()
	endpoint, bridge, delegate := startRealCLIWorkTools(t, ctx, home, session, gate)
	for name, value := range map[string]string{"provider": os.Getenv("DEEPSEEK_API_KEY"), "mcp": gate.mcpToken, "web": gate.webToken} {
		if _, err := secretEgressGuard().Add(session, "fixture-"+name, []byte(value)); err != nil {
			t.Fatal("fixture credentials could not be protected")
		}
	}
	permissions := make(chan wire.PermissionRequest, 8)
	supervisor := NewProcSupervisor(ctx, &Config{Workspace: work}, func(frame wire.Frame) {
		if frame.Type == wire.TypePermissionReq {
			var request wire.PermissionRequest
			if frame.Decode(&request) == nil && request.SessionID == session {
				permissions <- request
			}
		}
	}, nil, zap.NewNop())
	t.Cleanup(supervisor.CloseAll)
	supervisor.SetMCPEndpoint(endpoint.socketPath, bridge)
	supervisor.SetMCPIdentities(endpoint.identities)
	if sid, err := supervisor.StartAgent(wire.SessionStart{Agent: "hermes", Workspace: work, Transport: wire.SessionTransportACP,
		RequestedSessionID: session, RunID: "plugin-lifecycle", PermissionMode: wire.PermissionModeAttended}); err != nil || sid != session {
		t.Fatalf("open fixture CLI: %v", err)
	}
	rig := &dshRealRig{t: t, ctx: ctx, s: supervisor.acpSessionFor(session), permissions: permissions}
	rig.answerPermission = func(permission wire.PermissionRequest) {
		decision := wire.DecisionDenyOnce
		for _, name := range []string{sessiontools.SearchPlugins, sessiontools.GetPlugin, sessiontools.InstallPlugin,
			sessiontools.CallMCPTool, sessiontools.ListOpsCalls, sessiontools.UninstallPlugin, gate.tool} {
			if (permission.Action == "other" || permission.Action == "search") && strings.Contains(permission.Command, name) {
				decision = wire.DecisionAllowOnce
				break
			}
		}
		if err := supervisor.Resolve(wire.PermissionResponse{ReqID: permission.ReqID, Decision: decision}); err != nil {
			t.Fatal(err)
		}
	}
	var instructions string
	for _, section := range sessiontools.KiteSkill().Sections {
		if section.ID == "plugins" {
			instructions = section.Body
		}
	}
	if instructions == "" || rig.s == nil {
		t.Fatal("missing plugin Skill or CLI session")
	}
	rig.turn("Use this Kite Skill to find " + gate.name + ", install it, run its single read-only operation, check its history, and uninstall it.\n\n" + instructions)
	delegate.mu.Lock()
	defer delegate.mu.Unlock()
	want := []string{sessiontools.SearchPlugins, sessiontools.InstallPlugin, sessiontools.CallMCPTool, sessiontools.ListOpsCalls, sessiontools.UninstallPlugin}
	for _, got := range gate.steps {
		if len(want) > 0 && got == want[0] {
			want = want[1:]
		}
	}
	if len(want) != 0 || gate.installID != "" || delegate.badIdentity || !slices.Contains(gate.steps, sessiontools.CallMCPTool) {
		t.Fatalf("incomplete plugin lifecycle: %v", gate.steps)
	}
}
