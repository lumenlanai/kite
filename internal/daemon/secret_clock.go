package daemon

import (
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
)

// secret_clock.go —— 租约用的两个钟。
//
// 租约到期同时看两个钟，任一个到期就作废：
//   - 单调钟：Go 的 monotonic reading。防止有人往回改系统时间；但它在 Linux 上是 CLOCK_MONOTONIC、
//     在 macOS 上是 mach_absolute_time，都不计入系统睡眠的时间。
//   - 含睡眠的钟：Linux 用 CLOCK_BOOTTIME，macOS 用 mach_continuous_time，Windows 用 GetTickCount64。笔记本合盖睡几个小时后醒来，
//     单靠单调钟，租约和 24 小时上限都会被拉长；有了第二个钟，醒来时值就已经作废。
//
// relay 在 secret.lease 里给的是时长，不是时间点：daemon 按两个钟各自算出本地截止点，所以不依赖
// 两边墙上时钟是否一致。

// secretClock 抽出两个钟，测试可以分别拨动：Mono 是单调钟读数（不含睡眠）；Boot 是含睡眠的钟读数，
// 取不到时返回 ok=false，调用方按「已到期」处理（失败即关闭）。插件的密钥交付用同一个接口。
type secretClock = daemonext.SecretClock

var secretProcessStart = time.Now()

// realSecretClock 是生产用的两个钟。
type realSecretClock struct{}

func (realSecretClock) Mono() time.Duration { return time.Since(secretProcessStart) }
func (realSecretClock) Boot() (time.Duration, bool) {
	return bootClockNow()
}
