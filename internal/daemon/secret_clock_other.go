//go:build !linux && !darwin && !windows

package daemon

import "time"

// 其它平台本版不开放密钥交付，没有含睡眠的钟：取不到，调用方按已到期处理。
func bootClockNow() (time.Duration, bool) { return 0, false }
