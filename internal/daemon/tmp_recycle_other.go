//go:build windows

// Windows 的临时目录回收口径：临时目录本来就按用户隔开，这些目录也不走 flock 通道，保持不回收；
// 每个完成事件目录只有几 KB，随崩溃累积的部分如实记在已知边界里，不假装已回收。
// errOwnerLockLeftBehind 在 Windows 上永远不会产生（不加锁），只为让跨平台的调用方能统一判断。

package daemon

import (
	"errors"
	"time"
)

const tmpRecycleInterval = time.Hour

var errOwnerLockLeftBehind = errors.New("owner.lock 加锁失败且无法移除")

func acquireOwnerLock(string) error { return nil }
func releaseOwnerLock(string)       {}
func kiteTempBases() []string       { return nil }
func sweepKiteTempDirs([]string, time.Duration, time.Time) int {
	return 0
}
