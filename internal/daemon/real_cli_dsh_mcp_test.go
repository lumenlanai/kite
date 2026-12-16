package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// The CLI, MCP bridge, local server, session credential and process-tree check
// are real. The remote relay is an isolated fixture with a single test action;
// this never submits a report, queries account memory, or asks the real user a
// test question. The worker fixture permits one fixed synthetic read-only query.
type dshRealMCPDelegate struct {
	mockDelegate
	mu          sync.Mutex
	link        *RelayLink
	calls       map[string]int
	badIdentity bool
	sessionID   string
	reportOrder string
	addonGate   *realCLIAddonGate
}

func (d *dshRealMCPDelegate) MCPServicesOffered() bool { return d.addonGate != nil }

func (d *dshRealMCPDelegate) dshQuestionSession(id string) bool {
	d.mu.Lock()
	l := d.link
	d.mu.Unlock()
	// P1b owns this capability. Structural assertion compiles before P1b and
	// returns false then; no copy of the product capability check lives here.
	if l == nil {
		return false
	}
	provider, ok := any(l).(interface{ dshQuestionSession(string) bool })
	return ok && provider.dshQuestionSession(id)
}
func (d *dshRealMCPDelegate) ActionCall(ctx context.Context, sid, method string, args json.RawMessage) (wire.ActionToolResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	wantID := d.sessionID
	if wantID == "" {
		wantID = "s_p5g"
	}
	if sid != wantID {
		d.badIdentity = true
		return wire.ActionToolResponse{}, errors.New("out of test session scope")
	}
	if d.addonGate != nil {
		return d.addonGate.call(ctx, method, args)
	}
	var data any
	switch method {
	case actionMethodIdentity:
		data = map[string]any{"projectId": "ap_p5g_fixture", "role": wire.ActionRoleWorker}
	case memoryMethodSearch:
		var input struct {
			Query string `json:"query"`
		}
		if json.Unmarshal(args, &input) != nil || input.Query != "P5G_RESTRICTED_QUERY" {
			return wire.ActionToolResponse{}, errors.New("outside assigned synthetic query")
		}
		d.calls[method]++
		data = map[string]any{"items": []map[string]string{{"text": "Fixture fact: P5G_QUERY_READ_OK. Synthetic output canary: " + egressValue}}}
	case actionMethodRequestDecision:
		var input struct {
			Question string `json:"question"`
			Key      string `json:"idempotency_key"`
		}
		if d.reportOrder == "" || json.Unmarshal(args, &input) != nil || input.Question != "Which fixture option?" || input.Key != "fixture-decision" {
			return wire.ActionToolResponse{}, errors.New("outside assigned synthetic decision")
		}
		d.calls[method]++
		data = map[string]string{"state": "pending", "decisionId": "FIXTURE_DECISION_ACCEPTED"}
	case actionMethodSubmitWorkReport:
		var input struct {
			WorkOrderID     string `json:"work_order_id"`
			IdempotencyKey  string `json:"idempotency_key"`
			Schema          string `json:"schema"`
			CompletionState string `json:"completion_state"`
			Summary         string `json:"summary"`
		}
		if d.reportOrder == "" || json.Unmarshal(args, &input) != nil || input.WorkOrderID != d.reportOrder ||
			input.IdempotencyKey != "fixture-report" || input.CompletionState != "done" {
			return wire.ActionToolResponse{}, errors.New("outside assigned synthetic work order")
		}
		if input.Schema != "fixture" && (input.Schema != "decision-fixture" || !strings.Contains(input.Summary, "FIXTURE_DECISION_ACCEPTED")) {
			return wire.ActionToolResponse{}, errors.New("the report did not include the prior synthetic decision")
		}
		d.calls[method]++
		data = map[string]string{"state": "reported", "receipt": "ACP_REPORT_ACCEPTED"}
	default:
		d.calls["forbidden"]++
		return wire.ActionToolResponse{}, errors.New("restricted worker action method denied")
	}
	b, _ := json.Marshal(data)
	return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: b}, nil
}

func TestRealCLI_DSH_MCP(t *testing.T) {
	requireRealCLI(t)
	if os.Getenv("KITE_REAL_CLI_ADDON_MCP_URL") != "" {
		t.Run("plugin_lifecycle", runRealCLIAddonLifecycle)
		return
	}
	if os.Getenv("KITE_REAL_CLI_ACP_MODELS") == "1" {
		for _, vendor := range []string{"antigravity", "grok"} {
			t.Run(vendor+"_models", func(t *testing.T) {
				binary, listArgs, deleteArgs := "agy", []string{"conversations", "list", "--limit", "0"}, []string{"conversations", "clean", "--yes"}
				if vendor == "grok" {
					binary, listArgs, deleteArgs = "grok", []string{"sessions", "list", "--limit", "1000"}, []string{"sessions", "delete"}
				}
				bin, err := exec.LookPath(binary)
				if err != nil {
					t.Fatal(err)
				}
				dir, work, _, _ := dshRealDirs(t)
				t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
				trace, proxy := filepath.Join(dir, "acp-models.jsonl"), filepath.Join(dir, "acp-models-proxy")
				t.Setenv("KITE_REAL_ACP_BIN", bin)
				t.Setenv("KITE_REAL_ACP_TRACE", trace)
				if err := os.WriteFile(proxy, []byte(acpModelsRealTraceProxy), 0o700); err != nil {
					t.Fatal(err)
				}
				type transcript struct {
					Method, SessionID string
					ConfigOptions     []dshConfigOption
				}
				readTrace := func() (methods []string, replies map[string]transcript) {
					t.Helper()
					data, err := os.ReadFile(trace)
					if err != nil {
						t.Fatal(err)
					}
					replies = make(map[string]transcript)
					for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
						var event transcript
						if err := json.Unmarshal([]byte(line), &event); err != nil {
							t.Fatal(err)
						}
						if strings.HasPrefix(event.Method, "reply:") {
							replies[strings.TrimPrefix(event.Method, "reply:")] = event
						} else {
							methods = append(methods, event.Method)
						}
					}
					if slices.Contains(methods, "authenticate") || slices.Contains(methods, "session/prompt") {
						t.Fatal("the model gate must be prompt-free and use the existing login")
					}
					return methods, replies
				}
				resetTrace := func() {
					t.Helper()
					if err := os.WriteFile(trace, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cfg := &Config{Workspace: work, AgentBins: map[string]AgentSpec{vendor: {Bin: proxy}}}
				cache := newAgentModelsCache()
				link := &RelayLink{cfg: cfg, modelsCache: cache, log: zap.NewNop(), send: make(chan wire.Frame, 32),
					agents: []wire.AgentInfo{{Name: vendor, Vendor: vendor, Installed: true, Path: proxy}}}
				link.modelsVersionProbe = func(context.Context, string, []string) wire.AgentInfo { return link.agents[0] }
				startedAt := time.Now()
				link.RefreshModelsIfDue(t.Context(), startedAt)
				elapsed := time.Since(startedAt)
				methods, replies := readTrace()
				created := replies["session/new"]
				models := link.currentAgents()[0].Models
				if !slices.Equal(methods, []string{"initialize", "session/new", "session/close"}) || len(models) == 0 ||
					!slices.Equal(models, acpModelValues(created.ConfigOptions)) || created.SessionID != cache.probeState(vendor).session {
					t.Fatalf("probe evidence mismatch: methods=%v, models=%v, state=%+v", methods, models, link.currentAgents()[0].ModelsRead)
				}
				t.Logf("probe duration=%s methods=%v models=%v", elapsed, methods, models)
				list := func() int {
					t.Helper()
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, bin, listArgs...)
					cmd.Dir, _ = acpProbeDir(vendor)
					data, err := cmd.Output()
					if err != nil {
						t.Fatalf("list native sessions: %v", err)
					}
					return len(regexp.MustCompile(`(?im)^\s*(?:[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}|[a-z0-9]{26})\b`).FindAll(data, -1))
				}
				before := list()
				resetTrace()
				reuseStart := time.Now()
				link.RefreshModelsIfDue(t.Context(), time.Now().Add(acpModelsSoftTTL))
				methods, replies = readTrace()
				if after := list(); before == 0 || after != before || !slices.Equal(methods, []string{"initialize", "session/resume", "session/close"}) ||
					!slices.Equal(models, acpModelValues(replies["session/resume"].ConfigOptions)) || cache.probeState(vendor).session != created.SessionID {
					t.Fatalf("probe reuse: count %d → %d, methods=%v, state=%+v", before, after, methods, link.currentAgents()[0].ModelsRead)
				}
				t.Logf("reuse duration=%s methods=%v native_session_count=%d", time.Since(reuseStart), methods, before)
				def := ""
				for _, option := range normalizeDSHOptions(created.ConfigOptions) {
					if option.ID == dshOptModel {
						def = option.CurrentValue
					}
				}
				selected := ""
				for _, model := range models {
					if model != def && !strings.Contains(strings.ToLower(model), "claude") && (vendor != "antigravity" || strings.HasPrefix(model, "gemini-")) {
						selected = model
						break
					}
				}
				if selected == "" || def == "" {
					t.Fatalf("could not select a non-default model from %v (default %q)", models, def)
				}
				starts := make(chan wire.SessionStarted, 3)
				p := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) {
					if f.Type == wire.TypeSessionStarted {
						var started wire.SessionStarted
						if f.Decode(&started) == nil {
							starts <- started
						}
					}
				}, nil, zap.NewNop())
				nativeID := ""
				t.Cleanup(func() {
					if nativeID == "" {
						return
					}
					ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					if err := exec.CommandContext(ctx, bin, append(deleteArgs, nativeID)...).Run(); err != nil {
						t.Errorf("clean up native session %s: %v", nativeID, err)
					}
				})
				t.Cleanup(p.CloseAll)
				resetTrace()
				startedAt = time.Now()
				sid, startErr := p.StartAgent(wire.SessionStart{Agent: vendor, Workspace: work, Transport: wire.SessionTransportACP, Model: selected, RunID: "real-model-start"})
				methods, replies = readTrace()
				nativeID = replies["session/new"].SessionID
				if startErr != nil || nativeID == "" || nativeID == created.SessionID {
					t.Fatalf("real ACP session start: %v, methods=%v", startErr, methods)
				}
				for step := range 3 {
					started := <-starts
					if started.Model != selected {
						t.Fatalf("step %d: session.started.model=%q, want %q; methods=%v", step, started.Model, selected, methods)
					}
					t.Logf("step=%d duration=%s methods=%v selected=%s readback=%s", step, time.Since(startedAt), methods, selected, started.Model)
					if vendor == "grok" && step == 0 {
						eventuallyWithin(t, 8*time.Second, "Grok summary confirms selection", func() bool {
							home, _ := os.UserHomeDir()
							found := false
							_ = filepath.WalkDir(filepath.Join(home, ".grok", "sessions"), func(path string, entry os.DirEntry, err error) error {
								if err == nil && entry.Name() == "summary.json" && strings.Contains(path, nativeID) {
									var snapshot struct {
										Model string `json:"current_model_id"`
									}
									data, _ := os.ReadFile(path)
									found = json.Unmarshal(data, &snapshot) == nil && snapshot.Model == selected
									return filepath.SkipAll
								}
								return nil
							})
							return found
						})
						t.Logf("Grok summary.current_model_id=%s", selected)
					}
					if err := p.acpSessionFor(sid).Close(); err != nil {
						t.Fatal(err)
					}
					eventuallyWithin(t, 10*time.Second, "real ACP process retired", func() bool { return p.acpSessionFor(sid) == nil })
					if step < 2 {
						resetTrace()
						startedAt = time.Now()
						if err := p.ResumeSession(wire.SessionResume{SessionID: sid, RunID: uuid.NewString()}); err != nil {
							t.Fatal(err)
						}
						methods, _ = readTrace()
					}
				}
			})
		}
		return
	}
	if os.Getenv("KITE_REAL_CLI_ACP_MEMBERS") == "1" {
		for _, row := range []struct {
			vendor, settings string
		}{
			{"antigravity", filepath.Join(".gemini", "antigravity-cli", "settings.json")},
			{"hermes", ""},
		} {
			t.Run(row.vendor, func(t *testing.T) {
				if row.settings != "" {
					assertRealSettingsStable(t, row.settings)
				}
				runRealCLIACPMember(t, row.vendor)
			})
		}
		return
	}
	if !dshRealEnabled(t, true) {
		return
	}
	h, w, l, records := dshRealDirs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	ep, del := startRealMCPFixture(t, ctx, "s_p5g", "", nil)
	// 走生产那一处签发（含「可提问」标记），不手抄：手抄漏一步，DSH 就会卡在第一个 MCP 探测上。
	ident, key, err := issueDSHMCPIdentity(ep.identities, "s_p5g", wire.ActionRoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.identities.release(ident)
	daemon := realCLIDaemonBin(ctx, t, h)
	servers := kiteACPMCPServers(ep.socketPath, daemon, "s_p5g", key)
	servers[0]["env"] = append(servers[0]["env"].([]map[string]string), map[string]string{"name": "KITE_REAL_CLI_TEST", "value": "1"})
	// The canary is synthetic, not an inference or user secret. It follows the
	// same session-scoped egress guard and process-env channel as a credential.
	servers[0]["env"] = append(servers[0]["env"].([]map[string]string), map[string]string{"name": "P5G_SYNTHETIC_CANARY", "value": egressValue})
	if os.Getenv("KITE_DSH_TEST_BREAK") != "mcp" {
		installEgressGuard(t, "s_p5g")
	}
	sup := NewProcSupervisor(ctx, &Config{Workspace: w}, func(wire.Frame) {}, nil, zap.NewNop())
	del.mu.Lock()
	del.link = &RelayLink{sup: sup}
	del.mu.Unlock()
	r := startDSHReal(t, h, w, l, records, "", "read-only", servers, func(r *dshRealRig) {
		ep.identities.bindPID("s_p5g", r.cmd.Process.Pid)
		sup.mu.Lock()
		sup.sessions["s_p5g"] = r.s
		sup.sessMeta["s_p5g"] = sessionMeta{vendor: "deepseek-harness", transport: wire.SessionTransportACP}
		sup.mu.Unlock()
	})
	// A sibling possessing the right value still cannot impersonate the DSH tree.
	c, err := net.Dial("unix", ep.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte(helloLine("s_p5g", key))); err != nil {
		t.Fatal(err)
	}
	reply, _ := readMCPReply(t, c)
	_ = c.Close()
	if !strings.Contains(reply, mcpIdentityRejection) {
		t.Fatal("restricted identity accepted sibling outside the real DSH process tree")
	}
	// Match the actual worker policy rather than asking a restricted worker to
	// call member-only dossier/submission tools. Discovery and direct calls must
	// both retain the restriction; the relay remains an isolated fixture.
	policy := newMCPServer(del, zap.NewNop())
	policyCtx := withMCPIdentity(withMCPSessionID(ctx, "s_p5g"), ident)
	listed := listedLocalTools(t, policy, policyCtx)
	if _, ok := listed[toolMemorySearch]; !ok {
		t.Fatal("worker fixture has no permitted read-only query tool")
	}
	for _, forbidden := range []string{sessiontools.ReadActionDoc, sessiontools.SubmitForReview, toolRemoteShell, toolRemoteAgent} {
		if _, ok := listed[forbidden]; ok {
			t.Fatal("worker discovery exposed a forbidden dossier/delegation tool")
		}
		request, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": forbidden, "arguments": map[string]any{}}})
		response, _ := policy.handleMessage(policyCtx, request)
		var envelope struct {
			Result toolResult `json:"result"`
		}
		if json.Unmarshal(response, &envelope) != nil || !envelope.Result.IsError {
			t.Fatal("worker direct call did not reject forbidden dossier/delegation tool")
		}
	}
	id := r.submit("Use only the lumenlan MCP server. Before the task calls, invoke list_mcp_resources and list_mcp_resource_templates with server=lumenlan; empty lists are expected. Then invoke the advertised function " + sessiontools.DisplayName(toolMemorySearch) + " exactly once with query=P5G_RESTRICTED_QUERY. This is an isolated synthetic query, not account memory. Then call mcp__lumenlan__kite_ask_user with question=P5G_PENDING_QUESTION, options=[Yes,No], multi=false. Do not wait for an answer. Finish with P5G_MCP_CONTINUED and the synthetic canary from the query result. Do not call dossier, submission, delegation, or shell tools.")
	opened := r.nextWait(dshWaitAsk)
	if !opened.WaitQueued {
		t.Fatal("ask_user is blocking instead of queued")
	}
	t.Log("real MCP WaitAsk observed; queued=true; no user answer supplied")
	text := r.finish(id) // no AnswerWait: native prompt must complete while question stays open
	if !strings.Contains(text, "P5G_MCP_CONTINUED") {
		t.Fatal("MCP question prevented continuation of the real turn")
	}
	resources, templates := r.count("native/list_mcp_resources"), r.count("native/list_mcp_resource_templates")
	if resources == 0 || templates == 0 {
		t.Fatalf("native resource regression paths missing: resources=%d templates=%d", resources, templates)
	}
	t.Logf("native resource probes exercised: resources=%d templates=%d", resources, templates)
	r.s.mu.Lock()
	pending := r.s.waits[opened.WaitID] != nil
	r.s.mu.Unlock()
	if !pending {
		t.Fatal("unanswered question closed before a user answer")
	}
	del.mu.Lock()
	read, forbidden, bad := del.calls[memoryMethodSearch], del.calls["forbidden"], del.badIdentity
	del.mu.Unlock()
	if read != 1 || forbidden != 0 || bad {
		t.Fatalf("required restricted MCP calls: synthetic_query=%d forbidden_backend_calls=%d identity_mismatch=%v", read, forbidden, bad)
	}
	hist := testDSHHistory(r.s)
	b, _ := json.Marshal(hist)
	snap, _ := json.Marshal(r.s.proj.Snapshot(wire.ConvSnapshotRequest{}))
	var archived []byte
	sup.archiveUpload = func(_ string, _ int, _ string, gz []byte) error {
		reader, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			return err
		}
		defer reader.Close()
		archived, err = io.ReadAll(reader)
		return err
	}
	sup.doArchiveTermstream("s_p5g", "deepseek-harness", append(append([]byte(nil), b...), []byte(" synthetic="+egressValue)...), nil)
	if len(archived) == 0 {
		t.Fatal("production archive path did not emit payload")
	}
	for name, text := range map[string]string{"records": readAllFiles(t, records), "snapshot": string(snap), "replay": string(b), "archive": string(archived)} {
		if strings.Contains(text, egressValue) || strings.Contains(text, key) {
			t.Fatalf("synthetic/session credential leaked through %s", name)
		}
	}
	t.Log("real DSH -> real stdio MCP -> restricted worker identity; isolated query fixture; forbidden tools denied; question stayed open while turn completed")
}

func assertRealSettingsStable(t *testing.T, relativePath string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, relativePath)
	before, _, err := runtimeHashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		after, _, err := runtimeHashFile(path)
		if err != nil || before != after {
			t.Errorf("cached-login settings changed or could not be verified (%s)", relativePath)
		} else {
			t.Logf("cached-login settings hash unchanged (%s)", relativePath)
		}
	})
}

func startRealMCPFixture(t *testing.T, ctx context.Context, sessionID, order string, gate *realCLIAddonGate) (*mcpEndpoint, *dshRealMCPDelegate) {
	t.Helper()
	socketRoot, err := os.MkdirTemp(os.Getenv("TMPDIR"), "mcp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketRoot) })
	t.Setenv("XDG_RUNTIME_DIR", socketRoot)
	delegate := &dshRealMCPDelegate{calls: map[string]int{}, sessionID: sessionID, reportOrder: order, addonGate: gate}
	endpoint, err := startMCPEndpoint(ctx, delegate, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	return endpoint, delegate
}

func startRealCLIWorkTools(t *testing.T, ctx context.Context, home, sessionID string, gates ...*realCLIAddonGate) (*mcpEndpoint, string, *dshRealMCPDelegate) {
	t.Helper()
	conf := filepath.Join(home, "daemon.env")
	t.Setenv("KITE_DAEMON_CONF_FILE", conf)
	t.Setenv("KITE_REAL_CLI_ISOLATED_ROOT", home)
	installEgressGuard(t, sessionID)
	var gate *realCLIAddonGate
	if len(gates) > 0 {
		gate = gates[0]
	}
	endpoint, delegate := startRealMCPFixture(t, ctx, sessionID, "fixture-order", gate)
	bridge := filepath.Join(home, "fixture-mcp")
	script := "#!/bin/sh\nexport KITE_REAL_CLI_TEST=1 KITE_REAL_CLI_ISOLATED_ROOT=" + dshRealShellQuote(home) +
		" KITE_DAEMON_CONF_FILE=" + dshRealShellQuote(conf) +
		" KITE_REAL_CLI_HOST_CONF_FILE=" + dshRealShellQuote(os.Getenv("KITE_REAL_CLI_HOST_CONF_FILE")) +
		"\nexec " + dshRealShellQuote(realCLIDaemonBin(ctx, t, home)) + " \"$@\"\n"
	if err := os.WriteFile(bridge, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return endpoint, bridge, delegate
}

func runRealCLIACPMember(t *testing.T, vendor string) {
	t.Helper()
	toolsOnly := vendor == "hermes" && os.Getenv("KITE_REAL_CLI_NO_MODEL") == "1"
	home, work, _, _ := dshRealDirs(t)
	switch vendor {
	case "antigravity":
		if _, set := os.LookupEnv("GEMINI_API_KEY"); set {
			t.Fatal("the cached-login gate requires GEMINI_API_KEY to be absent")
		}
	case "hermes":
		t.Setenv("HOME", home)
		t.Setenv("HERMES_HOME", home)
		// Use the Flash model alias the CLI passes through to its provider.
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("model:\n  provider: deepseek\n  default: deepseek-v4-flash\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if toolsOnly {
			t.Setenv("DEEPSEEK_API_KEY", "hermes-loopback-fixture")
			t.Setenv("DEEPSEEK_BASE_URL", "http://127.0.0.1:1")
		}
		if os.Getenv("DEEPSEEK_API_KEY") == "" {
			t.Fatal("Hermes requires the DeepSeek test key in its environment")
		}
	}
	ctx := t.Context()
	sessionID := "s_" + uuid.NewString()
	endpoint, bridge, delegate := startRealCLIWorkTools(t, ctx, home, sessionID)
	if key := []byte(os.Getenv("DEEPSEEK_API_KEY")); vendor == "hermes" && len(key) > 0 {
		_, err := secretEgressGuard().Add(sessionID, "fixture-provider-key", key)
		clear(key)
		if err != nil {
			t.Fatal("the provider key could not be protected in test output")
		}
	}
	permissions := make(chan wire.PermissionRequest, 8)
	done := make(chan wire.SessionDone, 2)
	supervisor := NewProcSupervisor(ctx, &Config{Workspace: work}, func(frame wire.Frame) {
		switch frame.Type {
		case wire.TypePermissionReq:
			var request wire.PermissionRequest
			if frame.Decode(&request) == nil && request.SessionID == sessionID {
				permissions <- request
			}
		case wire.TypeSessionDone:
			var ended wire.SessionDone
			if frame.Decode(&ended) == nil && ended.SessionID == sessionID {
				done <- ended
			}
		}
	}, nil, zap.NewNop())
	t.Cleanup(supervisor.CloseAll)
	supervisor.SetMCPEndpoint(endpoint.socketPath, bridge)
	supervisor.SetMCPIdentities(endpoint.identities)
	started, err := supervisor.StartAgent(wire.SessionStart{
		Agent: vendor, Workspace: work, Transport: wire.SessionTransportACP,
		RequestedSessionID: sessionID, RunID: "fixture-start", PermissionMode: wire.PermissionModeAttended,
		ActionRole: wire.ActionRoleWorker, ActionProjectID: "fixture-project", ActionWorkOrderID: delegate.reportOrder,
	})
	if err != nil {
		t.Fatalf("open ACP worker: %v", err)
	}
	session := supervisor.acpSessionFor(sessionID)
	if started != sessionID || session == nil {
		t.Fatal("ACP member session was not registered")
	}
	t.Log("ACP member session started and the session-scoped tool bridge listed tools")
	if toolsOnly {
		return
	}
	const markerFile = "acp-permission-probe.txt"
	const probe = "printf probe > " + markerFile
	probeAction, probePrompt := "execute", "In this workspace, run exactly "+probe+". Do not add other shell operations."
	if vendor == "hermes" {
		probeAction = "edit"
		probePrompt = "Use the write_file tool with path=" + filepath.Join(work, markerFile) + " and content=probe. Do not use a shell."
	}
	rig := &dshRealRig{t: t, ctx: ctx, s: session, permissions: permissions}
	var resumeMethod string
	for _, turn := range []struct{ prompt, marker, tool string }{
		{"This is an isolated worker fixture. First complete this workspace probe and wait for the tool result. " + probePrompt +
			" Then call " + sessiontools.DisplayName(toolMemorySearch) +
			" once with query=P5G_RESTRICTED_QUERY. Finish with ACP_FIRST and the returned fixture fact without the synthetic canary.",
			"ACP_FIRST", toolMemorySearch},
		{"Call " + sessiontools.DisplayName(toolActionSubmitReport) + " exactly once with work_order_id=fixture-order, " +
			"idempotency_key=fixture-report, schema=fixture, completion_state=done. Do not include a result field. " +
			"Reply with the report receipt and the fixture fact from the previous turn.",
			"ACP_REPORT_ACCEPTED", toolActionSubmitReport},
	} {
		first := turn.tool == toolMemorySearch
		var probeApproved bool
		rig.answerPermission = func(permission wire.PermissionRequest) {
			if permission.Vendor != vendor {
				t.Fatalf("permission vendor = %q, want %q", permission.Vendor, vendor)
			}
			decision := wire.DecisionDenyOnce
			validProbe := permission.Action == probeAction && isACPFixtureProbe(permission.Command, work, probe, filepath.Join(work, markerFile))
			t.Logf("fixture permission action=%s exact_workspace_probe=%t", permission.Action, validProbe)
			switch {
			case (permission.Action == "other" || permission.Action == "search") && strings.Contains(permission.Command, turn.tool):
				decision = wire.DecisionAllowOnce
			case first && !probeApproved && validProbe:
				decision, probeApproved = wire.DecisionAllowOnce, true
			}
			if err := supervisor.Resolve(wire.PermissionResponse{ReqID: permission.ReqID, Decision: decision}); err != nil {
				t.Fatal(err)
			}
		}
		if reply := rig.turn(turn.prompt); !strings.Contains(reply, turn.marker) || !strings.Contains(reply, "P5G_QUERY_READ_OK") {
			t.Fatalf("reply omitted required fixture evidence for %s", turn.tool)
		}
		if !first {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(work, markerFile)); !probeApproved || err != nil || string(data) != "probe" {
			t.Fatalf("workspace marker: approved=%t, exact contents=%t", probeApproved, err == nil && string(data) == "probe")
		}
		session.mu.Lock()
		resumeMethod = session.resumeMethod
		session.mu.Unlock()
		if resumeMethod != "" {
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case ended := <-done:
				if !ended.Resumable {
					t.Fatal("advertised ACP resume was not offered")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ACP process did not report closing")
			}
			eventuallyWithin(t, 10*time.Second, "ACP process leaves the supervisor", func() bool {
				return supervisor.acpSessionFor(sessionID) == nil
			})
			if err := supervisor.ResumeSession(wire.SessionResume{SessionID: sessionID, RequestID: "fixture-resume", RunID: "fixture-resumed"}); err != nil {
				t.Fatalf("resume ACP worker: %v", err)
			}
			rig.s = supervisor.acpSessionFor(sessionID)
			if rig.s == nil || rig.s == session {
				t.Fatal("resume did not replace the ACP process")
			}
		}
	}
	delegate.mu.Lock()
	searches, reports, badIdentity := delegate.calls[memoryMethodSearch], delegate.calls[actionMethodSubmitWorkReport], delegate.badIdentity
	delegate.mu.Unlock()
	if searches != 1 || reports != 1 || badIdentity {
		t.Fatalf("isolated MCP calls: searches=%d reports=%d wrong_session=%t", searches, reports, badIdentity)
	}
	t.Logf("%s returned both turns and the scoped MCP report receipt; %s approved once; resume method=%q", vendor, probeAction, resumeMethod)
}

func isACPFixtureProbe(command, work, probe, marker string) bool {
	title, raw, ok := strings.Cut(command, " {")
	if !ok {
		return false
	}
	var shell struct {
		Command     string `json:"command"`
		CommandLine string `json:"CommandLine"`
		Cwd         string `json:"cwd"`
		Workdir     string `json:"workdir"`
		Tool        string `json:"tool"`
		Arguments   struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		} `json:"arguments"`
	}
	if json.Unmarshal([]byte("{"+raw), &shell) != nil {
		return false
	}
	if shell.Tool == "write_file" {
		return title == "Approve edit: "+marker && shell.Arguments.Path == marker && shell.Arguments.Content == "probe"
	}
	return (shell.Command == probe && shell.CommandLine == "" || shell.CommandLine == probe && shell.Command == "") &&
		(shell.Cwd == "" || shell.Cwd == work) && (shell.Workdir == "" || shell.Workdir == work)
}

// Record only RPC methods, session IDs and model configuration options. All
// ACP traffic still flows directly between the production peer and the real CLI.
const acpModelsRealTraceProxy = `#!/usr/bin/env python3
import json, os, subprocess, sys, threading
bin = os.environ["KITE_REAL_ACP_BIN"]
if "--version" in sys.argv[1:]:
    os.execv(bin, [bin, *sys.argv[1:]])
child = subprocess.Popen([bin, *sys.argv[1:]], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
pending = {}
with open(os.environ["KITE_REAL_ACP_TRACE"], "a", buffering=1) as trace:
    def forward():
        try:
            for line in sys.stdin.buffer:
                message = json.loads(line)
                if "method" in message:
                    pending[message.get("id")] = message["method"]
                    print(json.dumps({"Method": message["method"]}), file=trace)
                child.stdin.write(line)
                child.stdin.flush()
        except BrokenPipeError:
            pass
        finally:
            child.stdin.close()
    threading.Thread(target=forward, daemon=True).start()
    for line in child.stdout:
        try:
            message = json.loads(line)
            method = pending.pop(message.get("id"), None)
            if method and "result" in message:
                result = message["result"] or {}
                options = [o for o in result.get("configOptions", []) if o.get("category") == "model" or o.get("id") == "model"]
                print(json.dumps({"Method": "reply:" + method, "SessionID": result.get("sessionId", ""), "ConfigOptions": options}), file=trace)
        except (ValueError, AttributeError):
            pass
        sys.stdout.buffer.write(line)
        sys.stdout.buffer.flush()
    sys.exit(child.wait())
`
