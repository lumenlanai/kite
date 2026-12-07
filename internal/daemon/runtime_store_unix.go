//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

func linkCount(path string) (uint64, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !st.Mode().IsRegular() {
		return 0, os.ErrInvalid
	}
	return uint64(st.Sys().(*syscall.Stat_t).Nlink), nil
}
