//go:build windows

package main

import (
	"fmt"
	"io"
	"os"

	"github.com/lumenlanai/kite/internal/winlog"
)

// launcherLogSink 在 Windows 打开持久化 launcher 日志文件。
//
// 返回 (writer, closer)。打开成功 → 写 %LOCALAPPDATA%\Kite\logs\launcher.log（带轮转）；失败 → 回落
// stderr（红线 G1 诚实降级，绝不因日志失败而起不来）。closer 在 main 退出时关句柄（launcher 常驻、
// 正常不返回，closer 主要在 version 子命令等早退路径生效）。
func launcherLogSink() (io.Writer, func()) {
	w, err := winlog.Open("launcher")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[kite-launcher] 持久日志文件打开失败，回落 stderr：%v\n", err)
		return os.Stderr, func() {}
	}
	return w, func() { _ = w.Close() }
}
