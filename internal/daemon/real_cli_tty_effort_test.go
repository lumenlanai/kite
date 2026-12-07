//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 真机门：交互会话指定的思考深度真的进了 CLI 的启动参数，CLI 认它、并按它跑完一轮。
//
// 每家只跑一轮最小提示（只回复 OK），消耗可以忽略。证据三层：
//  1. 子进程 /proc/<pid>/cmdline 里有深度参数（不是「我们以为拼进去了」，是进程真收到了）；
//  2. CLI 自己的状态面（/status）报出的是这一档；
//  3. 一轮真实对话正常完成（CLI 没把这个参数当错误拒掉）。
func TestRealCLIInteractiveEffortReachesTheCLI(t *testing.T) {
	requireRealCLI(t)
	previous, present := os.LookupEnv("NO_COLOR")
	_ = os.Unsetenv("NO_COLOR")
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("NO_COLOR", previous)
		}
	})
	// ubuntu 只执行、不编译：用与测试二进制同一次 CI 编出的 daemon（KITE_REAL_CLI_DAEMON_BIN）。
	daemonBin := realCLIDaemonBin(context.Background(), t, t.TempDir())
	cases := []struct {
		vendor, agent, effort, wantArg string
		statusWant                     []string
	}{
		{"claude-code", "claude", "low", "--effort\x00low", []string{"low"}},
		{"codex", "codex", "low", "model_reasoning_effort=low", []string{"low"}},
	}
	for _, tc := range cases {
		t.Run(tc.vendor, func(t *testing.T) {
			if _, ok := resolveAgentBin(tc.agent); !ok {
				t.Skip("vendor not installed")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			outcomes := make(chan wire.Frame, 32)
			var startedEffort string
			workspace := t.TempDir()
			sup := NewProcSupervisor(ctx, &Config{Workspace: workspace, ClaudeBin: "claude"}, func(f wire.Frame) {
				switch f.Type {
				case wire.TypeTurnDone, wire.TypeSessionBlocked:
					select {
					case outcomes <- f:
					default:
					}
				case wire.TypeSessionStarted:
					var s wire.SessionStarted
					_ = f.Decode(&s)
					startedEffort = s.Effort
				}
			}, nil, zap.NewNop())
			sup.daemonBin = daemonBin
			sid, err := sup.StartAgent(wire.SessionStart{Agent: tc.agent, Effort: tc.effort, Cols: 140, Rows: 45})
			if err != nil {
				t.Fatal(err)
			}
			ps, _ := sup.reviewInjectTarget(sid)
			if ps == nil {
				t.Fatal("no native PTY")
			}
			t.Cleanup(func() { _ = ps.Close() })
			be, ok := realDeliveryUnixBackend(ps.be)
			if !ok || be.cmd.Process == nil {
				t.Fatal("no unix backend")
			}
			cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(be.cmd.Process.Pid) + "/cmdline")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("argv: %q", strings.ReplaceAll(string(cmdline), "\x00", " "))
			if !strings.Contains(string(cmdline), tc.wantArg) {
				t.Fatalf("子进程启动参数里没有深度：%q", cmdline)
			}
			if startedEffort != tc.effort {
				t.Fatalf("session.started 回报的深度 = %q", startedEffort)
			}
			screen := func() string {
				raw, _, _, _ := ps.Snapshot()
				var b strings.Builder
				for _, line := range splitVisibleLines(raw) {
					b.WriteString(line.text)
					b.WriteByte('\n')
				}
				return b.String()
			}
			deadline := time.Now().Add(30 * time.Second)
			trusted := false
			for time.Now().Before(deadline) {
				raw, _, _, _ := ps.Snapshot()
				if deliveryTestScreen(tc.vendor, raw) == "ready" || placeholderPrompt(screen()) {
					break
				}
				spec := ttySpecFor(tc.vendor)
				if !trusted && spec.menuDetect != nil {
					if menu, found := spec.menuDetect(raw); found && strings.Contains(strings.ToLower(menu.prompt), "trust") {
						_ = ps.WriteInput([]byte("\r"))
						trusted = true
					}
				}
				// codex 的目录信任提示没有菜单探测器：按屏幕文字认。信任记录写进 ~/.codex/config.toml，测试结束清掉这一条。
				if !trusted && tc.vendor == "codex" && strings.Contains(screen(), "Trust this folder") {
					_ = ps.WriteInput([]byte("\r"))
					trusted = true
					t.Cleanup(func() { forgetCodexTrust(t, workspace) })
				}
				time.Sleep(200 * time.Millisecond)
			}
			raw, _, _, _ := ps.Snapshot()
			if deliveryTestScreen(tc.vendor, raw) != "ready" && !placeholderPrompt(screen()) {
				t.Fatalf("native prompt unavailable: %s", screen())
			}
			time.Sleep(time.Second)
			// CLI 自己的状态面（不调用模型、不计费）。
			_ = ps.WriteInput([]byte("/status"))
			time.Sleep(600 * time.Millisecond)
			_ = ps.WriteInput([]byte("\r"))
			time.Sleep(3 * time.Second)
			status := screen()
			t.Logf("/status screen:\n%s", status)
			_ = ps.WriteInput([]byte{0x1b})
			time.Sleep(time.Second)
			if os.Getenv("KITE_REAL_CLI_EFFORT_STATUS_STRICT") != "" {
				for _, want := range tc.statusWant {
					if !strings.Contains(strings.ToLower(status), want) {
						t.Fatalf("状态面里没有 %q", want)
					}
				}
			}
			// 一轮最小真实对话。
			if err := sup.Prompt(wire.SessionPrompt{SessionID: sid, Text: "只回复 OK"}); err != nil {
				t.Fatal(err)
			}
			until := time.Now().Add(120 * time.Second)
			for time.Now().Before(until) {
				select {
				case f := <-outcomes:
					if f.Type == wire.TypeTurnDone {
						var d wire.TurnDone
						_ = f.Decode(&d)
						if d.Code == "completed" {
							t.Logf("final screen:\n%s", screen())
							return
						}
					}
				default:
				}
				if strings.Contains(strings.ToLower(screen()), "identity verification") {
					t.Fatal("vendor identity verification blocks the turn; not bypassed")
				}
				time.Sleep(300 * time.Millisecond)
			}
			t.Fatalf("no completed turn within 120s:\n%s", screen())
		})
	}
}

// forgetCodexTrust 删掉这次测试在 ~/.codex/config.toml 里留下的那一条目录信任（只删精确匹配的那一段）。
func forgetCodexTrust(t *testing.T, dir string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	path := filepath.Join(home, ".codex", "config.toml")
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	block := "[projects.\"" + dir + "\"]\ntrust_level = \"trusted\"\n"
	text := string(raw)
	if !strings.Contains(text, block) {
		return
	}
	text = strings.Replace(strings.Replace(text, "\n"+block, "\n", 1), block, "", 1)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Logf("清理 codex 目录信任失败：%v", err)
	}
}

// placeholderPrompt：claude 有时在空输入行里显示灰色的示例提示（❯ Try "…"），屏幕判定会把它当成草稿。
// 这只是测试等「可以输入了」的判据，产品侧的草稿保护照旧保守。
func placeholderPrompt(screen string) bool {
	for _, line := range strings.Split(screen, "\n") {
		// ❯ 与示例之间是不换行空格（U+00A0），按去掉空白后比。
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "❯"); ok && strings.HasPrefix(strings.TrimSpace(strings.ReplaceAll(rest, "\u00a0", " ")), "Try \"") {
			return true
		}
	}
	return false
}
