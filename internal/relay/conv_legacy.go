package relay

// 旧读法（caps 未声明 conv.stored.v1）的整窗。电脑端从入库位置续读后内存里只剩续读之后的条目，
// 所以整窗由 relay 拼：库里的历史 + 电脑端尚未入库的尾页，纪元与版本用电脑端的。
// 这些代码只为已装机的旧版 iOS / Android 应用而留，与 wsConn.legacyConv 一起删。
// compat: T-29 (scripts/guards/transitions.md)

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

const (
	// legacyConvWindow 是旧版手机应用每次请求的条数。
	legacyConvWindow = 200
	// 尾页最多续取这么多次；取不完就当作正忙，不拼出有缺口的窗口。
	legacyConvTailPages = 32
	// 电脑端重连后还在恢复入库时回 snapshot_busy，隔一会儿再取。
	legacyConvBusyTries = 6
	legacyConvBusyGap   = 500 * time.Millisecond
	// convStoreCheckBy 限住转发路径上那一次库流查询。
	convStoreCheckBy = 3 * time.Second
)

// legacyConvPos 是一条旧读法连接手上的纪元与版本。旧客户端往上翻时两者对不上就整份重取。
type legacyConvPos struct {
	epoch string
	rev   int64
}

// noteLegacyConv 按客户端的归并规则记下发给它的版本：同纪元里更旧的会被它丢弃。
func (c *wsConn) noteLegacyConv(session, epoch string, rev int64) {
	if epoch == "" {
		return
	}
	c.watchMu.Lock()
	defer c.watchMu.Unlock()
	if at := c.legacyConvAt[session]; at.epoch == epoch && at.rev > rev {
		return
	}
	if c.legacyConvAt == nil {
		c.legacyConvAt = map[string]legacyConvPos{}
	}
	c.legacyConvAt[session] = legacyConvPos{epoch, rev}
}

func (c *wsConn) legacyConvSent(session string) (legacyConvPos, bool) {
	c.watchMu.RLock()
	defer c.watchMu.RUnlock()
	at, ok := c.legacyConvAt[session]
	return at, ok
}

// serverConvWaiter 是 relay 自己向电脑端发起的读取：不扣任何人的限流额度、不占在途名额，
// 失败不记成用户被拒；同样参数的读取照常与别的请求合并。
type serverConvWaiter struct {
	actor string
	ch    chan wire.Frame
}

func (w *serverConvWaiter) waiterActor() string { return w.actor }
func (w *serverConvWaiter) isMCP() bool         { return false }
func (w *serverConvWaiter) deliver(f wire.Frame) {
	select {
	case w.ch <- f:
	default:
	}
}

// readDaemonConv 向电脑端取一份快照；code 非空是拒绝码。
func (a *App) readDaemonConv(ctx context.Context, actor string, req wire.ConvSnapshotRequest) (snap wire.ConvSnapshot, code string) {
	w := &serverConvWaiter{actor: actor, ch: make(chan wire.Frame, 1)}
	req.RequestID = uuid.NewString()
	a.requestLiveConversationSnapshot(ctx, w, req)
	select {
	case f := <-w.ch:
		if f.Type == wire.TypeConvSnapshotDenied {
			var denied wire.ConvSnapshotDenied
			if f.Decode(&denied) == nil {
				return snap, denied.Reason
			}
		} else if f.Decode(&snap) == nil {
			return snap, ""
		}
	case <-ctx.Done():
	}
	return wire.ConvSnapshot{}, wire.ConvSnapshotDeniedBusy
}

// readDaemonConvTail 把尾页取全。whole 为 true 表示电脑端回的是整窗（不支持尾页或没在入库），原样使用。
// 纪元、版本、当前轮与进行中层取第一页的：之后的变化帧会重放到后面几页上，不会漏。
func (a *App) readDaemonConvTail(ctx context.Context, actor, session string) (first wire.ConvSnapshot, whole bool, code string) {
	req := wire.ConvSnapshotRequest{SessionID: session, Tail: true}
	for page, busy := 0, 0; page < legacyConvTailPages; {
		snap, denied := a.readDaemonConv(ctx, actor, req)
		if denied == wire.ConvSnapshotDeniedBusy && busy < legacyConvBusyTries {
			busy++
			// 电脑端没有「恢复完成」的回信，等一个间隔重取；总次数与入口期限封顶。
			gap, stop := context.WithTimeout(ctx, legacyConvBusyGap)
			<-gap.Done()
			stop()
			if ctx.Err() != nil {
				return first, false, denied
			}
			continue
		}
		if denied != "" {
			return first, false, denied
		}
		if !snap.Tail {
			return snap, true, ""
		}
		if page == 0 {
			first = snap
		} else if snap.Epoch != first.Epoch {
			break
		} else {
			first.Items = append(first.Items, snap.Items...)
		}
		page++
		if !snap.More || len(snap.Items) == 0 {
			return first, false, ""
		}
		req.AfterSeq = snap.Items[len(snap.Items)-1].Seq
	}
	return first, false, wire.ConvSnapshotDeniedBusy
}

// legacyConvStream 回这段对话可读的库流；没有库流时 found=false。
func (a *App) legacyConvStream(ctx context.Context, actor, session string) (s convStoredStream, found bool, code string) {
	if a.convStore == nil {
		return s, false, ""
	}
	s, err := a.visibleConvStream(ctx, actor, session)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return s, false, ""
	case err != nil && err.Error() == wire.ConvSnapshotDeniedSessionGone:
		return s, false, wire.ConvSnapshotDeniedSessionGone
	case err != nil:
		return s, false, wire.ConvSnapshotDeniedBusy
	}
	return s, s.readable(), ""
}

// convReadableInStore 报告库里有没有这段对话可读的库流。
func (a *App) convReadableInStore(session string) (bool, error) {
	if a.convStore == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), convStoreCheckBy)
	defer cancel()
	s, err := a.convStore.stream(ctx, session)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && s.readable(), err
}

// legacyConvSnapshot 是首屏、往上翻与替代推送共用的组装：库里 BeforeSeq 之前最新的一窗并上尾页，
// 同一条目以尾页为准。先取尾页再读库，两次读取之间入库位置前进的条目一定在库里。
func (a *App) legacyConvSnapshot(ctx context.Context, actor string, req wire.ConvSnapshotRequest, at *legacyConvPos) (wire.ConvSnapshot, string) {
	s, found, code := a.legacyConvStream(ctx, actor, req.SessionID)
	if code != "" {
		return wire.ConvSnapshot{}, code
	}
	req.Tail = false
	if !found {
		return a.readDaemonConv(ctx, actor, req)
	}
	var snap wire.ConvSnapshot
	if at != nil && req.BeforeSeq > 0 && req.BeforeSeq <= s.Through+1 {
		// 要的页整个在库里，不必惊动电脑端。
		snap = wire.ConvSnapshot{SessionID: req.SessionID, LastSeq: s.MaxSeq, Support: wire.ConvSupport{Supported: true, Vendor: s.Vendor}}
		if s.Support != nil {
			snap.Support = *s.Support
		}
	} else {
		tail, whole, code := a.readDaemonConvTail(ctx, actor, req.SessionID)
		if code != "" || whole {
			if whole && req.BeforeSeq > 0 { // 尾页请求没带游标，往上翻要按原请求再取
				return a.readDaemonConv(ctx, actor, req)
			}
			return tail, code
		}
		snap = tail
		if s, found, code = a.legacyConvStream(ctx, actor, req.SessionID); code != "" || !found {
			return wire.ConvSnapshot{}, cmp.Or(code, wire.ConvSnapshotDeniedBusy)
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = legacyConvWindow
	}
	limit = min(limit, convproj.MaxSnapshotItems)
	stored, err := a.storedConversationItems(ctx, s, 0, req.BeforeSeq, limit+1, true, "")
	if err != nil {
		return wire.ConvSnapshot{}, wire.ConvSnapshotDeniedBusy
	}
	byID := make(map[string]wire.ConvItem, len(stored)+len(snap.Items))
	for _, item := range slices.Concat(stored, snap.Items) {
		if req.BeforeSeq == 0 || item.Seq < req.BeforeSeq {
			byID[item.ID] = item
		}
	}
	items := make([]wire.ConvItem, 0, len(byID))
	for _, item := range byID {
		items = append(items, item)
	}
	slices.SortFunc(items, func(x, y wire.ConvItem) int { return cmp.Or(cmp.Compare(x.Seq, y.Seq), cmp.Compare(x.ID, y.ID)) })
	snap.Items, snap.OlderSeq, _ = convproj.WindowItems(items, wire.ConvSnapshotRequest{Limit: limit})
	if snap.Items == nil {
		snap.Items = []wire.ConvItem{}
	}
	snap.Tail, snap.Through, snap.More = false, 0, false
	if req.BeforeSeq > 0 {
		snap.Turn, snap.Live = nil, nil
		// 往上翻的一页带客户端手上的版本：输出进行中版本一直在走，用电脑端的会让它丢掉这页重取。
		if at != nil {
			snap.Epoch, snap.Rev = at.epoch, at.rev
		}
	}
	return snap, ""
}

// sendLegacyConv 把拼好的整窗按这条连接的账号还原送达编号后发出。
func (a *App) sendLegacyConv(ctx context.Context, c *wsConn, to convWaiter, snap wire.ConvSnapshot) bool {
	frame, err := wire.NewFrame(wire.TypeConvSnapshot, snap)
	if err != nil {
		return false
	}
	ids, err := a.convDeliveryIDs(ctx, snap.SessionID, frame)
	if err != nil || ctx.Err() != nil {
		return false
	}
	c.noteLegacyConv(snap.SessionID, snap.Epoch, snap.Rev)
	to.deliver(restoreDeliveryIDs(frame, c.actor, ids))
	return true
}

// serveLegacyConv 应答旧读法连接自己的请求：限流按一次请求算，拼装用到的电脑端读取不另扣。
func (a *App) serveLegacyConv(ctx context.Context, c *wsConn, waiter convWaiter, req wire.ConvSnapshotRequest) {
	// 旧应用在请求在途时把变化帧攒着不并入，往上翻那页要带它发请求时的版本：越早记越准。
	var at *legacyConvPos
	if sent, ok := c.legacyConvSent(req.SessionID); ok {
		at = &sent
	}
	release, denial, expired := a.convRequests.admitStoredRead(callerOf(waiter), req.SessionID)
	a.denyExpiredConvFlights(expired)
	if denial != "" {
		a.denyConversationSnapshot("", waiter, req, denial)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	// 页面断开就立刻让出在途名额、不再等电脑端，与其它快照请求一致。
	forget := a.convRequests.onDrop(c, func() { release(); cancel() })
	defer forget()
	snap, code := a.legacyConvSnapshot(ctx, c.actor, req, at)
	if code == "" {
		snap.SessionID, snap.RequestID = req.SessionID, req.RequestID
		if a.sessionAccessibleTo(c.actor, req.SessionID) && a.sendLegacyConv(ctx, c, waiter, snap) {
			return
		}
		code = wire.ConvSnapshotDeniedBusy
	}
	a.denyConversationSnapshot("", waiter, req, code)
}

// onDrop 登记连接断开时要收尾的事；返回的函数撤销登记并执行收尾。fn 须可重复调用。
func (r *convRequestRouter) onDrop(c *wsConn, fn func()) func() {
	r.mu.Lock()
	if r.drops == nil {
		r.drops = map[*wsConn]map[*func()]struct{}{}
	}
	if r.drops[c] == nil {
		r.drops[c] = map[*func()]struct{}{}
	}
	key := &fn
	r.drops[c][key] = struct{}{}
	r.mu.Unlock()
	if c.closedNow() { // 断开可能发生在登记之前
		fn()
	}
	return func() {
		r.mu.Lock()
		delete(r.drops[c], key)
		if len(r.drops[c]) == 0 {
			delete(r.drops, c)
		}
		r.mu.Unlock()
		fn()
	}
}

// pushLegacyConv 把电脑端主动推的尾页换成整窗：读一次，分给命中的旧读法连接。不带请求号，
// 客户端按主动推送处理；失败就不发。
func (a *App) pushLegacyConv(session string, conns []*wsConn) {
	ctx, cancel := context.WithTimeout(a.backgroundParent(), convAnswerBy)
	defer cancel()
	snap, code := a.legacyConvSnapshot(ctx, conns[0].actor, wire.ConvSnapshotRequest{SessionID: session}, nil)
	if code != "" {
		return
	}
	snap.SessionID, snap.RequestID = session, ""
	for _, c := range conns {
		if !c.closedNow() && a.convSubscriberAllowed(c, session) {
			a.sendLegacyConv(ctx, c, c, snap)
		}
	}
}

// legacyConvReadsDaemon 报告此刻能否向电脑端取数。已结束、已挂起或电脑离线的对话仍从库里读，
// 这时没有实时增量，库里首屏不会引起重取。
func (a *App) legacyConvReadsDaemon(session string) bool {
	s, ok := a.sessions.Get(session)
	return ok && s.EndedAt == nil && s.Running && s.SuspendedAt == nil && s.Phase != wire.PhasePreparing &&
		a.hub.DaemonGen(s.MachineID) != 0 && !a.daemonLacksConversation(s.MachineID, s.Agent)
}

// legacyConvShape 是旧版应用会发的两种请求：最新一窗与往上翻一页。
func legacyConvShape(r wire.ConvSnapshotRequest) bool {
	return !r.TurnOnly && !r.IndexOnly && !r.Index && !r.AfterSeqSet && r.AfterSeq == 0 && r.AroundSeq == 0 && r.SinceRev == 0 && r.Epoch == ""
}
