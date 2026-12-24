package relay

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 忙时暂存：会话阶段在跑一轮时，网页（和别的会话经 MCP 带「等这一轮结束」）发来的话
// 先进排队条，会话阶段的一轮结束只送队首一条。列表的全部状态迁移在 internal/stagedq，落库在 session_staged_store.go；
// 这里把它接到 relay 上：谁来改（网页 / MCP / 一轮结束）、写出去走哪里（queueSessionDelivery）、
// 改完推给谁。送出的唯一入口仍是 queueSessionDelivery——暂存不另起一条写终端的路。

// stagedTimers 记每个会话下一次编辑租约到期的定时器：页面关了没人再来，也要在到期时把欠着的那一次补送。
type stagedTimers struct {
	mu sync.Mutex
	at map[string]*time.Timer
}

// stagedDo 是网页、MCP、一轮结束三个入口唯一的交汇点：改列表、把该写的写出去、推给页面。
// origin 是这次改动的发起页面（立即插话时那一次送达的提示只给它），没有就按消息自己的来源。
func (a *App) stagedDo(ctx context.Context, sid string, op stagedq.Op, origin *wire.DeliveryOrigin) (stagedq.Outcome, error) {
	if op.Kind == stagedq.OpResumeAuto {
		op.Busy, _ = a.stagedBusy(sid)
	}
	if op.Kind == stagedq.OpTurnEnded {
		_, op.UpdateHold = a.stagedBusy(sid)
	}
	out, before, err := a.staged.apply(ctx, sid, op)
	if err != nil {
		a.log.Warn("relay: 暂存列表改动失败", zap.String("session", sid), zap.String("op", string(op.Kind)), zap.Error(err))
		return out, err
	}
	// 之前标了送出却没确认交给送达入口的（relay 在两步之间重启过），先补上；这次要送的另走下面。
	a.stagedReconcile(ctx, sid, out.Sends)
	for _, m := range out.Sends {
		// 暂存列表里点「立即发送」的那一条就是插话：不等这一轮结束，交给送达入口时按插话送。
		whenBusy := ""
		if op.Kind == stagedq.OpInsertNow && m.ID == op.ID {
			whenBusy = "interject"
		}
		a.stagedDispatch(ctx, sid, m, origin, whenBusy)
	}
	if out.List.Rev != before.Rev {
		a.pushStaged(sid, out.List)
	}
	if before.Mode == wire.StagedModeAuto && out.List.Mode == wire.StagedModeHeld {
		a.noticeStagedHeld(sid, op.Kind, out.List)
	}
	// poll-ok: 租约到期没有可订阅的事件，到点只能自己叫醒
	a.armStagedLease(sid, out.List)
	return out, nil
}

// stagedHeldTrigger 是列表从逐条送出转为停止的起因，写进给发件方的通知。
func stagedHeldTrigger(k stagedq.OpKind) string {
	switch k {
	case stagedq.OpSessionResume:
		return "session_resumed"
	case stagedq.OpTurnInterrupt:
		return "turn_interrupted"
	case stagedq.OpHold:
		return "hold"
	case stagedq.OpReturnQueued:
		return "return_queued"
	}
	return string(k)
}

// stagedHeldReason 是「对方的待发列表停住了」那条通知的 reason。
const stagedHeldReason = "staged_held"

// noticeStagedHeld：列表刚从逐条送出转为停止，留着的条目里有智能体发的，就给每个发件会话各发一条通知——
// 停住以后这些不会自动送出，发件方不能只靠先前「一轮结束逐条送出」的回执。
// 事件挂在被暂存的对话上、派发者写成发件会话：只有那个发件会话等得到（见 stagedHeldRecipient）。
func (a *App) noticeStagedHeld(sid string, kind stagedq.OpKind, l stagedq.List) {
	target, ok := a.sessions.Get(sid)
	if !ok {
		return
	}
	owner := a.loopOwnerOf(target)
	counts := map[string]int{}
	for _, m := range l.Items {
		if m.From != "" && m.From != sid {
			counts[m.From]++
		}
	}
	froms := make([]string, 0, len(counts))
	for from := range counts {
		froms = append(froms, from)
	}
	slices.Sort(froms)
	for _, from := range froms {
		sess := target
		sess.DispatchedBySession, sess.DispatchedByCredential = from, ""
		detail := map[string]any{"reason": stagedHeldReason, "targetSessionId": sid, "count": counts[from], "trigger": stagedHeldTrigger(kind)}
		a.emitLoopEvent(owner, sessiontools.EventSessionNotice, &sess, "", "", detail, "staged-held:"+sid+":"+strconv.FormatUint(l.Rev, 10)+":"+from)
	}
}

// stagedHeldRecipient：「待发列表停住了」的通知只给发件会话本人，不按成员事件转给对方的主持。
func stagedHeldRecipient(ev AgentEvent) (string, bool) {
	if ev.Kind != sessiontools.EventSessionNotice || eventDetail(ev)["reason"] != stagedHeldReason {
		return "", false
	}
	return ev.DispatcherSession, true
}

// stagedSourceMCPInput：send_session_input 的 waitTurnEnd 暂存。它和 send_session_message 同是 MCP 来源，但不认占位，
// 送出时正文原样写进终端，所以单独记来源供审计归一；是否展开由持久化的 ExpandMentions 决定。
const stagedSourceMCPInput = "mcp_input"

// stagedSource 是这一条送出时记在送达记录上的来源。
func stagedSource(m stagedq.Message) string {
	if m.Source == "" {
		return "web"
	}
	return m.Source
}

// stagedDispatch 把一条标了「送出」的消息交给送达入口。编号就是幂等键：同一条再来一次不会写第二遍。
func (a *App) stagedDispatch(ctx context.Context, sid string, m stagedq.Message, page *wire.DeliveryOrigin, whenBusy string) {
	origin := page
	if origin == nil {
		origin = &wire.DeliveryOrigin{Kind: wire.OriginSystem}
		if m.From != "" {
			origin = &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: m.From}
		}
	}
	source := stagedSource(m)
	if source == "group" {
		origin = &wire.DeliveryOrigin{Kind: wire.OriginGroup}
		if whenBusy == "" {
			whenBusy = "queue"
		}
	}
	expand := m.ExpandMentions
	if source == stagedSourceMCPInput {
		source = "mcp"
	}
	opts := deliveryOpts{Origin: origin, Attachments: m.Attachments, ExpandMentions: expand, WhenBusy: whenBusy}
	if s, ok := a.sessions.Get(sid); ok && deadlineInherit(s) {
		// 一小时从暂存那一刻起算：送出时已经满了就不再送，直接落失败(超时)；没满就把受理时刻带下去。
		if a.stagedExpired(m) {
			if err := a.stagedFailTimeout(ctx, s, m); err == nil {
				if e := a.staged.markDispatched(ctx, sid, m.ID); e != nil {
					a.log.Warn("relay: 暂存消息已按超时结案，标记失败（重启后会再核一遍，不会写两条）", zap.String("session", sid), zap.String("message", m.ID), zap.Error(e))
				}
			} else {
				a.log.Warn("relay: 暂存消息超时结案失败，下一轮扫描再试", zap.String("session", sid), zap.String("message", m.ID), zap.Error(err))
			}
			return
		}
		opts.AcceptedAt = time.UnixMilli(m.At)
	}
	_, err := a.queueSessionDelivery(ctx, m.Owner, sid, m.ID, m.Text, source, nil, opts, "staged=1")
	switch {
	case err == nil:
		if e := a.staged.markDispatched(ctx, sid, m.ID); e != nil {
			a.log.Warn("relay: 暂存消息已送出，标记失败（重启后会按同一编号再交一次，不会写两遍）", zap.String("session", sid), zap.String("message", m.ID), zap.Error(e))
		}
	case stagedTransient(err):
		// 送达入口一时不可用（库抖动）：这条留在「已送出未确认」里，下次碰这个会话和 relay 启动时再交，编号即幂等键。
		a.log.Warn("relay: 暂存消息暂时没能交给送达入口", zap.String("session", sid), zap.String("message", m.ID), zap.Error(err))
	default:
		// 永久被拒（会话没了、不支持……）：放回队首，让人看得见，不静默丢。
		a.log.Warn("relay: 暂存消息被送达入口拒绝，放回列表", zap.String("session", sid), zap.String("message", m.ID), zap.Error(err))
		back, _, e := a.staged.apply(ctx, sid, stagedq.Op{Kind: stagedq.OpRestore, Message: m})
		if e == nil && back.Dirty {
			a.pushStaged(sid, back.List)
		}
	}
}

func stagedTransient(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errDeliveryUnavailable)
}

// stagedReconcile 补交这个会话里「已送出、未确认」的消息；skip 是这一次本来就要送的，不重复。
func (a *App) stagedReconcile(ctx context.Context, sid string, skip []stagedq.Message) {
	pending, err := a.staged.undispatchedFor(ctx, sid)
	if err != nil || len(pending) == 0 {
		return
	}
	for _, m := range pending {
		if stagedHas(skip, m.ID) {
			continue
		}
		a.stagedDispatch(ctx, sid, m, nil, "")
	}
}

func stagedHas(ms []stagedq.Message, id string) bool {
	for _, m := range ms {
		if m.ID == id {
			return true
		}
	}
	return false
}

// pushStaged 把整份列表推给能看到这个会话的页面。
func (a *App) pushStaged(sid string, l stagedq.List) {
	f, err := wire.NewFrame(wire.TypeSessionStaged, a.stagedView(sid, l))
	if err != nil {
		return
	}
	a.broadcastSessionEvent(sid, f)
}

// stagedView 是列表给页面和智能体看的样子。
func (a *App) stagedView(sid string, l stagedq.List) wire.StagedList {
	v := wire.StagedList{SessionID: sid, Rev: l.Rev, Mode: l.Mode, Owed: l.Owed, Items: make([]wire.StagedItem, 0, len(l.Items)), Max: wire.StagedMax}
	if s, ok := a.sessions.Get(sid); ok {
		v.Busy = turnStartBlockedReason(s, false) == turnStartBlockedRunning
		v.SendNowMode = a.sessionSendNowMode(s)
		v.SendNowInTurn = a.sessionSendNowInTurn(s)
		v.SendNow = v.SendNowMode != wire.SendNowNone
		if l.UpdateHold != "" {
			window := a.upgradeScheduler.activeUpdateWindow(s.MachineID)
			if window.id == l.UpdateHold {
				v.WaitFor, v.UpdateUntil = "update", window.until.UnixMilli()
			}
		}
	}
	if l.Undo != nil {
		v.UndoMerged = l.Undo.Merged
	}
	for _, m := range l.Items {
		it := wire.StagedItem{ID: m.ID, Text: m.Text, Attachments: m.Attachments, At: m.At, From: m.From, Editing: m.Editing(), LeaseUntil: m.LeaseUntil}
		it.ExpandMentions, it.DisplayText = m.ExpandMentions, m.Text
		if m.ExpandMentions {
			it.DisplayText = expandMentionTokens(m.Text) // 与送达使用同一持久标记
		}
		if m.From != "" {
			if s, ok := a.sessions.Get(m.From); ok {
				it.FromName, it.FromRole = a.sessionDisplayTitle(s), string(s.ActionRole)
			}
		}
		if stagedSource(m) == "group" {
			it.FromName = a.groupStagedName(sid, m.ID)
		}
		v.Items = append(v.Items, it)
	}
	return v
}

// armStagedLease 在最早的编辑租约到期时叫醒自己：到期按取消编辑处理，欠着的那一次随之补上。
func (a *App) armStagedLease(sid string, l stagedq.List) {
	at := stagedq.NextLeaseExpiry(l)
	key := "staged:" + sid
	if at == 0 {
		a.cancelSADelayed(key)
		return
	}
	a.armSADelayed("session.staged.lease", key, time.UnixMilli(at).Add(50*time.Millisecond), func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, _ = a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
	})
}

// stagedGate 取这个会话的排队锁（I1/I3）。判忙与暂存、一轮结束出队都在它里面；它外于 deliveryLanes，
// 持 deliveryLanes 的路径一律不进来。
func (a *App) stagedGate(sid string) func() {
	l := &a.stagedGates[stableLockStripe(sid)]
	l.Lock()
	return l.Unlock
}

// stagedBusy reports whether ordinary sends must wait and identifies a window
// when it is the reason an otherwise idle conversation must wait.
func (a *App) stagedBusy(sid string) (busy bool, windowID string) {
	s, ok := a.sessions.Get(sid)
	if !ok {
		return false, ""
	}
	windowID = a.updateWindowHolds(s).id
	// 换权限期间按开始换时定下的算，进程停没停不改变先后。还没定下时照原来判。
	// 一轮已经结束、出队记在占位上时，那条还排着，仍算忙。
	a.permissionSwitchMu.Lock()
	ph := a.permissionSwitching[sid]
	held := ph != nil && ph.step >= permissionStepHolding && (ph.busyKnown || ph.turnOp != nil)
	heldBusy := held && (ph.busy || ph.turnOp != nil)
	a.permissionSwitchMu.Unlock()
	if held {
		return heldBusy || windowID != "", windowID
	}
	return turnStartBlockedReason(s, false) == turnStartBlockedRunning || windowID != "", windowID
}

// admitQueuedSend 是网页发送与 MCP「等这一轮结束」的受理：在排队锁里看会话阶段，忙就进排队条（staged=true），
// 不忙就什么都不改、回 staged=false，由调用方在锁外直接走送达入口（I3：不在排队锁里等送达）。
func (a *App) admitQueuedSend(ctx context.Context, sid string, rev *uint64, m stagedq.Message, honorWindow bool, origin *wire.DeliveryOrigin) (stagedq.Outcome, bool, error) {
	unlock := a.stagedGate(sid)
	defer unlock()
	busy, windowID := a.stagedBusy(sid)
	if !busy || (!honorWindow && windowID != "") {
		return stagedq.Outcome{OK: true}, false, nil
	}
	out, err := a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpStage, Rev: rev, Message: m, UpdateHold: windowID}, origin)
	return out, true, err
}

// stagedKick releases an idle queue after a window closes or a conversation
// reconnects. The staged gate serializes it with the last admission and turn end.
func (a *App) stagedKick(sid, key string, requireUpdateHold bool) {
	unlock := a.stagedGate(sid)
	defer unlock()
	session, ok := a.sessions.Get(sid)
	if !ok || !session.Running || session.SuspendedAt != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	list, err := a.staged.snapshot(ctx, sid)
	if err != nil {
		a.log.Warn("relay: 更新后读取排队条失败", zap.String("session", sid), zap.Error(err))
		return
	}
	if len(list.Items) == 0 || (requireUpdateHold && list.UpdateHold == "") {
		return
	}
	if busy, _ := a.stagedBusy(sid); !busy && turnStartBlockedReason(session, false) == turnStartOK {
		out, err := a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpKick, TurnKey: key}, nil)
		if err != nil || out.List.Rev != list.Rev {
			return
		}
	}
	if list.UpdateHold != "" {
		a.pushStaged(sid, list) // Refresh the header even if the queue could not send yet.
	}
}

// stagedOnTurnDone 接会话阶段的一轮结束（phaseTurnDone 里、阶段迁移成功之后同步调用，I2）。轮次只来自 daemon 看到的
// 智能体真实一轮（T1）：正常结束或出错结束 → 送队首一条；被停下（cancelled）→ 留着的停住等用户；
// 但若这次 cancelled 是终端排队「强制送达」按的 ESC 引起的（T4），只记下、不停住，智能体接着处理插队的那条，那一轮结束再送。
func (a *App) stagedOnTurnDone(ev wire.TurnDone) {
	key := "turn:" + ev.Generation
	if ev.Generation == "" {
		key = "turn:" + uuid.NewString() // 老 daemon 不带代际：每个结束信号各算一次，不互相吞掉
	}
	op := stagedq.Op{Kind: stagedq.OpTurnEnded, TurnKey: key}
	// 标记只认紧接着的这一次结束：智能体若把插队的那条并在同一轮里、这一轮正常结束，标记也随之作废，
	// 不会留到之后把用户自己按的停止误当成强制送达。
	forced := a.takeQueueForceMark(ev.SessionID)
	if ev.Code == "cancelled" {
		op.Kind = stagedq.OpTurnInterrupt
		if forced {
			op.Kind = stagedq.OpTurnYielded
		}
	}
	if op.Kind == stagedq.OpTurnEnded && ev.ModelStop != nil && a.modelStopHoldTurn(ev) {
		op.Kind = stagedq.OpTurnYielded
	}
	// 换权限占着位：这次出队记在占位上，收口时再执行；旧进程被停产生的「中断」丢掉，不让列表停住。
	if a.deferTurnForPermission(ev.SessionID, op) {
		return
	}
	// 一轮结束先让切换槽走（S5）：排队的换模型请求此刻下发，排队条队首等它到终态再放。
	if a.switchOnTurnEnd(ev.SessionID, op) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	unlock := a.stagedGate(ev.SessionID)
	defer unlock()
	_, _ = a.stagedDo(ctx, ev.SessionID, op, nil)
}

func (a *App) deferTurnForPermission(sid string, op stagedq.Op) bool {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	ph := a.permissionSwitching[sid]
	if ph == nil || ph.step < permissionStepHolding {
		return false
	}
	if ph.step == permissionStepHolding && ph.turnOp == nil {
		ph.turnOp = &op
	}
	return true
}

// stagedSessionEnded / stagedSessionResumed / stagedSessionRemoved 接会话生命周期。
func (a *App) stagedSessionEnded(sid string) {
	a.switchSessionEnded(sid)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpSessionEnded}, nil)
}

func (a *App) stagedSessionResumed(sid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpSessionResume}, nil)
}

func (a *App) stagedSessionUpgradeResumed(sid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpUpgradeResumed}, nil)
}

func (a *App) stagedSessionRemoved(sid string) {
	a.cancelSADelayed("staged:" + sid)
	a.switchSessionRemoved(sid)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a.stagedTimers.mu.Lock()
	if t := a.stagedTimers.at[sid]; t != nil {
		t.Stop()
		delete(a.stagedTimers.at, sid)
	}
	a.stagedTimers.mu.Unlock()
	if err := a.staged.deleteSession(ctx, sid); err != nil {
		a.log.Warn("relay: 会话移除时清暂存失败", zap.String("session", sid), zap.Error(err))
	}
}

// startStaged 在 relay 启动时做两件事：把还有编辑租约的会话挂上到期定时器、把已标送出却没确认交给送达入口的补交一遍。
// 「忙不忙」不在这里存：它只看会话阶段（I1）。
func (a *App) startStaged(ctx context.Context) {
	if sids, err := a.staged.leasedSessions(ctx); err != nil {
		a.log.Warn("relay: 启动时读暂存的编辑租约失败", zap.Error(err))
	} else {
		for _, sid := range sids {
			_, _ = a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
		}
	}
	pending, err := a.staged.undispatchedAll(ctx, "")
	if err != nil {
		a.log.Warn("relay: 启动时读未确认的暂存消息失败", zap.Error(err))
		return
	}
	for _, p := range pending {
		a.stagedDispatch(ctx, p.SessionID, p.Message, nil, "")
	}
}

// stagedReasonMessage 给 MCP 与 API 一致的人可读解释；网页按原因码本地化。
func stagedReasonMessage(reason string) string {
	if reason == wire.StagedMixedMentions {
		return "这些消息对电脑提及的处理方式不同，不能合并"
	}
	return ""
}
