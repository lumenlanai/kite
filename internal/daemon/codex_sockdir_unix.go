//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"strconv"
)

// codexPrivateSockDir 是这个用户的 codex app-server 套接字目录：0700，只有本人能进。
func codexPrivateSockDir() (string, error) {
	dir := filepath.Join(os.TempDir(), "kite-codex-"+strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}
