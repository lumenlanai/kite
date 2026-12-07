//go:build !windows

package daemon

import (
	"context"
	"os"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 真机门：起真 claude（不发 prompt、零推理），确认它真的调用我们挂的状态栏命令并写出窗口大小。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIClaudeStatuslineTap -v
func TestRealCLIClaudeStatuslineTap(t *testing.T) {
	requireRealCLI(t)
	bin, ok := resolveAgentBin("claude")
	if !ok {
		t.Skip("本机没装 claude")
	}
	daemonBin := realCLIDaemonBin(context.Background(), t, t.TempDir()) // ubuntu 只执行、不编译
	res, err := completionInjectArgs("claude-code", daemonBin, "s-real-tap")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(res.cleanupPath)
	workspace, _, err := quotaProbeWorkspace("Claude Code") // 已信任的探针目录，不会弹信任框
	if err != nil {
		t.Fatal(err)
	}
	sup := NewProcSupervisor(context.Background(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	spec := ttySpecFor("claude-code")
	args := append(append([]string{}, spec.startupArgs...), res.args...)
	sess, err := startPTYSession(sup, "s-real-tap", spec, bin, args, workspace, envWith(ttyProbeEnv("claude-code"), nil), 140, 40)
	if err != nil {
		t.Fatalf("起真 TUI 失败：%v", err)
	}
	ps := sess.(*ptySession)
	t.Cleanup(func() { _ = ps.Close() })
	go ps.Run()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if used, window, ok := readContextUsageFile(res.contextFile); ok {
			t.Logf("claude 报来的上下文：已用 %d / 窗口 %d", used, window)
			if window < 100000 {
				t.Fatalf("窗口大小不对：%d", window)
			}
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatal("🔴 25 秒内 claude 没有调用状态栏旁听——它的状态栏输入或 --settings 的 statusLine 变了")
}
