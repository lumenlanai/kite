//go:build windows

package daemon

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// proc_remote_exec_windows.go —— remote_exec/agent 一次性子进程的**进程树收割**（Windows）。
//
// Windows 无 POSIX 进程组信号语义：子进程走 CREATE_NEW_PROCESS_GROUP 自成新进程组，收割走 `taskkill /T`
// 树杀（比 Unix 组杀弱、best-effort——Windows 是 headless/容灾回退平台，ALLOW_SHELL 亦按机 opt-in）。
// taskkill 经 newSysCmd（唯一 sanctioned 无窗口工厂）起，避免 Windows 闪黑框 + 绕过裸 exec.Command 守门。

// createNewProcessGroup（CREATE_NEW_PROCESS_GROUP = 0x00000200）在 service_windows.go 已声明，此处复用。

// setProcGroup 让子进程自成新进程组（Windows：CREATE_NEW_PROCESS_GROUP），使 taskkill /T 能定位树。
func setProcGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
}

// termProcGroup Windows 无优雅整组信号，直接走 killProcGroup 的树杀（best-effort）。
func termProcGroup(cmd *exec.Cmd) { killProcGroup(cmd) }

// killProcGroup 用 `taskkill /F /T /PID` 强杀整棵进程树（含子孙）。进程未起则 no-op。
func killProcGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = newSysCmd(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	_ = cmd.Process.Kill() // Direct parent fallback; detached children are explicitly best effort.
}
