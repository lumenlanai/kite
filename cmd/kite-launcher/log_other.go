//go:build !windows

package main

import (
	"io"
	"os"
)

// launcherLogSink 非 Windows 平台维持 stderr（systemd/launchd 已捕获并持久化）。
func launcherLogSink() (io.Writer, func()) { return os.Stderr, func() {} }
