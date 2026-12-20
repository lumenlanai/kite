package relay

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// session_close_intent.go —— 派发者自己关掉的会话，结束时不再提醒它。
//
// 主对话用 close_session（或结束行动时勾选关闭）关掉自己派出的会话，关闭结果已经同步回给了它；
// 随后的 session.ended 若仍按结果层推送，就是拿它自己刚做的事去打扰它。派发事件协议 v1 的做法：
// 这条结束事件照常入事件流，但落库时标 endedBy=dispatcher、降为例行层——不推送、默认不叫醒等待方，
// 要看仍可经 list_member_events 或带 classes=routine 的等待取到。用户在网页上关、别的会话关、
// 进程自己退出的，照常按结果层送达。
//
// 「谁请求关的」只记在内存里、短时有效：关闭请求到进程真正退出通常是几秒；relay 恰在这之间重启时
// 记录丢失，结束事件按结果层送达（多提醒一次，不会漏）。

// sessionCloseIntentTTL 之后还没等到结束的关闭请求作废（关闭没生效、之后进程因别的原因退出，不该算在派发者头上）。
const sessionCloseIntentTTL = 2 * time.Minute

type sessionCloseIntent struct {
	BySession    string // 会话内智能体发起：那个会话
	ByCredential string // 远程凭据发起：那枚凭据
	At           time.Time
}

type sessionCloseIntents struct {
	mu sync.Mutex
	m  map[string]sessionCloseIntent
}

// note 记下（或覆盖）这一次关闭是谁请求的；两个都为空表示用户本人（网页）。
func (s *sessionCloseIntents) note(sessionID, bySession, byCredential string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.m == nil {
		s.m = map[string]sessionCloseIntent{}
	}
	for id, in := range s.m {
		if now.Sub(in.At) > sessionCloseIntentTTL {
			delete(s.m, id)
		}
	}
	s.m[sessionID] = sessionCloseIntent{BySession: bySession, ByCredential: byCredential, At: now}
}

// peek 只读不删：结束事件落库可能失败重试，成功落库后再 forget。
func (s *sessionCloseIntents) peek(sessionID string) (sessionCloseIntent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.m[sessionID]
	if !ok || time.Since(in.At) > sessionCloseIntentTTL {
		return sessionCloseIntent{}, false
	}
	return in, true
}

func (s *sessionCloseIntents) forget(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sessionID)
}

// noteSessionCloseIntent 在关闭请求发出之前记下调用身份（进程退出可能比请求返回还快）。
func (a *App) noteSessionCloseIntent(ctx context.Context, sessionID string) {
	bySession, byCredential := dispatcherFromContext(ctx)
	a.closeIntents.note(sessionID, bySession, byCredential)
}

// closedByOwnDispatcher：这次结束是不是派发它的那一方（同一会话身份 / 同一枚凭据）自己请求的。
// 「派发方」与提醒的收件方同一口径：任务主对话或直接派它的会话。
func (a *App) closedByOwnDispatcher(sess Session) bool {
	in, ok := a.closeIntents.peek(sess.ID)
	if !ok {
		return false
	}
	if in.BySession != "" {
		return in.BySession != sess.ID && (in.BySession == a.memberRecipient(nil, sess) || in.BySession == sess.DispatchedBySession)
	}
	return in.ByCredential != "" && in.ByCredential == sess.DispatchedByCredential
}

// markEndedByDispatcher 把派发者自己关掉的会话的结束事件降为例行层（只入事件流）。
func markEndedByDispatcher(detail map[string]any) {
	detail["endedBy"] = "dispatcher"
	detail["class"], detail["severity"] = sessiontools.ClassRoutine, sessiontools.SeverityInfo
}

// ── 关闭一定有终点 ─────────────────────────────────────────────────────────────────
//
// killSessionAs 把关闭指令送到 daemon 以后，最迟 closeSettleDeadline 这个对话在 relay 上一定已经结束：
// 等到 daemon 的 session.done 就用它的码；daemon 回「登记表里没有」或到点仍没结束，relay 自己记成
// close_forced 并照常留档。登记只在内存里：relay 恰在关闭途中重启会丢，再关一次就会重新登记。

// closeSettleDeadline 从发出关闭指令算起的时限（测试可以注入）。
var closeSettleDeadline = 20 * time.Second

// 到点时持久化失败：每 closeSettleRetryEvery 重试一次，最多 closeSettleRetries 次，仍不成功就标成失败。
var closeSettleRetryEvery = 5 * time.Second

const closeSettleRetries = 3

type closeSettle struct {
	requestID string
	deadline  time.Time
	timer     *time.Timer
	retries   int
	failed    bool
}

type closeSettles struct {
	mu sync.Mutex
	m  map[string]*closeSettle
}

// armCloseSettle 登记一次已送到 daemon 的关闭；同一对话再关一次就重新计时。
func (a *App) armCloseSettle(sid, requestID string) {
	s := &a.closeSettles
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]*closeSettle{}
	}
	if old := s.m[sid]; old != nil && old.timer != nil {
		old.timer.Stop()
	}
	e := &closeSettle{requestID: requestID, deadline: time.Now().Add(closeSettleDeadline)}
	// poll-ok: daemon 的 session.done 是主信号（到了就清掉登记、停掉这个时限）；这里是关闭的收尾时限。
	e.timer = time.AfterFunc(closeSettleDeadline, func() { a.settleCloseEntry(sid, e, "deadline") })
	s.m[sid] = e
}

// forgetCloseSettle 对话已经结束（或不再需要收尾）时清掉登记。
func (a *App) forgetCloseSettle(sid string) {
	s := &a.closeSettles
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.m[sid]; e != nil {
		if e.timer != nil {
			e.timer.Stop()
		}
		delete(s.m, sid)
	}
}

// closeSettleState 读这次关闭最迟什么时候一定结束，以及收尾是否已经彻底失败。
func (a *App) closeSettleState(sid string) (deadline time.Time, failed, ok bool) {
	s := &a.closeSettles
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.m[sid]
	if e == nil {
		return time.Time{}, false, false
	}
	return e.deadline, e.failed, true
}

// settleClose 由 relay 把对话记成结束（why ∈ deadline / absent）。已经结束就只清登记。
func (a *App) settleClose(sid, why string) {
	a.settleCloseEntry(sid, nil, why)
}

// settleCloseEntry：e 非空时只在登记仍是这一次时生效（被新的关闭覆盖掉的旧定时器什么也不做）。
func (a *App) settleCloseEntry(sid string, e *closeSettle, why string) {
	s := &a.closeSettles
	if e != nil {
		s.mu.Lock()
		cur := s.m[sid]
		s.mu.Unlock()
		if cur != e {
			return
		}
	}
	unlock := a.lockSessionLifecycle(sid)
	defer unlock()
	sess, ok := a.sessions.Get(sid)
	if !ok || sess.EndedAt != nil {
		a.forgetCloseSettle(sid)
		return
	}
	transitioned, _, err := a.sessions.DoneDurable(sid, wire.SessionEndCloseForced, false)
	if err != nil {
		a.log.Error("relay: 关闭时限到了，把对话记成结束失败", zap.String("session", sid), zap.String("why", why), zap.Error(err))
		s.mu.Lock()
		if cur := s.m[sid]; cur != nil && (e == nil || cur == e) {
			if cur.retries < closeSettleRetries {
				cur.retries++
				// poll-ok: 持久化失败后的有上限重试（最多 closeSettleRetries 次），没有可订阅的「库恢复」事件。
				cur.timer = time.AfterFunc(closeSettleRetryEvery, func() { a.settleCloseEntry(sid, cur, why) })
			} else {
				cur.failed = true
			}
		}
		s.mu.Unlock()
		return
	}
	a.forgetCloseSettle(sid)
	if !transitioned {
		return
	}
	a.log.Warn("relay: 关闭指令发出后 daemon 没有确认结束，已由 relay 记成结束", zap.String("session", sid), zap.String("why", why))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.finalizeAndConvergeEndedSessionLocked(ctx, sid, wire.SessionEndCloseForced, "", notifySessionOwner); err != nil {
		a.log.Error("relay: close_forced 终态收敛失败，等待对账重试", zap.String("session", sid), zap.Error(err))
	}
}
