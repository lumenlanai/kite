package relay

import (
	"context"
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

const (
	resumeAdmitBudgetTerm = 60 * time.Second
	resumeAdmitBudgetACP  = 120 * time.Second
	resumeReadyBudget     = 90 * time.Second
	runCancelBudget       = 30 * time.Second
)

type resumeRunState uint8

const (
	resumeRunUnknown resumeRunState = iota
	resumeRunDispatched
	resumeRunAdmitted
	resumeRunCanceling
	resumeRunEstablished
	resumeRunTerminal
	resumeRunUnconfirmed
)

type resumeRunEntry struct {
	sessionID, runID, machineID string
	acp, runCancelCap           bool
	deadline                    time.Time
	state                       resumeRunState
	done                        chan struct{}
}

// Entries change under the lifecycle lock for their session. The tracker mutex
// also protects snapshots and lets the switch wait without holding that lock.
type resumeRunTracker struct {
	mu   sync.Mutex
	runs map[string]*resumeRunEntry
}

func (t *resumeRunTracker) dispatch(s Session, conn *wsConn, now time.Time) {
	budget := resumeAdmitBudgetTerm
	acp := isACPSession(s)
	if acp {
		budget = resumeAdmitBudgetACP
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.runs == nil {
		t.runs = make(map[string]*resumeRunEntry)
	}
	if previous := t.runs[s.ID]; previous != nil && previous.state < resumeRunEstablished {
		previous.state = resumeRunUnconfirmed
		close(previous.done)
	}
	t.runs[s.ID] = &resumeRunEntry{
		sessionID: s.ID, runID: s.RunID, machineID: s.MachineID, acp: acp, runCancelCap: conn.runCancelCap,
		deadline: now.Add(budget), state: resumeRunDispatched, done: make(chan struct{}),
	}
}

func (t *resumeRunTracker) get(sid, runID string) resumeRunEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry := t.runs[sid]; entry != nil && entry.runID == runID {
		return *entry
	}
	return resumeRunEntry{}
}

func (t *resumeRunTracker) await(ctx context.Context, sid, runID string) resumeRunState {
	t.mu.Lock()
	entry := t.runs[sid]
	t.mu.Unlock()
	if entry == nil || entry.runID != runID {
		return resumeRunUnknown
	}
	select {
	case <-entry.done:
		t.mu.Lock()
		defer t.mu.Unlock()
		return entry.state
	case <-ctx.Done():
		return resumeRunUnconfirmed
	}
}

func (t *resumeRunTracker) advance(sid, runID string, state resumeRunState, deadline time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.runs[sid]
	if entry == nil || entry.runID != runID || entry.state >= resumeRunEstablished || state <= entry.state {
		return
	}
	entry.state, entry.deadline = state, deadline
	if state >= resumeRunEstablished {
		close(entry.done)
	}
	if state == resumeRunEstablished || state == resumeRunTerminal {
		delete(t.runs, sid)
	}
}

func (t *resumeRunTracker) closeWithoutDone(sid, runID string) resumeRunState {
	state := t.get(sid, runID).state
	result := resumeRunUnknown
	switch state {
	case resumeRunDispatched:
		result = resumeRunTerminal
	case resumeRunAdmitted, resumeRunCanceling:
		result = resumeRunUnconfirmed
	}
	if result != resumeRunUnknown {
		t.advance(sid, runID, result, time.Time{})
	}
	return result
}

func (t *resumeRunTracker) pending() []resumeRunEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	var entries []resumeRunEntry
	for _, entry := range t.runs {
		if entry.state < resumeRunEstablished {
			entries = append(entries, *entry)
		}
	}
	return entries
}

func (a *App) expireResumeRuns() {
	for _, pending := range a.resumeRuns.pending() {
		unlock := a.lockSessionLifecycle(pending.sessionID)
		current, found := a.sessions.Get(pending.sessionID)
		entry := a.resumeRuns.get(pending.sessionID, pending.runID)
		now := a.sessions.now()
		failStarting := false
		switch {
		case entry.state == resumeRunUnknown || entry.state >= resumeRunEstablished:
		case !found || current.RunID != entry.runID:
			a.resumeRuns.advance(entry.sessionID, entry.runID, resumeRunUnconfirmed, time.Time{})
		case current.EndedAt != nil:
			a.resumeRuns.closeWithoutDone(current.ID, current.RunID)
			a.resumeInflight.clear(current.ID)
		case now.Before(entry.deadline):
		case entry.state == resumeRunDispatched:
			failStarting = a.closeFailedResumeLocked(entry.machineID, current.ID, current.PendingResumeRequestID, "resume_no_response", false)
			if ended, ok := a.sessions.Get(current.ID); ok && ended.EndedAt != nil {
				a.resumeRuns.advance(current.ID, current.RunID, resumeRunTerminal, time.Time{})
			}
		case entry.state == resumeRunAdmitted:
			a.killDaemonRun(entry.machineID, current.ID, current.RunID)
			a.resumeRuns.advance(current.ID, current.RunID, resumeRunCanceling, now.Add(runCancelBudget))
		case entry.state == resumeRunCanceling:
			if _, _, err := a.sessions.DoneDurable(current.ID, "run_cancel_unconfirmed", true); err == nil {
				failStarting = a.closeFailedResumeLocked(entry.machineID, current.ID, "", "run_cancel_unconfirmed", true)
				a.resumeRuns.advance(current.ID, current.RunID, resumeRunUnconfirmed, time.Time{})
				_ = a.publishCurrentPhase(current.ID)
				a.broadcastFleet()
			}
		}
		unlock()
		if failStarting {
			a.failStartingDeliveries(pending.sessionID, "resume_not_started")
		}
	}
}

func (a *App) resumeRunExpiryReady() bool {
	now := a.sessions.now()
	for _, pending := range a.resumeRuns.pending() {
		if !now.Before(pending.deadline) {
			return true
		}
		if s, found := a.sessions.Get(pending.sessionID); !found || s.RunID != pending.runID || s.EndedAt != nil {
			return true
		}
	}
	return false
}
