//go:build !windows

package daemon

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// watch_other.go —— 托管观察的进程启动与收割（Linux / macOS）。
//
// 命令通过垫片 `kite-daemon watch-exec` 启动：垫片自成进程组（pgid == pid），先等 daemon 的放行字节；
// daemon 在登记完成之前不放行，所以登记之前用户命令不会执行。垫片在 Linux 上设 PR_SET_PDEATHSIG，
// daemon 一退出它就收到 SIGTERM，把整组杀掉再退出。macOS 没有 pdeathsig，靠日志里的 {pid, 启动时刻}
// 在 daemon 下次启动时收割。

// watchRecordsProcs：只有 macOS 需要把进程记进本机日志。
const watchRecordsProcs = runtime.GOOS == "darwin"

type watchProcess struct {
	cmd  *exec.Cmd
	gate *os.File
}

func startWatchProcess(spec watchSpawn) (*watchProcess, error) {
	exe, err := watchExecutable()
	if err != nil {
		return nil, err
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	args := append([]string{"watch-exec", strconv.Itoa(os.Getpid()), "--"}, spec.argv...)
	cmd := newSysCmd(context.Background(), exe, args...)
	cmd.Dir, cmd.Env = spec.dir, spec.env
	cmd.Stdout, cmd.Stderr = spec.out, spec.out
	cmd.ExtraFiles = []*os.File{rd}
	cmd.WaitDelay = 2 * time.Second // 后台子孙攥着输出管道不放时，不无限等
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = rd.Close()
		_ = wr.Close()
		return nil, err
	}
	_ = rd.Close()
	return &watchProcess{cmd: cmd, gate: wr}, nil
}

// watchOpenLog 打开完整日志：不跟随符号链接、不会卡在没有读端的管道上；打开时不清空，复核是普通文件后才清。
func watchOpenLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	if err := watchPrepareLog(f); err != nil {
		return nil, err
	}
	return f, nil
}

func (p *watchProcess) pid() int { return p.cmd.Process.Pid }

// release 放行：垫片收到这一个字节才去起用户命令。
func (p *watchProcess) release() error {
	_, err := p.gate.Write([]byte{1})
	_ = p.gate.Close()
	return err
}

// kill 给整个进程组发 SIGKILL（垫片是组长，整组一次收掉）。
func (p *watchProcess) kill() {
	killProcGroup(p.cmd)
	_ = p.gate.Close()
}

func (p *watchProcess) wait() error { return p.cmd.Wait() }

// watchProcStart 取进程的启动时刻字符串（macOS 记日志用；其它平台不用）。
func watchProcStart(pid int) string {
	if !watchRecordsProcs {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := newSysCmd(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// watchReapStale 在 daemon 启动时收割上次留下的残余：pid 与启动时刻都对上才杀，对不上的不碰。
func watchReapStale(recs []watchProcRecord, log *zap.Logger) {
	for _, rec := range recs {
		if rec.PID <= 1 || rec.ProcStart == "" || watchProcStart(rec.PID) != rec.ProcStart {
			continue
		}
		_ = syscall.Kill(-rec.PID, syscall.SIGKILL)
		if log != nil {
			log.Info("已收割上次残留的观察进程", zap.String("watchId", rec.WatchID), zap.Int("pid", rec.PID))
		}
	}
}
