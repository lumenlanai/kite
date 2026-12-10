package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type webTermInputWait struct {
	mu            sync.Mutex
	origin        *wsConn
	clientRequest string
	sessionID     string
	machineID     string
	boundary      turnStartBoundary
	timer         *time.Timer
	result        chan wire.TermInputResult // synchronous control requests, without a browser origin
}

func (a *App) routeWebTermInput(actor string, origin *wsConn, cmd wire.TermInput) string {
	if a.isHostedTerminal(cmd.SessionID) {
		return a.inputHostedTerminal(actor, origin, cmd)
	}
	if origin != nil {
		a.inputOrigins.note(cmd.SessionID, origin)
	}
	if origin == nil || cmd.RequestID == "" {
		return a.relayTermInput(actor, origin, cmd)
	}
	clientID := cmd.RequestID
	if len(clientID) > 96 {
		return "invalid_input"
	}
	if origin.inputTracePending.Add(1) > 64 {
		origin.inputTracePending.Add(-1)
		a.replyWebTermInput(origin, wire.TermInputResult{SessionID: cmd.SessionID, RequestID: clientID, Result: "failed", Reason: "input_queue_full"})
		return "input_queue_full"
	}
	request := uuid.NewString() // Never let a browser choose another pending receipt's ID.
	machine, _ := a.sessions.MachineOf(cmd.SessionID)
	pending := &webTermInputWait{origin: origin, clientRequest: clientID, sessionID: cmd.SessionID, machineID: machine}
	pending.mu.Lock()
	a.termInputWaits.Store(request, pending)
	// poll-ok: 主信号是 term.input.result；该定时器仅为丢回执的未确认出口，不轮询状态。
	pending.timer = time.AfterFunc(10*time.Second, func() { a.finishWebTermInput(request, "unconfirmed", "no_reply") })
	pending.mu.Unlock()
	cmd.RequestID = request
	code := a.relayTermInput(actor, origin, cmd)
	a.log.Info("term.input.web", zap.String("session", cmd.SessionID), zap.String("request", request), zap.String("clientRequest", clientID), zap.String("reason", code))
	if code != "" {
		a.bindWebTermInputBoundary(request, turnStartBoundary{}) // relayTermInput already cancelled a rejected enqueue.
		a.finishWebTermInput(request, "failed", code)
		return code
	}
	// 旧 daemon 不回 term.input.result：已交给它就按旧行为算送达，不等一个永远不来的回执再报「没能确认」。
	if a.hub == nil || !a.hub.DaemonSupportsTermInputReceipt(machine) {
		a.finishWebTermInput(request, "written", "")
	}
	return code
}

// toolTermInput uses the same machine- and session-bound receipt as web paste.
func (a *App) toolTermInput(ctx context.Context, actor, machine string, cmd wire.TermInput, afterEnqueue func()) error {
	cmd.RequestID = uuid.NewString()
	pending := &webTermInputWait{sessionID: cmd.SessionID, machineID: machine, result: make(chan wire.TermInputResult, 1)}
	a.termInputWaits.Store(cmd.RequestID, pending)
	defer a.termInputWaits.Delete(cmd.RequestID)
	code := a.relayTermInput(actor, nil, cmd)
	afterEnqueue()
	if code != "" {
		return errors.New(code)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case receipt := <-pending.result:
		if receipt.Result == "written" {
			return nil
		}
		if receipt.Reason == "" {
			return errors.New("write_failed")
		}
		return errors.New(receipt.Reason)
	case <-ctx.Done():
		return &sessionInputPartialError{cause: errors.New("no_reply")}
	}
}

func (a *App) bindWebTermInputBoundary(request string, boundary turnStartBoundary) {
	if value, ok := a.termInputWaits.Load(request); ok {
		p := value.(*webTermInputWait)
		p.mu.Lock()
		p.boundary = boundary
		p.mu.Unlock()
	}
}

func (a *App) noteWebTermInputResult(machineID string, ev wire.TermInputResult) {
	if ev.Result != "written" && ev.Result != "failed" {
		return
	}
	if ev.RequestID == "" {
		a.forwardUnsolicitedTermInputFailure(machineID, ev)
		return
	}
	value, ok := a.termInputWaits.Load(ev.RequestID)
	if !ok {
		return
	}
	p := value.(*webTermInputWait)
	if p.machineID != machineID || p.sessionID != ev.SessionID {
		return
	}
	if p.result != nil {
		select {
		case p.result <- ev:
		default:
		}
		return
	}
	a.finishWebTermInput(ev.RequestID, ev.Result, ev.Reason)
}

func (a *App) finishWebTermInput(request, result, reason string) {
	value, ok := a.termInputWaits.LoadAndDelete(request)
	if !ok {
		return
	}
	p := value.(*webTermInputWait)
	p.mu.Lock()
	if p.timer != nil {
		p.timer.Stop()
	}
	boundary := p.boundary
	p.mu.Unlock()
	if result == "failed" && boundary.Generation != "" {
		a.cancelTurnStarted(boundary)
	}
	if p.result != nil {
		p.result <- wire.TermInputResult{SessionID: p.sessionID, RequestID: request, Result: result, Reason: reason}
		return
	}
	p.origin.inputTracePending.Add(-1)
	a.replyWebTermInput(p.origin, wire.TermInputResult{SessionID: p.sessionID, RequestID: p.clientRequest, Result: result, Reason: reason})
}

func (a *App) replyWebTermInput(origin *wsConn, result wire.TermInputResult) {
	if f, err := wire.NewFrame(wire.TypeTermInputResult, result); err == nil {
		origin.enqueue(f)
	}
}

// 无 requestId 的输入（单键、鼠标）没送到时的告知：只回给发起的那条连接，同一会话同一原因 5 秒最多一条。
// 不广播、不落库、不进会话历史——这是「你这一页的输入没送到」，不是会话本身的事。
const termInputNoticeInterval = 5 * time.Second

func (a *App) replyLimitedTermInput(origin *wsConn, sessionID, reason string) {
	if origin == nil || sessionID == "" {
		return
	}
	now := time.Now()
	key := sessionID + "\x00" + reason
	origin.inputNoticeMu.Lock()
	if origin.inputNoticeAt == nil {
		origin.inputNoticeAt = make(map[string]time.Time)
	}
	if last, ok := origin.inputNoticeAt[key]; ok && now.Sub(last) < termInputNoticeInterval {
		origin.inputNoticeMu.Unlock()
		return
	}
	// 表只增不减会随会话数涨：过期项顺手清掉，上限就是 5 秒内出现过的 (会话, 原因) 对。
	for k, at := range origin.inputNoticeAt {
		if now.Sub(at) >= termInputNoticeInterval {
			delete(origin.inputNoticeAt, k)
		}
	}
	origin.inputNoticeAt[key] = now
	origin.inputNoticeMu.Unlock()
	a.replyWebTermInput(origin, wire.TermInputResult{SessionID: sessionID, Result: "failed", Reason: reason})
}

// attachInputDropNotice 让一条 daemon 连接在关闭时，把输入槽里没写出的部分告诉各自的发起连接：
// 只回发起的那个网页一条限流的 machine_offline（这台电脑暂时连不上），不广播、不落库。
func (a *App) attachInputDropNotice(conn *wsConn) {
	conn.inputDropped = func(origin *wsConn, sessionID string) {
		a.replyLimitedTermInput(origin, sessionID, "machine_offline")
	}
}

type binaryOfflineTally struct {
	mu     sync.Mutex
	lastAt time.Time
	count  int
}

// noteBinaryInputOffline 把「二进制输入撞上机器不在线」的日志收成每机器每秒一条：
// 一次鼠标突发能有上百条，逐条打日志只会淹掉真正有用的行。
func (a *App) noteBinaryInputOffline(machineID string) {
	value, _ := a.binaryOfflineLog.LoadOrStore(machineID, &binaryOfflineTally{})
	tally := value.(*binaryOfflineTally)
	now := time.Now()
	tally.mu.Lock()
	tally.count++
	if now.Sub(tally.lastAt) < time.Second {
		tally.mu.Unlock()
		return
	}
	count := tally.count
	tally.count = 0
	tally.lastAt = now
	tally.mu.Unlock()
	a.log.Warn("relay: 二进制 term.input 目标机器不在线", zap.String("machine", machineID), zap.Int("dropped", count))
}

// webInputOrigins 记下每个会话最近一次往里敲键的网页连接。daemon 回的无 requestId 失败回执
// （排队满、写失败）没有带发起者，只能送给这一条——不广播给账号的其它连接。
type webInputOrigins struct {
	mu sync.Mutex
	m  map[string]*wsConn
}

func (o *webInputOrigins) note(sessionID string, conn *wsConn) {
	if conn == nil || sessionID == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.m == nil {
		o.m = make(map[string]*wsConn)
	}
	o.m[sessionID] = conn
}

func (o *webInputOrigins) get(sessionID string) *wsConn {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.m[sessionID]
}

// drop 在连接断开时收掉它名下的登记，不让表里留着已死的连接。
func (a *App) dropInputOrigins(conn *wsConn) {
	a.inputOrigins.mu.Lock()
	defer a.inputOrigins.mu.Unlock()
	for sid, c := range a.inputOrigins.m {
		if c == conn {
			delete(a.inputOrigins.m, sid)
		}
	}
}

// forwardUnsolicitedTermInputFailure 把 daemon 回的无 requestId 输入失败只送给最近敲键的那条连接。
// 只认两种原因，且机器必须就是这个会话所在的机器；其余一律丢弃。
func (a *App) forwardUnsolicitedTermInputFailure(machineID string, ev wire.TermInputResult) {
	if ev.Result != "failed" || (ev.Reason != "input_queue_full" && ev.Reason != "write_failed") {
		return
	}
	if owner, ok := a.sessions.MachineOf(ev.SessionID); !ok || owner != machineID {
		return
	}
	a.replyLimitedTermInput(a.inputOrigins.get(ev.SessionID), ev.SessionID, ev.Reason)
}
