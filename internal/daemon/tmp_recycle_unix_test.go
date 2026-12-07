//go:build !windows

package daemon

import (
	"os"
)

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
