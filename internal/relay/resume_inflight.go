package relay

import (
	"sync"
	"time"
)

// ── resume in-flight 标记─────────────────────────────
//
// 记「已下发 session.resume、尚未收到 daemon 回流（session.started 复活 / session.error 诚实报因）」的
// sid → 下发时刻。两个消费方：
//   - Y2：daemon 重连对账分支③（EndedReportedAlive）——resume 下发后 daemon 重挂成功但 `session.started`
//     丢帧（链路断/队列满）时，relay 仍 EndedAt!=nil 而 daemon hello 报该 sid 存活，旧逻辑判「孤儿 PTY」
//     下发 kill → 刚恢复的会话被杀、且 killed 连带记录转不可恢复。窗口内改走复活路（Reopen + 重广播
//     started）；窗口外维持孤儿收口（kill）零回归。
//   - Y3：reopenSession API 对同 sid 的重复请求（双击）幂等去重，不二次下发 resume 帧。
//
// 有界：条目仅随用户点「恢复会话」产生，TTL 过期惰性清（begin 时全表 prune）+ 回流即时清，不会膨胀。

// resumeInflightTTL 是 resume in-flight 标记的存活窗口：覆盖「下发 → daemon 重挂 → started 上行（或丢帧后
// 一次重连对账）」的正常时序，又不长期压制孤儿 kill 收口（超窗后分支③回归 kill 语义）。
const resumeInflightTTL = 2 * time.Minute

// resumeInflightTracker 并发安全地维护 sid → resume 下发时刻。
type resumeInflightTracker struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[string]time.Time
	now func() time.Time // 可注入（单测拨钟）
}

func newResumeInflightTracker(ttl time.Duration) *resumeInflightTracker {
	return &resumeInflightTracker{ttl: ttl, m: make(map[string]time.Time), now: time.Now}
}

// begin 登记一次 resume 下发；若该 sid 已在窗口内（重复点击）返回 false（调用方幂等处理、不二次下发）。
// 顺带惰性清过期条目（有界防泄漏）。
func (t *resumeInflightTracker) begin(sid string) bool {
	if sid == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	for id, at := range t.m {
		if now.Sub(at) > t.ttl {
			delete(t.m, id)
		}
	}
	if at, ok := t.m[sid]; ok && now.Sub(at) <= t.ttl {
		return false
	}
	t.m[sid] = now
	return true
}

// active 报告某 sid 是否在 resume in-flight 窗口内。
func (t *resumeInflightTracker) active(sid string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.m[sid]
	return ok && t.now().Sub(at) <= t.ttl
}

// clear 清除某 sid 的标记（收到 session.started / session.error 回流，或对账已复活）。
func (t *resumeInflightTracker) clear(sid string) {
	t.mu.Lock()
	delete(t.m, sid)
	t.mu.Unlock()
}
