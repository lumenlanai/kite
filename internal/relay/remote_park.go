package relay

import (
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// remote_park.go —— 跨机 exec/agent 撞授权门后的「真异步 park-等审批」。
//
// 修的现场：跨机调用撞门时 relay 过去**秒回 op_password_required 就 return**（remote_routing.go），
// 不 park 请求、不等审批——「异步 pending」只在给人看的控制台侧，没接到调用 agent 这一侧；agent 当硬失败
// 放弃/狂重试。改为：撞门 → **park 挂起**本次请求、限时（remoteParkWindow）等审批：
//   - 用户批准（authz_center_api.postAuthzAllowOnce）→ wakeParkedApprove → **重跑整条 dispatchRemoteWrite
//     授权闸**（此刻 Decide 命中批准装的 onceGrant → CrossAllow → 复用既有路由尾段下发目标机回真结果）；
//   - 用户拒绝（postAuthzReject）→ wakeParkedReject → 回终态 RemoteStatusRejected（agent 别重试）；
//   - 等待窗超时 → 回 op_password_required（PendingEvent 仍在，agent 可稍后重试重新 park）。
//
// **安全基石**：唤醒 = 把存下的原始 remoteWriteReq 重新喂 dispatchRemoteWrite，重跑 sameOwner /
// 订阅到期 / Decide 全套守门（绝不存/放行一条「已授权转发帧」）——与「秒回后 agent 自己重试」逐字等价，
// 不新开任何绕过授权的口。onceGrant 严绑 (owner,origin,target,action,command) 单次消费 → 保「允许这次=
// 放行一次」：并发同 tuple 两副本，批准装一个 grant，第一条 dispatch 命中消费 → 路由，第二条重跑 Decide
// 落空 → 自动重新 park（复用同一未过期 pending）。
//
// 有界性（照 remote_req_router）：① 唤醒/超时消费即删；② 发起 daemon 断连 dropMachine 清其全部 park；
// ③ TTL 兜底清 + 硬上界 maxParkedRemoteEntries 逐出最旧（逐出项回 op_password_required 可重试，不静默丢）。

const (
	// defaultRemoteParkWindow —— park 等审批窗口：agent 工具调用在此期间真阻塞，不宜拖到数分钟；
	// 90s 够用户看红点/webhook 点一下。须 < daemon 侧 remoteApprovalBudget（2min）以保 daemon 收到终态回执。
	defaultRemoteParkWindow = 90 * time.Second
	// maxParkedRemoteEntries —— 在途 park 硬上界：达界再 park 逐出最旧一项（防撞门被高频灌爆内存）。
	maxParkedRemoteEntries = 4096
	// remoteParkTTL —— park 兜底清窗口：正常由唤醒/90s 超时消费；TTL 只兜「唤醒与超时都没来」的残留。
	remoteParkTTL = 30 * time.Minute
)

// parkedRemote 记一次挂起的跨机写请求：原始请求全量（含 forward/reply 闭包、originMachine）+ 唤醒匹配元组 + 超时定时器。
type parkedRemote struct {
	w         remoteWriteReq  // 原始请求全量（唤醒 = 重新喂 dispatchRemoteWrite；拒绝/超时 = 调 w.reply）
	req       CrossMachineReq // 唤醒匹配元组（= 授权判定元组，直接作 map 键，comparable）
	pendingID string          // 关联 PendingEvent.ID：拒绝只回给挂在被拒那个事件下的实例
	// token 是这一次登记的实例身份（[汇流 DC-5b · V2-2]）：park 每登记一次发一个单调递增的 token。
	// 超时 timer 与登记后复核都按 (reqID, token) 取，只取走自己登记的那个实例。
	token uint64
	timer *time.Timer // 等待窗超时定时器（唤醒/逐出/断连时 Stop）
	at    time.Time
}

func (p *parkedRemote) stopTimer() {
	if p != nil && p.timer != nil {
		p.timer.Stop()
	}
}

// parkRoute 是 park 的路由索引键（owner + 来源 + 目标）：接入批准装上整条路由的委派后按它取存量。
type parkRoute struct {
	owner, origin, target string
}

func parkRouteOf(req CrossMachineReq) parkRoute {
	return parkRoute{req.Owner, req.OriginMachine, req.TargetMachine}
}

// remoteParkRouter 是「reqID→挂起项」+「授权元组→reqID 集」+「路由→reqID 集」三索引的有界表
// （TTL + dropMachine + 硬上界三重回收）。一个 PendingEvent(tuple) ↔ 一到多个 park(reqID)（agent 并发发了
// 一字不差的多条）——审批一次按 tuple 唤醒全部。三个索引在同一把锁里维护，同一实例只会被取走一次。
type remoteParkRouter struct {
	mu      sync.Mutex
	byReqID map[string]*parkedRemote
	byTuple map[CrossMachineReq]map[string]bool
	byRoute map[parkRoute]map[string]bool
	seq     uint64
	ttl     time.Duration
	now     func() time.Time
}

func newRemoteParkRouter() *remoteParkRouter {
	return &remoteParkRouter{
		byReqID: map[string]*parkedRemote{},
		byTuple: map[CrossMachineReq]map[string]bool{},
		byRoute: map[parkRoute]map[string]bool{},
		ttl:     remoteParkTTL,
		now:     time.Now,
	}
}

// park 登记一个挂起项并在锁内装超时定时器（timer 字段与 map 插入原子，杜绝「小窗口 timer 先于插入触发」竞态 +
// 与唤醒读 timer 的数据竞争）。同 reqID 已存在 → 先删旧项 Stop 旧 timer（旧实例的回调按 token 取不到新实例）。
// 达硬上界 → 逐出最旧（返回给调用方回投）。返回本次登记的 token。
func (r *remoteParkRouter) park(p *parkedRemote, window time.Duration, onTimeout func(reqID string, token uint64)) (token uint64, evicted *parkedRemote) {
	r.mu.Lock()
	r.pruneLocked()
	if old, ok := r.byReqID[p.w.reqID]; ok {
		r.removeLocked(old)
		old.stopTimer()
	}
	if len(r.byReqID) >= maxParkedRemoteEntries {
		evicted = r.evictOldestLocked()
	}
	r.seq++
	p.token = r.seq
	p.at = r.now()
	r.byReqID[p.w.reqID] = p
	addIndex(r.byTuple, p.req, p.w.reqID)
	addIndex(r.byRoute, parkRouteOf(p.req), p.w.reqID)
	reqID, tok := p.w.reqID, p.token
	p.timer = time.AfterFunc(window, func() { onTimeout(reqID, tok) })
	r.mu.Unlock()
	if evicted != nil {
		evicted.stopTimer()
	}
	return tok, evicted
}

func addIndex[K comparable](idx map[K]map[string]bool, key K, reqID string) {
	set := idx[key]
	if set == nil {
		set = map[string]bool{}
		idx[key] = set
	}
	set[reqID] = true
}

func dropIndex[K comparable](idx map[K]map[string]bool, key K, reqID string) {
	if set := idx[key]; set != nil {
		delete(set, reqID)
		if len(set) == 0 {
			delete(idx, key)
		}
	}
}

// takeInstance 原子取删 (reqID, token) 这一个实例（超时回调与登记后复核用）：同一 reqID 后来又登记了新实例时取不到。
func (r *remoteParkRouter) takeInstance(reqID string, token uint64) (*parkedRemote, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.byReqID[reqID]
	if !ok || p.token != token {
		return nil, false
	}
	r.removeLocked(p)
	p.stopTimer()
	return p, true
}

// dropReqID 删掉 reqID 当前登记着的实例，不看 token（MCP 调用方退出时用：调用方已经不等了）。
func (r *remoteParkRouter) dropReqID(reqID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.byReqID[reqID]; ok {
		r.removeLocked(p)
		p.stopTimer()
	}
}

// takeByTuple 原子取走某授权元组当时登记着的挂起项。pendingID 非空时只取挂在这个事件下的实例
// （旧事件晚到的拒绝不会把后来新事件下挂着的调用一并拒掉）；空串取全部（批准后重跑全套门）。
func (r *remoteParkRouter) takeByTuple(req CrossMachineReq, pendingID string) []*parkedRemote {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.takeSetLocked(r.byTuple[req], func(p *parkedRemote) bool { return pendingID == "" || p.pendingID == pendingID })
}

func (r *remoteParkRouter) takeSetLocked(set map[string]bool, keep func(*parkedRemote) bool) []*parkedRemote {
	if len(set) == 0 {
		return nil
	}
	out := make([]*parkedRemote, 0, len(set))
	for reqID := range set {
		if p, ok := r.byReqID[reqID]; ok && keep(p) {
			out = append(out, p)
		}
	}
	for _, p := range out {
		r.removeLocked(p)
		p.stopTimer()
	}
	return out
}

// dropMachine 清某发起机作为 origin 的全部挂起（发起 daemon 断连即回收——回投无处可去、不等 TTL/超时，防泄漏）。
func (r *remoteParkRouter) dropMachine(originMachine string) {
	if originMachine == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.byReqID {
		if p.w.originMachine == originMachine {
			r.removeLocked(p)
			p.stopTimer()
		}
	}
}

// removeLocked 从三个索引删除一项（调用方持锁；不 Stop timer，交调用方）。
func (r *remoteParkRouter) removeLocked(p *parkedRemote) {
	delete(r.byReqID, p.w.reqID)
	dropIndex(r.byTuple, p.req, p.w.reqID)
	dropIndex(r.byRoute, parkRouteOf(p.req), p.w.reqID)
}

func (r *remoteParkRouter) pruneLocked() {
	now := r.now()
	for _, p := range r.byReqID {
		if now.Sub(p.at) > r.ttl {
			r.removeLocked(p)
			p.stopTimer()
		}
	}
}

func (r *remoteParkRouter) evictOldestLocked() *parkedRemote {
	var oldest *parkedRemote
	for _, p := range r.byReqID {
		if oldest == nil || p.at.Before(oldest.at) {
			oldest = p
		}
	}
	if oldest != nil {
		r.removeLocked(oldest)
	}
	return oldest
}

// ── App 层 park / 唤醒（挂在 remote_routing 撞门分支 + authz_center_api 批准/拒绝 hook）──

// parkRemoteWrite 撞授权门后挂起本次请求，限时等审批。发起 daemon 的 awaitRemoteResponse
// 继续阻塞；超时回 op_password_required（可重试）；park 表满逐出亦回可重试提示（不静默丢）。
//
// 纪元握手（[汇流 DC-5b · V2-2]）：
//   - 截止时间固定：第一次 park 时定为当时 + 等待窗，之后每次重跑都带着它走，再次 park 只给剩下的时间；
//     剩余不大于 0 直接回 op_password_required，不再登记。批准再多、纪元变得再勤，也不会延长等待或重复下发。
//   - 登记后复核纪元与事件现态：事件已被拒绝 → 取回自己的实例回 rejected；其它终态或纪元变了（Decide 与登记之间
//     装过授权，对应的唤醒可能错过了这一条）→ 取回自己的实例重跑全套门。取不到说明唤醒或超时已经拿走它，什么都不做。
func (a *App) parkRemoteWrite(w remoteWriteReq, req CrossMachineReq, pendingID string, e0 AuthzEpoch) {
	window := a.remoteParkWindow
	if window <= 0 {
		window = defaultRemoteParkWindow
	}
	now := a.parkedRemote.now()
	if w.parkDeadline.IsZero() {
		w.parkDeadline = now.Add(window)
	}
	remaining := w.parkDeadline.Sub(now)
	if remaining <= 0 {
		w.reply(wire.RemoteStatusOpPasswordRequired, "approval timed out; retry the same call")
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusOpPasswordRequired, "park timeout")
		return
	}
	token, evicted := a.parkedRemote.park(&parkedRemote{w: w, req: req, pendingID: pendingID}, remaining, func(reqID string, tok uint64) {
		if got, ok := a.parkedRemote.takeInstance(reqID, tok); ok {
			got.w.reply(wire.RemoteStatusOpPasswordRequired, "approval timed out; retry the same call")
			a.auditRemote(got.w.auditKind, got.w.originMachine, got.w.claimedActor, got.w.target, got.w.action, got.w.command,
				wire.RemoteStatusOpPasswordRequired, "park timeout")
		}
	})
	if evicted != nil {
		evicted.w.reply(wire.RemoteStatusOpPasswordRequired, "approval queue full; retry the same call")
		a.auditRemote(evicted.w.auditKind, evicted.w.originMachine, evicted.w.claimedActor, evicted.w.target,
			evicted.w.action, evicted.w.command, wire.RemoteStatusOpPasswordRequired, "park evicted")
	}
	if a.parkRecheckHook != nil {
		a.parkRecheckHook(w.reqID)
	}
	state := a.crossAuthz.PendingOutcome(req.Owner, pendingID)
	e1 := a.crossAuthz.Epoch(req.Owner, req.OriginMachine, req.TargetMachine)
	if state == PendingStillPending && e1 == e0 {
		return
	}
	got, ok := a.parkedRemote.takeInstance(w.reqID, token)
	if !ok {
		return
	}
	if state == PendingOutcomeRejected {
		a.replyParkedRejected(got)
		return
	}
	a.dispatchRemoteWrite(got.w)
}

func (a *App) replyParkedRejected(p *parkedRemote) {
	p.w.reply(wire.RemoteStatusRejected, "operation rejected by user")
	a.auditRemote(p.w.auditKind, p.w.originMachine, p.w.claimedActor, p.w.target, p.w.action, p.w.command,
		wire.RemoteStatusRejected, "rejected by user")
}

// wakeParkedApprove 用户批准某待授权事件（允许这一次 / 始终允许）后唤醒同元组的全部挂起项：逐个**重跑当前全部授权门**，
// 命中任何一条仍然有效的授权就放行。绝不存放行帧、绝不跳守门。
func (a *App) wakeParkedApprove(req CrossMachineReq) {
	for _, p := range a.parkedRemote.takeByTuple(req, "") {
		go a.dispatchRemoteWrite(p.w)
	}
}

// wakeParkedReject 用户拒绝某待授权事件后，只唤醒挂在这个事件下的实例：回终态 RemoteStatusRejected（agent 别重试）。
func (a *App) wakeParkedReject(ev PendingEvent) {
	for _, p := range a.parkedRemote.takeByTuple(ev.Req(), ev.ID) {
		a.replyParkedRejected(p)
	}
}

// takeByRoute 原子取走 owner 在 origin→target 路由上的全部挂起项（接入批准装了整条路由的委派后唤醒存量）。
func (r *remoteParkRouter) takeByRoute(owner, origin, target string) []*parkedRemote {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.takeSetLocked(r.byRoute[parkRoute{owner, origin, target}], func(*parkedRemote) bool { return true })
}

// wakeParkedRoute 接入批准确实装了整条路由的委派（grant=true）后，取出 owner 在 origin→target 上的全部存量逐项重跑
// （[汇流 DC-5b · Q2]）。不依赖待授权列表：它们已经被覆盖清理结清了。
func (a *App) wakeParkedRoute(owner, origin, target string) {
	for _, p := range a.parkedRemote.takeByRoute(owner, origin, target) {
		go a.dispatchRemoteWrite(p.w)
	}
}
