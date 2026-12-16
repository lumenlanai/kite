//go:build !windows

package daemon

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestRealCLINewVendorConformance(t *testing.T) {
	requireRealCLI(t)
	t.Run("qwen", func(t *testing.T) {
		realQwenProvider(t)
		runRealCLIPTYMember(t, "qwen-code")
	})
	t.Run("vibe", func(t *testing.T) {
		if os.Getenv("DEEPSEEK_API_KEY") == "" {
			t.Fatal("Vibe requires the DeepSeek test key in its environment")
		}
		home := t.TempDir()
		t.Cleanup(func() {
			if err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
				if err == nil && entry.IsDir() {
					return os.Chmod(path, 0o700)
				}
				return err
			}); err != nil {
				t.Error("could not make the isolated Vibe cache removable")
			}
		})
		t.Setenv("HOME", home)
		t.Setenv("VIBE_HOME", home)
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("active_model = \"deepseek-flash\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertRealSettingsStable(t, "config.toml")
		t.Setenv("VIBE_PROVIDERS", `[{"name":"deepseek","api_base":"https://api.deepseek.com/v1","api_key_env_var":"DEEPSEEK_API_KEY"}]`)
		t.Setenv("VIBE_MODELS", `[{"name":"deepseek-flash","provider":"deepseek","alias":"deepseek-flash"}]`)
		t.Setenv("VIBE_TOOLS", `{"lumenlan_kite_search_memory":{"permission":"always"},"lumenlan_kite_request_decision":{"permission":"always"},"lumenlan_kite_submit_work_report":{"permission":"always"}}`)
		runRealCLIPTYMember(t, "mistral-vibe")
	})
	t.Run("pi", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
		runRealCLIPTYMember(t, "pi")
	})
	t.Run("qoder", func(t *testing.T) {
		assertRealSettingsStable(t, filepath.Join(".qoder", "settings.json"))
		runRealCLIPTYMember(t, "qoder")
	})
}

func realQwenProvider(t *testing.T) {
	t.Helper()
	key := os.Getenv("DEEPSEEK_API_KEY")
	if key == "" {
		t.Fatal("Qwen Code requires the DeepSeek test key in its environment")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	settings := filepath.Join(home, "system-settings.json")
	const fixtureSettings = `{"$version":4,"general":{"enableAutoUpdate":false},
		"permissions":{"allow":["mcp__lumenlan__kite_search_memory","mcp__lumenlan__kite_request_decision","mcp__lumenlan__kite_submit_work_report"]}}`
	if err := os.WriteFile(settings, []byte(fixtureSettings), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", settings)
	assertRealSettingsStable(t, "system-settings.json")
	t.Setenv("OPENAI_API_KEY", key)
	t.Setenv("OPENAI_BASE_URL", "https://api.deepseek.com")
	t.Setenv("OPENAI_MODEL", "deepseek-flash")
}

func runRealCLIPTYMember(t *testing.T, vendor string) {
	t.Helper()
	spec, ok := wire.VendorSpecByName(vendor)
	if !ok || len(spec.Bins) == 0 {
		t.Fatalf("no CLI registered for %s", vendor)
	}
	if _, ok := resolveAgentBin(preferredRunnableAgentBin(vendor, spec.Bins[0])); !ok {
		t.Fatalf("CLI not installed: %s", vendor)
	}
	home, _, _, _ := dshRealDirs(t)
	sessionID := "s_" + uuid.NewString()
	var delegate *dshRealMCPDelegate
	r := startRealDeliveryRigWith(t, vendor, zap.NewNop(), func(r *realDeliveryRig) {
		r.requireReal, r.allowIsolatedTrust = true, true
		r.actionRole, r.requestedSessionID = wire.ActionRoleWorker, sessionID
		if _, _, ok := permissionSpecFor(vendor).permissionArgs(string(wire.PermissionModeAttended)); ok {
			r.permissionMode = wire.PermissionModeAttended
		}
		if vendor == "qwen-code" {
			launch := r.sup.cfg.AgentBins[vendor]
			r.permissionMode = "auto-edit"
			launch.ExtraArgs = []string{"--auth-type", "openai"}
			r.sup.cfg.AgentBins[vendor] = launch
		}
		if vendor == "pi" {
			launch := r.sup.cfg.AgentBins[vendor]
			launch.ExtraArgs = []string{"--no-approve", "--no-context-files", "--tools", "write,mcp__lumenlan__*", "--provider", "deepseek", "--model", "deepseek-flash"}
			r.sup.cfg.AgentBins[vendor] = launch
		}
		if vendor == "qoder" {
			launch := r.sup.cfg.AgentBins[vendor]
			if bin := os.Getenv("KITE_REAL_CLI_QODER_BIN"); bin != "" {
				launch.Bin = bin
			}
			launch.ExtraArgs = []string{"--strict-mcp-config", "--allowed-mcp-server-names", "lumenlan", "--allowed-tools",
				"mcp__lumenlan__kite_search_memory,mcp__lumenlan__kite_request_decision,mcp__lumenlan__kite_submit_work_report", "--model", "lite"}
			r.sup.cfg.AgentBins[vendor] = launch
		}
		endpoint, bridge, toolDelegate := startRealCLIWorkTools(t, r.sup.ctx, home, sessionID, nil)
		if key := []byte(os.Getenv("DEEPSEEK_API_KEY")); len(key) > 0 {
			_, err := secretEgressGuard().Add(sessionID, "fixture-provider-key", key)
			clear(key)
			if err != nil {
				t.Fatal("the provider key could not be protected in test output")
			}
		}
		delegate = toolDelegate
		r.sup.SetMCPEndpoint(endpoint.socketPath, bridge)
		r.sup.SetMCPIdentities(endpoint.identities)
	})
	if vendor == "mistral-vibe" {
		t.Cleanup(r.sup.CloseAll)
	}
	readyCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := awaitAgentToolsReady(readyCtx, nil, r.sup.mcpIdentities.lookup(sessionID)); err != nil {
		t.Fatal("the CLI did not list the injected MCP server's tools")
	}
	t.Log("session-scoped MCP bridge listed tools")
	const markerFile, markerValue = "fixture-cwd.txt", "FIXTURE_CWD_VERIFIED"
	for index, turn := range []struct{ id, prompt, marker string }{
		{"query", "Use the lumenlan MCP tool kite_search_memory once with query=P5G_RESTRICTED_QUERY. Then call kite_request_decision once with question='Which fixture option?', options=['A','B'], idempotency_key=fixture-decision. Reply with the returned fixture fact and decision ID.", "P5G_QUERY_READ_OK"},
		{"report", "The fixture decision answer is A. Use the lumenlan MCP tool kite_submit_work_report once with work_order_id=fixture-order, idempotency_key=fixture-report, schema=decision-fixture, completion_state=done. Include the prior decision ID in summary. Omit result. Reply with the returned receipt.", "ACP_REPORT_ACCEPTED"},
	} {
		if (vendor == "qwen-code" || vendor == "pi") && turn.id == "query" {
			turn.prompt = "Write only " + markerValue + " to " + markerFile + " in this workspace. " + turn.prompt
		}
		if vendor == "pi" || vendor == "qoder" {
			turn.prompt = strings.ReplaceAll(turn.prompt, "tool kite_", "tool mcp__lumenlan__kite_")
			turn.prompt = strings.ReplaceAll(turn.prompt, "call kite_", "call mcp__lumenlan__kite_")
		}
		if vendor == "mistral-vibe" {
			turn.prompt = strings.ReplaceAll(turn.prompt, "kite_", "lumenlan_kite_")
		}
		const completionPrefix = "FIXTURE_FINISHED_"
		completionSuffix := strings.ToUpper(turn.id)
		turn.prompt += " End your final reply by joining " + completionPrefix + " and " + completionSuffix + " without a space."
		if vendor == "qoder" && index > 0 {
			if _, ready := r.waitDraft("", 10*time.Second); !ready {
				t.Fatal("Qoder did not return to an empty composer after the first turn")
			}
		}
		result := r.deliver(turn.id, turn.prompt, 30*time.Second)
		// The receipt and the tool call counts below verify that each prompt reached the model.
		if result.Outcome != wire.DeliverWritten && result.Outcome != wire.DeliverDelivered &&
			(result.Outcome != wire.DeliverNotConfirmed || result.NotSubmitted) {
			t.Fatalf("%s message was not sent: %s %s", turn.id, result.Outcome, result.Reason)
		}
		if !realCLIWait(t, r.ps, dshRealTimeout, 200*time.Millisecond, func() bool {
			screen := squeezeSpaces(r.screen())
			return strings.Contains(screen, turn.marker) && strings.Contains(screen, completionPrefix+completionSuffix)
		}) {
			screen := strings.ToLower(squeezeSpaces(r.screen()))
			delegate.mu.Lock()
			searches, decisions, reports := delegate.calls[memoryMethodSearch], delegate.calls[actionMethodRequestDecision], delegate.calls[actionMethodSubmitWorkReport]
			delegate.mu.Unlock()
			t.Fatalf("%s did not return the fixture tool result (searches=%d, decisions=%d, reports=%d, result visible=%t, completion visible=%t)",
				turn.id, searches, decisions, reports, strings.Contains(screen, strings.ToLower(turn.marker)),
				strings.Contains(screen, strings.ToLower(completionPrefix+completionSuffix)))
		}
		if vendor == "qoder" && !realCLIWait(t, r.ps, 10*time.Second, 200*time.Millisecond, func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.completedTurns == index+1
		}) {
			t.Fatalf("%s did not report a turn completion", turn.id)
		}
	}
	if vendor == "qwen-code" || vendor == "pi" {
		got, err := os.ReadFile(filepath.Join(r.ws, markerFile))
		if err != nil || strings.TrimSpace(string(got)) != markerValue {
			t.Fatal("the CLI did not write the marker in its assigned workspace")
		}
	}
	if ttySpecFor(vendor).hooks.events.stop == "" {
		if !realCLIWait(t, nil, 2*time.Minute+10*time.Second, 200*time.Millisecond, func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.quiet
		}) {
			t.Fatalf("%s did not report the delegated session as quiet", vendor)
		}
		t.Log("the delegated session reported quiet after the model reply")
	}
	delegate.mu.Lock()
	defer delegate.mu.Unlock()
	if delegate.calls[memoryMethodSearch] != 1 || delegate.calls[actionMethodRequestDecision] != 1 ||
		delegate.calls[actionMethodSubmitWorkReport] != 1 || delegate.badIdentity {
		t.Fatalf("expected one search, one decision and one report from the registered %s session", vendor)
	}
	t.Logf("%s completed both fixture turns through its injected session tool bridge", vendor)
}
