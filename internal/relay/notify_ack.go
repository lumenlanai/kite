package relay

import (
	"sync"

	"github.com/lumenlanai/kite/wire"
)

// ── 网页对通知的回执账本──
//
// agent 调 ask_to_show 之后，relay 把通知推给在线网页；但「推出去了」不等于「到人眼前了」——
// 连接可能刚好断了、标签页可能正在重连。所以网页收到 notification.new 会回一帧 notification.received，
// relay 在这里对账：等到回执才回「已送达」，等不到就如实回「存下来了、没等到回音」。
//
// 账本只服务在途的等待：登记 → 等 → 注销。没人等的回执直接丢，不留内存。
type notifyAckBook struct {
	mu    sync.Mutex
	waits map[string]*notifyAckWait
}

type notifyAckWait struct {
	owner string
	ch    chan struct{}
	done  bool
}

func newNotifyAckBook() *notifyAckBook {
	return &notifyAckBook{waits: map[string]*notifyAckWait{}}
}

// expect 登记「我在等 owner 对 notificationID 的回执」，返回收到回执时会被关闭的通道。
func (b *notifyAckBook) expect(notificationID, owner string) <-chan struct{} {
	w := &notifyAckWait{owner: owner, ch: make(chan struct{})}
	b.mu.Lock()
	b.waits[notificationID] = w
	b.mu.Unlock()
	return w.ch
}

// forget 注销登记（等待结束后调，无论等没等到）。
func (b *notifyAckBook) forget(notificationID string) {
	b.mu.Lock()
	delete(b.waits, notificationID)
	b.mu.Unlock()
}

// mark 记一条回执：只有登记里的 owner 本人回的才算数。
func (b *notifyAckBook) mark(notificationID, actor string) bool {
	if notificationID == "" || actor == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	w, ok := b.waits[notificationID]
	if !ok || w.owner != actor || w.done {
		return false
	}
	w.done = true
	close(w.ch)
	return true
}

// noteNotificationReceived 受理网页回执。 要弹提示卡的通知，卡没显示出来（窄屏不挂卡、页面在后台）
// 的回执不算「到人眼前」——继续等别的网页；等不到如实回「存下来了」。旧网页不带 shown，按收到处理。
func (a *App) noteNotificationReceived(actor string, nr wire.NotificationReceived) {
	// 待看记录（vw_）的「到人眼前」只能由 inbox.surfaced 证明：它只收非委托的网页登录连接、并且先持久写下首次展示。
	// 旧回执帧既不核连接是不是委托、也没有持久写入，缺 shown 还默认算数——让它去结 vw_ 的等待，
	// 一张带 ws.connect 的委托短票就能伪造「已经送到用户眼前」。
	if isViewRef(nr.ID) {
		return
	}
	if nr.Shown != nil && !*nr.Shown {
		return
	}
	a.notifyAcks.mark(nr.ID, actor)
}
