//go:build windows

package daemon

import (
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

var secretTickCount64 = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount64")

type secretTickCountProc interface {
	Find() error
	Call(...uintptr) (uintptr, uintptr, error)
}

// GetTickCount64 measures milliseconds since boot, including sleep/hibernation.
// Resolving the API may fail; there is no wall-clock fallback. The API itself
// has no failure return and does not clear LastError, so Call's error is ignored.
func bootClockNow() (time.Duration, bool) {
	return windowsBootClock(secretTickCount64)
}

func windowsBootClock(proc secretTickCountProc) (time.Duration, bool) {
	if err := proc.Find(); err != nil {
		return 0, false
	}
	lo, hi, _ := proc.Call()
	ms := uint64(lo)
	if strconv.IntSize == 32 {
		ms |= uint64(hi) << 32
	}
	// Refuse an unrepresentable uptime instead of wrapping a deadline.
	if ms > uint64((1<<63-1)/time.Millisecond) {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}
