//go:build windows

package daemon

import "errors"

// 发布机只会是 Linux；Windows 上这个函数永远不会被走到（systemd 启动器在 Windows 上创建失败）。
func checkTrustedReleasePath(string) error { return errors.New("发布任务不支持 Windows") }

func checkTrustedGitMeta(...string) error { return errors.New("发布任务不支持 Windows") }
