//go:build darwin

package daemon

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// macOS 没有 /proc：进程组走 ps，监听端口走 lsof——两者都是系统自带的。
const procGroupSparingSupported = true

// procTableTimeout 是一次枚举的上限：收割路径上不能被一个卡住的 ps / lsof 拖住。
const procTableTimeout = 3 * time.Second

func listProcGroup(pgid int) ([]procGroupMember, error) {
	ctx, cancel := context.WithTimeout(context.Background(), procTableTimeout)
	defer cancel()
	out, err := newSysCmd(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=").Output()
	if err != nil {
		return nil, err
	}
	var members []procGroupMember
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		group, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || group != pgid {
			continue
		}
		members = append(members, procGroupMember{PID: pid, PPID: ppid})
	}
	if len(members) == 0 {
		return nil, errors.New("进程组为空")
	}
	return members, nil
}

func listeningPIDs(ports []int, members []procGroupMember) ([]int, error) {
	inGroup := make(map[int]bool, len(members))
	for _, member := range members {
		inGroup[member.PID] = true
	}
	var pids []int
	for _, port := range ports {
		ctx, cancel := context.WithTimeout(context.Background(), procTableTimeout)
		out, err := newSysCmd(ctx, "lsof", "-nP", "-t",
			"-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN").Output()
		cancel()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(out) == 0 {
				continue // lsof 找不到监听者时以 1 退出：这个端口此刻没人在听
			}
			return nil, err
		}
		for _, line := range strings.Split(string(out), "\n") {
			pid, convErr := strconv.Atoi(strings.TrimSpace(line))
			if convErr == nil && inGroup[pid] {
				pids = append(pids, pid)
			}
		}
	}
	return pids, nil
}
