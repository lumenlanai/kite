//go:build !windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
)

// runWatchExec 是垫片 `kite-daemon watch-exec <daemon pid> -- <argv...>`。
// 它自成进程组（由 daemon 启动时 Setpgid），先在 fd 3 上等一个放行字节，再起用户命令并等它结束；
// 收到 SIGTERM（Linux 上是 daemon 退出触发的 pdeathsig）就把整组杀掉。
func runWatchExec(args []string) int {
	if len(args) < 3 || args[1] != "--" {
		return 2
	}
	parent, err := strconv.Atoi(args[0])
	if err != nil {
		return 2
	}
	gate := os.NewFile(3, "watch-gate")
	if gate == nil {
		return 2
	}
	watchSetPdeathsig()
	if os.Getppid() != parent { // 设信号之前 daemon 已经退出
		return 125
	}
	buf := make([]byte, 1)
	if n, err := gate.Read(buf); n != 1 || err != nil { // 没等到放行：daemon 放弃了，不执行
		return 125
	}
	_ = gate.Close()
	pgid := syscall.Getpgrp()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	cmd := newSysCmd(context.Background(), args[2], args[3:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr // stdin 保持为空设备
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 127
	}
	go func() {
		<-signals
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}()
	err = cmd.Wait()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	return 1
}
