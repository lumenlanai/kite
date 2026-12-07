package relay

import (
	"sync"
	"time"
)

// fleetBroadcastWindow 是机群快照广播的合并窗口：全仓有几十处在会话启停、状态变化、写行动档案时调
// broadcastFleet，一个动作常常连着触发好几次，每次都重新构造并整份推给每条网页连接。
const fleetBroadcastWindow = 200 * time.Millisecond

// fleetCoalescer 把短时间内的多次广播合并成一次：
//   - 窗口外的第一次通知立即广播（单次动作不增加延迟）；
//   - 窗口内的后续通知只做记号，窗口结束时补发一次。
//
// 广播函数每次都读调用当刻的最新状态，所以合并掉的那几次不会让最后一次状态丢失——
// 最后一次通知之后一定还有一次广播在路上。
type fleetCoalescer struct {
	mu     sync.Mutex
	window time.Duration
	now    func() time.Time
	flush  func()

	last  time.Time
	dirty bool
	timer *time.Timer
}

func newFleetCoalescer(window time.Duration, flush func()) *fleetCoalescer {
	return &fleetCoalescer{window: window, now: time.Now, flush: flush}
}

// Notify 登记一次「机群状态变了」。
func (c *fleetCoalescer) Notify() {
	c.mu.Lock()
	now := c.now()
	if c.timer == nil && (c.last.IsZero() || now.Sub(c.last) >= c.window) {
		c.last = now
		c.mu.Unlock()
		c.flush()
		return
	}
	c.dirty = true
	if c.timer == nil {
		wait := c.window - now.Sub(c.last)
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		// poll-ok: 合并窗口结束时的一次补发；主信号是 Notify（状态变化），这里只是把窗口内的多次变化收成一次
		c.timer = time.AfterFunc(wait, c.fire)
	}
	c.mu.Unlock()
}

func (c *fleetCoalescer) fire() {
	c.mu.Lock()
	c.timer = nil
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	c.dirty = false
	c.last = c.now()
	c.mu.Unlock()
	c.flush()
}
