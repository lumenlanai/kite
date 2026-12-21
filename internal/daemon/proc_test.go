package daemon

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestStartAgentPermissionFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	for _, tc := range []struct {
		name, agent, mode, source, detail, failure string
		disable, rejectHelp, earlyExit             bool
	}{
		{name: "factory_unavailable", agent: "kilo", rejectHelp: true, source: wire.RuntimePermissionFallback, detail: "version_too_old"},
		{name: "disabled_relaxing_mode", agent: "kilo", mode: "auto", disable: true, source: wire.RuntimePermissionFallback},
		{name: "missing_relaxing_mode", agent: "kilo", mode: "yolo", source: wire.RuntimePermissionFallback, detail: "not_supported"},
		{name: "carrier_cannot_apply_relaxing_mode", agent: "kilo", mode: "yolo", source: wire.RuntimePermissionFallback, detail: "not_supported"},
		{name: "cli_refuses_relaxing_mode", agent: "kilo", mode: "auto", rejectHelp: true, source: wire.RuntimePermissionFallback, detail: "version_too_old"},
		{name: "factory_early_exit", agent: "kilo", earlyExit: true, source: wire.RuntimePermissionFallback, detail: "version_too_old"},
		{name: "disabled_narrowing_mode", agent: "kilo", mode: "attended", disable: true, failure: "permission_mode_disabled"},
		{name: "attended_native_approval", agent: "auggie", mode: "attended", source: wire.RuntimePermissionMachine},
		{name: "attended_native_no_prompt", agent: "pi", mode: "attended", failure: "permission_mode_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "carrier_cannot_apply_relaxing_mode" {
				original := agentRows[tc.agent]
				row := original
				row.acp = &acpProfile{permissions: map[wire.PermissionMode]acpPermissionForm{"yolo": {setMode: "yolo"}}}
				agentRows[tc.agent] = row
				t.Cleanup(func() { agentRows[tc.agent] = original })
			}
			dir := t.TempDir()
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
			bin := filepath.Join(dir, "fixture-cli")
			script := "#!/bin/sh\n"
			script += "case \"$*\" in\n  --version) echo 1.2.3; exit 0;;\n"
			if tc.rejectHelp {
				script += "  *--help*) exit 2;;\n"
			} else {
				script += "  *--help*) exit 0;;\n"
			}
			if tc.earlyExit {
				script += "  --auto*) exit 2;;\n"
			}
			script += "esac\nexit 0\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			sink := &frameSink{}
			cfg := &Config{Workspace: dir, AgentBins: map[string]AgentSpec{tc.agent: {Bin: bin}}, PermissionModeAgentsConfigured: tc.disable}
			p := NewProcSupervisor(t.Context(), cfg, sink.emit, nil, zap.NewNop())
			t.Cleanup(func() { releaseAndWaitTestSessions(t, p, p.CloseAll) })
			cmd := wire.SessionStart{Agent: tc.agent, Workspace: dir, PermissionMode: wire.PermissionMode(tc.mode)}
			start := func() (wire.SessionStarted, wire.SessionError, error) {
				t.Helper()
				_, err := p.StartAgent(cmd)
				if !waitGroupTimeout(&p.sessWG, 5*time.Second) {
					t.Fatal("fixture PTY did not exit")
				}
				sink.mu.Lock()
				defer sink.mu.Unlock()
				var started wire.SessionStarted
				var failed wire.SessionError
				for _, frame := range sink.frames {
					switch frame.Type {
					case wire.TypeSessionStarted:
						if decodeErr := frame.Decode(&started); decodeErr != nil {
							t.Fatal(decodeErr)
						}
					case wire.TypeSessionError:
						if decodeErr := frame.Decode(&failed); decodeErr != nil {
							t.Fatal(decodeErr)
						}
					}
				}
				sink.frames = nil
				return started, failed, err
			}
			started, failed, err := start()
			if tc.failure != "" {
				if err == nil || started.SessionID != "" || failed.Code != tc.failure {
					t.Fatalf("start=%+v, failure=%+v, err=%v", started, failed, err)
				}
				return
			}
			if tc.earlyExit {
				if err != nil || started.RuntimeOptions == nil || started.RuntimeOptions.Permission != "auto" ||
					!p.permissionStartFailures.skip(tc.agent, "v1.2.3", "auto") {
					t.Fatalf("factory early exit was not recorded: %+v, %v", started.RuntimeOptions, err)
				}
				started, _, err = start()
			}
			if err != nil || started.RuntimeOptions == nil || started.RuntimeOptions.Permission != "default" ||
				started.RuntimeOptions.PermissionSource != tc.source {
				t.Fatalf("runtime options = %+v, err=%v", started.RuntimeOptions, err)
			}
			if tc.source == wire.RuntimePermissionFallback &&
				!slices.Contains(started.UnappliedDetails, wire.UnappliedDetail{Code: "permission", Reason: tc.detail}) {
				t.Fatalf("missing fallback reason %q: %+v", tc.detail, started.UnappliedDetails)
			}
		})
	}
}

func TestClaudeInteractiveLogin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "claude")
	const cli = `#!/bin/sh
case "$1" in
  --version) printf '2.1.0 (Claude Code)\n'; exit 0 ;;
  --help) exit 0 ;;
esac
if [ "$CLAUDE_CODE_OAUTH_TOKEN" = "fixture" ]; then
  printf 'inherited-login-token\n'
fi
case " $* " in *" --model claude-sonnet-5-5 "*) printf 'native-model-arg\n';; esac
`
	if err := os.WriteFile(bin, []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		token  string
		model  string // relay 声明了 model.key.v1：起会话帧里是规范键，启动参数里必须是目录的原生值
		resume bool
	}{
		{name: "no_credentials"},
		{name: "start_with_token", token: "fixture"},
		{name: "start_with_model_key", token: "fixture", model: "anthropic/claude-sonnet-5-5"},
		{name: "resume_with_token", token: "fixture", resume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			workspace := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("ANTHROPIC_API_KEY", "")
			t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
			t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tc.token)
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))

			sink := &frameSink{}
			sup := NewProcSupervisor(t.Context(), &Config{
				ClaudeBin: bin, MachineID: "m1", TUIResume: true, PermissionModeAgentsConfigured: true,
			}, sink.emit, nil, zap.NewNop())
			t.Cleanup(func() { releaseAndWaitTestSessions(t, sup, sup.CloseAll) })
			if tc.token != "" {
				// 这个 CLI 上次已拒绝 --mcp-config：这次启动前就滤掉，云鸢工具没装上随 started 报出。
				sup.SetMCPEndpoint(filepath.Join(home, "mcp.sock"), bin)
				sup.SetMCPIdentities(newMCPIdentityRegistry())
				resolved, _ := filepath.EvalSymlinks(bin)
				refusal := flagRefusalKey{resolved, "v2.1.0", "--mcp-config"}
				launchRefusalCache.Store(refusal, flagRefusalEntry{reason: "managed_refused"})
				t.Cleanup(func() { launchRefusalCache.Delete(refusal) })
			}

			var sid string
			var err error
			if tc.resume {
				sid = "s_claude_resume"
				err = sup.state.upsertChecked(persistedSession{
					SessionID: sid, Agent: "claude", Vendor: "claude-code", Workspace: workspace,
					ResumeKey: "4f37ce3c-3636-4118-85e2-53baee121368", CleanExit: true, Ended: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				err = sup.ResumeSession(wire.SessionResume{SessionID: sid})
			} else {
				if tc.model != "" {
					sup.modelKeys, sup.modelCatalog = func() bool { return true }, func(string) []wire.ModelOption {
						return []wire.ModelOption{{Key: "anthropic/claude-sonnet-5-5", Provider: "anthropic", Model: "claude-sonnet-5-5", Native: "claude-sonnet-5-5"}}
					}
				}
				sid, err = sup.StartAgent(wire.SessionStart{Agent: "claude", Workspace: workspace, Model: tc.model})
			}
			if !waitGroupTimeout(&sup.sessWG, 5*time.Second) {
				t.Fatal("fixture PTY did not exit")
			}
			sink.mu.Lock()
			frames := append([]wire.Frame(nil), sink.frames...)
			sink.mu.Unlock()
			var started wire.SessionStarted
			var sessionErr wire.SessionError
			var output strings.Builder
			for _, frame := range frames {
				var decodeErr error
				switch frame.Type {
				case wire.TypeSessionStarted:
					decodeErr = frame.Decode(&started)
				case wire.TypeSessionError:
					decodeErr = frame.Decode(&sessionErr)
				case wire.TypeTermOutput:
					var out wire.TermOutput
					if decodeErr = frame.Decode(&out); decodeErr == nil {
						var data []byte
						data, decodeErr = base64.StdEncoding.DecodeString(out.DataB64)
						output.Write(data)
					}
				}
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
			}
			wantStatus := wire.AgentAccountStatusDetected
			if tc.token == "" {
				wantStatus = wire.AgentAccountStatusNotLoggedIn
				if err == nil || sid != "" || sessionErr.Code != "agent_not_logged_in" || started.SessionID != "" {
					t.Errorf("start without credentials: session=%q started=%q error code=%q err=%v", sid, started.SessionID, sessionErr.Code, err)
				}
			} else {
				if err != nil || sessionErr.Code != "" {
					t.Fatalf("interactive login with only an OAuth token: error code=%q err=%v", sessionErr.Code, err)
				}
				if sid == "" || started.SessionID != sid || !started.TUI || started.Resumed == nil || *started.Resumed != tc.resume {
					t.Errorf("unexpected session.started for %q (resuming=%v): %+v", sid, tc.resume, started)
				}
				if !strings.Contains(output.String(), "inherited-login-token") {
					t.Error("PTY child did not receive the inherited OAuth token")
				}
				if tc.model != "" && (!strings.Contains(output.String(), "native-model-arg") || started.Model != tc.model || started.RuntimeOptions == nil || started.RuntimeOptions.Model != tc.model || started.RuntimeOptions.Provider != "anthropic") {
					t.Errorf("model key must reach the PTY as its native value and come back as a key: output=%q started=%+v", output.String(), started)
				}
				if started.ToolsAttached == nil || *started.ToolsAttached ||
					slices.ContainsFunc(started.UnappliedDetails, func(d wire.UnappliedDetail) bool { return d.Code == "kite_tools" }) {
					t.Errorf("filtered Kite tools must start detached, not as an unapplied setting: attached=%v details=%+v", started.ToolsAttached, started.UnappliedDetails)
				}
			}
			info := probeOneAgent(t.Context(), "claude-code", []string{bin})
			if !info.Installed || info.AccountStatus != wantStatus {
				t.Errorf("device agent installed=%v account status=%q, want installed and %q", info.Installed, info.AccountStatus, wantStatus)
			}
		})
	}
}

// fakeSession 是个最小 adapter.Session 桩，记下被下发的 prompt（验「拒发 vs 发出」）。
type fakeSession struct {
	id      string
	prompts []wire.SessionPrompt
}

func (s *fakeSession) ID() string { return s.id }
func (s *fakeSession) Run()       {}
func (s *fakeSession) Prompt(p wire.SessionPrompt) error {
	s.prompts = append(s.prompts, p)
	return nil
}
func (s *fakeSession) Resolve(wire.PermissionResponse) error    { return nil }
func (s *fakeSession) AnswerQuestion(wire.QuestionAnswer) error { return nil }
func (s *fakeSession) Stop() error                              { return nil }
func (s *fakeSession) Close() error                             { return nil }

var _ adapter.Session = (*fakeSession)(nil)
