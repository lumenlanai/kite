//go:build !windows

package daemon

import (
	"errors"
	"os"
	"runtime"
	"syscall"

	"github.com/lumenlanai/kite/wire"
)

func sampleFileDescriptors() *wire.FileDescriptorUsage {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil || limit.Cur == 0 || limit.Cur == ^uint64(0) {
		return nil
	}
	dir := "/proc/self/fd"
	if runtime.GOOS != "linux" {
		dir = "/dev/fd"
	}
	names, err := readFDNames(dir)
	if errors.Is(err, syscall.EMFILE) {
		// Even the sampling directory cannot be opened: report exhaustion.
		return descriptorUsage(limit.Cur, limit.Cur)
	}
	if err != nil {
		return nil
	}
	// The directory handle being enumerated is itself one of the entries.
	count := len(names) - 1
	if count < 0 {
		return nil
	}
	return descriptorUsage(uint64(count), limit.Cur)
}

// readFDNames 只读目录项名字，不对每一项 stat。os.ReadDir 会对每项做 lstat，
// 进程里只要有网络轮询器的 kqueue 描述符，darwin 上的 /dev/fd 就会对它返回 EBADF。
func readFDNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}
