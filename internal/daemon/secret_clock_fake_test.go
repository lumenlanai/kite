package daemon

import (
	"sync"
	"time"
)

// fakeSecretClock 让测试分别拨动两个钟（模拟系统睡眠：Boot 走、Mono 不走）。
type fakeSecretClock struct {
	mu   sync.Mutex
	mono time.Duration
	boot time.Duration
	dead bool // Boot 取不到
}

func (c *fakeSecretClock) Boot() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot, !c.dead
}

func (c *fakeSecretClock) Mono() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}
