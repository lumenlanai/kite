//go:build linux

package daemon

import "syscall"

// watchSetPdeathsig：daemon（父进程）一退出，内核给垫片发 SIGTERM。
func watchSetPdeathsig() {
	const prSetPdeathsig = 1
	_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, prSetPdeathsig, uintptr(syscall.SIGTERM), 0)
}
