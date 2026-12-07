//go:build !windows

package daemon

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 真机门（C17 第 2 项）：启动环境里设了 CLAUDE_CODE_EFFORT_LEVEL 时，它优先于 --effort。
// 此时云鸢不能把请求的深度当成「已应用」的事实：会话快照与 session.started 回报的深度，
// 要么与 CLI 实际生效值一致，要么不报（未知），不能报请求值。
//
// 证据：CLI 自己的 /status 读屏（不调用模型、不计费）与云鸢回报的深度两边对照。
func TestRealCLIEffortEnvOverrideIsNotReportedAsApplied(t *testing.T) {
	requireRealCLI(t)
	if _, ok := resolveAgentBin("claude"); !ok {
		t.Fatal("claude is required for the explicit effort-override acceptance gate")
	}
	scrubParentClaudeEnv(t)
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "low")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := make(chan wire.Frame, 64)
	workspace := t.TempDir()
	sup := NewProcSupervisor(ctx, &Config{Workspace: workspace, ClaudeBin: "claude"}, func(f wire.Frame) {
		select {
		case frames <- f:
		default:
		}
	}, nil, zap.NewNop())
	sid, err := sup.StartAgent(wire.SessionStart{Agent: "claude", Effort: "high", Cols: 140, Rows: 45})
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatal("no native PTY")
	}
	t.Cleanup(func() { _ = ps.Close() })
	screen := func() string {
		raw, _, _, _ := ps.Snapshot()
		var b strings.Builder
		for _, line := range splitVisibleLines(raw) {
			b.WriteString(line.text)
			b.WriteByte('\n')
		}
		return b.String()
	}
	trusted := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		raw, _, _, _ := ps.Snapshot()
		if deliveryTestScreen("claude-code", raw) == "ready" || placeholderPrompt(screen()) {
			break
		}
		if spec := ttySpecFor("claude-code"); !trusted && spec.menuDetect != nil {
			if menu, found := spec.menuDetect(raw); found && strings.Contains(strings.ToLower(menu.prompt), "trust") {
				_ = ps.WriteInput([]byte("\r"))
				trusted = true
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(time.Second)
	_ = ps.WriteInput([]byte("/status"))
	time.Sleep(600 * time.Millisecond)
	_ = ps.WriteInput([]byte("\r"))
	time.Sleep(3 * time.Second)
	status := screen()
	t.Logf("/status screen:\n%s", status)
	_ = ps.WriteInput([]byte{0x1b})

	var reported []string
	var startedEffort, snapshotEffort, snapshotReason string
	for drained := false; !drained; {
		select {
		case f := <-frames:
			switch f.Type {
			case wire.TypeSessionStarted:
				var s wire.SessionStarted
				_ = f.Decode(&s)
				reported = append(reported, "session.started effort="+s.Effort)
				startedEffort = s.Effort
				if s.RuntimeOptions != nil {
					snapshotEffort = s.RuntimeOptions.Effort
					snapshotReason = s.RuntimeOptions.EffortReason
					reported = append(reported, "  runtimeOptions effort="+s.RuntimeOptions.Effort+" source="+s.RuntimeOptions.Source)
				}
			case wire.TypeSessionRuntimeOptions:
				var e wire.SessionRuntimeOptions
				_ = f.Decode(&e)
				reported = append(reported, "runtime_options effort="+e.Options.Effort+" source="+e.Options.Source)
			}
		default:
			drained = true
		}
	}
	t.Logf("云鸢回报：\n%s", strings.Join(reported, "\n"))
	if !strings.Contains(status, "with low effort") && !strings.Contains(status, "○ low") {
		t.Fatalf("CLI 实际生效的深度不是环境变量里的 low：\n%s", status)
	}
	if snapshotReason != "env_override" {
		t.Fatalf("environment override reason missing: %q", snapshotReason)
	}
	if startedEffort != "low" || snapshotEffort != "low" {
		t.Fatalf("云鸢回报的深度 started=%q snapshot=%q，CLI 实际是 low", startedEffort, snapshotEffort)
	}
}

// scrubParentClaudeEnv 清掉从外层 Claude 会话继承来的环境（NO_COLOR、CLAUDE_CODE_CHILD_SESSION 等）：
// 带着它们起的 CLI 行为与真实用户机器不同（例如不落盘会话记录）。结束时原样还原。
func scrubParentClaudeEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if key != "NO_COLOR" && key != "AI_AGENT" && !(strings.HasPrefix(key, "CLAUDE_") && key != "CLAUDE_CONFIG_DIR") {
			continue
		}
		_ = os.Unsetenv(key)
		t.Cleanup(func() { _ = os.Setenv(key, value) })
	}
}
