//go:build !windows

package singleton

import (
	"fmt"
	"syscall"
)

// heldFile 记住当前进程持有的锁文件，供 KeepAcrossExec 清 FD_CLOEXEC。
// 单实例锁本身全进程唯一，用包级变量表达这一点比把 *os.File 一路传下去更直白。
var heldFD uintptr

func keepAcrossExec(release Release) error {
	if release == nil || heldFD == 0 {
		return fmt.Errorf("singleton: 当前进程未持有实例锁")
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, heldFD, syscall.F_SETFD, 0); errno != 0 {
		return fmt.Errorf("singleton: 清除 close-on-exec 失败: %w", errno)
	}
	return nil
}
