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

	last    time.Time
	dirty   bool
	running bool
}

func newFleetCoalescer(window time.Duration, flush func()) *fleetCoalescer {
	return &fleetCoalescer{window: window, now: time.Now, flush: flush}
}

// Notify 登记一次「机群状态变了」。
func (c *fleetCoalescer) Notify() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dirty = true
	if !c.running {
		c.running = true
		go c.run()
	}
}

func (c *fleetCoalescer) run() {
	for {
		c.mu.Lock()
		if !c.dirty {
			c.running = false
			c.mu.Unlock()
			return
		}
		wait := c.window - c.now().Sub(c.last)
		c.mu.Unlock()

		if wait > 0 {
			ready := make(chan struct{})
			// poll-ok: Notify 登记变更后才等待一次窗口边界，flush 仍由本 worker 执行。
			time.AfterFunc(wait, func() { close(ready) })
			<-ready
		}
		c.mu.Lock()
		c.dirty = false
		c.last = c.now()
		c.mu.Unlock()
		c.flush()
	}
}
