//go:build windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

// watch_windows.go —— 托管观察的进程启动与收割（Windows）。
//
// 不用垫片：以 CREATE_SUSPENDED 创建进程，先放进带 KILL_ON_JOB_CLOSE 的 Job Object，登记完成后再恢复执行。
// daemon 退出时句柄关闭，整棵进程树随之结束。建 Job 或放进 Job 失败就杀掉这个还没放行的进程并报错，不放行。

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
	job, err := newKillOnCloseJob()
	if err == nil {
		if err = windows.AssignProcessToJobObject(job, handle); err != nil {
			_ = windows.CloseHandle(job)
		}
	}
	if err != nil { // 进程树收不住就不放行：进程还停在挂起态，直接杀掉
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = windows.CloseHandle(handle)
		return nil, err
	}
	p.job = job
	return p, nil
}

// watchOpenLog 打开完整日志：先拒绝符号链接等非普通文件，打开时不清空，复核是普通文件后才清。
func watchOpenLog(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("log path is not a regular file")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := watchPrepareLog(f); err != nil {
		return nil, err
	}
	return f, nil
}

func (p *watchProcess) pid() int { return p.cmd.Process.Pid }

// release 恢复主线程：登记完成之前用户命令不会执行。
func (p *watchProcess) release() error {
	if status, _, _ := procNtResumeProcess.Call(uintptr(p.proc)); status != 0 {
		return fmt.Errorf("NtResumeProcess failed: 0x%x", status)
	}
	return nil
}

// kill 收割整棵进程树：TerminateJobObject（没有 Job 的进程不会被放行，这里的 taskkill /T 只是兜底）。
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
