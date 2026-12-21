package daemon

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

func TestHelloAndHeartbeatReportLegacyGuardData(t *testing.T) {
	const key = "v049-fixture-test-key-0123456789"
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	openGuard := func() *secretguard.Guard {
		t.Helper()
		pool := secretmem.NewUnlocked(secretmem.DaemonPoolSize)
		g, err := secretguard.New(secretguard.Options{Pool: pool, Key: []byte(key), PersistLowEntropy: true})
		if err != nil {
			_ = pool.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close(); _ = pool.Close() })
		return g
	}
	load := func(path string, guard *secretguard.Guard) []secretguard.ExportEntry {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var entries []secretguard.ExportEntry
		if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
			t.Fatalf("guard fixture %s: entries=%d, error=%v", path, len(entries), err)
		}
		for _, entry := range entries {
			guard.LoadFile(entry.SessionID, entry.RequestID, entry.Fingerprint)
		}
		return entries
	}
	legacyGuard := openGuard()
	entries := load("../../kit/secretguard/testdata/guard-v049.json", legacyGuard)
	writing := openGuard()
	if _, err := writing.Add("modern", "modern", []byte("synthetic-modern-guard-713affc9")); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(writing.Export())
	if err != nil {
		t.Fatal(err)
	}
	modernFile := filepath.Join(t.TempDir(), "modern.json")
	if err := os.WriteFile(modernFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	modernGuard := openGuard()
	load(modernFile, modernGuard)
	defer installSecretEgress(nil, nil)
	for _, tc := range []struct {
		name  string
		guard *secretguard.Guard
		want  []string
	}{
		{"legacy", legacyGuard, []string{"guard.legacy-prefilter"}},
		{"modern", modernGuard, nil},
		{"missing guard", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			frames := make(chan wire.Frame, 32)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				for {
					var frame wire.Frame
					if ws.ReadJSON(&frame) != nil {
						return
					}
					select {
					case frames <- frame:
					case <-ctx.Done():
						return
					}
				}
			}))
			defer server.Close()
			link := NewRelayLink(ctx, &Config{MachineID: "m-legacy-guard", RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"), Workspace: t.TempDir(), Heartbeat: 50 * time.Millisecond}, zap.NewNop())
			// NewRelayLink installs its own guard; the fixture replaces it afterwards.
			installSecretEgress(tc.guard, nil)
			done := make(chan error, 1)
			go func() { done <- link.ConnectOnce(ctx) }()
			defer func() { cancel(); <-done }()
			waitData := func(kind wire.Type, want []string) {
				t.Helper()
				timer := time.NewTimer(2 * time.Second)
				defer timer.Stop()
				for {
					select {
					case frame := <-frames:
						if frame.Type != kind {
							continue
						}
						var payload struct{ LegacyData []string }
						if err := frame.Decode(&payload); err != nil {
							t.Fatal(err)
						}
						if slices.Equal(payload.LegacyData, want) {
							return
						}
					case <-timer.C:
						t.Fatalf("no %s with legacy data %v", kind, want)
					}
				}
			}
			waitData(wire.TypeHello, tc.want)
			waitData(wire.TypeHeartbeat, tc.want)
			if tc.guard == legacyGuard {
				for _, entry := range entries {
					legacyGuard.Expire(entry.SessionID)
				}
				waitData(wire.TypeHeartbeat, nil)
			}
		})
	}
}

func TestACPStartWaitsForAgentWithoutDeadline(t *testing.T) {
	const sid = "s_7dba44b5-ad34-49b2-b940-e288592ebbc9"
	const request = "fixture-acp-start"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, mode, code string }{
		{"slow creation", "slow_new", ""},
		{"process exits before creation", "exit_before_new", "agent_exited"},
		{"user cancels startup", "slow_new", "start_cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace.jsonl")
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
			t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
			t.Setenv("KITE_ACP_FAKE_MODE", tc.mode)
			t.Setenv("KITE_ACP_FAKE_TRACE", trace)
			cfg := &Config{Workspace: dir, AgentBins: map[string]AgentSpec{"antigravity": {Bin: self}}}
			errorsSeen := make(chan wire.SessionError, 4)
			p := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) {
				var event wire.SessionError
				if f.Type == wire.TypeSessionError && f.Decode(&event) == nil {
					errorsSeen <- event
				}
			}, nil, zap.NewNop())
			t.Cleanup(p.CloseAll)
			var barrier atomic.Bool
			p.SetSessionStartedBarrier(func(ctx context.Context, _ wire.Frame, timeout time.Duration) error {
				if _, deadline := ctx.Deadline(); deadline || timeout != 0 {
					t.Errorf("startup barrier has deadline=%t timeout=%s", deadline, timeout)
				}
				barrier.Store(true)
				return nil
			})
			at := time.Now()
			done := make(chan error, 1)
			go func() {
				_, err := p.startAgentAt(wire.SessionStart{RequestID: request, RequestedSessionID: sid, RunID: "fixture-run",
					Agent: "antigravity", Workspace: dir, Transport: wire.SessionTransportACP}, at)
				done <- err
			}()
			if tc.code == "start_cancelled" {
				cutoff := time.Now().Add(4 * time.Second)
				for {
					raw, _ := os.ReadFile(trace)
					if strings.Contains(string(raw), `"Method":"session/new"`) {
						break
					}
					if time.Now().After(cutoff) {
						t.Fatal("fixture did not enter session/new")
					}
					time.Sleep(10 * time.Millisecond)
				}
				if err := p.Kill(wire.SessionKill{SessionID: sid, RequestID: "reservation-cancel:x"}); !errors.Is(err, errKillSessionStarting) {
					t.Fatalf("reservation close during startup: %v", err)
				}
				select {
				case err := <-done:
					t.Fatalf("reservation close stopped the process: %v", err)
				default:
				}
				if err := p.Kill(wire.SessionKill{SessionID: sid}); err != nil {
					t.Fatal(err)
				}
			}
			limit := 2 * time.Second
			if tc.code == "" {
				limit = 52 * time.Second
			}
			select {
			case err := <-done:
				if tc.code == "" {
					if err != nil || time.Since(at) < 45*time.Second || !barrier.Load() || len(errorsSeen) != 0 {
						t.Fatalf("slow ACP startup: %v, duration %s, barrier=%t, errors=%d", err, time.Since(at), barrier.Load(), len(errorsSeen))
					}
					return
				}
				if err == nil || len(errorsSeen) != 1 {
					t.Fatalf("ACP startup outcome: %v, errors=%d", err, len(errorsSeen))
				}
				ev := <-errorsSeen
				if ev.Code != tc.code || ev.RequestID != request || ev.SessionID != sid || barrier.Load() {
					t.Fatalf("early startup error: %+v, barrier=%t", ev, barrier.Load())
				}
			case <-time.After(limit):
				t.Fatal("ACP startup did not settle on the observed event")
			}
		})
	}
}

func TestACPUnrecognizedUpdatesAreCounted(t *testing.T) {
	const id, secret = "s-acp-diagnostics", "fixture-sensitive-acp-content-7129"
	installSecretTestGuard(t, id, secret)
	var shapes []wire.ConvShape
	opts := dshOptions{SessionID: id, Vendor: "antigravity", LedgerDir: t.TempDir(), Emit: func(f wire.Frame) {
		if strings.Contains(string(f.Payload), secret) {
			t.Fatalf("diagnostics leaked fixture text in %s", f.Type)
		}
		if f.Type == wire.TypeConvShape {
			var shape wire.ConvShape
			if err := f.Decode(&shape); err != nil {
				t.Fatal(err)
			}
			shapes = append(shapes, shape)
		}
	}}
	update := func(s *acpSession, kind, fields string) {
		s.handleNotification("session/update", json.RawMessage(fmt.Sprintf(`{"update":{"sessionUpdate":%q%s}}`, kind, fields)))
	}
	endTurn := func(s *acpSession) {
		t.Helper()
		input, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer input.Close()
		peer := acp.NewPeer(input, strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`), nil, nil)
		pending, err := peer.Send("session/prompt", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := peer.Serve(t.Context()); err != nil {
			t.Fatal(err)
		}
		it := &deliveryItem{id: s.runID, repl: true}
		s.mu.Lock()
		err = s.openTurnLocked(it)
		s.inflight, s.state = it, dshRunning
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		s.awaitResponse(it, pending)
	}
	s := newACPSession(opts)
	update(s, "brand_new_kind", `,"text":"`+secret+`"`)
	update(s, "brand_new_kind", `,"text":"`+secret+`"`)
	update(s, "agent_message_chunk", `,"content":{"type":"image"}`)
	s.handleNotification("fixture/odd", nil)
	s.handleNotification("session/update", json.RawMessage(`{`))
	update(s, "available_commands_update", "")
	if _, err := s.handleRequest(t.Context(), acp.Request{Method: "fixture/ask"}); err == nil || err.Code != -32601 {
		t.Fatalf("unknown request reply = %v", err)
	}
	update(s, strings.Repeat("x", 60), "")
	s.restoreReplaying.Store(true)
	update(s, "brand_new_kind", "")
	s.restoreReplaying.Store(false)
	want := []string{"update:brand_new_kind", "content:agent_message_chunk:image", "method:fixture/odd", "malformed", "request:fixture/ask", "update:other"}
	if !slices.EqualFunc(shapes, want, func(c wire.ConvShape, key string) bool {
		return c.RecordType == key && c.Count == 1
	}) {
		t.Fatalf("first reports = %+v", shapes)
	}
	endTurn(s)
	if len(shapes) != len(want)+1 || shapes[len(want)].RecordType != want[0] || shapes[len(want)].Count != 2 {
		t.Fatalf("turn reports = %+v", shapes)
	}
	state, err := os.ReadFile(filepath.Join(opts.LedgerDir, dshStateFile+".json"))
	if err != nil || strings.Contains(string(state), secret) {
		t.Fatalf("unsafe or unreadable diagnostics state, read error = %v", err)
	}
	shapes = nil
	s = newACPSession(opts)
	if _, _, err := s.restore(); err != nil || len(shapes) != 0 {
		t.Fatalf("restore emitted %d diagnostics, err = %v", len(shapes), err)
	}
	s.reportRestoredShapes()
	restored := make(map[string]int)
	for _, shape := range shapes {
		restored[shape.RecordType] = shape.Count
	}
	missing := slices.ContainsFunc(want[1:], func(key string) bool { return restored[key] != 1 })
	if len(shapes) != len(want) || restored[want[0]] != 2 || missing {
		t.Fatalf("restored reports = %+v", shapes)
	}
	update(s, "brand_new_kind", "")
	endTurn(s)
	if len(shapes) != len(want)+1 || shapes[len(want)].RecordType != want[0] || shapes[len(want)].Count != 3 {
		t.Fatalf("post-restore reports = %+v", shapes)
	}
	for i := range 28 {
		update(s, fmt.Sprintf("new_%d", i), "")
	}
	if len(s.ignored) != 32 || s.ignored["other"] != 3 {
		t.Fatalf("bounded counts = %v", s.ignored)
	}
}

func TestACPCarrierGenericAgent(t *testing.T) {
	if mode := os.Getenv("KITE_ACP_FAKE_MODE"); mode != "" {
		runACPPeerFixture(t.Context(), mode)
		return
	}
	t.Run("automation permission order", func(t *testing.T) {
		var frames []wire.Frame
		session := newACPSession(dshOptions{
			SessionID: "automation", LedgerDir: t.TempDir(), RecordsDir: t.TempDir(), Vendor: "antigravity",
			Profile: agentRows["antigravity"].acp, Identity: dshIdentity{Purpose: wire.SessionPurposeAutomation, PermissionMode: wire.PermissionModeAttended},
			MCPDeclared: []wire.SessionMCPListingServer{{Name: "kite", Source: "kite"}, {Name: "another-app", Source: "app"}},
			Emit:        func(frame wire.Frame) { frames = append(frames, frame) },
		})
		session.agentID = "native"
		for _, tc := range []struct{ id, kind, server, tool, want string }{
			{"kite-load", "other", "kite", "load_tools", "allow"},
			{"kite-call", "other", "kite", "call_tool", "allow"},
			{"unrecognized", "other", "other", "tool", "deny"},
			{"edit", "edit", "", "write", "deny"},
			{"execute", "execute", "", "shell", "deny"},
			{"forged", "execute", "kite", "call_tool", "deny"},
			{"app", "other", "another-app", "call_tool", "deny"},
		} {
			raw, err := json.Marshal(map[string]any{"sessionId": "native", "toolCall": map[string]any{
				"toolCallId": tc.id, "kind": tc.kind, "title": tc.id,
				"rawInput": map[string]string{"ServerName": tc.server, "ToolName": tc.tool},
			}, "options": []map[string]string{
				{"optionId": "allow", "kind": "allow_once", "name": "Allow once"},
				{"optionId": "deny", "kind": "reject_once", "name": "Reject once"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			reply, rpcErr := session.handleRequest(t.Context(), acp.Request{Method: "session/request_permission", Params: raw})
			body, _ := json.Marshal(reply)
			if rpcErr != nil || !strings.Contains(string(body), `"optionId":"`+tc.want+`"`) {
				t.Fatalf("%s response = %s, error = %+v", tc.id, body, rpcErr)
			}
		}
		if err := session.OpenAsk("ask", "tool", "Which one?", nil, false); err == nil || err.Error() != "cancelled" {
			t.Fatalf("automation ask = %v, want cancelled", err)
		}
		session.mu.Lock()
		blocked := session.hasBlockingPermissionLocked()
		session.mu.Unlock()
		if blocked {
			t.Fatal("automation opened a blocking permission")
		}
		for _, frame := range frames {
			if frame.Type == wire.TypePermissionReq {
				t.Fatal("automation emitted a permission request")
			}
		}
	})
	for vendor, row := range agentRows {
		if row.acp != nil && acpModelsHandshake(vendor) != (row.acp.startManaged == nil) {
			t.Errorf("%s: ACP model discovery differs from its carrier registration", vendor)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	type testCase struct {
		mode, vendor, argv, keyEnv string
		resume                     acpResumeMode
		permission                 wire.PermissionMode
	}
	for _, tc := range []testCase{
		{mode: "tools"}, {mode: "ignored_tools"}, {mode: "reject_tools"}, {mode: "load"}, {mode: "resume"},
		{mode: "authenticate"}, {mode: "login_required"}, {mode: "permission"},
		{mode: "permission", vendor: "antigravity", argv: "acp", keyEnv: "GEMINI_API_KEY", resume: acpResumeSession | acpLoadSession, permission: "auto"},
		{mode: "permission", vendor: "antigravity", argv: "acp", keyEnv: "GEMINI_API_KEY", resume: acpResumeSession | acpLoadSession, permission: wire.PermissionModeAttended},
		{mode: "resume", vendor: "antigravity", argv: "acp", keyEnv: "GEMINI_API_KEY", resume: acpResumeSession | acpLoadSession},
		{mode: "load", vendor: "antigravity", argv: "acp", keyEnv: "GEMINI_API_KEY", resume: acpResumeSession | acpLoadSession},
		{mode: "no_resume", vendor: "antigravity", argv: "acp", keyEnv: "GEMINI_API_KEY", resume: acpResumeSession | acpLoadSession},
		{mode: "resume", vendor: "grok", argv: "agent stdio", keyEnv: "XAI_API_KEY", resume: acpResumeSession | acpLoadSession},
		{mode: "load", vendor: "kiro", argv: "acp", keyEnv: "KIRO_API_KEY", resume: acpLoadSession},
		{mode: "load", vendor: "hermes", argv: "acp", keyEnv: "DEEPSEEK_API_KEY", resume: acpLoadSession},
		{mode: "load", vendor: "prime-agent", argv: "--mode acp", resume: acpLoadSession},
		{mode: "resume", vendor: "minimax-code", argv: "acp", resume: acpResumeSession | acpLoadSession},
		{mode: "load", vendor: "command-code", argv: "acp", resume: acpLoadSession},
		{mode: "load", vendor: "devin", argv: "acp", keyEnv: "WINDSURF_API_KEY", resume: acpLoadSession},
	} {
		mode, vendor := tc.mode, tc.vendor
		name := strings.TrimPrefix(vendor+"_"+mode, "_")
		if tc.permission != "" {
			name += "_" + string(tc.permission)
		}
		t.Run(name, func(t *testing.T) {
			profile := &acpProfile{resume: acpResumeSession | acpLoadSession, keyEnv: "FIXTURE_KEY", authMethod: "fixture-auth"}
			if vendor == "" {
				vendor = "fixture-cli"
			} else {
				row, ok := rowFor(vendor)
				if !ok || row.acp == nil || row.carrier != carrierACP || strings.Join(row.acp.argv, " ") != tc.argv ||
					row.acp.resume != tc.resume || row.acp.keyEnv != tc.keyEnv || row.acp.authMethod != "" || !row.acp.reportChannelVerified {
					t.Fatalf("inconsistent ACP launch row for %s", vendor)
				}
				profile = row.acp
			}
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			t.Cleanup(cancel)
			cmd := exec.CommandContext(ctx, self, "-test.run=^TestACPCarrierGenericAgent$")
			cmd.Env = append(os.Environ(), "KITE_ACP_FAKE_MODE="+mode)
			cmd.Stderr = os.Stderr
			input, inErr := cmd.StdinPipe()
			output, outErr := cmd.StdoutPipe()
			if err := errors.Join(inErr, outErr); err != nil {
				t.Fatal(err)
			}
			identity, sessionKey, err := newMCPIdentityRegistry().issue("fixture", false)
			if err != nil {
				t.Fatal(err)
			}
			frames := make(chan wire.Frame, 16)
			wantErr := map[string]int{"reject_tools": -32602, "login_required": -32000}[mode]
			if wantErr != 0 {
				installEgressGuard(t, "fixture")
			}
			session := newACPSession(dshOptions{
				SessionID: "fixture", Workspace: dir, LedgerDir: dir, Cmd: cmd, AuthKeyPresent: mode == "authenticate",
				Agent: vendor, Vendor: vendor,
				Profile: profile, Identity: dshIdentity{PermissionMode: tc.permission},
				Emit: func(frame wire.Frame) {
					if frame.Type == wire.TypePermissionAuto || frame.Type == wire.TypePermissionReq || tc.permission == "" && frame.Type == wire.TypeConvEvent {
						frames <- frame
					}
				},
				MCPServers: kiteACPMCPServers("/socket", self, "fixture", sessionKey),
				MCPDeclared: []wire.SessionMCPListingServer{
					{Name: mcpServerName, Transport: "stdio", Source: "kite"},
				},
			})
			session.peer = acp.NewPeer(input, output, session.handleRequest, session.handleNotification)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				session.serveACP(ctx)
			}()
			// Both process exit and peer disconnect can persist session state.
			t.Cleanup(func() {
				cancel()
				session.onProcessExit(cmd.Wait())
				session.markProcessDone()
				<-peerDone
			})
			wantResumeMethod := map[string]string{"load": "session/load", "resume": "session/resume"}[mode]
			nativeID := map[string]string{"load": "native", "resume": "native"}[mode]
			if mode == "no_resume" {
				if err := session.handshake(ctx, "native"); err == nil || !strings.Contains(err.Error(), "did not advertise") {
					t.Fatalf("handshake without advertised resume: %v", err)
				}
				return
			}
			err = session.handshake(ctx, nativeID)
			if wantErr != 0 {
				var rpcErr *acp.Error
				if !errors.As(err, &rpcErr) || rpcErr.Code != wantErr {
					t.Fatalf("handshake error = %v, want ACP %d", err, wantErr)
				}
				if (wantErr == -32000 && session.handshakeCode(err) != "agent_login_required") || strings.Contains(err.Error(), egressValue) {
					t.Fatal("ACP error was misclassified or echoed the fixture credential")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if session.permissionUnapplied || session.resumeMethod != wantResumeMethod {
				t.Fatalf("unexpected handshake settings: unapplied=%t, resume method=%q, want %q", session.permissionUnapplied, session.resumeMethod, wantResumeMethod)
			}
			if nativeID != "" {
				saved, err := loadDSHState(dir)
				if err != nil || saved.NativeID != nativeID || saved.ResumeMethod != wantResumeMethod {
					t.Fatalf("saved handshake state = %+v, %v", saved, err)
				}
			}
			switch mode {
			case "tools":
				close(identity.toolsListReady)
				if err := awaitAgentToolsReady(ctx, nil, identity); err != nil {
					t.Fatal(err)
				}
			case "ignored_tools":
				waitCtx, stop := context.WithTimeout(ctx, 10*time.Millisecond)
				defer stop()
				if err := awaitAgentToolsReady(waitCtx, nil, identity); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("tool readiness without an acknowledgment = %v", err)
				}
			case "load":
				items := session.snapshotDSH(wire.ConvSnapshotRequest{SessionID: "fixture"}).Items
				if len(frames) != 0 || len(items) != 1 || items[0].Text != "fixture-replay-1fixture-replay-2fixture-replay-3" {
					t.Fatal("load should restore every chunk in the snapshot without publishing live deltas")
				}
			case "permission":
				// C2: use agy's recorded requests through the same ACP peer as the generic fixture.
				if tc.permission != "" {
					for _, check := range []struct {
						sample    int
						server    string
						tool      string
						allowAuto bool
					}{
						{0, mcpServerName, "load_tools", tc.permission == "auto"},
						{1, mcpServerName, "call_tool", tc.permission == "auto"},
						{0, "other", "load_tools", false},
					} {
						request, err := session.peer.Send("fixture/request_permission", map[string]any{"sample": check.sample, "server": check.server})
						if err != nil {
							t.Fatal(err)
						}
						wantOption := "deny"
						select {
						case f := <-frames:
							if check.allowAuto {
								var auto wire.PermissionAuto
								if f.Type != wire.TypePermissionAuto || f.Decode(&auto) != nil || auto.Decision != wire.DecisionAllowOnce ||
									auto.ClassKey != "mcp:"+mcpServerName+"/"+check.tool {
									t.Fatalf("unexpected auto permission: %s %+v", f.Type, auto)
								}
								wantOption = "allow"
							} else {
								var prompt wire.PermissionRequest
								if f.Type != wire.TypePermissionReq || f.Decode(&prompt) != nil {
									t.Fatalf("expected permission request, got %s", f.Type)
								}
								if err := session.Resolve(wire.PermissionResponse{ReqID: prompt.ReqID, Decision: wire.DecisionDenyOnce}); err != nil {
									t.Fatal(err)
								}
							}
						case <-ctx.Done():
							t.Fatal("permission flow did not emit a frame")
						}
						var result struct {
							Outcome struct{ Outcome, OptionID string }
						}
						if err := request.Wait(ctx, &result); err != nil || result.Outcome.Outcome != "selected" || result.Outcome.OptionID != wantOption || len(frames) != 0 {
							t.Fatalf("permission reply = %+v, want %s, extra frames=%d: %v", result, wantOption, len(frames), err)
						}
					}
					return
				}
				request, err := session.peer.Send("fixture/request_permission", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer request.Abandon()
				select {
				case f := <-frames:
					var req wire.PermissionRequest
					if f.Decode(&req) != nil || req.Vendor != vendor {
						t.Fatalf("permission request lost its vendor: %+v", req)
					}
				case <-ctx.Done():
					t.Fatal("permission request was not published")
				}
			}
		})
	}
}

//go:embed testdata/acp_models/*.json
var acpModelFixtures embed.FS

type acpFixtureCall struct {
	Method string
	Path   string
	PID    int
	Args   []string
	Env    string
	Params struct {
		ConfigID, Value, ModeID string
		Meta                    map[string]any `json:"_meta"`
	}
}

func runACPPeerFixture(ctx context.Context, mode string) {
	if os.Getenv("KITE_ACP_FAKE_ENTRY") == "main" {
		name := "antigravity-1.5.25"
		if mode == "grok_shape" || mode == "grok_switch" {
			name = "grok-1.0.104"
		}
		data, err := acpModelFixtures.ReadFile("testdata/acp_models/" + name + "-session-new.json")
		if err != nil {
			panic(err)
		}
		var fixture struct {
			AgentCapabilities json.RawMessage
			SessionNew        json.RawMessage
		}
		if err := json.Unmarshal(data, &fixture); err != nil {
			panic(err)
		}
		if mode == "dsh_shape" {
			fixture.SessionNew = json.RawMessage(dshRealSessionNew)
		}
		var response dshConfigResult
		var recorded struct {
			AutoModeError, AutoConfigError, XhighError acp.Error
			AutoModeOK                                 json.RawMessage
			AutoConfigOK                               dshConfigResult
			Carbon                                     dshConfigResult
		}
		sandboxCopy := os.Getenv("KITE_ACP_SANDBOX_COPY")
		if mode == "recorded_options" || mode == "recorded_refusal" || sandboxCopy != "" {
			data, err := acpModelFixtures.ReadFile("testdata/acp_models/antigravity-1.5.25-set-config.json")
			if err != nil {
				panic(err)
			}
			if err := json.Unmarshal(data, &recorded); err != nil {
				panic(err)
			}
		}
		if err := json.Unmarshal(fixture.SessionNew, &response); err != nil {
			panic(err)
		}
		if mode == "odd_model_id" {
			for i := range response.ConfigOptions {
				if response.ConfigOptions[i].Category == "model" {
					response.ConfigOptions[i].ID = "llm_model"
				}
			}
		}
		if mode == "mode_only" {
			response.ConfigOptions = []dshConfigOption{{ID: "mode", Category: "mode", CurrentValue: "default"}}
		}
		initialResponse := response
		type replayFrame struct {
			Marker string `json:"kite_recording"`
			Method string
			Params json.RawMessage
			Result json.RawMessage
		}
		var replay [][]replayFrame
		var prompt atomic.Int32
		cancelled := make(chan struct{}, 1)
		finishIngestTurn := make(chan struct{}, 1)
		if mode == "replay" {
			record, err := os.ReadFile(os.Getenv("KITE_ACP_FAKE_REPLAY"))
			if err != nil {
				panic(err)
			}
			workspace, _ := json.Marshal(os.Getenv("KITE_ACP_FAKE_WORKSPACE"))
			for _, line := range strings.Split(strings.TrimSpace(string(record)), "\n") {
				var row replayFrame
				if err := json.Unmarshal([]byte(strings.ReplaceAll(line, "/w/parity", string(workspace[1:len(workspace)-1]))), &row); err != nil {
					panic(err)
				}
				if row.Marker == "prompt" {
					replay = append(replay, nil)
				} else {
					replay[len(replay)-1] = append(replay[len(replay)-1], row)
				}
			}
		}
		var peer *acp.Peer
		var late dshConfigResult
		peer = acp.NewPeer(os.Stdout, os.Stdin, func(ctx context.Context, req acp.Request) (any, *acp.Error) {
			call := acpFixtureCall{Method: req.Method, Path: os.Args[0], PID: os.Getpid(), Args: os.Args[1:], Env: os.Getenv("KITE_ACP_FIXTURE_PERMISSION")}
			_ = json.Unmarshal(req.Params, &call.Params)
			trace, err := os.OpenFile(os.Getenv("KITE_ACP_FAKE_TRACE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				panic(err)
			}
			_ = json.NewEncoder(trace).Encode(call)
			_ = trace.Close()
			switch req.Method {
			case "initialize":
				if mode == "conv_ingest" {
					return json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"agentInfo":{"version":"1.5.25"}}`), nil
				}
				return map[string]any{"protocolVersion": 1, "agentCapabilities": fixture.AgentCapabilities, "agentInfo": map[string]string{"version": "1.5.25"}}, nil
			case "session/resume", "session/load":
				if mode == "conv_ingest" && req.Method == "session/load" {
					_ = peer.Notify("session/update", map[string]any{"sessionId": response.SessionID, "update": json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"native history"}}`)})
				}
				if mode == "resume_error" {
					return nil, &acp.Error{Code: -32603, Message: "session not found"}
				}
				fallthrough
			case "session/new":
				if req.Method == "session/new" {
					switch mode {
					case "slow_new":
						select {
						case <-time.After(45 * time.Second):
						case <-ctx.Done():
							return nil, nil
						}
					case "exit_before_new":
						os.Exit(3)
					case "login_required":
						return nil, &acp.Error{Code: -32000, Message: "login required"}
					case "reject_meta":
						if len(call.Params.Meta) > 0 {
							return nil, &acp.Error{Code: -32602, Message: "unsupported session metadata"}
						}
					case "hang":
						<-ctx.Done()
						return nil, nil
					case "slow_start":
						select {
						case <-time.After(50 * time.Millisecond):
						case <-ctx.Done():
						}
					}
				}
				if mode == "update_only" {
					update := map[string]any{"sessionUpdate": "config_option_update", "configOptions": response.ConfigOptions}
					_ = peer.Notify("session/update", map[string]any{"sessionId": response.SessionID, "update": update})
					return dshConfigResult{SessionID: response.SessionID}, nil
				}
				if mode == "resume_error" {
					var changed map[string]json.RawMessage
					_ = json.Unmarshal(fixture.SessionNew, &changed)
					changed["sessionId"], _ = json.Marshal(response.SessionID + "-replacement")
					return changed, nil
				}
				if mode == "mode_only" || mode == "odd_model_id" {
					return response, nil
				}
				return fixture.SessionNew, nil
			case "session/set_mode":
				if call.Params.ModeID == "auto" {
					if mode == "recorded_refusal" || sandboxCopy != "" && sandboxCopy != os.Args[0] {
						return nil, &recorded.AutoModeError
					}
					if len(recorded.AutoModeOK) > 0 {
						return recorded.AutoModeOK, nil
					}
				}
				if mode == "recorded_refusal" && call.Params.ModeID == "plan" {
					return nil, &acp.Error{Code: -32602, Message: "unsupported mode"}
				}
				return struct{}{}, nil
			case "session/set_config_option":
				if mode == "recorded_options" || mode == "recorded_refusal" {
					switch {
					case call.Params.ConfigID == "mode" && call.Params.Value == "auto" && mode == "recorded_refusal":
						return nil, &recorded.AutoConfigError
					case call.Params.ConfigID == "mode" && call.Params.Value == "auto":
						return recorded.AutoConfigOK, nil
					case call.Params.ConfigID == "model" && call.Params.Value == "gemini-4-carbon":
						response = recorded.Carbon
						return recorded.Carbon, nil
					case call.Params.ConfigID == "model":
						response = initialResponse
					case call.Params.ConfigID == "thought_level" && call.Params.Value == "xhigh":
						return nil, &recorded.XhighError
					}
				}
				refuse := os.Getenv("KITE_ACP_FAKE_REFUSE_SET")
				if refuse == "1" && mode == "revert_on_resume" || refuse == call.Params.ConfigID ||
					mode == "no_effort_model" && call.Params.Value == "gemini-helium" {
					return nil, &acp.Error{Code: -32603, Message: "cannot configure option"}
				}
				echo := response
				echo.ConfigOptions = slices.Clone(response.ConfigOptions)
				for i := range echo.ConfigOptions {
					if echo.ConfigOptions[i].ID == call.Params.ConfigID {
						echo.ConfigOptions[i].CurrentValue = call.Params.Value
						if mode == "odd_model_id" {
							echo.ConfigOptions[i].Options = nil
						}
					}
				}
				if mode == "no_effort_model" && call.Params.Value == "gemini-4-hydrogen" {
					// The recorded agy response with the depth option removed for this model.
					echo.ConfigOptions = slices.DeleteFunc(echo.ConfigOptions, func(option dshConfigOption) bool { return option.ID == "thought_level" })
				}
				if mode == "no_effort_model" && call.Params.Value == "gemini-pro-orchestrator-neon" {
					late = echo
					return response, nil
				}
				if mode == "no_effort_model" || mode == "grok_switch" || mode == "dsh_shape" || mode == "revert_on_resume" {
					response = echo
				}
				return echo, nil
			case "fixture/late_echo", "fixture/choices_only":
				if req.Method == "fixture/late_echo" {
					response = late
				} else {
					for i := range response.ConfigOptions {
						if response.ConfigOptions[i].ID == "model" {
							response.ConfigOptions[i].Options = response.ConfigOptions[i].Options[:2]
						}
					}
				}
				update := map[string]any{"sessionUpdate": "config_option_update", "configOptions": response.ConfigOptions}
				_ = peer.Notify("session/update", map[string]any{"sessionId": response.SessionID, "update": update})
				return struct{}{}, nil
			case "session/close":
				return struct{}{}, nil
			case "fixture/finish_ingest_turn":
				finishIngestTurn <- struct{}{}
				return struct{}{}, nil
			case "session/prompt":
				if mode == "conv_ingest" {
					n := prompt.Add(1)
					updates := []string{
						`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"before tool"}}`,
						`{"sessionUpdate":"tool_call","toolCallId":"read-file","title":"Read example.txt","kind":"read","status":"completed"}`,
						`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after"}}`,
						`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" tool"}}`,
					}
					switch n {
					case 4: // a question card that stays open after the turn, and an edit with a patch
						updates = []string{`{"sessionUpdate":"tool_call","toolCallId":"question","title":"mcp__` + mcpServerName + `__kite_ask_user","kind":"other","status":"completed","rawInput":{"question":"Keep going?","options":["Yes"],"multi":false}}`,
							`{"sessionUpdate":"tool_call","toolCallId":"edit","title":"Edit notes.txt","kind":"edit","status":"completed","content":[{"type":"diff","path":"/w/notes.txt","oldText":"old\n","newText":"new\n"}]}`}
					case 5: // a tool that never reports completion
						updates = []string{`{"sessionUpdate":"tool_call","toolCallId":"build","title":"Run build","kind":"execute","status":"pending"}`}
					}
					for i, update := range updates {
						if n == 1 && i == 3 {
							time.Sleep(time.Second) // the projection takes "after" before the rest arrives
						}
						_ = peer.Notify("session/update", map[string]any{"sessionId": response.SessionID, "update": json.RawMessage(update)})
					}
					if n == 3 {
						select {
						case <-finishIngestTurn:
						case <-ctx.Done():
							return nil, nil
						}
					}
					return json.RawMessage(`{"stopReason":"end_turn"}`), nil
				}
				if mode != "replay" {
					return nil, &acp.Error{Code: -32601, Message: req.Method}
				}
				n := int(prompt.Add(1)) - 1
				if n >= len(replay) {
					return nil, &acp.Error{Code: -32603, Message: "missing recorded prompt"}
				}
				for _, row := range replay[n] {
					switch {
					case row.Marker == "cancel":
						select {
						case <-cancelled:
						case <-time.After(10 * time.Second):
							return nil, &acp.Error{Code: -32603, Message: "missing recorded cancellation"}
						}
					case row.Method == "session/update":
						var params map[string]json.RawMessage
						if err := json.Unmarshal(row.Params, &params); err != nil {
							panic(err)
						}
						params["sessionId"], _ = json.Marshal(initialResponse.SessionID)
						if err := peer.Notify(row.Method, params); err != nil {
							return nil, &acp.Error{Code: -32603, Message: err.Error()}
						}
					case row.Result != nil:
						return row.Result, nil
					}
				}
				return nil, &acp.Error{Code: -32603, Message: "missing recorded prompt response"}
			default:
				return nil, &acp.Error{Code: -32601, Message: req.Method}
			}
		}, func(method string, _ json.RawMessage) {
			if mode == "replay" && method == "session/cancel" {
				select {
				case cancelled <- struct{}{}:
				default:
				}
			}
		})
		_ = peer.Serve(ctx)
		return
	}
	var authed atomic.Bool
	var peer *acp.Peer
	peer = acp.NewPeer(os.Stdout, os.Stdin, func(_ context.Context, req acp.Request) (any, *acp.Error) {
		var params struct {
			MethodID, ModeID, SessionID string
			Sample                      *int
			Server                      string
			MCPServers                  []struct {
				Name string
				Args []string
				Env  []struct{ Name, Value string }
			} `json:"mcpServers"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil {
			return nil, &acp.Error{Code: -32603, Message: "invalid ACP parameters"}
		}
		switch req.Method {
		case "initialize":
			return map[string]any{
				"protocolVersion": 1, "authMethods": []map[string]string{{"id": "fixture-auth"}},
				"agentCapabilities": map[string]any{"loadSession": mode == "load" || mode == "resume", "sessionCapabilities": map[string]bool{"resume": mode == "resume"}},
			}, nil
		case "authenticate":
			if mode != "authenticate" || params.MethodID != "fixture-auth" || authed.Swap(true) {
				return nil, &acp.Error{Code: -32603, Message: "unexpected authentication"}
			}
		case "session/set_mode":
			if mode == "permission" && (params.ModeID == "auto" || params.ModeID == "default") {
				return struct{}{}, nil
			}
			return nil, &acp.Error{Code: -32603, Message: "unexpected ACP mode request"}
		case "fixture/request_permission":
			if params.Sample != nil {
				data, err := acpModelFixtures.ReadFile("testdata/acp_models/antigravity-1.5.27-mcp-permission.json")
				var sample struct{ Requests []map[string]any }
				if err != nil || json.Unmarshal(data, &sample) != nil {
					return nil, &acp.Error{Code: -32603, Message: "invalid permission recording"}
				}
				record := sample.Requests[*params.Sample]
				record["sessionId"] = "native"
				call := record["toolCall"].(map[string]any)
				call["rawInput"].(map[string]any)["ServerName"] = params.Server
				// Each tool invocation has its own request id, even when reusing a sample.
				call["toolCallId"] = call["toolCallId"].(string) + ":" + params.Server
				var result json.RawMessage
				if err := peer.Call(ctx, "session/request_permission", record, &result); err != nil {
					return nil, &acp.Error{Code: -32603, Message: err.Error()}
				}
				return result, nil
			}
			params := json.RawMessage(`{"sessionId":"native","options":[{"optionId":"deny","name":"No","kind":"reject_once"}],"toolCall":{"toolCallId":"permission","title":"fixture approval","kind":"execute"}}`)
			_ = peer.Call(ctx, "session/request_permission", params, nil)
		case "session/new", "session/resume", "session/load":
			wantMethod := map[string]string{"load": "session/load", "resume": "session/resume"}[mode]
			if wantMethod == "" {
				wantMethod = "session/new"
			}
			if mode == "no_resume" || req.Method != wantMethod ||
				(req.Method != "session/new" && params.SessionID != "native") || (mode == "authenticate" && !authed.Load()) {
				return nil, &acp.Error{Code: -32603, Message: "unexpected session method: " + req.Method}
			}
			servers := params.MCPServers
			if len(servers) != 1 || servers[0].Name != mcpServerName || len(servers[0].Args) == 0 {
				return nil, &acp.Error{Code: -32603, Message: "missing stdio client tools"}
			}
			var sessionKey string
			for _, env := range servers[0].Env {
				if env.Name == mcpSessionKeyEnv {
					sessionKey = env.Value
				}
			}
			if sessionKey == "" || strings.Contains(strings.Join(servers[0].Args, " "), sessionKey) {
				return nil, &acp.Error{Code: -32603, Message: "session key must be present only in the server environment"}
			}
			switch mode {
			case "reject_tools":
				return nil, &acp.Error{Code: -32602, Message: mode + " " + egressValue}
			case "login_required":
				return nil, &acp.Error{Code: -32000, Message: mode + " " + egressValue}
			case "load":
				for i := 1; i <= 3; i++ {
					frame := `{"sessionId":"native","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fixture-replay-` + strconv.Itoa(i) + `"}}}`
					if err := peer.Notify("session/update", json.RawMessage(frame)); err != nil {
						return nil, &acp.Error{Code: -32603, Message: err.Error()}
					}
				}
			}
			return map[string]string{"sessionId": "native"}, nil
		default:
			return nil, &acp.Error{Code: -32601, Message: req.Method}
		}
		return struct{}{}, nil
	}, nil)
	_ = peer.Serve(ctx)
}

func TestACPConversationUploadsAndFinishesOnRestart(t *testing.T) {
	const sid, native = "s-acp-ingest", "ae67a542-17bc-43f1-bbc5-f00284d715e2"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
	t.Setenv("KITE_ACP_FAKE_MODE", "conv_ingest")
	t.Setenv("KITE_ACP_FAKE_TRACE", filepath.Join(dir, "trace.jsonl"))
	cfg := &Config{Archive: true, Workspace: dir, AgentBins: map[string]AgentSpec{"antigravity": {Bin: self}}}
	snapshots := make(chan wire.ConvSnapshot, 16)
	denials := make(chan wire.ConvSnapshotDenied, 4)
	p := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) {
		var snap wire.ConvSnapshot
		if f.Type == wire.TypeConvSnapshot && f.Decode(&snap) == nil {
			select {
			case snapshots <- snap:
			default:
			}
		}
		var denied wire.ConvSnapshotDenied
		if f.Type == wire.TypeConvSnapshotDenied && f.Decode(&denied) == nil {
			select {
			case denials <- denied:
			default:
			}
		}
	}, nil, zap.NewNop())
	t.Cleanup(p.CloseAll)
	blobs := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(blobs.Close)
	makeLink := func() *RelayLink {
		return &RelayLink{cfg: cfg, sup: p, log: zap.NewNop(), send: make(chan linkItem, 32), http: blobs.Client(), httpBase: blobs.URL}
	}
	link := makeLink()
	p.convLink = link
	var records atomic.Int32
	p.recordUpload = func(string, []byte) error { records.Add(1); return nil }
	if err := saveDurableJSON(p.deliveryDir(sid), "dsh-state", dshStateDoc{NativeID: native, Agent: "agy", Workspace: dir}); err != nil {
		t.Fatal(err)
	}
	link.onConvHelloAck([]string{"conv.store.v1"})
	if err := p.spawnACPSession(sid, cfg.AgentSpecFor("antigravity"), sessionMeta{agent: "agy", vendor: "antigravity", workspace: dir, transport: wire.SessionTransportACP}, true, true); err != nil {
		t.Fatal(err)
	}
	s := p.acpSessionFor(sid)
	next := func(typ wire.Type, v any) {
		t.Helper()
		select {
		case f := <-link.send:
			if f.Type != typ || f.Decode(v) != nil {
				t.Fatalf("expected %s, got %s", typ, f.Type)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("no ACP %s frame", typ)
		}
	}
	reply := func(typ wire.Type, v any) { f, _ := wire.NewFrame(typ, v); link.dispatch(f) }
	ack := func(b wire.ConvIngest) {
		reply("conv.ingest.ack", wire.ConvIngestAck{SessionID: sid, Batch: b.Batch, Through: b.Through, Result: "ok"})
	}
	var open wire.ConvStreamOpen
	next("conv.stream.open", &open)
	if open.Vendor != "antigravity" || open.Existing {
		t.Fatalf("live ACP open: %+v", open)
	}
	reply("conv.stream.state", wire.ConvStreamState{SessionID: sid, State: "live"})
	var committed []wire.ConvSeqID
	var maxSeq int64
	var tail string
	commit := func(it wire.ConvItem) {
		maxSeq = max(maxSeq, it.Seq)
		committed = append(committed, wire.ConvSeqID{Seq: it.Seq, Ver: it.Ver, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(it.ID)))})
	}
	for round := range 3 {
		if round == 2 {
			link.onConvHelloAck([]string{"conv.store.v1"})
			next("conv.stream.open", &open)
			reply("conv.stream.state", wire.ConvStreamState{SessionID: sid, State: "detached"})
		}
		if _, err := s.Submit("Run this turn", nil); err != nil {
			t.Fatal(err)
		}
		if round == 2 {
			eventuallyWithin(t, 5*time.Second, "ACP turn running", func() bool {
				_, state := s.proj.CurrentTurn()
				return state == "running"
			})
			epoch := s.proj.Epoch()
			link.onConvHelloAck([]string{"conv.store.v1"})
			next("conv.stream.open", &open)
			reply("conv.stream.state", wire.ConvStreamState{SessionID: sid, State: "backfilling", Cursor: &wire.ConvCursor{}, MaxSeq: maxSeq, Committed: committed})
			eventuallyWithin(t, 5*time.Second, "ACP renew waits for the current turn", func() bool {
				s.convStream.mu.Lock()
				defer s.convStream.mu.Unlock()
				return s.convStream.resyncDeferred || s.proj.Epoch() != epoch
			})
			if s.proj.Epoch() != epoch || len(link.send) != 0 {
				t.Fatal("ACP replay started while a turn was running")
			}
			if err := s.peer.Call(t.Context(), "fixture/finish_ingest_turn", nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		var texts, kinds []string
		var turn string
		for turn == "" || len(texts) < 2 {
			b := wire.ConvIngest{}
			next("conv.ingest", &b)
			for _, input := range b.Items {
				it := input.Item
				if strings.HasPrefix(it.ID, sid+":acp-replay:") {
					t.Fatal("session/load replay was uploaded")
				}
				kinds = append(kinds, it.Kind)
				commit(it)
				switch it.Kind {
				case "turn":
					if turn != "" || it.Ver != 2 || it.State != "done" {
						t.Fatalf("ACP turn was not sent once as a final version: %+v", it)
					}
					turn = strings.TrimPrefix(it.ID, sid+":turn:")
				case "text":
					texts = append(texts, it.ID)
				}
			}
			ack(b)
		}
		if !slices.Equal(texts, []string{sid + ":text:" + turn + ":1", sid + ":text:" + turn + ":2"}) || !slices.Contains(kinds, "user") {
			t.Fatalf("ACP turn %s uploaded kinds %v and text IDs %v", turn, kinds, texts)
		}
		tail = cmp.Or(tail, texts[1])
	}
	// 已入库的对话页向电脑要尾巴：只回入库位置之后的条目，不回整窗。
	reply(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: sid, RequestID: "tail-1", Tail: true})
	for got := false; !got; {
		select {
		case snap := <-snapshots:
			if snap.RequestID != "tail-1" {
				continue
			}
			got = true
			through, _ := s.convStream.active()
			if !snap.Tail || snap.Through == 0 || snap.Through != through {
				t.Fatalf("ACP tail request answered with a full window: tail=%t through=%d acked=%d items=%d", snap.Tail, snap.Through, through, len(snap.Items))
			}
			for _, it := range snap.Items {
				if it.Seq <= snap.Through {
					t.Fatalf("ACP tail carried stored sequence %d (through %d)", it.Seq, snap.Through)
				}
			}
		case <-time.After(6 * time.Second):
			t.Fatal("no ACP tail snapshot")
		}
	}
	link.onConvHelloAck([]string{"conv.store.v1"})
	next("conv.stream.open", &open)
	// 重连后入库流还在 opening：带编号的 Tail 按原请求号收到可重试的 snapshot_busy，不是会被网页丢掉的整窗。
	reply(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: sid, RequestID: "tail-opening", Tail: true})
	select {
	case d := <-denials:
		if d.RequestID != "tail-opening" || d.SessionID != sid || d.Reason != wire.ConvSnapshotDeniedBusy {
			t.Fatalf("ACP tail while opening was answered with %+v", d)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("ACP tail while opening got no answer")
	}
	reply("conv.stream.state", wire.ConvStreamState{SessionID: sid, State: "detached"})
	backfill := func(committed []wire.ConvSeqID) {
		link.onConvHelloAck([]string{"conv.store.v1"})
		next("conv.stream.open", &open)
		reply("conv.stream.state", wire.ConvStreamState{SessionID: sid, State: "backfilling", Cursor: &wire.ConvCursor{}, MaxSeq: maxSeq, Committed: committed})
	}
	backfill(committed)
	batch := wire.ConvIngest{}
	next("conv.ingest", &batch)
	if len(batch.Items) != 0 || !batch.CaughtUp {
		t.Fatalf("ACP same-object replay uploaded %d items, caughtUp=%t", len(batch.Items), batch.CaughtUp)
	}
	ack(batch)
	// 转入 streaming 以后再要尾巴：回 tail=true 的尾页。
	eventuallyWithin(t, 5*time.Second, "ACP stream streaming again", func() bool { _, active := s.convStream.active(); return active })
	reply(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: sid, RequestID: "tail-streaming", Tail: true})
	for got := false; !got; {
		select {
		case snap := <-snapshots:
			if snap.RequestID == "tail-streaming" {
				got = true
				if !snap.Tail {
					t.Fatalf("ACP tail after streaming resumed answered with a full window: items=%d", len(snap.Items))
				}
			}
		case <-time.After(6 * time.Second):
			t.Fatal("no ACP tail snapshot after streaming resumed")
		}
	}
	s.convStream.mu.Lock()
	incomplete := s.convStream.req.Incomplete
	s.convStream.mu.Unlock()
	if incomplete != "" {
		t.Fatalf("ACP replay after turn completion incorrectly marked incomplete: %q", incomplete)
	}
	// The relay holds only the first hand-off of the first turn's second text: the replay sends the whole text.
	partial := slices.Clone(committed)
	partial[slices.IndexFunc(partial, func(c wire.ConvSeqID) bool { return c.IDHash == fmt.Sprintf("%x", sha256.Sum256([]byte(tail))) })].Ver--
	backfill(partial)
	next("conv.ingest", &batch)
	if len(batch.Items) != 1 || batch.Items[0].Item.ID != tail || batch.Items[0].Item.Ver != 2 || batch.Items[0].Item.Text != "after tool" {
		t.Fatalf("ACP replay over a partly committed text sent %+v", batch.Items)
	}
	ack(batch)
	collectTurn := func() {
		for turn, b := false, (wire.ConvIngest{}); !turn; ack(b) {
			b = wire.ConvIngest{}
			next("conv.ingest", &b)
			for _, input := range b.Items {
				commit(input.Item)
				turn = turn || input.Item.Kind == "turn"
			}
		}
	}
	if _, err := s.Submit("Ask a question", nil); err != nil {
		t.Fatal(err)
	}
	collectTurn()
	live := s.patchBytes
	backfill(committed)
	batch = wire.ConvIngest{}
	next("conv.ingest", &batch)
	card := slices.ContainsFunc(s.proj.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items, func(it wire.ConvItem) bool { return it.MenuID == "ask-question" && it.State == wire.ConvWaitOpen })
	if len(batch.Items) != 0 || !batch.CaughtUp || !card || live == 0 || s.patchBytes != live {
		t.Fatalf("ACP replay with an open question card: items=%d caughtUp=%t card=%t patch bytes %d, live %d", len(batch.Items), batch.CaughtUp, card, s.patchBytes, live)
	}
	ack(batch)
	if _, err := s.Submit("Start a build", nil); err != nil {
		t.Fatal(err)
	}
	collectTurn()
	backfill(committed)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for end := (wire.ConvIngest{}); end.End == nil; ack(end) {
		end = wire.ConvIngest{}
		next("conv.ingest", &end)
	}
	state := wire.ConvStreamState{SessionID: sid, Cursor: &wire.ConvCursor{}, MaxSeq: maxSeq, Committed: committed}
	for _, truncated := range []bool{false, true} {
		if truncated {
			raw, err := os.ReadFile(s.rec.path)
			if err != nil || os.WriteFile(s.rec.path, append([]byte("{\"t\":1,\"kind\":\"truncated\"}\n"), raw...), 0o600) != nil {
				t.Fatal("could not prepend truncation marker")
			}
		}
		link = makeLink()
		link.onConvHelloAck([]string{"conv.store.v1"})
		next("conv.stream.open", &open)
		if !open.Existing || (open.Incomplete == "head_skipped") != truncated {
			t.Fatalf("ACP orphan open: %+v", open)
		}
		state.State = "live"
		reply("conv.stream.state", state)
		next("conv.ingest", &batch)
		if len(batch.Items) != 0 || batch.End == nil || batch.End.Complete == truncated {
			t.Fatalf("ACP orphan replay: truncated=%t items=%d end=%+v", truncated, len(batch.Items), batch.End)
		}
		ack(batch)
	}
	err = p.spawnACPSession("s-acp-start-failed", AgentSpec{Bin: filepath.Join(dir, "missing")}, sessionMeta{agent: "agy", vendor: "antigravity", workspace: dir, transport: wire.SessionTransportACP}, false, false)
	if _, open := p.convLink.convStreams.Load("s-acp-start-failed"); err == nil || open || records.Load() != 0 {
		t.Fatalf("ACP launch without a binary: err=%v, uploader left open=%t; legacy uploads=%d", err, open, records.Load())
	}
}

func TestDSHSessionCommandListsDeclaredMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	declare := []wire.SessionMCPListingServer{
		{Name: mcpServerName, Transport: "stdio", Source: "kite"},
		{Name: "app-fixture", Transport: "stdio", Source: "app"},
	}
	initialize := recordedDSHInitialize(t, "flash")
	handshake := func(vendor string) *acpSession {
		t.Helper()
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
		peer := acp.NewPeer(server, server, func(_ context.Context, req acp.Request) (any, *acp.Error) {
			switch req.Method {
			case "initialize":
				return initialize, nil
			case "session/new":
				return dshConfigResult{SessionID: "native"}, nil
			default:
				return nil, &acp.Error{Code: -32601}
			}
		}, nil)
		s := newACPSession(dshOptions{SessionID: vendor, Vendor: vendor, MCPDeclared: declare})
		s.peer = acp.NewPeer(client, client, nil, nil)
		go func() { _ = peer.Serve(ctx) }()
		go func() { _ = s.peer.Serve(ctx) }()
		if err := s.handshake(ctx, ""); err != nil {
			t.Fatal(err)
		}
		return s
	}
	dsh := handshake("deepseek")
	other := handshake("antigravity")
	if len(other.commands()) != 0 || slices.Contains(other.snapshotDSH(wire.ConvSnapshotRequest{}).Support.Features, wire.ConvFeatureCommandV1) {
		t.Fatal("non-DSH ACP must not advertise the command")
	}
	if snap := dsh.snapshotDSH(wire.ConvSnapshotRequest{}); len(snap.Support.Commands) != 1 || !slices.Contains(snap.Support.Features, wire.ConvFeatureCommandV1) {
		t.Fatalf("DSH snapshot is missing its command: %+v", snap.Support)
	}
	for _, session := range []*acpSession{dsh, other} {
		var runtime wire.SessionRuntimeOptions
		p := &ProcSupervisor{cfg: &Config{}, emit: func(f wire.Frame) {
			if f.Type == wire.TypeSessionRuntimeOptions && f.Decode(&runtime) != nil {
				t.Errorf("invalid runtime options frame: %+v", f)
			}
		}}
		meta := sessionMeta{agent: session.vendor, vendor: session.vendor, transport: wire.SessionTransportACP}
		p.prepareRuntimeOptions(session.id, meta, false, false)
		p.recordConnCommands(session.id, session.commands())
		frame, err := p.sessionStartedFrame(session.id, meta, false)
		var started wire.SessionStarted
		if err != nil || frame.Decode(&started) != nil || started.RuntimeOptions == nil ||
			!slices.Equal(started.RuntimeOptions.Commands, session.commands()) {
			t.Fatalf("session.started lost command capabilities: %+v, %v", started.RuntimeOptions, err)
		}
		p.changeSessionOptions(session.id, "fixture-model", "high", "user_switch", time.Now())
		if runtime.SessionID != session.id || !slices.Equal(runtime.Options.Commands, session.commands()) {
			t.Fatalf("runtime_options lost command capabilities: %+v", runtime)
		}
	}
	mcp := newMCPServer(nil, nil)
	ident, key, err := mcp.identities.issue(dsh.id, false)
	if err != nil {
		t.Fatal(err)
	}
	var response wire.SessionCommandResponse
	p := &ProcSupervisor{sessions: map[string]adapter.Session{dsh.id: dsh}, mcpIdentities: mcp.identities, emit: func(f wire.Frame) {
		if f.Type != wire.TypeSessionCommandResponse || f.Decode(&response) != nil {
			t.Errorf("invalid command response: %+v", f)
		}
	}}
	run := func(text string) wire.SessionCommandResponse {
		t.Helper()
		response = wire.SessionCommandResponse{}
		p.onSessionCommandRequest(wire.SessionCommandRequest{ReqID: "request", SessionID: dsh.id, Text: text})
		return response
	}

	client, server := net.Pipe()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	closed := make(chan struct{})
	go func() { serveMCPConn(ctx, server, mcp); close(closed) }()
	enc := json.NewEncoder(client)
	hello := map[string]any{"kiteHello": map[string]string{"sessionId": dsh.id, "sessionKey": key}}
	list := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}
	if err := enc.Encode(hello); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(list); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(client).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ident.toolsListReady:
	case <-ctx.Done():
		t.Fatal("bridge did not acknowledge its tool list")
	}
	got := run("/mcp")
	if got.State != "ok" || got.MCP == nil || len(got.MCP.Servers) != 2 ||
		got.MCP.Servers[0].State != "connected" || got.MCP.Servers[1].State != "connected_at_start" {
		t.Fatalf("open bridge returned %+v", got.MCP)
	}
	if got := run("/mcp " + mcpServerName); got.MCP == nil || len(got.MCP.Servers) != 1 || got.MCP.Servers[0].Name != mcpServerName {
		t.Fatalf("filter did not select a single server: %+v", got.MCP)
	}
	const args = `"a b"  c `
	if got := run("/mcp " + args); got.Args != args || got.MCP == nil || len(got.MCP.Servers) != 2 {
		t.Fatalf("arguments or fallback listing changed: %+v", got)
	}
	if got := run("/unknown"); got.State != "unknown_command" || len(got.Commands) != 1 || got.Commands[0].Name != "mcp" {
		t.Fatalf("unknown command result = %+v", got)
	}
	_ = client.Close()
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("bridge did not close")
	}
	got = run("/mcp")
	if got.MCP == nil || len(got.MCP.Servers) != 2 ||
		got.MCP.Servers[0].State != "not_connected" || got.MCP.Servers[0].Reason != "bridge_closed" {
		t.Fatalf("closed bridge returned %+v", got.MCP)
	}
}

func TestACPSessionStartAppliesSelectedModel(t *testing.T) {
	const selected, def = "gemini-4-carbon", "gemini-4-neon"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode, requested, machineDefault, configID, reason string
		key                                                     string // relay 声明了 model.key.v1：起会话帧里是这个规范键，对端收到的仍是 requested（原生值）
		keyed, resume, retry                                    bool
		permissionMode                                          wire.PermissionMode
		effort, effective, effortReason                         string
		permission, permissionSource, permissionReason          string
		startError                                              string
		sandbox                                                 string
	}{
		{name: "selection", mode: "agy_shape", requested: selected, configID: "model", permissionMode: "auto"},
		{name: "already_current", mode: "agy_shape", requested: def},
		{name: "outside_catalog", mode: "agy_shape", requested: "missing", reason: "not_listed"},
		{name: "default", mode: "agy_shape", resume: true},
		{name: "machine_default", mode: "agy_shape", machineDefault: selected},
		{name: "native_option_id", mode: "odd_model_id", requested: selected, configID: "llm_model"},
		{name: "resume", mode: "revert_on_resume", requested: selected, configID: "model", resume: true},
		{name: "resume_retries", mode: "revert_on_resume", requested: selected, configID: "model", resume: true, retry: true},
		{name: "selection_by_key", mode: "agy_shape", requested: selected, key: "google/gemini-4-carbon", configID: "model"},
		{name: "private_catalog", mode: "agy_shape", requested: selected, configID: "model", keyed: true},
		{name: "effort_applied", mode: "recorded_options", requested: selected, configID: "model", effort: "low", effective: "low"},
		{name: "effort_unlisted", mode: "recorded_options", requested: selected, configID: "model", effort: "xhigh", effective: "high", effortReason: "not_listed"},
		{name: "permission_refused", mode: "recorded_refusal", permissionMode: "auto", permission: "default", permissionSource: wire.RuntimePermissionFallback, permissionReason: "not_supported"},
		{name: "plan_refused", mode: "recorded_refusal", permissionMode: "plan", startError: "permission_mode_unsupported"},
		{name: "sandbox_factory_granted", mode: "agy_shape", sandbox: "grant", permission: "auto", permissionSource: wire.RuntimePermissionFactory},
		{name: "sandbox_factory_closed", mode: "agy_shape", sandbox: "none", permission: "bypassPermissions", permissionSource: wire.RuntimePermissionFactory},
	} {
		if tc.sandbox != "" && runtime.GOOS != "linux" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
			trace := filepath.Join(dir, "trace.jsonl")
			t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
			t.Setenv("KITE_ACP_FAKE_MODE", tc.mode)
			t.Setenv("KITE_ACP_FAKE_TRACE", trace)
			const agent, version = "antigravity", "reported-cli-version"
			cfg := &Config{Workspace: dir, Model: tc.machineDefault, AgentBins: map[string]AgentSpec{agent: {Bin: self}}}
			if tc.permissionMode != "" {
				t.Setenv("KITE_DAEMON_RELAY_URL", "ws://127.0.0.1")
				t.Setenv("KITE_DAEMON_PERMISSION_MODE_AGENTS", "")
				if err := os.Unsetenv("KITE_DAEMON_PERMISSION_MODE_AGENTS"); err != nil {
					t.Fatal(err)
				}
				defaults, err := loadConfig(false)
				if err != nil {
					t.Fatal(err)
				}
				cfg.PermissionModeAgents = defaults.PermissionModeAgents
				cfg.PermissionModeAgentsConfigured = defaults.PermissionModeAgentsConfigured
			}
			link := &RelayLink{cfg: cfg, modelsCache: newAgentModelsCache(), log: zap.NewNop(),
				send: make(chan linkItem, 64), agents: []wire.AgentInfo{{Name: agent, Installed: true, Version: version}}}
			starts := make(chan wire.SessionStarted, 4)
			startErrors := make(chan wire.SessionError, 4)
			var startedSeen atomic.Bool
			p := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) {
				if f.Type != wire.TypeSessionStarted && isCriticalDaemonEvent(f.Type) && !startedSeen.Load() {
					t.Errorf("reliable frame %s before session.started", f.Type)
				}
				if f.Type == wire.TypeSessionStarted {
					startedSeen.Store(true)
					var started wire.SessionStarted
					if f.Decode(&started) == nil {
						starts <- started
					}
				}
				if f.Type == wire.TypeSessionError {
					var failed wire.SessionError
					if f.Decode(&failed) == nil {
						startErrors <- failed
					}
				}
			}, nil, zap.NewNop())
			p.onACPModelsObserved = link.observeACPSessionModels
			p.permissionStartFailures.sandboxFS = &sandboxFS{}
			var sandboxBin string
			if tc.sandbox != "" {
				fs, src, copyPath, grant := sandboxTestBinaries(t, self)
				grant(tc.sandbox == "grant")
				cfg.AgentBins[agent] = AgentSpec{Bin: src}
				p.permissionStartFailures.sandboxFS = fs
				p.permissionStartFailures.withSandbox("none").record(agent, "v1.5.25", "auto", permissionRefused)
				sandboxBin = src
				if tc.sandbox == "grant" {
					sandboxBin = copyPath
				}
				t.Setenv("KITE_ACP_SANDBOX_COPY", copyPath)
			}
			t.Cleanup(p.CloseAll)
			cmd := wire.SessionStart{Agent: agent, Model: tc.requested, Effort: tc.effort, Workspace: dir, Transport: wire.SessionTransportACP, RunID: "start"}
			cmd.PermissionMode = tc.permissionMode
			if tc.key != "" {
				cmd.Model = tc.key
				p.modelKeys, p.modelCatalog = func() bool { return true }, func(string) []wire.ModelOption {
					return []wire.ModelOption{{Key: "google/gemini-4-neon", Provider: "google", Model: "gemini-4-neon", Native: "gemini-4-neon"},
						{Key: tc.key, Provider: "google", Model: selected, Native: selected}}
				}
			}
			if tc.name == "selection" {
				cmd.RequestedSessionID = "s_a87672f0-8a30-4754-b0f8-c17129a21ce0"
				link.sup = p
				settle := link.prepareDeliveryStart(cmd)
				defer settle()
				p.SetSessionStartedBarrier(func(_ context.Context, frame wire.Frame, _ time.Duration) error {
					ids, running, starting := p.helloSessionRuns()
					want := []wire.RunningRun{{SessionID: cmd.RequestedSessionID, RunID: cmd.RunID}}
					if len(ids) != 0 || len(running) != 0 || !slices.Equal(starting, want) {
						t.Fatalf("before ACK: running IDs=%v runs=%v starting=%v, want starting=%v", ids, running, starting, want)
					}
					p.emit(frame)
					return nil
				})
			}
			if tc.keyed {
				installEgressGuard(t, "")
				cmd.EphemeralEnv = map[string]string{"GEMINI_API_KEY": "fixture-provider-key"}
			}
			sid, err := p.StartAgent(cmd)
			if tc.startError != "" {
				if err == nil || len(starts) != 0 || len(startErrors) == 0 {
					t.Fatalf("start=%q, error=%v, started events=%d", sid, err, len(starts))
				}
				if failed := <-startErrors; failed.Code != tc.startError {
					t.Fatalf("session.error = %+v, want %s", failed, tc.startError)
				}
				// The daemon killed the agent itself: its exit must not turn the
				// refusal into agent_exited, nor add a second terminal error.
				var startup acpStartupError
				if errors.As(err, &startup) || !errors.Is(err, errACPPermissionUnsupported) || len(startErrors) != 0 {
					t.Fatalf("start error = %v (startup classification %+v), extra session.error=%d", err, startup, len(startErrors))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "selection" {
				ids, running, starting := p.helloSessionRuns()
				want := []wire.RunningRun{{SessionID: sid, RunID: cmd.RunID, Ready: true}}
				if !slices.Equal(ids, []string{sid}) || !slices.Equal(running, want) || len(starting) != 0 {
					t.Fatalf("after ACK: running IDs=%v runs=%v starting=%v, want running=%v", ids, running, starting, want)
				}
			}
			check := func(want, reason string) {
				t.Helper()
				select {
				case start := <-starts:
					if start.Model != want || reason != "" && !slices.Contains(start.UnappliedDetails, wire.UnappliedDetail{Code: "model", Reason: reason}) {
						t.Fatalf("unexpected session.started model=%q, details=%v", start.Model, start.UnappliedDetails)
					}
					if tc.effective != "" && (start.RuntimeOptions == nil || start.RuntimeOptions.Effort != tc.effective) {
						t.Fatalf("runtime effort = %+v, want %s", start.RuntimeOptions, tc.effective)
					}
					if tc.effortReason != "" && !slices.Contains(start.UnappliedDetails, wire.UnappliedDetail{Code: "effort", Reason: tc.effortReason}) {
						t.Fatalf("missing effort warning: %+v", start.UnappliedDetails)
					}
					if tc.permission != "" && (start.RuntimeOptions == nil || start.RuntimeOptions.Permission != tc.permission ||
						start.RuntimeOptions.PermissionSource != tc.permissionSource ||
						tc.permissionReason != "" && !slices.Contains(start.UnappliedDetails, wire.UnappliedDetail{Code: "permission", Reason: tc.permissionReason})) {
						t.Fatalf("unexpected permission snapshot: %+v, details=%+v", start.RuntimeOptions, start.UnappliedDetails)
					}
				default:
					t.Fatal("missing session.started")
				}
				data, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				pid, count, efforts := 0, 0, 0
				var modes []string
				for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
					var call acpFixtureCall
					if err := json.Unmarshal([]byte(line), &call); err != nil || pid != 0 && pid != call.PID {
						t.Fatalf("expected a single ACP process: %v", err)
					}
					pid = call.PID
					if tc.sandbox != "" && (call.Path != sandboxBin ||
						tc.sandbox == "none" && !slices.Equal(call.Args, []string{"--dangerously-skip-permissions", "acp"})) {
						t.Fatalf("unexpected sandbox launch: %+v", call)
					}
					if (tc.permissionMode == "auto" || tc.sandbox == "grant") && !slices.Equal(call.Args, []string{"acp"}) {
						t.Fatalf("unexpected auto launch arguments: %v", call.Args)
					}
					if call.Method == "session/set_mode" {
						modes = append(modes, call.Params.ModeID)
					}
					if call.Method == "session/set_config_option" {
						if call.Params.ConfigID == "thought_level" {
							if call.Params.Value != tc.effort {
								t.Fatalf("unexpected effort RPC: %+v", call)
							}
							efforts++
							continue
						}
						count++
						if call.Params.ConfigID != tc.configID || call.Params.Value != tc.requested {
							t.Fatalf("unexpected set_config_option: %+v", call)
						}
					}
				}
				if count != map[bool]int{true: 1}[tc.configID != ""] {
					t.Fatalf("set_config_option count=%d", count)
				}
				if efforts != map[bool]int{true: 1}[tc.effort != "" && tc.effortReason == ""] {
					t.Fatalf("thought_level RPC count = %d", efforts)
				}
				if (tc.permissionMode == "auto" || tc.sandbox == "grant") && !slices.Equal(modes, []string{"auto"}) ||
					tc.sandbox == "none" && slices.Contains(modes, "auto") {
					t.Fatalf("unexpected session/set_mode IDs for %s: %q", tc.name, modes)
				}
			}
			want, stored := def, tc.requested
			switch {
			case tc.reason != "" || tc.requested == "":
				stored = def
			default:
				want = tc.requested
			}
			if tc.key != "" {
				want = tc.key // session.started 回报规范键
			}
			check(want, tc.reason)
			state, err := loadDSHState(p.deliveryDir(sid))
			if err != nil || state.SelectedModel != stored {
				t.Fatalf("selected model was not durably recorded: %+v, %v", state, err)
			}
			if tc.permission != "" && tc.permissionMode != "" && (state.Identity.PermissionMode != wire.PermissionMode(tc.permission) ||
				!p.permissionStartFailures.skip(agent, "v1.5.25", string(tc.permissionMode))) {
				t.Fatalf("permission fallback was not recorded: %+v", state.Identity)
			}
			rec := link.modelsCache.data.Agents[agent]
			if tc.keyed && (len(rec.Models) != 0 || len(link.send) != 0) ||
				!tc.keyed && (len(rec.Models) != 8 || rec.CLIVer != version || len(link.send) != 1 || (<-link.send).Type != wire.TypeAgentsUpdated) {
				t.Fatalf("incorrect cache publication: %+v", rec)
			}
			if !tc.resume {
				return
			}
			for n := range 2 {
				if err := p.acpSessionFor(sid).Close(); err != nil {
					t.Fatal(err)
				}
				eventuallyWithin(t, 5*time.Second, "ACP process retired", func() bool { return p.acpSessionFor(sid) == nil })
				if err := os.WriteFile(trace, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				refused := tc.retry && n == 0
				t.Setenv("KITE_ACP_FAKE_REFUSE_SET", map[bool]string{true: "1"}[refused])
				if err := p.ResumeSession(wire.SessionResume{SessionID: sid, RunID: fmt.Sprintf("resume-%d", n)}); err != nil {
					t.Fatal(err)
				}
				if refused {
					check(def, "not_confirmed")
				} else {
					check(want, "")
				}
			}
		})
	}

	// DSH 起会话要走受管运行时，这里用 DSH 形态的对端走换模型真实入口：目录键进来，对端收到原始选项串，回执是键；目录里没有的键不打扰对端。
	t.Run("dsh_native_request", func(t *testing.T) {
		const flashRaw = `["deepseek-official","deepseek-flash"]`
		var session dshConfigResult
		if err := json.Unmarshal([]byte(dshRealSessionNew), &session); err != nil {
			t.Fatal(err)
		}
		client, peerSide := net.Pipe()
		root, initialize, sets := t.TempDir(), recordedDSHInitialize(t, "flash"), make(chan string, 4)
		row, _ := rowFor("deepseek-harness")
		s := newACPSession(dshOptions{Vendor: "deepseek-harness", Profile: row.acp, SessionID: "s-dsh-key", Workspace: root, Agent: "deepseek-harness",
			Log: zap.NewNop(), Emit: func(wire.Frame) {}, LedgerDir: filepath.Join(root, "ledger"), RecordsDir: filepath.Join(root, "records"),
			ModelKeyOn: func() bool { return true }})
		s.peer = acp.NewPeer(client, client, s.handleRequest, s.handleNotification)
		s.peer.AfterRespond = s.afterACPResponse
		t.Cleanup(func() { _ = s.ForceKill(); _ = peerSide.Close(); _ = client.Close() })
		go func() {
			_ = acp.NewPeer(peerSide, peerSide, func(_ context.Context, req acp.Request) (any, *acp.Error) {
				var params struct{ ConfigID, Value string }
				_ = json.Unmarshal(req.Params, &params)
				switch req.Method {
				case "initialize":
					return initialize, nil
				case "session/new":
					return session, nil
				case "session/set_config_option":
					sets <- params.Value
					echo := session
					echo.ConfigOptions = slices.Clone(session.ConfigOptions)
					for i := range echo.ConfigOptions {
						if echo.ConfigOptions[i].ID == params.ConfigID {
							echo.ConfigOptions[i].CurrentValue = params.Value
						}
					}
					return echo, nil
				}
				return struct{}{}, nil
			}, nil).Serve(t.Context())
		}()
		go func() { _ = s.peer.Serve(t.Context()) }()
		if err := s.handshake(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		sup := &ProcSupervisor{sessions: map[string]adapter.Session{s.id: s}, log: zap.NewNop(), emit: func(wire.Frame) {}, modelKeys: func() bool { return true }}
		got := sup.SwitchModel(wire.SessionSwitchModel{SessionID: s.id, RequestID: "sw-dsh", Model: "deepseek-official/deepseek-flash"})
		if got.Outcome != wire.SwitchOutcomeApplied || got.Model != "deepseek-official/deepseek-flash" || len(sets) != 1 || <-sets != flashRaw {
			t.Fatalf("DSH 对端应收到原始选项串、回执是键：%+v", got)
		}
		if bad := sup.SwitchModel(wire.SessionSwitchModel{SessionID: s.id, RequestID: "sw-missing", Model: "deepseek-official/missing"}); bad.Outcome != wire.SwitchOutcomeNotApplied || bad.Reason != wire.SwitchReasonModelNotListed || len(sets) != 0 {
			t.Fatalf("目录里没有的键应拒绝：%+v", bad)
		}
	})

	// 新 relay + 新 daemon：daemon 不缓存 DSH 的就绪目录，真实 StartAgent 不能因目录为空把 DSH 起会话拒成 model_not_listed
	// （relay 已按它手里的目录发原始选项串，daemon 对 DSH 直接放行）。能力位走真实的 RelayLink 开关。
	t.Run("dsh_start_not_gated_by_catalog", func(t *testing.T) {
		codes := make(chan string, 8)
		sup := NewProcSupervisor(t.Context(), &Config{MachineID: "m1"}, func(f wire.Frame) {
			var failed wire.SessionError
			if f.Type == wire.TypeSessionError && f.Decode(&failed) == nil {
				codes <- failed.Code
			}
		}, nil, zap.NewNop())
		t.Cleanup(sup.CloseAll)
		link := &RelayLink{cfg: &Config{}, log: zap.NewNop()}
		link.modelKeyCap.Store(true)
		sup.modelKeys = link.modelKeyOn
		_, err := sup.StartAgent(wire.SessionStart{Agent: "deepseek", Model: `["deepseek-official","deepseek-flash"]`, Workspace: t.TempDir()})
		if err != nil && err.Error() == wire.SwitchReasonModelNotListed {
			t.Fatalf("DSH 起会话被目录为空拒成了 model_not_listed：%v", err)
		}
		for len(codes) > 0 {
			if code := <-codes; code == wire.SwitchReasonModelNotListed {
				t.Fatalf("DSH 起会话发出了 model_not_listed 会话错误")
			}
		}
	})

	t.Run("factory_forms", func(t *testing.T) {
		for _, tc := range []struct {
			name, fixture string
			form          acpPermissionForm
			check         func([]acpFixtureCall) bool
		}{
			{"set_mode", "agy_shape", acpPermissionForm{setMode: "auto"}, func(calls []acpFixtureCall) bool {
				return slices.ContainsFunc(calls, func(c acpFixtureCall) bool { return c.Method == "session/set_mode" && c.Params.ModeID == "auto" })
			}},
			{"config_value", "agy_shape", acpPermissionForm{configValue: "accept-edits"}, func(calls []acpFixtureCall) bool {
				return slices.ContainsFunc(calls, func(c acpFixtureCall) bool {
					return c.Method == "session/set_config_option" && c.Params.ConfigID == "mode" && c.Params.Value == "accept-edits"
				})
			}},
			{"args", "agy_shape", acpPermissionForm{args: []string{"--fixture-permission"}, argsBefore: "acp"}, func(calls []acpFixtureCall) bool {
				return slices.Equal(calls[0].Args, []string{"--fixture-permission", "acp"})
			}},
			{"env", "agy_shape", acpPermissionForm{env: []string{"KITE_ACP_FIXTURE_PERMISSION=auto"}}, func(calls []acpFixtureCall) bool {
				return calls[0].Env == "auto"
			}},
			{"meta", "agy_shape", acpPermissionForm{sessionMeta: map[string]any{"autoMode": true}}, func(calls []acpFixtureCall) bool {
				return len(calls) == 2 && calls[1].Method == "session/new" && calls[1].Params.Meta["autoMode"] == true
			}},
			{"meta_refused", "reject_meta", acpPermissionForm{sessionMeta: map[string]any{"autoMode": true}}, func(calls []acpFixtureCall) bool {
				return len(calls) == 3 && calls[1].Method == "session/new" && calls[1].Params.Meta["autoMode"] == true &&
					calls[2].Method == "session/new" && len(calls[2].Params.Meta) == 0
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const agent = "antigravity"
				dir := t.TempDir()
				trace := filepath.Join(dir, "trace.jsonl")
				t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
				t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
				t.Setenv("KITE_ACP_FAKE_MODE", tc.fixture)
				t.Setenv("KITE_ACP_FAKE_TRACE", trace)
				original := agentRows[agent]
				row, profile := original, *original.acp
				profile.permissions = map[wire.PermissionMode]acpPermissionForm{"auto": tc.form}
				profile.permissionConfigID = "mode"
				profile.factory = []wire.PermissionMode{"auto"}
				row.acp = &profile
				agentRows[agent] = row
				t.Cleanup(func() { agentRows[agent] = original })

				start := make(chan wire.SessionStarted, 1)
				p := NewProcSupervisor(t.Context(), &Config{Workspace: dir, AgentBins: map[string]AgentSpec{agent: {Bin: self}}}, func(f wire.Frame) {
					if f.Type == wire.TypeSessionStarted {
						var event wire.SessionStarted
						if f.Decode(&event) == nil {
							start <- event
						}
					}
				}, nil, zap.NewNop())
				p.permissionStartFailures.sandboxFS = &sandboxFS{}
				t.Cleanup(p.CloseAll)
				cmd := wire.SessionStart{Agent: agent, Workspace: dir, Transport: wire.SessionTransportACP}
				if _, err := p.StartAgent(cmd); err != nil {
					t.Fatal(err)
				}
				event := <-start
				mode, source := "auto", wire.RuntimePermissionFactory
				if tc.fixture == "reject_meta" {
					mode, source = "default", wire.RuntimePermissionFallback
					if !p.permissionStartFailures.skip(agent, "v1.5.25", "auto") ||
						!slices.Contains(event.UnappliedDetails, wire.UnappliedDetail{Code: "permission", Reason: "not_supported"}) {
						t.Fatalf("metadata rejection not recorded: %+v", event.UnappliedDetails)
					}
				}
				if event.RuntimeOptions == nil || event.RuntimeOptions.Permission != mode || event.RuntimeOptions.PermissionSource != source {
					t.Fatalf("runtime permission = %+v", event.RuntimeOptions)
				}
				data, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				var calls []acpFixtureCall
				for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
					var call acpFixtureCall
					if err := json.Unmarshal([]byte(line), &call); err != nil {
						t.Fatal(err)
					}
					calls = append(calls, call)
				}
				if len(calls) == 0 || !tc.check(calls) {
					t.Fatalf("unexpected ACP trace: %+v", calls)
				}
			})
		}
	})

	t.Run("factory_refusal_and_explicit_auto", func(t *testing.T) {
		const agent = "antigravity"
		dir := t.TempDir()
		trace := filepath.Join(dir, "trace.jsonl")
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
		t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
		t.Setenv("KITE_ACP_FAKE_MODE", "recorded_refusal")
		t.Setenv("KITE_ACP_FAKE_TRACE", trace)
		original := agentRows[agent]
		row, profile := original, *original.acp
		profile.factory = []wire.PermissionMode{"auto", "bypassPermissions"}
		row.acp = &profile
		row.secretDelivery = []secretCheckRecord{{os: runtime.GOOS, permissionModes: []string{"auto"}, level: verifyReal}}
		agentRows[agent] = row
		t.Cleanup(func() { agentRows[agent] = original })

		starts := make(chan wire.SessionStarted, 4)
		p := NewProcSupervisor(t.Context(), &Config{Workspace: dir, AgentBins: map[string]AgentSpec{agent: {Bin: self}}}, func(f wire.Frame) {
			if f.Type == wire.TypeSessionStarted {
				var event wire.SessionStarted
				if f.Decode(&event) == nil {
					starts <- event
				}
			}
		}, nil, zap.NewNop())
		p.permissionStartFailures.sandboxFS = &sandboxFS{}
		p.SetMCPIdentities(newMCPIdentityRegistry())
		p.SetMCPEndpoint(filepath.Join(dir, "mcp.sock"), self)
		p.secretEligible = func(string, string, string) bool { return true }
		t.Cleanup(p.CloseAll)
		for _, tc := range []struct {
			request                    wire.PermissionMode
			mode, source               string
			setAuto, eligible, recheck bool
		}{
			{"", "default", wire.RuntimePermissionFallback, true, false, false},
			{"", "bypassPermissions", wire.RuntimePermissionFactory, false, false, false},
			{"auto", "default", wire.RuntimePermissionFallback, false, true, false},
			{"auto", "default", wire.RuntimePermissionFallback, true, true, true},
		} {
			if tc.recheck {
				p.permissionStartFailures.clearRefused(agent, "v1.5.25", "auto")
			}
			if tc.eligible {
				row.secretDelivery = []secretCheckRecord{{os: runtime.GOOS, permissionModes: []string{"default"}, level: verifyReal}}
				agentRows[agent] = row
			}
			if err := os.WriteFile(trace, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			id, err := p.StartAgent(wire.SessionStart{Agent: agent, Workspace: dir, Transport: wire.SessionTransportACP, PermissionMode: tc.request})
			if err != nil {
				t.Fatal(err)
			}
			var event wire.SessionStarted
			select {
			case event = <-starts:
			default:
				t.Fatal("missing session.started")
			}
			if event.RuntimeOptions == nil || event.RuntimeOptions.Permission != tc.mode || event.RuntimeOptions.PermissionSource != tc.source {
				t.Fatalf("request %q runtime options = %+v", tc.request, event.RuntimeOptions)
			}
			if tc.source == wire.RuntimePermissionFallback &&
				!slices.Contains(event.UnappliedDetails, wire.UnappliedDetail{Code: "permission", Reason: "not_supported"}) {
				t.Fatalf("fallback did not report the refusal: %+v", event.UnappliedDetails)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			var auto, bypass bool
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var call acpFixtureCall
				if err := json.Unmarshal([]byte(line), &call); err != nil {
					t.Fatal(err)
				}
				auto = auto || call.Method == "session/set_mode" && call.Params.ModeID == "auto"
				bypass = bypass || slices.Equal(call.Args, []string{"--dangerously-skip-permissions", "acp"})
			}
			if auto != tc.setAuto || bypass != (tc.mode == "bypassPermissions") ||
				!p.permissionStartFailures.skip(agent, "v1.5.25", "auto") ||
				agentAutoApproval(agent, "1.5.25", p.permissionStartFailures, true) != "allow_all" {
				t.Fatalf("request %q selected the wrong factory mode: %s", tc.request, data)
			}
			identity := p.mcpIdentities.lookup(id)
			if identity == nil {
				t.Fatal("missing session MCP identity")
			}
			identity.mu.Lock()
			eligible, reason := identity.secretEligible, identity.secretIneligible
			identity.mu.Unlock()
			if eligible != tc.eligible || tc.eligible && reason != "" {
				t.Fatalf("permission %s secret eligibility = %t (%s)", tc.mode, eligible, reason)
			}
			if err := p.acpSessionFor(id).Close(); err != nil {
				t.Fatal(err)
			}
			eventuallyWithin(t, 5*time.Second, "ACP process retired", func() bool { return p.acpSessionFor(id) == nil })
		}
	})
}

func TestACPPlanAndToolLocationsReachPanels(t *testing.T) {
	sink := &frameSink{}
	s := newACPSession(dshOptions{SessionID: "s-acp-panels", Vendor: "antigravity", Emit: sink.emit})
	t.Cleanup(func() { _ = s.Close() })
	s.turn = &dshTurn{key: "turn-panels"}
	const plan = `{"update":{"sessionUpdate":"plan","entries":[{"content":"read","priority":"high","status":"completed"},{"content":"edit","priority":"medium","status":"in_progress"},{"content":"check","priority":"low","status":"unknown"}]}}`
	s.handleNotification("session/update", json.RawMessage(plan))
	s.handleNotification("session/update", json.RawMessage(plan))
	var updates []wire.TodoUpdate
	for _, f := range sink.frames {
		if f.Type == wire.TypeTodoUpdate {
			var update wire.TodoUpdate
			if err := f.Decode(&update); err != nil {
				t.Fatal(err)
			}
			updates = append(updates, update)
		}
	}
	wantTodos := []wire.TodoItem{{Content: "read", Status: wire.TodoCompleted}, {Content: "edit", Status: wire.TodoInProgress}, {Content: "check", Status: wire.TodoPending}}
	if len(updates) != 1 || updates[0].SessionID != s.id || !slices.Equal(updates[0].Todos, wantTodos) {
		t.Errorf("todo.update = %+v, want one update with %+v", updates, wantTodos)
	}
	path, err := filepath.Abs("/w/a.go")
	if err != nil {
		t.Fatal(err)
	}
	toolCall := fmt.Sprintf(`{"update":{"sessionUpdate":"tool_call","toolCallId":"read-1","title":"Read","kind":"read","status":"in_progress","locations":[{"path":%q}]}}`, path)
	const toolUpdate = `{"update":{"sessionUpdate":"tool_call_update","toolCallId":"read-1","kind":"read","status":"completed"}}`
	for _, notification := range []string{toolCall, toolUpdate} {
		s.handleNotification("session/update", json.RawMessage(notification))
		items := s.proj.Snapshot(wire.ConvSnapshotRequest{}).Items
		if len(items) != 1 || items[0].Summary == nil || items[0].Summary.Path != path {
			t.Errorf("projected tool location after %s: %+v", notification, items)
		}
	}
	steps := `[{"title":"read again","status":"done"},{"title":"edit","status":"in_progress"},{"title":"check","status":"pending"}]`
	send := func(update, id, kind, title, steps string) {
		s.handleNotification("session/update", json.RawMessage(fmt.Sprintf(
			`{"update":{"sessionUpdate":%q,"toolCallId":%q,"kind":%q,"title":%q,"rawInput":{"steps":%s}}}`, update, id, kind, title, steps)))
	}
	send("tool_call", "steps-1", "other", " Run update_steps ", steps)
	send("tool_call_update", "steps-1", "other", "Run update_steps", steps)
	send("tool_call", "steps-2", "other", "update_steps", `[{"title":"changed","status":"completed"}]`)
	send("tool_call", "wrong-name", "other", "Run something_else", steps)
	send("tool_call", "wrong-kind", "execute", "Run update_steps", steps)
	send("tool_call", "bad-title", "other", "Run update_steps", `[{"title":1}]`)
	frames := parityFrames(sink, s.id, wire.TypeTodoUpdate)
	var first, second wire.TodoUpdate
	wantTodos[0].Content = "read again"
	if len(frames) != 3 || frames[1].Decode(&first) != nil || frames[2].Decode(&second) != nil ||
		!slices.Equal(first.Todos, wantTodos) || !slices.Equal(second.Todos, []wire.TodoItem{{Content: "changed", Status: wire.TodoCompleted}}) {
		t.Fatalf("expected two updates after plan, got %d: %+v %+v", len(frames), first.Todos, second.Todos)
	}
	items := s.proj.Snapshot(wire.ConvSnapshotRequest{}).Items
	if !slices.ContainsFunc(items, func(item wire.ConvItem) bool {
		return strings.HasSuffix(item.ID, ":steps-1") && item.ActionKind == wire.ConvActionTodo
	}) {
		t.Fatal("update_steps tool row did not become a todo action")
	}
}

func TestACPSessionSwitchesMidConversation(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		agent, vendor, mode, target, effortID string
		models, efforts                       []string
	}{
		{"agy", "antigravity", "no_effort_model", "gemini-4-carbon", "thought_level",
			[]string{"gemini-4-neon", "gemini-4-carbon", "gemini-helium", "gemini-4-hydrogen", "gemini-pro-orchestrator-neon", "gemini-pro-orchestrator", "claude-opus-5-5", "claude-sonnet-5-5"},
			[]string{"low", "medium", "high", "xhigh"}},
		{"grok", "grok", "grok_switch", "grok-4.7-build-fast", "reasoning_effort",
			[]string{"grok-4.7", "grok-4.7-build-fast", "grok-4.6", "grok-4.5"}, []string{"xhigh", "high", "medium", "low"}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			dir := t.TempDir()
			trace := filepath.Join(dir, "trace.jsonl")
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
			t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
			t.Setenv("KITE_ACP_FAKE_MODE", tc.mode)
			t.Setenv("KITE_ACP_FAKE_TRACE", trace)
			cfg := &Config{Workspace: dir, AgentBins: map[string]AgentSpec{tc.vendor: {Bin: self}}}
			starts := make(chan wire.SessionStarted, 2)
			updates := make(chan wire.SessionRuntimeOptions, 16)
			p := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) {
				switch f.Type {
				case wire.TypeSessionStarted:
					var start wire.SessionStarted
					if f.Decode(&start) == nil {
						starts <- start
					}
				case wire.TypeSessionRuntimeOptions:
					var update wire.SessionRuntimeOptions
					if f.Decode(&update) == nil && update.Options.Source == wire.RuntimeSourceUserSwitch {
						updates <- update
					}
				}
			}, nil, zap.NewNop())
			t.Cleanup(p.CloseAll)
			sid, err := p.StartAgent(wire.SessionStart{Agent: tc.agent, Workspace: dir, Transport: wire.SessionTransportACP, RunID: "start"})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := loadBaselineMeta(p.baselineDir(sid)); !ok {
				t.Fatal("ACP session did not capture its worktree baseline")
			}
			getStart := func() wire.SessionStarted {
				t.Helper()
				select {
				case start := <-starts:
					return start
				case <-time.After(5 * time.Second):
					t.Fatal("missing session.started")
					return wire.SessionStarted{}
				}
			}
			initial := getStart()
			values := func(choices []wire.RuntimeChoice) []string {
				out := make([]string, 0, len(choices))
				for _, choice := range choices {
					out = append(out, choice.Value)
				}
				return out
			}
			if initial.RuntimeOptions == nil || initial.RuntimeOptions.Choices == nil {
				t.Fatalf("session.started omitted ACP choices: %+v", initial.RuntimeOptions)
			}
			choices := initial.RuntimeOptions.Choices
			if !slices.Equal(values(choices.Models), tc.models) || !slices.Equal(values(choices.Efforts), tc.efforts) {
				t.Fatalf("ACP choices differ from recorded native choices: %+v", choices)
			}
			switchTo := func(id, model, effort string) wire.SessionSwitchResult {
				return p.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: id, Model: model, Effort: effort})
			}
			if got := switchTo("model", tc.target, ""); got.Outcome != wire.SwitchOutcomeApplied || got.Model != tc.target {
				t.Fatalf("model switch = %+v", got)
			}
			select {
			case update := <-updates:
				if update.Options.Model != tc.target || update.Options.Choices == nil {
					t.Fatalf("user_switch omitted model readback or choices: %+v", update)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing model switch readback")
			}
			selectedEffort := "low"
			if tc.agent == "grok" {
				selectedEffort = "medium"
			}
			if got := switchTo("effort", "", selectedEffort); got.Outcome != wire.SwitchOutcomeApplied || got.Effort != selectedEffort || got.Model != tc.target {
				t.Fatalf("effort switch = %+v", got)
			}
			if got := switchTo("outside", "missing", ""); got.Outcome != wire.SwitchOutcomeNotApplied || got.Reason != wire.SwitchReasonModelNotListed {
				t.Fatalf("out-of-catalog model = %+v", got)
			}
			checkTrace := func() {
				t.Helper()
				data, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				var calls []string
				for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
					var call acpFixtureCall
					if err := json.Unmarshal([]byte(line), &call); err != nil {
						t.Fatal(err)
					}
					if call.Method == "session/set_config_option" {
						calls = append(calls, call.Params.ConfigID+"="+call.Params.Value)
					}
				}
				if !slices.Equal(calls, []string{"model=" + tc.target, tc.effortID + "=" + selectedEffort}) {
					t.Fatalf("set_config_option calls = %v", calls)
				}
			}
			checkTrace()
			s := p.acpSessionFor(sid)
			s.mu.Lock()
			s.state = dshStarting
			s.mu.Unlock()
			got := switchTo("not-ready", tc.target, "high")
			s.mu.Lock()
			s.state = dshIdle
			s.mu.Unlock()
			if got.Outcome != wire.SwitchOutcomeNotApplied || got.Reason != wire.SwitchReasonSessionBusy {
				t.Fatalf("starting ACP switch = %+v", got)
			}
			resume := func(run, refuse string) wire.SessionStarted {
				t.Helper()
				if err := p.acpSessionFor(sid).Close(); err != nil {
					t.Fatal(err)
				}
				eventuallyWithin(t, 5*time.Second, "ACP process retired", func() bool { return p.acpSessionFor(sid) == nil })
				t.Setenv("KITE_ACP_FAKE_REFUSE_SET", refuse)
				if err := os.WriteFile(trace, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := p.ResumeSession(wire.SessionResume{SessionID: sid, RunID: run, KeySource: wire.AgentKeySourceLocal}); err != nil {
					t.Fatal(err)
				}
				return getStart()
			}
			for _, refuse := range []string{tc.effortID} {
				failed := resume("refused-"+refuse, refuse)
				code := "effort"
				if refuse == "model" {
					code = "model"
				}
				if !slices.Contains(failed.UnappliedDetails, wire.UnappliedDetail{Code: code, Reason: "not_confirmed"}) {
					t.Fatalf("refused reapply was not reflected in session.started: %+v", failed)
				}
				st, err := loadDSHState(p.deliveryDir(sid))
				if err != nil || st.SelectedModel != tc.target || st.SelectedEffort != selectedEffort {
					t.Fatalf("refused reapply changed durable selection: %+v, %v", st, err)
				}
			}
			start := resume("resume", "")
			if start.RuntimeOptions == nil || start.RuntimeOptions.Model != tc.target || start.RuntimeOptions.Effort != selectedEffort {
				t.Fatalf("resume did not restore model and effort: %+v", start.RuntimeOptions)
			}
			checkTrace()
			if tc.mode == "no_effort_model" {
				const noEffort, delayed = "gemini-4-hydrogen", "gemini-pro-orchestrator-neon"
				if got := switchTo("refused", "gemini-helium", ""); got.Outcome != wire.SwitchOutcomeNotApplied || got.Reason != wire.SwitchReasonNotApplied {
					t.Fatalf("native rejection = %+v", got)
				}
				if got := switchTo("no-effort", noEffort, ""); got.Outcome != wire.SwitchOutcomeApplied || got.Effort != "" {
					t.Fatalf("model without depth = %+v", got)
				}
				findUpdate := func(match func(wire.RuntimeOptions) bool) {
					t.Helper()
					timeout := time.After(5 * time.Second)
					for {
						select {
						case update := <-updates:
							if match(update.Options) {
								return
							}
						case <-timeout:
							t.Fatal("missing ACP readback frame")
						}
					}
				}
				findUpdate(func(o wire.RuntimeOptions) bool {
					return o.Model == noEffort && o.ClearEffort && o.Choices != nil && len(o.Choices.Efforts) == 0
				})
				if got := switchTo("late-echo", delayed, ""); got.Outcome != wire.SwitchOutcomeUnconfirmed {
					t.Fatalf("mismatched readback must be unconfirmed: %+v", got)
				}
				peer := p.acpSessionFor(sid).peer
				if err := peer.Call(t.Context(), "fixture/late_echo", nil, nil); err != nil {
					t.Fatal(err)
				}
				findUpdate(func(o wire.RuntimeOptions) bool { return o.Model == delayed })
				st, err := loadDSHState(p.deliveryDir(sid))
				if err != nil || st.SelectedModel != delayed || st.SelectedEffort != "" {
					t.Fatalf("late echo did not persist the selection: %+v, %v", st, err)
				}
				if err := peer.Call(t.Context(), "fixture/choices_only", nil, nil); err != nil {
					t.Fatal(err)
				}
				findUpdate(func(o wire.RuntimeOptions) bool { return o.Choices != nil && len(o.Choices.Models) == 2 })
			}
		})
	}
}
