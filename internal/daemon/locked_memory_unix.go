//go:build linux || darwin

package daemon

import (
	"math"

	"golang.org/x/sys/unix"
)

// memlockSoftLimit 读不到限额时按无限处理，由真正的锁页动作决定成败。
func memlockSoftLimit() uint64 {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err != nil {
		return math.MaxUint64
	}
	return uint64(limit.Cur)
}
