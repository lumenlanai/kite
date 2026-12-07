//go:build linux

package daemon

import (
	"time"

	"golang.org/x/sys/unix"
)

// bootClockNow 读 CLOCK_BOOTTIME：含系统睡眠的单调钟。
func bootClockNow() (time.Duration, bool) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}
