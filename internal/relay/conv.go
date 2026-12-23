package relay

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/wire"
)

var convAnswerBy = 12 * time.Second

func (c *wsConn) setConvWatch(ids []string) {
	c.watchMu.Lock()
	defer c.watchMu.Unlock()
	c.convWatch = make(map[string]struct{}, len(ids))
	for _, id := range ids {
		c.convWatch[id] = struct{}{}
	}
	for id := range c.legacyConvAt {
		if _, ok := c.convWatch[id]; !ok {
			delete(c.legacyConvAt, id)
		}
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
	// 库通知（hide / stored）不带纪元与版本，尾页只有最后一段：旧读法收到会反复重取或整窗被换掉。
	var head struct {
		Op    string `json:"op"`
		Tail  bool   `json:"tail"`
		Epoch string `json:"epoch"`
		Rev   int64  `json:"rev"`
	}
	_ = f.Decode(&head)
	storeOnly := head.Op == wire.ConvOpHide || head.Op == wire.ConvOpStored
	send := func(c *wsConn) {
		if c.legacyConv {
			c.noteLegacyConv(session, head.Epoch, head.Rev)
		}
		out, ok := byActor[c.actor]
		if !ok {
			if !loaded { // 没人在看就不查库
				ids, _ = a.convDeliveryIDs(a.backgroundParent(), session, f)
				loaded = true
			}
			out = restoreDeliveryIDs(f, c.actor, ids)
			byActor[c.actor] = out
		}
		c.enqueue(out)
	}
	var replaced []*wsConn // 旧读法连接收不了尾页，稍后合起来换成整窗
	var whole []*wsConn    // 电脑端主动推的整窗：库里可读时旧读法连接同样要换
	for _, c := range a.hub.snapshotWebs() {
		if !a.convSubscriberAllowed(c, session) {
			continue
		}
		switch {
		case !c.legacyConv:
			send(c)
		case head.Tail:
			replaced = append(replaced, c)
		case f.Type == wire.TypeConvSnapshot:
			whole = append(whole, c)
		case !storeOnly:
			send(c)
		}
	}
	// 其他连接都转发完才查库；仍在本会话的处理顺序里，不改变旧读法连接收帧的先后。
	if len(whole) != 0 {
		switch readable, err := a.convReadableInStore(session); {
		case err != nil: // 判断不了就不发：原样发下去可能冲掉已显示的历史
			a.log.Warn("对话库流读取失败，整窗未发给旧读法连接", zap.String("session", session), zap.Error(err))
		case readable:
			replaced = append(replaced, whole...)
		default:
			for _, c := range whole {
				send(c)
			}
		}
	}
	if len(replaced) != 0 {
		go a.pushLegacyConv(session, replaced)
	}
}

func (a *App) convSubscriberAllowed(c *wsConn, session string) bool {
	return c.watchesConv(session) && a.sessionAccessibleTo(c.actor, session)
}
func (a *App) forwardConversation(machine string, gen uint64, f wire.Frame) {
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
	snapshotReply := f.Type == wire.TypeConvSnapshot && env.RequestID != ""
	f = a.decorateConvReplies(env.SessionID, f) // DSH 提问卡补上答复状态（网页、MCP 读同一份）
	if f.Type == "" {
		if snapshotReply {
			r := &a.convRequests
			r.mu.Lock()
			failed := r.takeFlight(func(f *convSnapshotFlight) bool {
				return f.matches(machine, gen, env.SessionID, env.RequestID)
			})
			r.mu.Unlock()
			a.settleDenied(failed, wire.ConvSnapshotDeniedBusy)
		}
		return
	}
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
	if snapshotReply {
		a.replyConversationSnapshot(machine, gen, env.SessionID, env.RequestID, f)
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
	isMCP() bool
	deliver(wire.Frame)
}

func (c *wsConn) waiterActor() string  { return c.actor }
func (c *wsConn) isMCP() bool          { return false }
func (c *wsConn) deliver(f wire.Frame) { c.enqueue(f) }

// mcpConvWaiter 每次 MCP 调用新建一个；通道容量 1，deliver 永不阻塞（读取方走了也不会卡住回包）。
type mcpConvWaiter struct {
	who  string
	ch   chan wire.Frame
	left bool // protected by the request router mutex
}

func newMCPConvWaiter(actor string) *mcpConvWaiter {
	return &mcpConvWaiter{who: actor, ch: make(chan wire.Frame, 1)}
}
func (w *mcpConvWaiter) waiterActor() string { return w.who }
func (w *mcpConvWaiter) isMCP() bool         { return true }
func (w *mcpConvWaiter) deliver(f wire.Frame) {
	select {
	case w.ch <- f:
	default:
	}
}

type convCaller struct {
	actor  string
	mcp    bool
	server bool
}

func callerOf(w convWaiter) convCaller {
	_, server := w.(*serverConvWaiter)
	return convCaller{actor: w.waiterActor(), mcp: w.isMCP(), server: server}
}

// A local read may still be in progress when the deadline fires. Once an answer
// has been chosen, the local worker and a later daemon reply cannot enqueue it again.
type webConvWaiter struct {
	*wsConn
	once sync.Once
}

func (w *webConvWaiter) deliver(f wire.Frame) {
	w.once.Do(func() { w.wsConn.deliver(f) })
}

type convSnapshotFlight struct {
	id, session, machine string
	gen                  uint64
	started, deadline    time.Time
	timer                *time.Timer
	waiters              map[convWaiter][]string
	mcpActors            map[string]bool
}

type convFlightReply struct {
	conn     convWaiter
	clientID string
}

type convRequestRouter struct {
	mu                                 sync.Mutex
	pending                            map[string]*convSnapshotFlight
	webSession, webAccount, mcpAccount *ratelimit.Keyed
	stored                             map[convCaller]map[string]int
	storedInFlight                     int
	drops                              map[*wsConn]map[*func()]struct{}
	now                                func() time.Time
	afterFunc                          func(time.Duration, func()) *time.Timer
}

func (r *convRequestRouter) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *convRequestRouter) startTimer(delay time.Duration, fn func()) *time.Timer {
	if r.afterFunc != nil {
		return r.afterFunc(delay, fn)
	}
	// poll-ok: 入口绝对期限到点结算；期限本身就是主信号，回包与拒绝帧各自先经 takeFlight 摘除
	return time.AfterFunc(delay, fn)
}

// takeFlight is the only removal path. Call under mu and settle outside it.
func (r *convRequestRouter) takeFlight(match func(*convSnapshotFlight) bool) *convSnapshotFlight {
	for key, flight := range r.pending {
		if match(flight) {
			delete(r.pending, key)
			if flight.timer != nil {
				flight.timer.Stop()
			}
			return flight
		}
	}
	return nil
}

func (r *convRequestRouter) takeExpiredLocked(now time.Time) []*convSnapshotFlight {
	var expired []*convSnapshotFlight
	for {
		flight := r.takeFlight(func(f *convSnapshotFlight) bool { return !now.Before(f.deadline) })
		if flight == nil {
			return expired
		}
		expired = append(expired, flight)
	}
}

func (a *App) settleDenied(flight *convSnapshotFlight, code string) {
	if flight == nil {
		return
	}
	a.convStats.observeLatency("daemon", a.convRequests.clock().Sub(flight.started))
	for waiter, ids := range flight.waiters {
		for _, id := range ids {
			a.denyConversationSnapshot(flight.machine, waiter, wire.ConvSnapshotRequest{SessionID: flight.session, RequestID: id}, code)
		}
	}
}

func (a *App) denyExpiredConvFlights(expired []*convSnapshotFlight) {
	for _, flight := range expired {
		a.settleDenied(flight, wire.ConvSnapshotDeniedBusy)
	}
}

func convFlightKey(cmd wire.ConvSnapshotRequest) string {
	return fmt.Sprintf("%q|%d|%t|%d|%d|%t|%q|%d|%d|%t|%t|%d|%t", cmd.SessionID, cmd.AfterSeq, cmd.AfterSeqSet, cmd.BeforeSeq, cmd.Limit, cmd.TurnOnly, cmd.Epoch, cmd.SinceRev, cmd.AroundSeq, cmd.Index, cmd.IndexOnly, cmd.IndexSinceSeq, cmd.Tail)
}

// startWebConvRequest admits a page's conversation read and hands it to a worker
// that owns release. It reports whether the worker took release over.
func (a *App) startWebConvRequest(opCtx context.Context, enteredAt time.Time, origin *wsConn, f wire.Frame, release func()) bool {
	var cmd wire.ConvSnapshotRequest
	if origin == nil || f.Decode(&cmd) != nil || len(cmd.RequestID) > 128 {
		return false
	}
	if !origin.admitConvSnapshot(cmd.SessionID, enteredAt) {
		a.denyConversationSnapshot("", origin, cmd, wire.ConvSnapshotDeniedConnectionRateLimit)
		return false
	}
	ctx, cancel := context.WithDeadline(opCtx, enteredAt.Add(convAnswerBy))
	go func() {
		defer release()
		defer cancel()
		a.serveConvRequest(ctx, origin, cmd)
	}()
	return true
}

func (a *App) serveConvRequest(ctx context.Context, c *wsConn, req wire.ConvSnapshotRequest) {
	if c.closedNow() {
		return
	}
	waiter := &webConvWaiter{wsConn: c}
	stop := context.AfterFunc(ctx, func() {
		a.denyConversationSnapshot("", waiter, req, wire.ConvSnapshotDeniedBusy)
	})
	defer stop()
	switch {
	case req.Record:
		a.serveRecordSnapshot(ctx, waiter, req)
	case c.legacyConv && a.legacyConvReadsDaemon(req.SessionID):
		live := req // 超时回调还在按值读 req，这里只改副本
		live.Tail = false
		if legacyConvShape(live) {
			a.serveLegacyConv(ctx, c, waiter, live)
		} else {
			a.requestLiveConversationSnapshot(ctx, waiter, live)
		}
	default:
		a.serveStoredSnapshot(ctx, waiter, req)
	}
}

func (a *App) serveStoredSnapshot(ctx context.Context, c convWaiter, req wire.ConvSnapshotRequest) {
	snap, stored, code := a.readConversation(ctx, callerOf(c), req)
	if !stored {
		a.requestLiveConversationSnapshot(ctx, c, req)
		return
	}
	if code == "" {
		if frame, err := wire.NewFrame(wire.TypeConvSnapshot, snap); err == nil {
			ids, restoreErr := a.convDeliveryIDs(ctx, req.SessionID, frame)
			if restoreErr == nil && ctx.Err() == nil {
				c.deliver(restoreDeliveryIDs(frame, c.waiterActor(), ids))
				return
			}
		}
		code = wire.ConvSnapshotDeniedBusy
	}
	a.denyConversationSnapshot("", c, req, code)
}

// admitLocked counts a caller's work once per flight, even when multiple tabs
// share a window. An MCP request remains charged while its flight is running.
func (r *convRequestRouter) admitLocked(c convCaller, session string, join *convSnapshotFlight) string {
	if r.pending == nil {
		r.pending = make(map[string]*convSnapshotFlight)
		r.stored = make(map[convCaller]map[string]int)
		r.webSession = ratelimit.NewKeyed(60, 8)
		r.webSession.Now = r.clock
		r.webAccount = ratelimit.NewKeyed(240, 32)
		r.webAccount.Now = r.clock
		r.mcpAccount = ratelimit.NewKeyed(120, 16)
		r.mcpAccount.Now = r.clock
	}
	if c.server { // relay 自己的读取只受全平台上限与单次读取的等待者上限
		if join == nil && len(r.pending)+r.storedInFlight >= 512 {
			return convDenialGlobalInflightLimit
		}
		return ""
	}
	if c.mcp {
		if ok, _ := r.mcpAccount.Allow(c.actor); !ok {
			return wire.ConvSnapshotDeniedAccountRateLimit
		}
	} else {
		if ok, _ := r.webSession.Allow(c.actor + "\x00" + session); !ok {
			return wire.ConvSnapshotDeniedAccountRateLimit
		}
		if ok, _ := r.webAccount.Allow(c.actor); !ok {
			return wire.ConvSnapshotDeniedAccountRateLimit
		}
	}
	account, window := 0, r.stored[c][session]
	for _, count := range r.stored[c] {
		account += count
	}
	for _, f := range r.pending {
		charged := f.mcpActors[c.actor] && c.mcp
		if !c.mcp {
			for waiter := range f.waiters {
				if other := callerOf(waiter); !other.mcp && !other.server && other.actor == c.actor {
					charged = true
					break
				}
			}
		}
		if charged {
			if f == join {
				return ""
			}
			account++
			if f.session == session {
				window++
			}
		}
	}
	if c.mcp && account >= 8 || !c.mcp && (account >= 32 || window >= 2) {
		return wire.ConvSnapshotDeniedAccountInflightLimit
	}
	if join == nil && len(r.pending)+r.storedInFlight >= 512 {
		return convDenialGlobalInflightLimit
	}
	return ""
}

func (r *convRequestRouter) admitStoredRead(c convCaller, session string) (func(), string, []*convSnapshotFlight) {
	r.mu.Lock()
	defer r.mu.Unlock()
	expired := r.takeExpiredLocked(r.clock())
	if code := r.admitLocked(c, session, nil); code != "" {
		return nil, code, expired
	}
	if r.stored[c] == nil {
		r.stored[c] = make(map[string]int)
	}
	r.stored[c][session]++
	r.storedInFlight++
	return sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.stored[c][session]--
		r.storedInFlight--
		if r.stored[c][session] == 0 {
			delete(r.stored[c], session)
		}
		if len(r.stored[c]) == 0 {
			delete(r.stored, c)
		}
	}), "", expired
}

func (a *App) requestLiveConversationSnapshot(ctx context.Context, c convWaiter, cmd wire.ConvSnapshotRequest) {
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
	a.requestConversationSnapshot(ctx, sess.MachineID, c, cmd)
}

// Only callers in the same daemon generation share a window.
func (a *App) requestConversationSnapshot(ctx context.Context, machine string, c convWaiter, cmd wire.ConvSnapshotRequest) {
	if c == nil {
		return
	}
	r := &a.convRequests
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = r.clock().Add(convAnswerBy)
	}
	if ctx.Err() != nil || !r.clock().Before(deadline) {
		a.denyConversationSnapshot(machine, c, cmd, wire.ConvSnapshotDeniedBusy)
		return
	}
	switch w := c.(type) {
	case *wsConn:
		if w == nil || w.closedNow() {
			return
		}
	case *webConvWaiter:
		if w.closedNow() {
			return
		}
	}
	if cmd.Record {
		a.serveRecordSnapshot(ctx, c, cmd)
		return
	}
	gen := a.hub.DaemonGen(machine)
	if gen == 0 {
		a.denyConversationSnapshot(machine, c, cmd, wire.ConvSnapshotDeniedMachineOffline)
		return
	}
	cmd = a.dshAsks.sinceToSource(cmd)
	key := convFlightKey(cmd)
	r.mu.Lock()
	switch w := c.(type) {
	case *wsConn:
		if w.closedNow() {
			r.mu.Unlock()
			return
		}
	case *webConvWaiter:
		if w.closedNow() {
			r.mu.Unlock()
			return
		}
	case *mcpConvWaiter:
		if w.left {
			r.mu.Unlock()
			return
		}
	}
	expired := r.takeExpiredLocked(r.clock())
	flight := r.pending[key]
	if flight != nil && flight.gen > gen {
		r.mu.Unlock()
		a.denyExpiredConvFlights(expired)
		a.denyConversationSnapshot(machine, c, cmd, wire.ConvSnapshotDeniedBusy)
		return
	}
	if flight != nil && (flight.machine != machine || flight.gen != gen) {
		expired = append(expired, r.takeFlight(func(f *convSnapshotFlight) bool { return f == flight }))
		flight = nil
	}
	code := r.admitLocked(callerOf(c), cmd.SessionID, flight)
	newFlight := false
	if code == "" {
		if flight == nil {
			flight = &convSnapshotFlight{id: uuid.NewString(), session: cmd.SessionID, machine: machine, gen: gen,
				started: r.clock(), deadline: deadline, waiters: make(map[convWaiter][]string), mcpActors: make(map[string]bool)}
			r.pending[key] = flight
			a.armConvFlight(flight)
			newFlight = true
		}
		keyWaiter := c
		if web, ok := c.(*webConvWaiter); ok {
			keyWaiter = web.wsConn
		}
		total, perConn := 0, 0
		for waiter, ids := range flight.waiters {
			total += len(ids)
			conn := waiter
			if web, ok := waiter.(*webConvWaiter); ok {
				conn = web.wsConn
			}
			if conn == keyWaiter {
				if slices.Contains(ids, cmd.RequestID) {
					r.mu.Unlock()
					a.denyExpiredConvFlights(expired)
					return
				}
				perConn += len(ids)
			}
		}
		if total >= 64 || perConn >= 64 {
			code = wire.ConvSnapshotDeniedSessionWaiterLimit
		} else {
			if deadline.Before(flight.deadline) {
				flight.timer.Stop()
				flight.deadline = deadline
				a.armConvFlight(flight)
			}
			flight.waiters[c] = append(flight.waiters[c], cmd.RequestID)
			if c.isMCP() {
				flight.mcpActors[c.waiterActor()] = true
			}
		}
	}
	r.mu.Unlock()
	a.denyExpiredConvFlights(expired)
	if code != "" {
		a.denyConversationSnapshot(machine, c, cmd, code)
		return
	}
	if !newFlight {
		return
	}
	cmd.RequestID = flight.id
	if !a.attachRestoredWaits(&cmd) {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
		return
	}
	r.mu.Lock()
	stillPending := r.pending[key] == flight && r.clock().Before(flight.deadline)
	r.mu.Unlock()
	if !stillPending {
		return
	}
	if a.hub.DaemonGen(machine) != gen {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
		return
	}
	if !a.routeRestoredSnapshot(machine, cmd) {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedMachineOffline)
		return
	}
	if a.hub.DaemonGen(machine) != gen {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
	}
}

// Called under the router lock after installing a flight or shortening its deadline.
func (a *App) armConvFlight(flight *convSnapshotFlight) {
	r := &a.convRequests
	// poll-ok: 入口绝对期限到点结算；期限本身就是主信号，不是等状态变化
	flight.timer = r.startTimer(max(0, flight.deadline.Sub(r.clock())), func() {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
	})
}

func (a *App) abandonConversationFlight(flight *convSnapshotFlight, code string) {
	r := &a.convRequests
	r.mu.Lock()
	taken := r.takeFlight(func(f *convSnapshotFlight) bool { return f == flight })
	r.mu.Unlock()
	a.settleDenied(taken, code)
}

func (a *App) failGenFlights(machine string, gen uint64) {
	r := &a.convRequests
	r.mu.Lock()
	var taken []*convSnapshotFlight
	for {
		f := r.takeFlight(func(f *convSnapshotFlight) bool { return f.machine == machine && f.gen == gen })
		if f == nil {
			break
		}
		taken = append(taken, f)
	}
	r.mu.Unlock()
	a.denyExpiredConvFlights(taken)
}

func (a *App) acceptConvDenied(machine string, gen uint64, frame wire.Frame) {
	var denied wire.ConvSnapshotDenied
	if frame.Decode(&denied) != nil || denied.RequestID == "" {
		return
	}
	if owner, ok := a.sessions.MachineOf(denied.SessionID); !ok || owner != machine {
		return
	}
	r := &a.convRequests
	r.mu.Lock()
	flight := r.takeFlight(func(f *convSnapshotFlight) bool {
		return f.matches(machine, gen, denied.SessionID, denied.RequestID)
	})
	r.mu.Unlock()
	if flight != nil {
		code := denied.Reason
		if code != wire.ConvSnapshotDeniedSessionGone || !r.clock().Before(flight.deadline) {
			code = wire.ConvSnapshotDeniedBusy
		}
		go a.settleDenied(flight, code)
	}
}

func (f *convSnapshotFlight) matches(machine string, gen uint64, session, id string) bool {
	return f.machine == machine && f.gen == gen && f.session == session && f.id == id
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
	source := "web"
	switch {
	case c.isMCP():
		source = "mcp"
	case cmd.Record:
		source = "record"
	case cmd.Tail:
		source = "tail"
	case machine != "":
		source = "daemon"
	}
	_, internal := c.(*serverConvWaiter)
	if !internal {
		a.convStats.denied(source, convDenialPublicReason(reason))
	}
	if f, err := wire.NewFrame(wire.TypeConvSnapshotDenied, wire.ConvSnapshotDenied{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Reason: convDenialPublicReason(reason)}); err == nil {
		c.deliver(f)
	}
	if !internal {
		a.convDenials.record(a.audit, machine, c.waiterActor(), cmd.SessionID, reason)
	}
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
	writes  sync.WaitGroup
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
	d.writes.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.writes.Done()
		if audit != nil {
			audit.Log(AuditEntry{Kind: AuditConvSnapshotDenied, MachineID: machine, Actor: actor, SessionID: session, Result: "denied", Detail: reason})
		}
	}()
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
	d.writes.Wait()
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

func (a *App) replyConversationSnapshot(machine string, gen uint64, session, requestID string, f wire.Frame) {
	r := &a.convRequests
	r.mu.Lock()
	var flight *convSnapshotFlight
	var deadline time.Time
	for _, pending := range r.pending {
		if pending.matches(machine, gen, session, requestID) {
			flight = pending
			deadline = flight.deadline
			break
		}
	}
	r.mu.Unlock()
	if flight == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), deadline.Sub(r.clock()))
	defer cancel()
	var snapshot wire.ConvSnapshot
	if f.Decode(&snapshot) != nil {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
		return
	}
	ids, err := a.convDeliveryIDs(ctx, session, f)
	if err != nil {
		a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
		return
	}
	for {
		// Prepare replies before claiming the flight. A new coalesced request
		// can arrive during preparation and must receive its own response as well.
		r.mu.Lock()
		var replies []convFlightReply
		for waiter, requestIDs := range flight.waiters {
			for _, id := range requestIDs {
				replies = append(replies, convFlightReply{conn: waiter, clientID: id})
			}
		}
		r.mu.Unlock()
		frames := make([]wire.Frame, len(replies))
		for i, reply := range replies {
			if ctx.Err() != nil {
				break
			}
			snapshot.RequestID = reply.clientID
			if !a.sessionAccessibleTo(reply.conn.waiterActor(), session) {
				frames[i], _ = wire.NewFrame(wire.TypeConvSnapshotDenied, wire.ConvSnapshotDenied{
					SessionID: session, RequestID: reply.clientID, Reason: wire.ConvSnapshotDeniedSessionGone})
				continue
			}
			if response, err := wire.NewFrame(wire.TypeConvSnapshot, snapshot); err == nil {
				if _, internal := reply.conn.(*serverConvWaiter); internal {
					frames[i] = response // 拼好后再按收件账号还原
				} else {
					frames[i] = restoreDeliveryIDs(response, reply.conn.waiterActor(), ids)
				}
			}
		}
		r.mu.Lock()
		if ctx.Err() != nil || !r.clock().Before(flight.deadline) {
			r.mu.Unlock()
			a.abandonConversationFlight(flight, wire.ConvSnapshotDeniedBusy)
			return
		}
		count := 0
		for _, requestIDs := range flight.waiters {
			count += len(requestIDs)
		}
		ready := count == len(replies)
		for _, reply := range replies {
			ready = ready && slices.Contains(flight.waiters[reply.conn], reply.clientID)
		}
		if !ready {
			r.mu.Unlock()
			continue
		}
		taken := r.takeFlight(func(f *convSnapshotFlight) bool { return f == flight })
		r.mu.Unlock()
		if taken == nil {
			return
		}
		a.convStats.observeLatency("daemon", r.clock().Sub(flight.started))
		for i, reply := range replies {
			if frames[i].Type == "" {
				a.denyConversationSnapshot(machine, reply.conn, wire.ConvSnapshotRequest{SessionID: session, RequestID: reply.clientID}, wire.ConvSnapshotDeniedBusy)
			} else {
				reply.conn.deliver(frames[i])
			}
		}
		return
	}
}

// Dropping a waiter leaves its MCP admission charged until the work settles.
func (a *App) dropConvWaiter(w convWaiter) {
	r := &a.convRequests
	var drops []func()
	defer func() { // 收尾要再拿路由锁，放在解锁之后
		for _, drop := range drops {
			drop()
		}
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	if conn, ok := w.(*wsConn); ok {
		for drop := range r.drops[conn] {
			drops = append(drops, *drop)
		}
		delete(r.drops, conn)
	}
	if mcp, ok := w.(*mcpConvWaiter); ok {
		mcp.left = true
	}
	for _, flight := range r.pending {
		delete(flight.waiters, w)
		if conn, ok := w.(*wsConn); ok {
			for waiting := range flight.waiters {
				if wrapped, ok := waiting.(*webConvWaiter); ok && wrapped.wsConn == conn {
					delete(flight.waiters, waiting)
				}
			}
		}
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
