//go:build !windows

package daemon

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func historyRealGate(t *testing.T, agent string) {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "1" {
		t.Skip("set KITE_REAL_CLI_TEST=1")
	}
	if _, ok := resolveAgentBin(agent); !ok {
		t.Fatalf("required native CLI missing: %s", agent)
	}
}
func waitHistorySubtask(t *testing.T, r *realDeliveryRig, within time.Duration, accept func(wire.ConvSnapshot) bool) wire.ConvSnapshot {
	t.Helper()
	deadline := time.Now().Add(within)
	var last wire.ConvSnapshot
	for time.Now().Before(deadline) {
		last, _ = r.sup.ConversationSnapshot(r.sid)
		if accept(last) {
			return last
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("native child projection did not reach required state; items=%d", len(last.Items))
	return last
}
func TestRealCLIClaudeSubtask(t *testing.T) {
	requireRealCLI(t)
	historyRealGate(t, "claude")
	r := startRealDeliveryRigWith(t, "claude-code", nil, func(r *realDeliveryRig) {
		r.requireReal = true
		r.allowIsolatedTrust = true
		r.permissionMode = wire.PermissionMode("auto")
	})
	if err := os.WriteFile(filepath.Join(r.ws, "fixture.txt"), []byte("CLI_CHILD_NATIVE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prompt := "This is an isolated native child acceptance test. Launch exactly one Agent in the background with description CLI child native. Ask it to run sleep 8, read only fixture.txt in this directory, then return exactly CLI_CHILD_DONE. Do not do its work yourself. Wait for the native child completion notification. Do not access credentials or any other directory."
	if got := r.deliver("cli-child-claude", prompt, 60*time.Second); got.Outcome != wire.DeliverWritten {
		t.Fatalf("send=%+v", got)
	}
	waitHistorySubtask(t, r, 120*time.Second, func(s wire.ConvSnapshot) bool {
		for _, it := range s.Items {
			if it.Subtask != nil && it.State == wire.ConvActionDone && it.Subtask.State == wire.ConvSubtaskRunning {
				return true
			}
		}
		return false
	})
	terminal := waitHistorySubtask(t, r, 240*time.Second, func(s wire.ConvSnapshot) bool {
		for _, it := range s.Items {
			if it.Subtask != nil && it.Subtask.State == wire.ConvSubtaskDone && strings.Contains(it.Subtask.Result, "CLI_CHILD_DONE") && it.Subtask.Tokens > 0 && it.Subtask.Steps > 0 && it.Subtask.TokenBasis == wire.ConvTokenBasisClaude {
				return true
			}
		}
		return false
	})
	agents := 0
	path, _ := r.ps.convSrcPath.Load().(string)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var reportedTokens int64
	var reportedSteps int
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var record struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "user" || !bytes.Contains(line, []byte("<status>completed</status>")) {
			continue
		}
		if match := regexp.MustCompile(`<subagent_tokens>([0-9]+)</subagent_tokens>`).FindSubmatch(line); len(match) == 2 {
			reportedTokens, _ = strconv.ParseInt(string(match[1]), 10, 64)
		}
		if match := regexp.MustCompile(`<tool_uses>([0-9]+)</tool_uses>`).FindSubmatch(line); len(match) == 2 {
			reportedSteps, _ = strconv.Atoi(string(match[1]))
		}
	}
	for _, it := range terminal.Items {
		if it.Subtask != nil {
			agents++
			if reportedTokens <= 0 || reportedSteps <= 0 || it.Subtask.Tokens != reportedTokens || it.Subtask.Steps != reportedSteps {
				t.Fatalf("projected usage differs from native notice: tokens=%d/%d steps=%d/%d", it.Subtask.Tokens, reportedTokens, it.Subtask.Steps, reportedSteps)
			}
			if len(it.Subtask.Recent) != 0 {
				t.Fatal("terminal child retained recent steps")
			}
		}
	}
	if agents != 1 {
		t.Fatalf("native child rows=%d", agents)
	}
}
func TestRealCLICodexSubtask(t *testing.T) {
	requireRealCLI(t)
	historyRealGate(t, "codex")
	t.Setenv("KITE_REAL_CODEX_MODEL", "gpt-6.1-sol")
	r := startRealDeliveryRigWith(t, "codex", nil, func(r *realDeliveryRig) {
		r.requireReal = true
		r.permissionMode = wire.PermissionMode("auto")
		r.sup.cfg.AgentBins = map[string]AgentSpec{"codex": {Bin: "codex", ExtraArgs: []string{"--enable", "multi_agent", "-c", "agents.max_threads=1"}}}
	})
	prompt := "This is an isolated native child projection test. Use collaboration.spawn_agent to create exactly one child named cli_child_native. Ask it to run sleep 8 then reply exactly CLI_CHILD_FIRST. Wait for its FINAL_ANSWER. Then use followup_task to the same child to reply CLI_CHILD_SECOND and wait for its FINAL_ANSWER. Do not create another child. Do not read or change files or credentials."
	if got := r.deliver("cli-child-codex", prompt, 60*time.Second); got.Outcome != wire.DeliverWritten {
		t.Fatalf("send=%+v", got)
	}
	waitHistorySubtask(t, r, 120*time.Second, func(s wire.ConvSnapshot) bool {
		for _, it := range s.Items {
			if it.Subtask != nil && it.Subtask.State == wire.ConvSubtaskRunning {
				return true
			}
		}
		return false
	})
	terminal := waitHistorySubtask(t, r, 300*time.Second, func(s wire.ConvSnapshot) bool {
		for _, it := range s.Items {
			if it.Subtask != nil && it.Subtask.State == wire.ConvSubtaskDone && it.Subtask.Rounds == 2 && strings.Contains(it.Subtask.Result, "CLI_CHILD_SECOND") {
				return true
			}
		}
		return false
	})
	agents := 0
	for _, it := range terminal.Items {
		if it.Subtask != nil {
			agents++
			if it.Subtask.TokenBasis != wire.ConvTokenBasisCodexCumulative {
				t.Fatal("lost native cumulative token basis")
			}
		}
	}
	if agents != 1 {
		t.Fatalf("followup created %d rows", agents)
	}
}
