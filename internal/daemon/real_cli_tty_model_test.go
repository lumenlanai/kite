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

// 真机门：交互会话指定的模型真的进了 CLI 的启动参数，CLI 认它、屏幕上显示的就是它、并按它跑完一轮。
//
// 证据四层：
//  1. 子进程 /proc/<pid>/cmdline 里有模型参数（不是「我们以为拼进去了」，是进程真收到了）；
//  2. session.started 回报的模型就是请求的那个；
//  3. CLI 自己的状态面（/status，不调用模型、不计费）读屏里是这个模型；
//  4. 一轮真实对话正常完成（CLI 没把这个参数当错误拒掉）。
//
// 模型取值：claude 用别名 sonnet（一定认）；codex 取这台机器上 codex 自己问出来的清单里与默认不同的一个，
// 清单为空则跳过（不编模型名）。屏幕全文写进 KITE_REAL_CLI_EVIDENCE_DIR（若设置）。
func TestRealCLIInteractiveModelReachesTheCLI(t *testing.T) {
	requireRealCLI(t)
	previous, present := os.LookupEnv("NO_COLOR")
	_ = os.Unsetenv("NO_COLOR")
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("NO_COLOR", previous)
		}
	})
	// 这条用例会真起 codex 交互会话（答目录信任提示会写 config.toml）：结束时把配置原样还原，不在用户机器上留痕。
	configGuard := snapshotAgentConfig("codex")
	t.Cleanup(func() { configGuard.restore() })
	// ubuntu 只执行、不编译：用与测试二进制同一次 CI 编出的 daemon（KITE_REAL_CLI_DAEMON_BIN）。
	daemonBin := realCLIDaemonBin(context.Background(), t, t.TempDir())
	pickCodex := func() string {
		resolved, ok := resolveAgentBin("codex")
		if !ok {
			return ""
		}
		models, _, _ := probeAgentRunOptionsTTY(context.Background(), "codex", resolved, nil, nil)
		current := strings.ToLower(os.Getenv("KITE_REAL_CLI_CODEX_DEFAULT"))
		for _, m := range models {
			if wire.ModelValueValid(m) && strings.ToLower(m) != current {
				return m
			}
		}
		return ""
	}
	cases := []struct {
		vendor, agent, wantArg string
		model                  func() string
		statusWant             func(model string) string
	}{
		{"claude-code", "claude", "--model\x00sonnet", func() string { return "sonnet" }, func(string) string { return "sonnet" }},
		{"codex", "codex", "model=", pickCodex, func(model string) string { return strings.ToLower(model) }},
	}
	for _, tc := range cases {
		t.Run(tc.vendor, func(t *testing.T) {
			if _, ok := resolveAgentBin(tc.agent); !ok {
				t.Skip("vendor not installed")
			}
			model := tc.model()
			if model == "" {
				t.Skip("这家问不出模型清单，不编模型名")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			outcomes := make(chan wire.Frame, 32)
			var startedModel string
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
					startedModel = s.Model
				}
			}, nil, zap.NewNop())
			sup.daemonBin = daemonBin
			sid, err := sup.StartAgent(wire.SessionStart{Agent: tc.agent, Model: model, Cols: 140, Rows: 45})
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
			if !strings.Contains(string(cmdline), tc.wantArg) || !strings.Contains(string(cmdline), model) {
				t.Fatalf("子进程启动参数里没有模型 %q：%q", model, cmdline)
			}
			if startedModel != model {
				t.Fatalf("session.started 回报的模型 = %q，want %q", startedModel, model)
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
			bannerScreen := screen()
			// CLI 自己的状态面（不调用模型、不计费）。
			_ = ps.WriteInput([]byte("/status"))
			time.Sleep(600 * time.Millisecond)
			_ = ps.WriteInput([]byte("\r"))
			time.Sleep(3 * time.Second)
			status := screen()
			t.Logf("/status screen:\n%s", status)
			writeRealCLIEvidence(t, "model-"+tc.vendor+"-status.txt", "argv: "+strings.ReplaceAll(string(cmdline), "\x00", " ")+"\n\n--- banner ---\n"+bannerScreen+"\n--- /status ---\n"+status)
			_ = ps.WriteInput([]byte{0x1b})
			time.Sleep(time.Second)
			// 屏幕上（启动横幅或 /status）必须看得到所选的模型，才算「读屏确认」。
			want := tc.statusWant(model)
			if !strings.Contains(strings.ToLower(bannerScreen+"\n"+status), want) {
				t.Fatalf("读屏里没有所选模型 %q（横幅与 /status 都没有）", want)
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
							writeRealCLIEvidence(t, "model-"+tc.vendor+"-final.txt", screen())
							return
						}
					}
				default:
				}
				// 完成信号（turn.done）有时被 CLI 自己的提示（如 claude 的「Teach auto mode…」）挡住：
				// 这里要证明的是「按所选模型答了一轮」，屏幕上出现了回答就够了。
				if answeredOK(screen()) {
					t.Logf("final screen:\n%s", screen())
					writeRealCLIEvidence(t, "model-"+tc.vendor+"-final.txt", screen())
					return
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

// writeRealCLIEvidence 把读屏全文写进 KITE_REAL_CLI_EVIDENCE_DIR（未设置则只在日志里）。
func writeRealCLIEvidence(t *testing.T, name, body string) {
	t.Helper()
	dir := os.Getenv("KITE_REAL_CLI_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Logf("evidence dir: %v", err)
		return
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Logf("evidence write: %v", err)
	}
}

// answeredOK：屏幕上有一行以「●」或「•」开头、内容恰为 OK 的回答（我们问的是「只回复 OK」）。
func answeredOK(screen string) bool {
	for _, line := range strings.Split(screen, "\n") {
		line = strings.TrimSpace(strings.ReplaceAll(line, "\u00a0", " "))
		if line == "● OK" || line == "• OK" {
			return true
		}
	}
	return false
}
