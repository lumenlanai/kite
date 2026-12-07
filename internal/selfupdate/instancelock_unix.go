//go:build !windows

package selfupdate

import (
	"errors"
	"os"
	"syscall"
)

func isReadOnlyFS(err error) bool { return errors.Is(err, syscall.EROFS) }

// tryLockFile 非阻塞 flock 排他锁：被占返回 (false, nil)。
// flock 锁挂在 open file description 上——进程退出（含崩溃）内核自动释放，无残留。
func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return false, err
}

func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
