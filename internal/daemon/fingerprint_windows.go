//go:build windows

package daemon

import (
	"context"
	"strings"
)

// platformHardwareID 读 Windows MachineGuid（HKLM\SOFTWARE\Microsoft\Cryptography，安装时生成、稳定）。
// 走 reg query（经 newSysCmd 无窗口工厂，防闪黑框）；输出形如
// `    MachineGuid    REG_SZ    <uuid>`。
func platformHardwareID() string {
	out, err := newSysCmd(context.Background(), "reg", "query",
		`HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "MachineGuid") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			return strings.TrimSpace(fields[len(fields)-1])
		}
	}
	return ""
}
