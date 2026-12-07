//go:build !windows

package daemon

import (
	"os/exec"
	"syscall"
)

// termProcGroupSparing / killProcGroupSparing 与 termProcGroup / killProcGroup 相同，
// 只是跳过声明保留的那几个端口上的服务（见 proc_reap_spare.go）。
// ports 为空时逐字节退回整组收割。
func termProcGroupSparing(cmd *exec.Cmd, ports []int) {
	if len(ports) == 0 {
		termProcGroup(cmd)
		return
	}
	signalProcGroupSparing(cmd, syscall.SIGTERM, ports)
}

func killProcGroupSparing(cmd *exec.Cmd, ports []int) {
	if len(ports) == 0 {
		killProcGroup(cmd)
		return
	}
	signalProcGroupSparing(cmd, syscall.SIGKILL, ports)
}

func signalProcGroupSparing(cmd *exec.Cmd, sig syscall.Signal, ports []int) {
	if cmd.Process == nil {
		return
	}
	leader := cmd.Process.Pid
	members, err := listProcGroup(leader)
	if err != nil {
		// 枚举不出组员：只收组长，不整组杀——宁可多留几个进程，也不违背「声明保留的不杀」。
		_ = syscall.Kill(leader, sig)
		return
	}
	listeners, err := listeningPIDs(ports, members)
	if err != nil {
		_ = syscall.Kill(leader, sig)
		return
	}
	spared := sparedProcGroupMembers(members, listeners, leader)
	leaderSignalled := false
	for _, member := range members {
		if spared[member.PID] {
			continue
		}
		if member.PID == leader {
			leaderSignalled = true
		}
		_ = syscall.Kill(member.PID, sig)
	}
	if !leaderSignalled {
		// 组长已不在组员表里（刚退出、还没被 Wait 收走）：照样补一枪，与整组收割时的语义一致。
		_ = syscall.Kill(leader, sig)
	}
}
