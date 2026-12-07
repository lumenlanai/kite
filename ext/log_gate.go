package ext

import (
	"sync"
	"time"
)

// LogGate 给「每个对象一类日志」限频：窗口内只放过第一条，被压下的条数带在下一条里。
// 一台坏掉的设备每 2 秒重连一次时，日志里每 30 秒只出一行，而不是每次都出；会话等待提问的日志也用它。
type LogGate struct {
	mu      sync.Mutex
	last    map[string]time.Time
	skipped map[string]int
}

const logGateEvery = 30 * time.Second

// Allow reports whether to log and how many entries were suppressed.
func (g *LogGate) Allow(key string, now time.Time) (bool, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last, g.skipped = map[string]time.Time{}, map[string]int{}
	}
	if at, ok := g.last[key]; ok && now.Sub(at) < logGateEvery {
		g.skipped[key]++
		return false, 0
	}
	if len(g.last) >= 1024 { // 设备数很小；万一被打满就整张表重来，不让它无限长
		g.last, g.skipped = map[string]time.Time{}, map[string]int{}
	}
	n := g.skipped[key]
	delete(g.skipped, key)
	g.last[key] = now
	return true, n
}
