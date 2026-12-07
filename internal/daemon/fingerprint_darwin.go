//go:build darwin

package daemon

import (
	"context"
	"regexp"
	"strings"
)

// ioPlatformUUIDRe 从 ioreg 输出里抓 IOPlatformUUID（主板级唯一，重装不变）。
var ioPlatformUUIDRe = regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([^"]+)"`)

// platformHardwareID 取 macOS IOPlatformUUID。经 newSysCmd 起子进程（无窗口收口工厂）。
func platformHardwareID() string {
	out, err := newSysCmd(context.Background(), "ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	if m := ioPlatformUUIDRe.FindSubmatch(out); m != nil {
		return strings.TrimSpace(string(m[1]))
	}
	return ""
}
