//go:build !windows

package daemon

import "golang.org/x/sys/unix"

func runtimeFreeBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	return uint64(stat.Bavail) * uint64(stat.Bsize), err
}
