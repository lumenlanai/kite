package daemon

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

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
`
	if err := os.WriteFile(bin, []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		token  string
		resume bool
	}{
		{name: "no_credentials"},
		{name: "start_with_token", token: "fixture"},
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
				sid, err = sup.StartAgent(wire.SessionStart{Agent: "claude", Workspace: workspace})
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
