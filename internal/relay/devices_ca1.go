package relay

import (
	"time"

	"github.com/lumenlanai/kite/ext"
)

// ca1Presence 是设备与机器共用的在线状态：最后一次看到的时刻与在线与否。
type ca1Presence ext.Ca1Presence

func changedCA1Presence(a, b ca1Presence) bool {
	return a.Online != b.Online || b.At.Sub(a.At) >= 5*time.Minute
}
func changedCA1Time(a, b time.Time) bool { return b.Sub(a) >= 5*time.Minute }
