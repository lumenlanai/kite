//go:build windows

package daemon

import (
	"errors"
	"os"
)

// 发布机只会是 Linux；Windows 上这个函数永远不会被走到（systemd 启动器在 Windows 上创建失败）。
func checkTrustedReleasePath(string) error { return errors.New("发布任务不支持 Windows") }

func checkTrustedGitMeta(...string) error { return errors.New("发布任务不支持 Windows") }

func readPrivateReleaseFile(path string) ([]byte, error) {
	if _, err := os.Lstat(path); err != nil {
		return nil, err
	}
	return nil, errors.New("release jobs run on Linux only")
}
