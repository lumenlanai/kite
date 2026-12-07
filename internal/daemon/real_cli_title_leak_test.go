//go:build !windows

package daemon

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门：真 Claude Code 一轮结束、自动起名之后，补屏快照的输入行里不能出现新名字。
//
// 为什么必须真跑：根因在「Claude 往终端窗口标题写什么」与「屏幕模型怎么解析它」的交界——标题里用什么
// 符号、写不写中文、什么时候写，都是那一版 claude 说了算；单测喂的是我们抄下来的一段，证明不了今天的
// claude 还这样写。同一次真跑里把同一段原始字节喂给**不过滤**的屏幕模型，对照出修前的样子。
//
// 花一次极小的模型调用（只回一行标题）。
func TestRealCLIClaudeTitleNeverLeaksIntoInputRow(t *testing.T) {
	requireRealCLI(t)
	bin, ok := resolveAgentBin("claude")
	if !ok {
		t.Skip("本机没装 claude")
	}
	workspace := os.Getenv("KITE_REAL_CLI_WORKSPACE")
	if workspace == "" {
		workspace = t.TempDir()
	}
	const cols, rows = 194, 34
	sup := NewProcSupervisor(context.Background(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	spec := ttySpecFor("claude-code")
	args := append(append([]string{}, spec.startupArgs...), "--permission-mode", "bypassPermissions")
	sess, err := startPTYSession(sup, "s-title-leak", spec, bin, args, workspace, nil, cols, rows)
	if err != nil {
		t.Fatalf("起真 TUI 失败：%v", err)
	}
	ps := sess.(*ptySession)
	t.Cleanup(func() { _ = ps.Close() })
	go ps.Run()

	screen := func() string {
		raw, _, _, _ := ps.Snapshot()
		e, closeEmulator := newDrainedEmu(cols, rows)
		defer closeEmulator()
		_, _ = e.Write(raw)
		return e.String()
	}
	waitFor := func(what string, d time.Duration, ok func(string) bool) string {
		deadline := time.Now().Add(d)
		for time.Now().Before(deadline) {
			if s := screen(); ok(s) {
				return s
			}
			time.Sleep(300 * time.Millisecond)
		}
		t.Fatalf("等不到%s；屏幕：\n%s", what, screen())
		return ""
	}
	s := waitFor("TUI 起来", 30*time.Second, func(s string) bool {
		return strings.Contains(s, "trust this folder") || strings.Contains(s, "❯")
	})
	if strings.Contains(s, "trust this folder") {
		_, _ = ps.be.Write([]byte("\x1b[B"))
		time.Sleep(300 * time.Millisecond)
		_, _ = ps.be.Write([]byte("\r"))
		waitFor("信任后回到输入行", 20*time.Second, func(s string) bool { return !strings.Contains(s, "trust this folder") })
	}
	time.Sleep(1500 * time.Millisecond)
	_, _ = ps.be.Write([]byte("给短视频栏目《厨房有道》第五期起一个标题，这期讲一周备餐和冰箱收纳。只回一行标题，不要调用任何工具。"))
	time.Sleep(800 * time.Millisecond)
	_, _ = ps.be.Write([]byte("\r"))

	// 等这一轮结束：Claude 在一轮结束时用「✳ <会话名>」写窗口标题。
	// 结尾 2.1.284 是 BEL，2.1.318 改成 ST（ESC \\，2026-11-04 真机字节）；两种都认。
	titleRe := regexp.MustCompile("\x1b\\]0;✳ ([^\x07\x1b]+)(?:\x07|\x1b\\\\)")
	var title string
	deadline := time.Now().Add(150 * time.Second)
	// 启动时它先写一次「✳ Claude Code」，要等到换成自动起的名字。
	for time.Now().Before(deadline) && (title == "" || title == "Claude Code") {
		ps.ringMu.Lock()
		if m := titleRe.FindAllSubmatch(ps.ring, -1); len(m) > 0 {
			title = string(m[len(m)-1][1])
		}
		ps.ringMu.Unlock()
		if title == "" || title == "Claude Code" {
			time.Sleep(time.Second)
		}
	}
	if title == "" || title == "Claude Code" {
		t.Fatalf("这一轮没等到自动起名（title=%q）", title)
	}
	time.Sleep(3 * time.Second) // 一轮结束后的收尾重绘
	t.Logf("自动起名：%q", title)

	// 修前对照：同一段原始字节喂给不过滤的屏幕模型。
	ps.ringMu.Lock()
	raw := append([]byte(nil), ps.ring...)
	ps.ringMu.Unlock()
	before := drainedEmu(t, cols, rows)
	_, _ = before.Write(raw)
	beforeRow := screenInputRow(before.String())
	t.Logf("修前（不过滤）输入行：%q", beforeRow)

	after := screen()
	afterRow := screenInputRow(after)
	t.Logf("修后（补屏快照）输入行：%q", afterRow)
	if strings.Contains(after, title) {
		t.Fatalf("🔴 补屏快照里出现了会话名 %q；输入行 %q", title, afterRow)
	}
	if afterRow != "❯" {
		t.Fatalf("🔴 一轮结束后输入行应只有提示符，got %q", afterRow)
	}
	if !strings.Contains(beforeRow, title) {
		t.Logf("注意：这一次修前对照没把会话名画进输入行（claude 这一版可能换了标题写法），修后断言仍然成立")
	}
}
