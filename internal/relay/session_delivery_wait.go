package relay

import (
	"context"
	"sync"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// deliveryWaiterSet 让 MCP 的发送调用能等到这条消息离开「待送」：智能体发起的发送，结果只回到这张回执，
// 不弹给用户。每条送达记录一个等待集，状态一变就叫醒。
type deliveryWaiterSet struct {
	mu sync.Mutex
	m  map[string][]chan struct{}
}

func (w *deliveryWaiterSet) wait(key string) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string][]chan struct{}{}
	}
	c := make(chan struct{}, 1)
	w.m[key] = append(w.m[key], c)
	return c
}

func (w *deliveryWaiterSet) drop(key string, c chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	list := w.m[key]
	for i := range list {
		if list[i] == c {
			w.m[key] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(w.m[key]) == 0 {
		delete(w.m, key)
	}
}

func (w *deliveryWaiterSet) wake(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.m[key] {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (a *App) deliveryWake(d sessionDelivery) {
	a.deliveryWaiters.wake(deliveryKey(d.Owner, d.SessionID, d.DeliveryID))
	a.wakeWaitEventsForUserDelivery(d)
}

func isWaitingUserMessage(d sessionDelivery) bool {
	// 网页和 App 共用 web 送达来源，暂存自动送出也保留该来源。
	if d.Source != "web" || !deliveryPending(d) || d.Outcome != wire.DeliverWaiting {
		return false
	}
	return d.Reason == wire.WaitTurn || d.Reason == wire.WaitTurnNoInterject || d.Reason == wire.WaitPrevious
}

func (a *App) wakeWaitEventsForUserDelivery(d sessionDelivery) {
	if isWaitingUserMessage(d) {
		a.userMessageWaiters.wake(deliveryScope(d.Recipient, d.SessionID))
	}
}

func (a *App) waitingUserMessageCount(ctx context.Context, recipient, sessionID string) (int, error) {
	rows, err := a.deliveries.list(ctx, "", sessionID, true)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, d := range rows {
		if d.Recipient == recipient && isWaitingUserMessage(d) {
			count++
		}
	}
	return count, nil
}

// deliveryReceiptWait 是 MCP 发送调用等回执的上限。等待不是失败：到点还在等就把「在等」和原因如实回给发起方。
var deliveryReceiptWait = 8 * time.Second

// awaitDeliveryReceipt 等 daemon 对这条送达回话（在等 / 已写入 / 没送到任何一种），最多 deliveryReceiptWait。
// 下发之后记录就是 inflight 了，所以看的不是状态而是 daemon 有没有回出结果。
func (a *App) awaitDeliveryReceipt(ctx context.Context, d sessionDelivery) sessionDelivery {
	return a.awaitDelivery(ctx, d, deliveryReceiptWait, func(d sessionDelivery) bool {
		return d.Outcome != "" || d.State == "done" || d.State == "failed"
	})
}

// awaitDeliverySettled 等这条送达有定论（已提交或已失败，「在等」不算），最多 limit。恢复会话带话用它：
// 会话重载期间 daemon 会一直等输入框出现，这段等待不是失败。
func (a *App) awaitDeliverySettled(ctx context.Context, d sessionDelivery, limit time.Duration) sessionDelivery {
	return a.awaitDelivery(ctx, d, limit, func(d sessionDelivery) bool { return d.State != "pending" && d.State != "inflight" })
}

func (a *App) awaitDelivery(ctx context.Context, d sessionDelivery, limit time.Duration, done func(sessionDelivery) bool) sessionDelivery {
	key := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
	c := a.deliveryWaiters.wait(key)
	defer a.deliveryWaiters.drop(key, c)
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		fresh, err := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
		if err == nil {
			d = fresh
		}
		if done(d) {
			return d
		}
		select {
		case <-c:
		case <-timer.C:
			return d
		case <-ctx.Done():
			return d
		}
	}
}

// sessionDeliveryReceipt 是 MCP 回给发送方的回执：在送达记录之上加一个一眼能看懂的结论。
type sessionDeliveryReceipt struct {
	sessionDelivery
	Receipt          string               `json:"receipt"`
	Question         *deliveryQuestionRef `json:"question,omitempty"`
	QueuedUntil      string               `json:"queuedUntil,omitempty"`
	ReturnedToStaged bool                 `json:"returnedToStaged,omitempty"`
}

func (a *App) queuedUntilOf(d sessionDelivery, s Session) string {
	if d.State == "failed" || d.State == "canceled" || d.Outcome != wire.DeliverWritten || !wire.IsNativeQueuedReason(d.Reason) {
		return ""
	}
	return a.nativeQueuedUntil(s)
}

// receiptOf 把送达状态翻成给智能体看的结论：
// committed 已提交（正在等记录确认）/ delivered 记录里已出现 / queued 对方忙，进了它自己的排队 /
// waiting 还在等（原因在 reason：waiting_answer / waiting_terminal / waiting_draft）/ not_confirmed 没确认送到 / failed 没送到 / pending 还没回。
func receiptOf(d sessionDelivery) string {
	switch {
	case d.State == "failed":
		return "failed"
	case d.Outcome == "written" && wire.IsNativeQueuedReason(d.Reason), d.Outcome == "delivered" && d.Reason == "queued":
		return "queued"
	case d.Outcome == "delivered":
		return "delivered"
	case d.Outcome == "written":
		return "committed"
	case d.Outcome == "not_confirmed":
		return "not_confirmed"
	case d.Outcome == "waiting":
		return "waiting"
	}
	return "pending"
}

type deliveryQuestionRef struct {
	WaitID     string `json:"waitId"`
	Answerable bool   `json:"answerable"`
	UseInstead string `json:"useInstead,omitempty"`
}

func (a *App) withQuestionRef(r sessionDeliveryReceipt) sessionDeliveryReceipt {
	if r.Outcome != wire.DeliverWaiting || r.Reason != wire.WaitAnswer {
		return r
	}
	q, ok := a.currentSessionQuestions(r.SessionID)
	if !ok || q.Card == nil {
		return r
	}
	r.Question = &deliveryQuestionRef{WaitID: q.Card.WaitID, Answerable: q.Card.Answerable}
	if q.Card.Answerable {
		r.Question.UseInstead = sessiontools.Menu
	}
	return r
}
