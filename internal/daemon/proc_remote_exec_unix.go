//go:build !windows

package daemon

import (
	"os/exec"
	"syscall"
)

// proc_remote_exec_unix.go —— remote_exec/agent 一次性子进程的**进程组收割**（Unix）。
//
// 复用组杀经验（proc_pty.go）：子进程 Setpgid 自成新进程组（pgid==pid），收割时 `kill(-pgid, sig)`
// 一次打整组，闭合「命令/agent 拉起的子工具在超时被杀后 reparent 到 init 继续存活」的孤儿窗口。

// setProcGroup 让子进程另起一个进程组（自身为组长 pgid==pid），使 kill(-pgid) 能整组收割。
func setProcGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// termProcGroup 给整个进程组发 SIGTERM（宽限自清）。进程未起（Process==nil）则 no-op。
func termProcGroup(cmd *exec.Cmd) { signalProcGroup(cmd, syscall.SIGTERM) }

// killProcGroup 给整个进程组发 SIGKILL（强收，治 SIGTERM-ignoring 子进程）。
func killProcGroup(cmd *exec.Cmd) { signalProcGroup(cmd, syscall.SIGKILL) }

// signalProcGroup 向子进程所在进程组（负 pid）发信号；进程未起则 no-op。
func signalProcGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, sig) // 负 pid = 整个进程组
}
