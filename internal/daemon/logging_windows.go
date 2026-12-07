//go:build windows

package daemon

import (
	"fmt"
	"io"
	"os"

	"github.com/lumenlanai/kite/internal/winlog"
)

// openDaemonLogSink 在 Windows 打开持久化日志文件 sink。
//
// 返回非 nil 时 newLogger 据此把 daemon 日志落 %LOCALAPPDATA%\Kite\logs\daemon.log（带轮转）——
// 自启脱离控制台后这是唯一可排查渠道。打开失败（目录不可写等）则**回落 stderr**（返回 nil + 一行
// stderr 告警，红线 G1 诚实降级、绝不因日志文件失败而起不来）。
func openDaemonLogSink() io.Writer {
	w, err := winlog.Open("daemon")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[kite-daemon] 持久日志文件打开失败，回落 stderr：%v\n", err)
		return nil
	}
	return w
}
