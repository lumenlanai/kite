//go:build linux

package daemon

import (
	"os"
	"strings"
)

// platformHardwareID 读 Linux 稳定机器 id（systemd /etc/machine-id，回落 D-Bus 版）。
// 该 id 于系统安装时生成、之后不变，daemon 重装/卸载都不动它——理想的同机恒等锚。
func platformHardwareID() string {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				return s
			}
		}
	}
	return ""
}
