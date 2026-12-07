//go:build darwin

package daemon

import (
	"time"

	"golang.org/x/sys/unix"
)

// bootClockNow 读 CLOCK_MONOTONIC。在 macOS（10.12 起）上它背后是 mach_continuous_time，
// 含系统睡眠；而 Go 运行时自己的单调钟用的是 mach_absolute_time，不含睡眠。
func bootClockNow() (time.Duration, bool) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}
