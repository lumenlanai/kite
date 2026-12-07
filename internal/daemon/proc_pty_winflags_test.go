package daemon

import "testing"

// TestConPTYCreationFlagsNoCreateNoWindow 守门 ConPTY 真 TUI 零输出 bug 的回归红线。
//
// 本测试**无 build tag**，在 Linux CI（go test ./...）就能跑——proc_pty_windows.go 是 windows-tagged、
// CI 不编译，故把回归断言放这里。CREATE_NO_WINDOW 会让 ConPTY 子进程绑到自己的隐形 console、绕开伪控制台
// → 网页零输出（claude 裸 exe 与 codex.cmd 通杀全黑）。所有生产 ConPTY 实现都不带它。
func TestConPTYCreationFlagsNoCreateNoWindow(t *testing.T) {
	f := conptyCreationFlags()
	if f&flagCreateNoWindow != 0 {
		t.Fatalf("ConPTY 创建标志绝不能含 CREATE_NO_WINDOW（会让子进程绑隐形 console、网页零输出）：flags=0x%x", f)
	}
	if f&flagExtendedStartupInfoPresent == 0 {
		t.Errorf("ConPTY 须带 EXTENDED_STARTUPINFO_PRESENT（挂伪控制台属性列表）：flags=0x%x", f)
	}
	if f&flagCreateUnicodeEnvironment == 0 {
		t.Errorf("ConPTY 须带 CREATE_UNICODE_ENVIRONMENT（传 UTF-16 环境块）：flags=0x%x", f)
	}
}
