//go:build windows

package daemon

import (
	"os/exec"
	"syscall"
)

// childNoWindowFlag = CREATE_NO_WINDOW（Win32 Process Creation Flags）：子进程不分配可见控制台窗口。
const childNoWindowFlag = 0x08000000

// hideChildWindow 给 Windows 上 spawn 的 agent 子进程设「无可见控制台窗口」属性。
//
// HideWindow=true + CreationFlags|=CREATE_NO_WINDOW：cmd.exe /c claude.cmd（npm shim）/ powershell /
// 裸 exe 起子进程时不弹/不留控制台窗口。叠加既有 CreationFlags（保留调用方可能已设的标志，按位或合入）。
func hideChildWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= childNoWindowFlag
}
