package relay

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/wire"
)

const convSnapshotFlightTTL = 20 * time.Second

func (c *wsConn) setConvWatch(ids []string) {
	c.watchMu.Lock()
	defer c.watchMu.Unlock()
	c.convWatch = make(map[string]struct{}, len(ids))
	for _, id := range ids {
		c.convWatch[id] = struct{}{}
	}
}
func (c *wsConn) watchesConv(session string) bool {
	c.watchMu.RLock()
	defer c.watchMu.RUnlock()
	_, ok := c.convWatch[session]
	return ok
}
func (h *Hub) ConversationHasViewer(session string, allow func(string) bool) bool {
	for _, c := range h.snapshotWebs() {
		if c.watchesConv(session) && allow(c.actor) {
			return true
		}
	}
	return false
}
func (a *App) broadcastConversation(session string, f wire.Frame) {
	var ids map[string]wireDeliveryRef
	loaded := false
	byActor := map[string]wire.Frame{}
	for _, c := range a.hub.snapshotWebs() {
		if a.convSubscriberAllowed(c, session) {
			out, ok := byActor[c.actor]
			if !ok {
				if !loaded { // 没人在看就不查库
					ids, loaded = a.convDeliveryIDs(session, f), true
				}
				out = restoreDeliveryIDs(f, c.actor, ids)
				byActor[c.actor] = out
			}
			c.enqueue(out)
		}
	}
}
func (a *App) convSubscriberAllowed(c *wsConn, session string) bool {
	return c.watchesConv(session) && a.sessionAccessibleTo(c.actor, session)
}
func (a *App) forwardConversation(machine string, f wire.Frame) {
	var env struct {
		SessionID string `json:"sessionId"`
		RequestID string `json:"requestId"`
	}
	if f.Decode(&env) != nil {
		return
	}
	owner, ok := a.sessions.MachineOf(env.SessionID)
	if !ok || owner != machine {
		return
	}
	f = a.decorateConvReplies(env.SessionID, f) // DSH 提问卡补上答复状态（网页、MCP 读同一份）
	if f.Type == "" {
		return
	} // Superseded projection: do not broadcast or satisfy a snapshot waiter.
	var live *wire.ConvLive
	if f.Type == wire.TypeConvEvent {
		var delta wire.ConvDelta
		if f.Decode(&delta) == nil {
			live = delta.Live
		}
	} else {
		var snapshot wire.ConvSnapshot
		if f.Decode(&snapshot) == nil {
			live = snapshot.Live
		}
	}
	if live != nil {
		if live.Queue == nil {
			a.sessionNativeQueues.Delete(env.SessionID)
		} else {
			a.sessionNativeQueues.Store(env.SessionID, *live.Queue)
		}
	}
	if f.Type == wire.TypeConvSnapshot && env.RequestID != "" {
		a.replyConversationSnapshot(env.SessionID, env.RequestID, f)
		return
	}
	a.broadcastConversation(env.SessionID, f)
}

func (a *App) handleConvWatch(c *wsConn, f wire.Frame) {
	var watch wire.ConvWatch
	if f.Decode(&watch) != nil || len(watch.SessionIDs) > 64 {
		return
	}
	c.setConvWatch(watch.SessionIDs)
	a.viewers.scheduleSyncAll()
}

// convWaiter 是一次对话快照请求的等待方：网页连接，或读会话 MCP 工具的一次调用。
// 两者走同一个 flight 表、同一套限流，回包前同样先核对会话仍可访问。
type convWaiter interface {
	waiterActor() string
	deliver(wire.Frame)
}

func (c *wsConn) waiterActor() string  { return c.actor }
func (c *wsConn) deliver(f wire.Frame) { c.enqueue(f) }

// mcpConvWaiter 每次 MCP 调用新建一个；通道容量 1，deliver 永不阻塞（读取方走了也不会卡住回包）。
type mcpConvWaiter struct {
	who string
	ch  chan wire.Frame
}

func newMCPConvWaiter(actor string) *mcpConvWaiter {
	return &mcpConvWaiter{who: actor, ch: make(chan wire.Frame, 1)}
}
func (w *mcpConvWaiter) waiterActor() string { return w.who }
func (w *mcpConvWaiter) deliver(f wire.Frame) {
	select {
	case w.ch <- f:
	default:
	}
}

type convSnapshotFlight struct {
	id      string
	session string
	owner   string
	until   time.Time
	// waiters holds every client request ID a waiter has on this window: a second
	// request from the same connection adds its ID instead of replacing the first.
	waiters map[convWaiter][]string
}

// convFlightReply is one client request waiting on a flight.
type convFlightReply struct {
	conn     convWaiter
	clientID string
}

// replies copies every waiting client request. Call it under the router lock.
func (f *convSnapshotFlight) replies() []convFlightReply {
	out := make([]convFlightReply, 0, len(f.waiters))
	for conn, ids := range f.waiters {
		for _, id := range ids {
			out = append(out, convFlightReply{conn: conn, clientID: id})
		}
	}
	return out
}

// expiredConvFlight is a flight removed past its deadline whose waiters still need an answer.
type expiredConvFlight struct {
	session string
	replies []convFlightReply
}

// takeExpiredLocked removes the flights past their deadline and returns their
// waiters; the caller answers them after releasing the router lock.
func (r *convRequestRouter) takeExpiredLocked(now time.Time) []expiredConvFlight {
	var expired []expiredConvFlight
	for key, flight := range r.pending {
		if now.After(flight.until) {
			expired = append(expired, expiredConvFlight{session: flight.session, replies: flight.replies()})
			delete(r.pending, key)
		}
	}
	return expired
}

func (a *App) denyConvFlightReplies(machine, session string, replies []convFlightReply, code string) {
	for _, reply := range replies {
		a.denyConversationSnapshot(machine, reply.conn, wire.ConvSnapshotRequest{SessionID: session, RequestID: reply.clientID}, code)
	}
}

// denyExpiredConvFlights answers the waiters of flights removed past their deadline with an explicit busy code.
func (a *App) denyExpiredConvFlights(expired []expiredConvFlight) {
	for _, flight := range expired {
		a.denyConvFlightReplies("", flight.session, flight.replies, wire.ConvSnapshotDeniedBusy)
	}
}

type convRequestRouter struct {
	mu             sync.Mutex
	pending        map[string]*convSnapshotFlight // key = convFlightKey（会话 + 取哪一窗）
	accounts       *ratelimit.Keyed
	storedReads    map[string]int
	storedInFlight int
}

// convFlightKey 让同一会话、同一窗的请求合并成一次向 daemon 的请求；窗不同的请求各走各的，
// 否则后到的会拿到别人那一窗。
func convFlightKey(cmd wire.ConvSnapshotRequest) string {
	return fmt.Sprintf("%q|%d|%d|%d|%t|%q|%d|%d|%t|%t|%d|%t", cmd.SessionID, cmd.AfterSeq, cmd.BeforeSeq, cmd.Limit, cmd.TurnOnly, cmd.Epoch, cmd.SinceRev, cmd.AroundSeq, cmd.Index, cmd.IndexOnly, cmd.IndexSinceSeq, cmd.Tail)
}

func (a *App) serveStoredSnapshot(c convWaiter, req wire.ConvSnapshotRequest) {
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
	defer cancel()
	snap, stored, code := a.readConversation(ctx, c.waiterActor(), req)
	if !stored {
		a.requestLiveConversationSnapshot(c, req)
		return
	}
	if code != "" {
		a.denyConversationSnapshot("", c, req, code)
		return
	}
	if frame, err := wire.NewFrame(wire.TypeConvSnapshot, snap); err == nil {
		c.deliver(restoreDeliveryIDs(frame, c.waiterActor(), a.convDeliveryIDs(req.SessionID, frame)))
	}
}

// admitStoredRead also returns the flights it removed past their deadline; the
// caller answers their waiters after the router lock is released.
func (r *convRequestRouter) admitStoredRead(actor string) (func(), string, []expiredConvFlight) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accounts == nil {
		r.accounts = ratelimit.NewKeyed(60, 8)
		r.pending = map[string]*convSnapshotFlight{}
	}
	if !r.admitAccount(actor) {
		return nil, wire.ConvSnapshotDeniedAccountRateLimit, nil
	}
	expired := r.takeExpiredLocked(time.Now())
	if r.storedReads[actor] >= 8 || !r.admitFlight(actor, "") {
		return nil, wire.ConvSnapshotDeniedAccountInflightLimit, expired
	}
	if r.storedInFlight+len(r.pending) >= 512 {
		return nil, convDenialGlobalInflightLimit, expired
	}
	if r.storedReads == nil {
		r.storedReads = make(map[string]int)
	}
	r.storedReads[actor]++
	r.storedInFlight++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.storedReads[actor]--
		r.storedInFlight--
		if r.storedReads[actor] == 0 {
			delete(r.storedReads, actor)
		}
	}, "", expired
}

func (a *App) requestLiveConversationSnapshot(c convWaiter, cmd wire.ConvSnapshotRequest) {
	sess, found := a.sessions.Get(cmd.SessionID)
	if !found || !a.ownsMachine(c.waiterActor(), sess.MachineID) || !a.sessionAccessibleTo(c.waiterActor(), cmd.SessionID) ||
		sess.EndedAt != nil || (!sess.Running && sess.SuspendedAt == nil) {
		a.denyConversationSnapshot("", c, cmd, wire.ConvSnapshotDeniedSessionGone)
		return
	}
	if sess.Phase == wire.PhasePreparing {
		a.denyConversationSnapshot(sess.MachineID, c, cmd, wire.ConvSnapshotDeniedSessionStarting)
		return
	}
	if a.daemonLacksConversation(sess.MachineID, sess.Agent) {
		a.denyConversationSnapshot(sess.MachineID, c, cmd, wire.ConvSnapshotDeniedUnsupported)
		return
	}
	a.requestConversationSnapshot(sess.MachineID, c, cmd)
}

// One in-flight daemon request per session. Client correlation stays at relay;
// neither a different tab nor a subscriber that did not request gets the reply.
func (a *App) requestConversationSnapshot(machine string, c convWaiter, cmd wire.ConvSnapshotRequest) {
	if c == nil {
		return
	}
	if w, ok := c.(*wsConn); ok && w == nil {
		return
	}
	// 记录视图不找 daemon：从归档记录里切窗口。这一步要读对象存储，
	// 不能占住 web 连接的读循环——放到自己的 goroutine 里做，回包仍走同一条 deliver。
	if cmd.Record {
		go a.serveRecordSnapshot(c, cmd)
		return
	}
	cmd = a.dshAsks.sinceToSource(cmd)
	r := &a.convRequests
	r.mu.Lock()
	if r.accounts == nil {
		r.accounts = ratelimit.NewKeyed(60, 8)
		r.pending = map[string]*convSnapshotFlight{}
	}
	if !r.admitAccount(c.waiterActor()) {
		r.mu.Unlock()
		a.denyConversationSnapshot(machine, c, cmd, wire.ConvSnapshotDeniedAccountRateLimit)
		return
	}
	now := time.Now()
	expired := r.takeExpiredLocked(now)
	if !r.admitFlight(c.waiterActor(), cmd.SessionID) {
		r.mu.Unlock()
		a.denyExpiredConvFlights(expired)
		a.denyConversationSnapshot(machine, c, cmd, wire.ConvSnapshotDeniedAccountInflightLimit)
		return
	}
	key := convFlightKey(cmd)
	flight := r.pending[key]
	if flight != nil {
		ids, existing := flight.waiters[c]
		if len(flight.waiters) >= 64 && !existing || len(ids) >= 64 {
			r.mu.Unlock()
			a.denyExpiredConvFlights(expired)
			a.denyConversationSnapshot(machine, c, cmd, wire.ConvSnapshotDeniedSessionWaiterLimit)
			return
		}
		if !slices.Contains(ids, cmd.RequestID) {
			flight.waiters[c] = append(ids, cmd.RequestID)
		}
		r.mu.Unlock()
		a.denyExpiredConvFlights(expired)
		return
	}
	if len(r.pending)+r.storedInFlight >= 512 {
		r.mu.Unlock()
		a.denyExpiredConvFlights(expired)
		a.denyConversationSnapshot(machine, c, cmd, convDenialGlobalInflightLimit)
		return
	}
	flight = &convSnapshotFlight{id: uuid.NewString(), session: cmd.SessionID, owner: c.waiterActor(), until: now.Add(convSnapshotFlightTTL), waiters: map[convWaiter][]string{c: {cmd.RequestID}}}
	r.pending[key] = flight
	r.mu.Unlock()
	a.denyExpiredConvFlights(expired)
	cmd.RequestID = flight.id
	if !a.attachRestoredWaits(&cmd) {
		a.abandonConversationFlight(machine, cmd.SessionID, flight)
		return
	}
	if a.routeRestoredSnapshot(machine, cmd) {
		return
	}
	a.abandonConversationFlight(machine, cmd.SessionID, flight)
}

// abandonConversationFlight answers every waiter of a flight whose request never
// reached the daemon, and drops the registration so nothing waits on it.
func (a *App) abandonConversationFlight(machine, session string, flight *convSnapshotFlight) {
	r := &a.convRequests
	r.mu.Lock()
	for key, pending := range r.pending {
		if pending == flight {
			delete(r.pending, key)
		}
	}
	replies := flight.replies()
	r.mu.Unlock()
	a.denyConvFlightReplies(machine, session, replies, wire.ConvSnapshotDeniedMachineOffline)
}

// daemonLacksConversation: the machine is online and its daemon reported this
// agent without conversation support info (a daemon that predates the
// projection). Offline machines are answered by the routing failure instead.
func (a *App) daemonLacksConversation(machineID, agent string) bool {
	m, ok := a.registry.Get(machineID)
	if !ok || !m.Online {
		return false
	}
	for _, reported := range m.ReportedAgents {
		if reported.Name == agent {
			return reported.Conversation == nil
		}
	}
	return true
}

// A denied request answers the requesting connection with a code and writes at
// most one audit row per (actor, reason) per window. The audit chain is one
// process-wide serialized writer, so a flood of rejected requests must not
// become a flood of rows; the rest are counted and summarized once.
func (a *App) denyConversationSnapshot(machine string, c convWaiter, cmd wire.ConvSnapshotRequest, reason string) {
	if f, err := wire.NewFrame(wire.TypeConvSnapshotDenied, wire.ConvSnapshotDenied{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Reason: convDenialPublicReason(reason)}); err == nil {
		c.deliver(f)
	}
	a.convDenials.record(a.audit, machine, c.waiterActor(), cmd.SessionID, reason)
}

const convDenialGlobalInflightLimit = "global_inflight_limit"

// convDenialPublicReason is the code a requester sees. The platform-wide in-flight
// cap says how loaded the whole relay is, which is not the requester's business:
// it goes out as a generic busy code and only the audit row keeps the detail.
func convDenialPublicReason(reason string) string {
	if reason == convDenialGlobalInflightLimit {
		return wire.ConvSnapshotDeniedBusy
	}
	return reason
}

const (
	convDenyAuditWindow = time.Minute
	convDenyAuditKeys   = 4096
)

type convDenyKey struct{ actor, reason string }
type convDenyEntry struct {
	machine, session string
	suppressed       int
	timer            *time.Timer
}
type convDenyAudit struct {
	mu      sync.Mutex
	window  time.Duration // zero means convDenyAuditWindow; tests shorten it
	entries map[convDenyKey]*convDenyEntry
	audit   AuditSink
}

func (d *convDenyAudit) record(audit AuditSink, machine, actor, session, reason string) {
	d.mu.Lock()
	if d.entries == nil {
		d.entries = map[convDenyKey]*convDenyEntry{}
	}
	d.audit = audit
	key := convDenyKey{actor, reason}
	if _, tracked := d.entries[key]; !tracked && len(d.entries) >= convDenyAuditKeys {
		// Bounded memory: past the cap, further actors share one overflow bucket.
		key.actor = "*"
	}
	if entry := d.entries[key]; entry != nil {
		entry.suppressed++
		d.mu.Unlock()
		return
	}
	window := d.window
	if window <= 0 {
		window = convDenyAuditWindow
	}
	entry := &convDenyEntry{machine: machine, session: session}
	// poll-ok: 窗口结束时的一次汇总补发；主信号是被拒请求本身（record），这里只把窗口内的多次折成一行
	entry.timer = time.AfterFunc(window, func() { d.flush(key) })
	d.entries[key] = entry
	d.mu.Unlock()
	audit.Log(AuditEntry{Kind: AuditConvSnapshotDenied, MachineID: machine, Actor: actor, SessionID: session, Result: "denied", Detail: reason})
}

// flush closes the window for one key: a single summary row carries how many
// further denials were folded into it.
func (d *convDenyAudit) flush(key convDenyKey) {
	d.mu.Lock()
	entry := d.entries[key]
	delete(d.entries, key)
	audit := d.audit
	d.mu.Unlock()
	if entry == nil {
		return
	}
	entry.timer.Stop()
	if entry.suppressed > 0 && audit != nil {
		audit.Log(AuditEntry{Kind: AuditConvSnapshotDenied, MachineID: entry.machine, Actor: key.actor, SessionID: entry.session, Result: "denied",
			Detail: fmt.Sprintf("%s; count=%d", key.reason, entry.suppressed)})
	}
}

// flushAll closes every open window now (shutdown and tests).
func (d *convDenyAudit) flushAll() {
	d.mu.Lock()
	keys := make([]convDenyKey, 0, len(d.entries))
	for key := range d.entries {
		keys = append(keys, key)
	}
	d.mu.Unlock()
	for _, key := range keys {
		d.flush(key)
	}
}

func (r *convRequestRouter) admitAccount(actor string) bool {
	ok, _ := r.accounts.Allow(actor)
	return ok
}

// Called under mu after expired flights have been removed. One account cannot
// occupy the global in-flight map by spreading requests across sessions.
func (r *convRequestRouter) admitFlight(actor, session string) bool {
	n := r.storedReads[actor]
	for _, flight := range r.pending {
		present := flight.owner == actor
		for conn := range flight.waiters {
			if conn.waiterActor() == actor {
				present = true
				break
			}
		}
		if present {
			if flight.session == session {
				return true
			}
			n++
		}
	}
	return n < 8
}

func (a *App) replyConversationSnapshot(session, requestID string, f wire.Frame) {
	r := &a.convRequests
	r.mu.Lock()
	var flight *convSnapshotFlight
	for key, candidate := range r.pending {
		if candidate.session == session && candidate.id == requestID {
			flight = candidate
			delete(r.pending, key)
			break
		}
	}
	if flight == nil {
		r.mu.Unlock()
		return
	}
	replies := flight.replies()
	if time.Now().After(flight.until) {
		// Past the deadline the waiters still get an answer: an explicit busy code, not silence.
		r.mu.Unlock()
		a.denyConvFlightReplies("", session, replies, wire.ConvSnapshotDeniedBusy)
		return
	}
	r.mu.Unlock()
	var snapshot wire.ConvSnapshot
	if f.Decode(&snapshot) != nil {
		return
	}
	ids := a.convDeliveryIDs(session, f)
	for _, reply := range replies {
		if !a.sessionAccessibleTo(reply.conn.waiterActor(), session) {
			continue
		}
		snapshot.RequestID = reply.clientID
		if response, err := wire.NewFrame(wire.TypeConvSnapshot, snapshot); err == nil {
			reply.conn.deliver(restoreDeliveryIDs(response, reply.conn.waiterActor(), ids))
		}
	}
}

// dropConvWaiter 把一个等待方从所有在途请求里摘掉（MCP 调用超时走人时用；flight 本身按原有期限过期）。
func (a *App) dropConvWaiter(w convWaiter) {
	r := &a.convRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, flight := range r.pending {
		delete(flight.waiters, w)
	}
}

func (c *wsConn) admitConvSnapshot(session string, now time.Time) bool {
	c.watchMu.Lock()
	defer c.watchMu.Unlock()
	if c.convSnapshotAt == nil {
		c.convSnapshotAt = map[string]time.Time{}
	}
	if last, ok := c.convSnapshotAt[session]; ok && now.Sub(last) < time.Second {
		return false
	}
	if len(c.convSnapshotAt) >= 64 {
		for id, at := range c.convSnapshotAt {
			if now.Sub(at) >= time.Second {
				delete(c.convSnapshotAt, id)
			}
		}
		if len(c.convSnapshotAt) >= 64 {
			return false
		}
	}
	c.convSnapshotAt[session] = now
	return true
}

// ── 「这一次编辑」的差异请求 ─────────────────────────────────────────────────
//
// 网页按动作编号取差异原文；relay 换成自己的请求号转给 daemon，回来再按请求号只还给发起的那条连接。
// 每条连接同时在途的请求有上限，过期的自动丢弃。

const (
	convEditTimeout = 10 * time.Second
	convEditPerConn = 16
)

type convEditFlight struct {
	session string
	conn    *wsConn
	client  string
	until   time.Time
}

type convEditRouter struct {
	mu      sync.Mutex
	pending map[string]*convEditFlight
}

func (a *App) requestConversationEdit(machine string, c *wsConn, cmd wire.ConvEditRequest) {
	if c == nil {
		return
	}
	r := &a.convEdits
	now := time.Now()
	id := uuid.NewString()
	r.mu.Lock()
	if r.pending == nil {
		r.pending = map[string]*convEditFlight{}
	}
	mine := 0
	for key, flight := range r.pending {
		if now.After(flight.until) {
			delete(r.pending, key)
		} else if flight.conn == c {
			mine++
		}
	}
	if mine >= convEditPerConn {
		r.mu.Unlock()
		a.replyConversationEditDenied(c, cmd)
		return
	}
	r.pending[id] = &convEditFlight{session: cmd.SessionID, conn: c, client: cmd.RequestID, until: now.Add(convEditTimeout)}
	r.mu.Unlock()
	cmd.RequestID = id
	if f, err := wire.NewFrame(wire.TypeConvEditRequest, cmd); err == nil {
		a.routeToDaemon(machine, f)
	}
}

// replyConversationEditDenied 在在途请求太多时直接回「取不到」，不转给 daemon。
func (a *App) replyConversationEditDenied(c *wsConn, cmd wire.ConvEditRequest) {
	reply := wire.ConvEdit{SessionID: cmd.SessionID, RequestID: cmd.RequestID, ActionID: cmd.ActionID, Index: cmd.Index, Reason: wire.ConvEditUnavailable}
	if f, err := wire.NewFrame(wire.TypeConvEdit, reply); err == nil {
		c.enqueue(f)
	}
}

// replyConversationEdit 把 daemon 回的差异只还给发起请求的那条连接（先核对会话仍可访问）。
func (a *App) replyConversationEdit(machine string, f wire.Frame) {
	var reply wire.ConvEdit
	if f.Decode(&reply) != nil {
		return
	}
	owner, ok := a.sessions.MachineOf(reply.SessionID)
	if !ok || owner != machine {
		return
	}
	r := &a.convEdits
	r.mu.Lock()
	flight := r.pending[reply.RequestID]
	if flight != nil {
		delete(r.pending, reply.RequestID)
	}
	r.mu.Unlock()
	if flight == nil || flight.session != reply.SessionID || time.Now().After(flight.until) {
		return
	}
	if !a.sessionAccessibleTo(flight.conn.actor, reply.SessionID) {
		return
	}
	reply.RequestID = flight.client
	if out, err := wire.NewFrame(wire.TypeConvEdit, reply); err == nil {
		flight.conn.enqueue(out)
	}
}

// ── 子任务自己的过程请求（conv.subtask.request / conv.subtask.process）──────────────────
//
// 与「这一次编辑」同一套路：relay 换成自己的请求号转给 daemon，回来按请求号只还给发起方（网页那一条连接，
// 或 MCP 的等待通道）。只读、无副作用，没有幂等键；每个发起方同时在途 ≤ convEditPerConn，超时 convEditTimeout，
// 与 conv.edit 共用这两个常量。

type convSubtaskFlight struct {
	session string
	holder  any    // 限流的单位：网页是那条连接，MCP 是调用账号
	actor   string // 回包前再核一次会话仍可访问
	conn    *wsConn
	ch      chan wire.ConvSubtaskProcess
	client  string
	until   time.Time
}

type convSubtaskRouter struct {
	mu      sync.Mutex
	pending map[string]*convSubtaskFlight
}

// startConvSubtask 核对对话与机器的状态并把请求转给 daemon。返回非空 reason 表示没有转，调用方直接按该码回话。
func (a *App) startConvSubtask(flight *convSubtaskFlight, cmd wire.ConvSubtaskRequest) string {
	sess, found := a.sessions.Get(cmd.SessionID)
	if !found || sess.EndedAt != nil || sess.SuspendedAt != nil || !sess.Running {
		return wire.ConvSubtaskProcessEnded
	}
	dc, online := a.hub.DaemonConn(sess.MachineID)
	if !online {
		return wire.ConvSubtaskProcessUnavailable
	}
	if !dc.convSubtaskProcessCap {
		return wire.ConvSubtaskProcessOutdated
	}
	r := &a.convSubtasks
	now := time.Now()
	id := uuid.NewString()
	r.mu.Lock()
	if r.pending == nil {
		r.pending = map[string]*convSubtaskFlight{}
	}
	mine := 0
	for key, f := range r.pending {
		if now.After(f.until) {
			delete(r.pending, key)
		} else if f.holder == flight.holder {
			mine++
		}
	}
	if mine >= convEditPerConn {
		r.mu.Unlock()
		return wire.ConvSubtaskProcessUnavailable
	}
	flight.session, flight.client, flight.until = cmd.SessionID, cmd.RequestID, now.Add(convEditTimeout)
	r.pending[id] = flight
	r.mu.Unlock()
	cmd.RequestID = id
	f, err := wire.NewFrame(wire.TypeConvSubtaskRequest, cmd)
	if err == nil {
		a.routeToDaemon(sess.MachineID, f)
		return ""
	}
	r.mu.Lock()
	delete(r.pending, id)
	r.mu.Unlock()
	return wire.ConvSubtaskProcessUnavailable
}

// requestConversationSubtask 是网页帧的入口：取不到的原因直接回给发起的那条连接。
func (a *App) requestConversationSubtask(actor string, c *wsConn, cmd wire.ConvSubtaskRequest) {
	if c == nil {
		return
	}
	if reason := a.startConvSubtask(&convSubtaskFlight{holder: c, actor: actor, conn: c}, cmd); reason != "" {
		a.replyConversationSubtaskDenied(c, cmd, reason)
	}
}

// replyConversationSubtaskDenied 在没有转给 daemon 时直接回「取不到」。
func (a *App) replyConversationSubtaskDenied(c *wsConn, cmd wire.ConvSubtaskRequest, reason string) {
	reply := wire.ConvSubtaskProcess{SessionID: cmd.SessionID, RequestID: cmd.RequestID, ActionID: cmd.ActionID, Reason: reason}
	if f, err := wire.NewFrame(wire.TypeConvSubtaskProcess, reply); err == nil {
		c.enqueue(f)
	}
}

// replyConversationSubtask 把 daemon 回的过程只还给发起请求的那一方（先核对会话仍可访问）。
func (a *App) replyConversationSubtask(machine string, f wire.Frame) {
	var reply wire.ConvSubtaskProcess
	if f.Decode(&reply) != nil {
		return
	}
	owner, ok := a.sessions.MachineOf(reply.SessionID)
	if !ok || owner != machine {
		return
	}
	r := &a.convSubtasks
	r.mu.Lock()
	flight := r.pending[reply.RequestID]
	if flight != nil {
		delete(r.pending, reply.RequestID)
	}
	r.mu.Unlock()
	if flight == nil || flight.session != reply.SessionID || time.Now().After(flight.until) {
		return
	}
	if !a.sessionAccessibleTo(flight.actor, reply.SessionID) {
		return
	}
	reply.RequestID = flight.client
	if flight.ch != nil {
		select {
		case flight.ch <- reply:
		default:
		}
		return
	}
	if out, err := wire.NewFrame(wire.TypeConvSubtaskProcess, reply); err == nil {
		flight.conn.enqueue(out)
	}
}
