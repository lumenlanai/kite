//go:build windows

package daemon

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

// watch_windows.go —— 托管观察的进程启动与收割（Windows）。
//
// 不用垫片：以 CREATE_SUSPENDED 创建进程，先放进带 KILL_ON_JOB_CLOSE 的 Job Object，登记完成后再恢复执行。
// daemon 退出时句柄关闭，整棵进程树随之结束。Job Object 不可用时退到 `taskkill /T`。

const (
	watchRecordsProcs        = false
	watchProcessSuspendResum = 0x0800 // PROCESS_SUSPEND_RESUME
)

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

type watchProcess struct {
	cmd  *exec.Cmd
	job  windows.Handle
	proc windows.Handle
}

func startWatchProcess(spec watchSpawn) (*watchProcess, error) {
	cmd := newSysCmd(context.Background(), spec.argv[0], spec.argv[1:]...)
	cmd.Dir, cmd.Env = spec.dir, spec.env
	cmd.Stdout, cmd.Stderr = spec.out, spec.out
	cmd.WaitDelay = 2 * time.Second
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED | createNewProcessGroup
	if spec.cmdLine != "" {
		cmd.SysProcAttr.CmdLine = spec.cmdLine
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &watchProcess{cmd: cmd}
	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|watchProcessSuspendResum, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	p.proc = handle
	if job, jerr := newKillOnCloseJob(); jerr == nil {
		if aerr := windows.AssignProcessToJobObject(job, handle); aerr == nil {
			p.job = job
		} else {
			_ = windows.CloseHandle(job)
		}
	}
	return p, nil
}

func (p *watchProcess) pid() int { return p.cmd.Process.Pid }

// release 恢复主线程：登记完成之前用户命令不会执行。
func (p *watchProcess) release() error {
	if status, _, _ := procNtResumeProcess.Call(uintptr(p.proc)); status != 0 {
		return fmt.Errorf("NtResumeProcess failed: 0x%x", status)
	}
	return nil
}

// kill 收割整棵进程树：Job Object 可用时 TerminateJobObject，否则 taskkill /T。
func (p *watchProcess) kill() {
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
		return
	}
	killProcGroup(p.cmd)
}

func (p *watchProcess) wait() error {
	err := p.cmd.Wait()
	if p.proc != 0 {
		_ = windows.CloseHandle(p.proc)
	}
	if p.job != 0 {
		_ = windows.CloseHandle(p.job) // KILL_ON_JOB_CLOSE：结束时顺手收掉遗留的子孙
	}
	return err
}

func watchProcStart(int) string { return "" }

func watchReapStale([]watchProcRecord, *zap.Logger) {}

// runWatchExec：Windows 不用垫片。
func runWatchExec([]string) int { return 2 }
