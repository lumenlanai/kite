//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Exercise a separate session using the signed-in CLI, never the user's running thread.
// The terminal-side resume may lack a bindable native identity. In that case the
// approved fallback is an explicit support reason, shared with Web/MCP readers.
func TestRealCLIResumedNativeConversationHistory(t *testing.T) {
	requireRealCLI(t)
	bin, ok := resolveAgentBin("codex")
	if !ok {
		t.Fatal("Codex is required")
	}
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	version, err := agentExecCmd(context.Background(), bin, []string{"--version"}).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	sup, _ := hardeningSup(t)
	// hardeningSup supplies a fake key for fixture-only tests. Real CLI evidence
	// uses the CLI already signed in on the machine.
	t.Setenv("OPENAI_API_KEY", "")
	evidence := map[string]any{"cliVersion": strings.TrimSpace(string(version)), "terminalResume": "not_run", "nativeResume": "not_run"}
	defer func() {
		if dir := os.Getenv("KITE_NATIVE_HISTORY_EVIDENCE_DIR"); dir != "" {
			data, e := json.MarshalIndent(evidence, "", "  ")
			if e != nil {
				t.Error(e)
				return
			}
			if e := os.WriteFile(filepath.Join(dir, "native-history.json"), append(data, '\n'), 0o600); e != nil {
				t.Error(e)
			}
		}
	}()
	await := func(label string, within time.Duration, ready func() bool) {
		t.Helper()
		deadline := time.NewTimer(within)
		defer deadline.Stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for !ready() {
			select {
			case <-deadline.C:
				t.Fatalf("%s did not become ready", label)
			case <-tick.C:
			}
		}
	}
	screen := func(s *ptySession) string { raw, _, _, _ := s.Snapshot(); return string(stripCSIAndCR(raw)) }
	spawn := func(sid, key string) *ptySession {
		t.Helper()
		if err := sup.spawnPTYSession(sid, AgentSpec{Bin: bin}, sessionMeta{vendor: "codex", agent: "codex", workspace: workspace, permissionMode: "auto", model: "gpt-6.1-sol"}, false, key, 160, 42); err != nil {
			t.Fatal(err)
		}
		sup.mu.Lock()
		ps, _ := sup.sessions[sid].(*ptySession)
		sup.mu.Unlock()
		if ps == nil {
			t.Fatal("missing PTY")
		}
		await("Codex TUI", 60*time.Second, func() bool { return strings.Contains(screen(ps), "GPT-") })
		return ps
	}
	const seedID = "xkg-native-seed"
	const marker = "XKG_NATIVE_HISTORY_OK"
	spawn(seedID, "")
	if err := sup.Prompt(wire.SessionPrompt{SessionID: seedID, Text: "Reply exactly " + marker + ". Do not call any tools."}); err != nil {
		t.Fatal(err)
	}
	await("native assistant answer", 120*time.Second, func() bool {
		snap, _ := sup.ConversationSnapshot(seedID)
		for _, it := range snap.Items {
			if it.Kind == wire.ConvKindText && strings.TrimSpace(it.Text) == marker {
				return true
			}
		}
		return false
	})
	await("native identity", 20*time.Second, func() bool { return sup.sessionArchiveID(seedID) != "" })
	nativeID := sup.sessionArchiveID(seedID)
	evidence["nativeId"] = nativeID
	if err := sup.Kill(wire.SessionKill{SessionID: seedID}); err != nil {
		t.Fatal(err)
	}
	waitHistorySessionGone(t, sup, seedID, 30*time.Second)
	// A fresh Web-launched PTY, followed by the native /resume command.
	const terminalID = "xkg-native-terminal-resume"
	terminal := spawn(terminalID, "")
	if err := terminal.WriteInput([]byte("/resume " + nativeID)); err != nil {
		t.Fatal(err)
	}
	await("native resume command input", 10*time.Second, func() bool { return strings.Contains(screen(terminal), nativeID) })
	if err := terminal.WriteInput([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	await("terminal restored history", 45*time.Second, func() bool { return strings.Contains(screen(terminal), marker) })
	snap, _ := sup.ConversationSnapshot(terminalID)
	evidence["terminalHistoryVisible"] = true
	evidence["terminalProjectionItems"] = len(snap.Items)
	if len(snap.Items) == 0 {
		if snap.Support.Reason != wire.ConvReasonNativeHistoryUnavailable {
			t.Fatalf("silent empty native history: %+v", snap.Support)
		}
		evidence["terminalResume"] = "explicit_fallback"
		evidence["supportReason"] = snap.Support.Reason
	} else {
		found := false
		for _, it := range snap.Items {
			if it.Kind == wire.ConvKindText && strings.TrimSpace(it.Text) == marker {
				found = true
			}
		}
		if !found {
			t.Fatal("terminal and projection restored different histories")
		}
		evidence["terminalResume"] = "replayed"
	}
	if err := sup.Kill(wire.SessionKill{SessionID: terminalID}); err != nil {
		t.Fatal(err)
	}
	waitHistorySessionGone(t, sup, terminalID, 30*time.Second)
	// An exact native ID is available on the normal daemon-controlled resume.
	const boundID = "xkg-native-bound-resume"
	bound := spawn(boundID, nativeID)
	await("bound native history", 45*time.Second, func() bool {
		snap, _ := sup.ConversationSnapshot(boundID)
		for _, it := range snap.Items {
			if it.Kind == wire.ConvKindText && strings.TrimSpace(it.Text) == marker {
				return true
			}
		}
		return false
	})
	first, _ := sup.ConversationSnapshot(boundID)
	seen := map[string]bool{}
	for _, it := range first.Items {
		if seen[it.ID] {
			t.Fatalf("duplicate native item %q", it.ID)
		}
		seen[it.ID] = true
	}
	web := bound.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: boundID})
	if len(web.Items) != len(first.Items) {
		t.Fatal("Web/MCP history count differs")
	}
	evidence["nativeResume"] = "replayed"
	evidence["nativeProjectionItems"] = len(first.Items)
	evidence["duplicateItems"] = 0
	t.Logf("Codex %s: terminal resume=%s; exact native ID history items=%d", strings.TrimSpace(string(version)), evidence["terminalResume"], len(first.Items))
}
