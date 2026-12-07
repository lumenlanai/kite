//go:build !windows

package daemon

import "io"

// openDaemonLogSink 非 Windows 平台不另开文件 sink——systemd（journald）/ launchd 已捕获 stderr 并
// 持久化（持久日志缺口只在 Windows）。返回 nil → newLogger 维持 stderr production 日志。
func openDaemonLogSink() io.Writer { return nil }
