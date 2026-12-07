//go:build !windows

package singleton

import (
	"os"
	"syscall"
)

// tryLock 用 flock(LOCK_EX|LOCK_NB) 取独占锁。EWOULDBLOCK/EAGAIN = 已被别的进程持有（busy，非错误）。
// flock 是 advisory lock 且随 fd 关闭自动释放——进程被 kill -9 也不会留下需要人工清理的陈旧锁。
func tryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch err {
	case nil:
		return true, nil
	case syscall.EWOULDBLOCK: // == EAGAIN
		return false, nil
	default:
		return false, err
	}
}

func unlock(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
