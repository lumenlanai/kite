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

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 换权限的停止与续接，密钥卡与用户换档共用。
//
// 全局锁序（左边先拿，只能往右）：
//   permissionAskGate → 机器生命周期锁 → 会话生命周期锁 → stagedGate → deliveryLanes → permissionRequestMu →
//   switches.mu → sessionWriteLock → permissionSwitchMu
// permissionRequestMu 串行化记录的读改写，持有它会写库，所以持会话生命周期锁、stagedGate、deliveryLanes 时
// 都不得去拿它；持 permissionSwitchMu 时不拿任何锁、不写库、不发送、不等待。停止与续接指令都在锁外发。

// 占位分步，只在内存里。后两步才算「正在换」。
type permissionSwitchStep uint8

const (
	permissionStepQueued  permissionSwitchStep = iota + 1
	permissionStepHolding                      // 消息先存着，还没停
	permissionStepStopping
	permissionStepResuming
)

// permissionSwitch 是占位。登记之后会变的字段都由 permissionSwitchMu 保护。
// permissionState 嵌在 App 里。
type permissionState struct {
	permissionSwitchMu      sync.Mutex
	permissionSwitching     map[string]*permissionSwitch
	permissionResumes       map[string]string // 沿用了用户最后换成的档、还没确认起好的续接：会话 → 运行编号
	permissionSwitchTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	permissionRequestMu     sync.Mutex // 串行化换权限记录的读改写
	// permissionAskGates 按对话串行化申请卡的建、答、撤。锁序最靠前：拿着它可以进上面任何一把，
	// 拿着别的锁时不得来拿它。
	permissionAskGates [128]sync.Mutex
	// permissionNoticeSleep 是补发提示前的等待；nil 用真实时钟。返回 false 表示不等了。
	permissionNoticeSleep func(context.Context, time.Duration) bool
	// permissionLaunch 开始停止与续接，在所有锁外调用。
	permissionLaunch func(sessionID, requestID string) error
}

type permissionSwitch struct {
	step      permissionSwitchStep
	sid       string
	requestID string
	// user：用户换档；false 是密钥卡，对外发进度帧。
	user      bool
	owner     string // 密钥卡是答卡的人，用户换档是提请人
	name      string // 密钥卡要的密钥名
	machineID string
	killID    string
	original  wire.PermissionMode
	mode      wire.PermissionMode
	at        int64
	ack       []string
	killError context.CancelCauseFunc
	settled   bool // 已发终态帧

	announced  bool
	launching  bool
	busyKnown  bool // busy 已经定下；定下之前按会话阶段判
	busy       bool // 这段时间发来的消息是否进排队条
	generation string
	turnOp     *stagedq.Op // 占位期间压下的那次出队
	closing    bool
	reconciled chan struct{}

	// 以下只在发停止指令前写一次，之后只读。
	target, rollback wire.PermissionMode // 下发给电脑端的两档，"" = 不指定
	resolve          bool
	ctx              context.Context
	cancel           context.CancelCauseFunc
}

var errPermissionClosed = errors.New("session_ended")

const (
	// Includes the daemon's 15-second preflight, process termination and delivery margin.
	permissionSwitchStopBudget   = 45 * time.Second
	permissionSwitchLateBudget   = 60 * time.Second
	permissionSwitchResumeBudget = 240 * time.Second
	permissionSwitchOnlineBudget = 2 * time.Minute
	// 一次换权限最长走不到这么久；更早的 applying 记录是回滚到旧版本再升回来带回的，运行号已说明不了什么。
	permissionSwitchStaleAfter = 15 * time.Minute
	// 续接就绪后再看这么久：新进程在这段时间里自己结束，按没起来算。
	permissionSettleWindow = 3 * time.Second
)

// permissionRunUnseen：观察期满时看不到结局（对话挂起、电脑连接变过或不在线、服务端在关停）。只由
// settlePermissionRun 返回，不进 resumeRuns。
const permissionRunUnseen = resumeRunUnconfirmed + 1

func (a *App) withPermissionSwitchTimeout(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if a.permissionSwitchTimeout != nil {
		return a.permissionSwitchTimeout(ctx, budget)
	}
	return context.WithTimeout(ctx, budget)
}

func (a *App) isPermissionSwitching(sid string) bool {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	s := a.permissionSwitching[sid]
	return s != nil && s.step >= permissionStepStopping
}

// permissionHeld：占位已到「消息先存着」。
func (a *App) permissionHeld(sid string) bool {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	s := a.permissionSwitching[sid]
	return s != nil && s.step >= permissionStepHolding
}

// startHeld：发给这个对话的消息要等启动。
func (a *App) startHeld(s Session) bool {
	return s.Phase == wire.PhasePreparing || a.permissionHeld(s.ID)
}

func newPermissionHold(sid string, request *permissionRequest, step permissionSwitchStep) *permissionSwitch {
	return &permissionSwitch{step: step, sid: sid, requestID: request.RequestID, user: true, owner: request.Actor,
		mode: request.Mode, original: request.From, at: request.At.UnixMilli(), reconciled: make(chan struct{}, 1)}
}

// holdPermissionSwitch 登记或改写占位。换模型还排着、占位属于别的请求、或已经开始换时回 false。
// 在 switches.mu 内确认换模型的槽，与 requestSessionSwitch 看占位用同一把锁。
func (a *App) holdPermissionSwitch(sid string, next *permissionSwitch) (previous *permissionSwitch, ok bool) {
	a.switches.mu.Lock()
	defer a.switches.mu.Unlock()
	s, found := a.sessions.Get(sid)
	if !found || s.SwitchSlot != nil && s.SwitchSlot.Pending != nil {
		return nil, false
	}
	next.machineID = s.MachineID
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	previous = a.permissionSwitching[sid]
	if previous != nil && (previous.requestID != next.requestID || previous.step >= permissionStepHolding) {
		return nil, false
	}
	if a.permissionSwitching == nil {
		a.permissionSwitching = make(map[string]*permissionSwitch)
	}
	a.permissionSwitching[sid] = next
	return previous, true
}

func (a *App) restorePermissionHold(sid string, previous *permissionSwitch) {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	if previous == nil {
		delete(a.permissionSwitching, sid)
		return
	}
	a.permissionSwitching[sid] = previous
}

func (a *App) permissionSwitchOf(sid string) *permissionSwitch {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	return a.permissionSwitching[sid]
}

// ownsPermissionHold 读一次占位里会变的几项；ok 为 false 表示占位已经换人。
func (a *App) ownsPermissionHold(ph *permissionSwitch) (step permissionSwitchStep, closing, ok bool) {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	return ph.step, ph.closing, a.permissionSwitching[ph.sid] == ph
}

func (a *App) setPermissionStep(ph *permissionSwitch, step permissionSwitchStep) {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	ph.step = step
}

func (a *App) notePermissionSwitchKillFailure(machine, sid, request, code string) bool {
	a.permissionSwitchMu.Lock()
	switching := a.permissionSwitching[sid]
	matched := switching != nil && switching.killError != nil && machine == switching.machineID && request == switching.killID
	a.permissionSwitchMu.Unlock()
	if !matched {
		return false
	}
	switching.killError(errors.New(orDefault(code, "permission_mode_unavailable")))
	return true
}

// switchSessionPermission 是密钥卡的入口：校验后走与用户换档同一套流程。返回 nil 表示停止指令已送到电脑端
// 的连接，不表示已切换成功；结论经 session.permission_switch 帧与对话自身的状态体现。
func (a *App) switchSessionPermission(ctx context.Context, owner, sid string, mode wire.PermissionMode) error {
	unlock := a.lockSessionLifecycle(sid)
	session, found := a.sessions.Get(sid)
	if !found || session.StartedBy != owner || !session.Running || session.EndedAt != nil || !a.sessionAccessibleTo(owner, sid) {
		unlock()
		return errors.New("session_not_found")
	}
	conn, online := a.hub.DaemonConn(session.MachineID)
	caps := a.reportedDispatchCaps(session.MachineID, session.Agent)
	unlock()
	refuse := func(err error) error {
		a.auditPermissionSwitch(owner, session, mode, err.Error())
		return err
	}
	reject := func(code string) error { return refuse(errors.New(code)) }
	switch {
	case !online:
		return reject("machine_offline")
	case !conn.sessionResumeModeCap || caps == nil || !caps.Resume || session.PermissionMode == "":
		return reject("resume_unsupported")
	case !permissionModeReceivesSecrets(caps, mode) || !wire.PermissionModeReviewed(session.Vendor, string(mode)):
		return reject("mode_not_receivable")
	}
	name, _ := ctx.Value(ext.PermissionSwitchSecretNameKey{}).(string)
	card, _ := ctx.Value(ext.PermissionSwitchCardKey{}).(string)
	ph, err := a.recordCardPermissionSwitch(owner, name, card, sid, mode)
	if err != nil {
		return refuse(err)
	}
	// Once the stop has been sent, finish or roll it back even if the browser disconnected.
	if err := a.launchPermission(context.WithoutCancel(ctx), sid, ph.requestID); err != nil {
		return reject(err.Error())
	}
	return nil
}

// recordCardPermissionSwitch 记下密钥卡的这次换档，服务端重启后按同一份记录收口。
func (a *App) recordCardPermissionSwitch(owner, name, card, sid string, mode wire.PermissionMode) (*permissionSwitch, error) {
	a.permissionRequestMu.Lock()
	defer a.permissionRequestMu.Unlock()
	s, ok := a.sessions.Get(sid)
	if !ok {
		return nil, errors.New("session_not_found")
	}
	record := permissionRecord{}
	if s.PermissionRecord != nil {
		record = *s.PermissionRecord
	}
	if record.Pending != nil {
		return nil, errors.New(errSwitchInProgress)
	}
	next := &permissionRequest{Actor: owner, Card: card, BaseRunID: s.RunID, FromNative: approvedNativeDefault(s), SessionPermissionRequest: wire.SessionPermissionRequest{
		RequestID: newPermissionRequestID(), Mode: mode, From: approvedPermission(s),
		When: wire.PermissionWhenNow, State: wire.PermissionRequestApplying, At: a.sessions.now().UTC(),
	}}
	ph := newPermissionHold(sid, next, permissionStepHolding)
	ph.user, ph.name, ph.original = false, name, wire.PermissionMode(s.PermissionMode)
	if _, ok := a.holdPermissionSwitch(sid, ph); !ok {
		return nil, errors.New(errSwitchInProgress)
	}
	// 占位拿到之后再读一次：没有别的换档在进行、对话又已在目标档位，就不停它。
	if now, ok := a.sessions.Get(sid); ok && now.Running && now.EndedAt == nil && now.PermissionMode == string(mode) {
		a.restorePermissionHold(sid, nil)
		return nil, ext.ErrPermissionAlreadySet
	}
	record.Pending = next
	if err := a.sessions.SetPermissionRecord(sid, &record); err != nil {
		a.restorePermissionHold(sid, nil)
		return nil, errors.New("request_unavailable")
	}
	return ph, nil
}

// cardPermissionSwitch 按卡号读对话上的换档记录。没有占位而记录还在：结局还没写进库，仍算受理中。
func (a *App) cardPermissionSwitch(sid, card string) (ext.CardSwitch, bool) {
	s, ok := a.sessions.Get(sid)
	if !ok || card == "" || s.PermissionRecord == nil {
		return ext.CardSwitch{}, false
	}
	r := s.PermissionRecord
	switch {
	case r.Pending != nil && r.Pending.Card == card:
		return ext.CardSwitch{State: ext.CardSwitchAccepted}, true
	case r.Last == nil || r.Last.Card != card:
		return ext.CardSwitch{}, false
	case r.Last.State == wire.PermissionRequestApplied:
		return ext.CardSwitch{State: ext.CardSwitchApplied}, true
	case r.Last.State == wire.PermissionRequestUnconfirmed:
		return ext.CardSwitch{State: ext.CardSwitchUnconfirmed}, true
	}
	return ext.CardSwitch{State: ext.CardSwitchFailed, Reason: r.Last.Reason}, true
}

// launchPermissionSwitch 是用户换档的启动接缝，在所有锁外调用。
func (a *App) launchPermissionSwitch(sid, requestID string) error {
	return a.launchPermission(a.backgroundParent(), sid, requestID)
}

// launchPermission 走停止之前的五步，停止指令发出后另起协程等停止与续接。
func (a *App) launchPermission(ctx context.Context, sid, requestID string) error {
	// 1. 占位转「消息先存着」，定下这段时间算不算忙。
	ph := a.beginPermissionHold(ctx, sid, requestID)
	if ph == nil {
		return nil
	}
	// 2. 等正在写的那条消息写完；数一数写给智能体、还没开始处理的。
	queued, err := a.permissionQueuedCount(ctx, sid)
	if err != nil {
		return a.abortPermissionLaunch(ph, errors.New("request_unavailable"))
	}
	// 3. 重核。
	if err := a.recheckPermissionSwitch(ctx, ph, queued); err != nil {
		if errors.Is(err, errPermissionSuperseded) {
			return nil
		}
		return a.abortPermissionLaunch(ph, err)
	}
	// 4. 写库 applying，记下旧进程的运行号。
	s, err := a.markPermissionApplying(ph)
	if err != nil {
		return a.abortPermissionLaunch(ph, errors.New("request_unavailable"))
	}
	// 5. 发停止指令。
	return a.sendPermissionStop(ctx, ph, s)
}

var errPermissionSuperseded = errors.New("superseded")

func (a *App) beginPermissionHold(ctx context.Context, sid, requestID string) *permissionSwitch {
	unlock := a.stagedGate(sid)
	defer unlock()
	s, ok := a.sessions.Get(sid)
	if !ok {
		return nil
	}
	busy := turnStartBlockedReason(s, false) == turnStartBlockedRunning || a.hasAutoStaged(ctx, sid)
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	ph := a.permissionSwitching[sid]
	if ph == nil || ph.requestID != requestID || ph.launching || ph.closing || ph.step >= permissionStepStopping {
		return nil
	}
	ph.launching, ph.step, ph.busy, ph.generation = true, permissionStepHolding, ph.busy || busy, s.PhaseGeneration
	ph.busyKnown = true
	return ph
}

// hasAutoStaged：排队条里有等着自动送出的。读不到按有算，新消息排在后面。
func (a *App) hasAutoStaged(ctx context.Context, sid string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second) // 调用方持暂存锁，不能无限等
	defer cancel()
	list, err := a.staged.snapshot(ctx, sid)
	return err != nil || len(list.Items) > 0 && list.Mode == wire.StagedModeAuto
}

func (a *App) permissionQueuedCount(ctx context.Context, sid string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return 0, err
	}
	defer unlock()
	s, _ := a.sessions.Get(sid)
	return a.permissionQueuedInTurn(ctx, s)
}

// recheckPermissionSwitch 在会话生命周期锁内重核，通过就转 stopping。
func (a *App) recheckPermissionSwitch(ctx context.Context, ph *permissionSwitch, queued int) error {
	unlock := a.lockSessionLifecycle(ph.sid)
	defer unlock()
	_, closing, ok := a.ownsPermissionHold(ph)
	if !ok {
		return errPermissionSuperseded
	}
	s, found := a.sessions.Get(ph.sid)
	if !found || s.EndedAt != nil || closing {
		return rejectPermission(errSwitchSessionEnded)
	}
	conn, online := a.hub.DaemonConn(s.MachineID)
	if !s.Running || !online || s.Phase == wire.PhasePreparing {
		return rejectPermission("machine_offline")
	}
	if ph.user {
		owner, err := a.ownsMachineStrictChecked(ph.owner, s.MachineID)
		if err != nil || !owner || s.StartedBy != ph.owner || !a.sessionAccessibleTo(ph.owner, ph.sid) {
			return rejectPermission("not_owner")
		}
		if !conn.sessionResumeModeV2Cap {
			return rejectPermission("machine_outdated")
		}
		var needs []permissionNeed
		if a.switchTurnBusy(ctx, s) {
			needs = append(needs, permissionNeed{Kind: permissionAckInterrupt})
		}
		if conn.sessionShellsCap && s.BackgroundShells > 0 {
			needs = append(needs, permissionNeed{Kind: permissionAckBackground, Count: s.BackgroundShells})
		}
		if queued > 0 {
			needs = append(needs, permissionNeed{Kind: permissionAckQueued, Count: queued})
		}
		newTurn := s.Phase == wire.PhaseTurnRunning && s.PhaseGeneration != ph.generation
		if newTurn || slices.ContainsFunc(needs, func(n permissionNeed) bool { return !slices.Contains(ph.ack, n.Kind) }) {
			return &permissionRejection{code: errSwitchAckRequired, needs: needs}
		}
	}
	a.setPermissionStep(ph, permissionStepStopping)
	return nil
}

func (a *App) markPermissionApplying(ph *permissionSwitch) (Session, error) {
	a.permissionRequestMu.Lock()
	defer a.permissionRequestMu.Unlock()
	s, ok := a.sessions.Get(ph.sid)
	if !ok || s.PermissionRecord == nil || s.PermissionRecord.Pending == nil || s.PermissionRecord.Pending.RequestID != ph.requestID {
		return s, errors.New("request_unavailable")
	}
	record := *s.PermissionRecord
	pending := *record.Pending
	pending.State, pending.BaseRunID, pending.Stage = wire.PermissionRequestApplying, s.RunID, ""
	pending.At = a.sessions.now().UTC()
	record.Pending = &pending
	var err error
	for range 3 {
		if err = a.sessions.SetPermissionRecord(ph.sid, &record); err == nil {
			return s, nil
		}
	}
	return s, err
}

// abortPermissionLaunch：第 2–4 步不过。答完再换的退回 queued，现在就换的撤掉请求并回错误码；都放行消息。
func (a *App) abortPermissionLaunch(ph *permissionSwitch, cause error) error {
	s, _ := a.sessions.Get(ph.sid)
	afterTurn := ph.user && s.PermissionRecord != nil && s.PermissionRecord.Pending != nil &&
		s.PermissionRecord.Pending.RequestID == ph.requestID && s.PermissionRecord.Pending.When == wire.PermissionWhenAfterTurn
	_, online := a.hub.DaemonConn(s.MachineID)
	ended := s.EndedAt != nil
	_, closing, _ := a.ownsPermissionHold(ph)
	switch {
	case afterTurn && (ended || closing):
		a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, errSwitchSessionEnded)
	case afterTurn && !online:
		a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, "machine_offline")
	case afterTurn:
		a.requeuePermissionSwitch(ph)
	default:
		a.dropPermissionRecord(ph)
		a.releasePermissionSwitch(ph, nil)
	}
	return cause
}

func (a *App) dropPermissionRecord(ph *permissionSwitch) {
	a.persistPermission(ph.sid, func() error {
		a.permissionRequestMu.Lock()
		defer a.permissionRequestMu.Unlock()
		s, ok := a.sessions.Get(ph.sid)
		if !ok || s.PermissionRecord == nil || s.PermissionRecord.Pending == nil || s.PermissionRecord.Pending.RequestID != ph.requestID {
			return nil
		}
		record := *s.PermissionRecord
		record.Pending = nil
		return a.sessions.SetPermissionRecord(ph.sid, &record)
	})
}

func (a *App) requeuePermissionSwitch(ph *permissionSwitch) {
	a.permissionRequestMu.Lock()
	if s, ok := a.sessions.Get(ph.sid); ok && s.PermissionRecord != nil && s.PermissionRecord.Pending != nil && s.PermissionRecord.Pending.RequestID == ph.requestID {
		record := *s.PermissionRecord
		pending := *record.Pending
		pending.State, pending.BaseRunID = wire.PermissionRequestQueued, ""
		record.Pending = &pending
		if err := a.sessions.SetPermissionRecord(ph.sid, &record); err != nil {
			a.log.Warn("换权限退回排队失败", zap.String("session", ph.sid), zap.Error(err))
		}
	}
	a.permissionRequestMu.Unlock()
	a.permissionSwitchMu.Lock()
	if a.permissionSwitching[ph.sid] != ph {
		a.permissionSwitchMu.Unlock()
		return
	}
	turnOp := ph.turnOp
	ph.step, ph.launching, ph.busy, ph.busyKnown, ph.turnOp = permissionStepQueued, false, false, false, nil
	a.permissionSwitchMu.Unlock()
	a.resumePermissionTraffic(ph, turnOp)
	a.broadcastFleet()
}

// permissionWireMode 把记录里的档换成下发给电脑端的：默认档取这台电脑设的档，没设就不指定。
// 读不到设置或身份已失效时返回 false，不能当成「没设档」。
func (a *App) permissionWireMode(s Session, mode wire.PermissionMode) (wire.PermissionMode, bool) {
	if mode != permissionModeDefault {
		return mode, true
	}
	scope, active, err := a.effectiveScope(s.StartedBy, s.MachineID)
	if err != nil || !active {
		return "", false
	}
	return permissionModeFromScope(scope, s.Agent, false), true
}

// resolvePermissionModes 在发停止指令之前把目标档和回滚档都算好。
func (a *App) resolvePermissionModes(s Session, ph *permissionSwitch) bool {
	approved := approvedPermission(s)
	target, ok := a.permissionWireMode(s, ph.mode)
	if !ok {
		return false
	}
	ph.target = target
	switch r := s.PermissionRecord; {
	// 明确选的原生默认回滚时传字面量，换成电脑设置会续成更宽的档。
	case r != nil && r.Pending != nil && r.Pending.FromNative:
		ph.rollback = permissionModeDefault
	// 旧电脑端只认具体的档：批准档是默认时用启动时生效的档回滚。
	case !ph.resolve && approved == permissionModeDefault:
		ph.rollback = wire.PermissionMode(s.PermissionMode)
	default:
		ph.rollback, ok = a.permissionWireMode(s, approved)
	}
	return ok
}

func (a *App) sendPermissionStop(ctx context.Context, ph *permissionSwitch, s Session) error {
	conn, online := a.hub.DaemonConn(s.MachineID)
	if !online {
		a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, "machine_offline")
		return rejectPermission("machine_offline")
	}
	ph.resolve = conn.sessionResumeModeV2Cap
	if !a.resolvePermissionModes(s, ph) {
		return a.abortPermissionLaunch(ph, errors.New("request_unavailable"))
	}
	flow, cancelFlow := context.WithCancelCause(ctx)
	a.permissionSwitchMu.Lock()
	ph.ctx, ph.cancel = flow, cancelFlow // 关对话在同一把锁内读它
	a.permissionSwitchMu.Unlock()
	killDeadline, cancelDeadline := a.withPermissionSwitchTimeout(ph.ctx, permissionSwitchStopBudget)
	killCtx, cancelKill := context.WithCancelCause(killDeadline)
	release := func() {
		cancelKill(nil)
		cancelDeadline()
	}
	a.permissionSwitchMu.Lock()
	ph.killID, ph.killError, ph.machineID = uuid.NewString(), cancelKill, s.MachineID
	closing := ph.closing
	a.permissionSwitchMu.Unlock()
	if closing {
		release()
		a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, errSwitchSessionEnded)
		return rejectPermission(errSwitchSessionEnded)
	}
	command := wire.SessionKill{RequestID: ph.killID, SessionID: ph.sid, Reason: "permission_switch", PreflightMode: ph.target}
	if ph.resolve {
		command.PermissionResolve, command.FallbackMode = true, ph.rollback
	}
	if conn.eventAckCap && conn.runCancelCap && !s.PhaseLegacy {
		command.RunID = s.RunID
	}
	frame, err := wire.NewFrame(wire.TypeSessionKill, command)
	if err != nil || !a.hub.sendToDaemonConn(conn, frame) {
		release()
		a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, "machine_offline")
		return rejectPermission("machine_offline")
	}
	if !ph.user {
		a.permissionSwitchMu.Lock()
		ph.announced = true
		a.permissionSwitchMu.Unlock()
		a.broadcastPermissionSwitch(ph.owner, ph.sid, ph, wire.PermissionSwitchSwitching, "")
	}
	a.broadcastFleet()
	go func() {
		defer release()
		a.finishPermissionSwitch(ph, killCtx)
	}()
	return nil
}

// finishPermissionSwitch 走完停止指令发出后的部分：等停止 → 用新档续接 → 不成就回批准过的档。
// 每个出口恰好收口一次。
func (a *App) finishPermissionSwitch(ph *permissionSwitch, killCtx context.Context) {
	defer ph.cancel(nil)
	sid := ph.sid
	ended := func(current Session, found bool) bool { return found && current.EndedAt != nil }
	failed := func(reason string) { a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, reason) }
	closed := func() bool { return errors.Is(context.Cause(ph.ctx), errPermissionClosed) }
	stoppedLate := false
	if _, _, err := a.waitSessionSB(killCtx, sid, ended); err != nil {
		cause := context.Cause(killCtx)
		switch {
		case closed():
			failed(errSwitchSessionEnded)
			return
		case cause != nil && !errors.Is(cause, context.DeadlineExceeded):
			failed(orDefault(sanitizeReasonCode(cause.Error()), "permission_mode_unavailable"))
			return
		}
		late, cancel := a.withPermissionSwitchTimeout(ph.ctx, permissionSwitchLateBudget)
		_, _, err = a.waitSessionSB(late, sid, ended)
		cancel()
		if err != nil {
			switch {
			case closed():
				failed(errSwitchSessionEnded)
			case !a.hub.DaemonOnline(ph.machineID):
				a.concludePermissionSwitch(ph, wire.PermissionRequestUnconfirmed, "")
			default:
				failed("switch_timeout")
			}
			return
		}
		stoppedLate = true
	}
	a.setPermissionStep(ph, permissionStepResuming)
	a.dropPermissionCards(sid)
	if !stoppedLate {
		state, runCancelCap := a.resumeForPermission(ph, ph.target, "target")
		switch {
		case closed():
			failed(errSwitchSessionEnded)
			return
		case state == permissionRunUnseen:
			a.concludePermissionSwitch(ph, wire.PermissionRequestUnconfirmed, "")
			return
		case state == resumeRunEstablished:
			a.queuePermissionSwitchNotice(ph, "secret.notice.mode_switched")
			a.concludePermissionSwitch(ph, wire.PermissionRequestApplied, "")
			return
		case state == resumeRunUnconfirmed && !a.hub.DaemonOnline(ph.machineID):
			a.concludePermissionSwitch(ph, wire.PermissionRequestUnconfirmed, "")
			return
		case state == resumeRunUnconfirmed && !runCancelCap:
			// 确认不了新进程已经停掉，不能再起第二个。
			failed("switch_failed_ended")
			return
		}
	}
	state, _ := a.resumeForPermission(ph, ph.rollback, "original")
	switch {
	case closed():
		failed(errSwitchSessionEnded)
	case state == resumeRunEstablished:
		a.queuePermissionSwitchNotice(ph, "secret.notice.mode_reverted")
		failed("switch_reverted")
	case state == permissionRunUnseen, state == resumeRunUnconfirmed && !a.hub.DaemonOnline(ph.machineID):
		a.concludePermissionSwitch(ph, wire.PermissionRequestUnconfirmed, "")
	default:
		failed("switch_failed_ended")
	}
}

func (a *App) auditPermissionSwitch(owner string, session Session, mode wire.PermissionMode, code string) {
	result, detail := "ok", "permission_switch mode="+string(mode)
	if code != "" {
		result, detail = "failed", detail+" reason="+code
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: session.MachineID, SessionID: session.ID,
		Actor: owner, Result: result, Detail: detail})
}

// 换档结果提示没被收下时的补发：间隔依次如下，从首次发出起总共不超过 permissionNoticeWindow。
var permissionNoticeDelays = []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}

const (
	permissionNoticeWindow = 3 * time.Minute
	// permissionNoticeSettle 是等「已写入」变成最终结果的总上限。
	permissionNoticeSettle   = 10 * time.Minute
	permissionNoticeLost     = "permission_notice_lost"
	permissionNoticeReverted = "mode_reverted"
)

// permissionNotice 是一次换档结果提示的发送与观察。只在内存里：relay 重启后不补发。
type permissionNotice struct {
	ph       *permissionSwitch
	text     noticeText
	reverted bool
	// 发出时对话所在的轮与运行：之后变了就说明对话已经往下走了。
	generation, runID string
}

func (n permissionNotice) id(attempt int) string {
	id := "permission-switch:" + n.ph.killID
	if attempt > 0 {
		id += ":" + strconv.Itoa(attempt)
	}
	return id
}

// queuePermissionSwitchNotice 给密钥卡的智能体发一句结果；用户换档不通知智能体。占位还在，随其余消息一起放行。
// 发出后另起协程看最终结果，不拖住换档本身。
func (a *App) queuePermissionSwitchNotice(ph *permissionSwitch, key string) {
	session, ok := a.sessions.Get(ph.sid)
	if ph.user || !ok {
		return
	}
	text := agenttext.T(agenttext.Normalize(session.AgentLocale), key, agenttext.P{"mode": ph.mode, "name": ph.name})
	n := permissionNotice{ph: ph, reverted: key == "secret.notice.mode_reverted", generation: session.PhaseGeneration, runID: session.RunID,
		text: noticeText{Body: text, Refs: []wire.NoticeRef{{Kind: wire.NoticeRefSession, ID: session.ID, Label: noticeLabel(session.Title)}}}}
	d, err := a.sendPermissionNotice(ph.ctx, n, 0)
	if err != nil {
		a.log.Warn("换档结束后发送提示失败", zap.String("key", key), zap.Error(err))
		// 现在就看对话有没有往下走：放行后排着的消息会开新一轮。
		if !a.permissionNoticeMoot(n, nil) {
			go a.alertPermissionNoticeLost(a.backgroundParent(), n)
		}
		return
	}
	go a.watchPermissionNotice(a.backgroundParent(), n, d, a.sessions.now())
}

func (a *App) sendPermissionNotice(parent context.Context, n permissionNotice, attempt int) (sessionDelivery, error) {
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	opts := deliveryOpts{WhenBusy: "queue"}
	if attempt > 0 {
		opts.Replaces = n.id(attempt - 1)
	}
	return a.queueNoticeDelivery(ctx, n.ph.owner, n.ph.sid, n.id(attempt), n.text, "decision", noticeSourceDecision, opts)
}

// watchPermissionNotice 等每次发送的最终结果：明确没收下的有限次补发；可能已写进去的不补发；
// 最后仍没把握送到，提醒派发者和用户。对话已结束或已经往下走时什么都不做。
func (a *App) watchPermissionNotice(ctx context.Context, n permissionNotice, d sessionDelivery, started time.Time) {
	var ours []string
	for attempt := 0; ; {
		ours = append(ours, daemonDeliveryID(d))
		var settled bool
		if d, settled = a.awaitPermissionNotice(ctx, d, started); !settled {
			return
		}
		if deliveryAccepted(d.Outcome) || permissionNoticeWithdrawn(d.Reason) || a.permissionNoticeMoot(n, ours) {
			return
		}
		if d.State != "failed" || !permissionNoticeNotTaken(d.Reason) {
			break
		}
		sent := false
		for !sent && attempt < len(permissionNoticeDelays) {
			delay := permissionNoticeDelays[attempt]
			if a.sessions.now().Add(delay).Sub(started) > permissionNoticeWindow || !a.waitPermissionNotice(ctx, delay) {
				break
			}
			if a.permissionNoticeMoot(n, ours) {
				return
			}
			attempt++
			next, err := a.sendPermissionNotice(ctx, n, attempt)
			if err != nil {
				// 可能已经建了记录，不再重发，直接提醒。
				a.log.Warn("换档提示补发失败", zap.String("session", n.ph.sid), zap.Error(err))
				break
			}
			d, sent = next, true
		}
		if !sent {
			break
		}
	}
	if ctx.Err() == nil && !a.permissionNoticeMoot(n, ours) {
		a.alertPermissionNoticeLost(ctx, n)
	}
}

// awaitPermissionNotice 等一次发送的最终结果。「已写入」还会变（擦掉改报没收下、配对超时改报没确认），
// 继续等到它开的那一轮结束后再过一个配对窗口；到点仍是「已写入」按送达处理。false 表示不再盯。
func (a *App) awaitPermissionNotice(ctx context.Context, d sessionDelivery, started time.Time) (sessionDelivery, bool) {
	// 一条送达最多排一小时就会结案；到这之后仍没结果就不再盯。
	giveUp := time.Now().Add(sessionDeliveryReplayWindow + time.Minute)
	var confirmBy time.Time
	for {
		written := d.State == "done" && d.Outcome == wire.DeliverWritten
		if !written && d.State != "pending" && d.State != "inflight" {
			return d, true
		}
		if written {
			now := a.sessions.now()
			if s, ok := a.sessions.Get(d.SessionID); confirmBy.IsZero() && (!ok || s.Phase != wire.PhaseTurnRunning || s.PhaseGeneration != d.Generation) {
				confirmBy = now.Add(wire.DeliverPairTimeout)
			}
			if now.Sub(started) >= permissionNoticeSettle || !confirmBy.IsZero() && !now.Before(confirmBy) {
				return d, true
			}
		}
		state, outcome := d.State, d.Outcome
		d = a.awaitDelivery(ctx, d, time.Second, func(x sessionDelivery) bool { return x.State != state || x.Outcome != outcome })
		if ctx.Err() != nil || time.Now().After(giveUp) {
			return d, false
		}
	}
}

func (a *App) waitPermissionNotice(ctx context.Context, delay time.Duration) bool {
	if a.permissionNoticeSleep != nil {
		return a.permissionNoticeSleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// permissionNoticeNotTaken：这些原因确定什么都没进到对话里，可以补发。
func permissionNoticeNotTaken(reason string) bool {
	switch reason {
	case wire.DeliverReasonSubmitNotTaken, wire.DeliverReasonNotSent:
		return true
	}
	return false
}

// permissionNoticeWithdrawn：有人撤回了它，或对话结束了，不补发也不提醒。
func permissionNoticeWithdrawn(reason string) bool {
	switch reason {
	case "canceled", "cancelled", "withdrawn", "ended", wire.DeliverReasonSessionEnded:
		return true
	}
	return false
}

// permissionNoticeMoot：对话结束、重启、又在换档，或开了不是这条提示开的新一轮。
func (a *App) permissionNoticeMoot(n permissionNotice, ours []string) bool {
	s, ok := a.sessions.Get(n.ph.sid)
	if !ok || s.EndedAt != nil || s.Phase == wire.PhaseEnded || s.RunID != n.runID {
		return true
	}
	if other := a.permissionSwitchOf(s.ID); other != nil && other != n.ph {
		return true
	}
	if s.PhaseGeneration == n.generation {
		return false
	}
	opened, found := a.sessions.TurnStartedBy(s.ID, s.PhaseGeneration)
	return !found || !slices.Contains(ours, opened)
}

// alertPermissionNoticeLost 给派发者和用户各一次提醒（按这次换档去重）。
func (a *App) alertPermissionNoticeLost(ctx context.Context, n permissionNotice) {
	session, ok := a.sessions.Get(n.ph.sid)
	if !ok {
		return
	}
	dedupe := permissionNoticeLost + ":" + n.ph.killID
	detail := map[string]any{"noticeKind": permissionNoticeLost, "class": sessiontools.ClassDispatcher, "severity": sessiontools.SeverityWarn}
	bodyKey := "permission.notice_lost.body"
	if n.reverted {
		detail["reason"], bodyKey = permissionNoticeReverted, "permission.notice_lost.body_reverted"
	}
	a.emitLoopEvent(a.loopOwnerOf(session), sessiontools.EventSessionNotice, &session, "", "", detail, dedupe)
	recipient, allowed, err := a.sessionNotificationRecipient(session)
	if err != nil || !allowed || recipient == "" || !a.notifyEnabled() || isDevEscapeActor(recipient) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	loc := a.agentLocaleOf(session.ID)
	if _, _, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: recipient, Type: notify.TypeAgentNotice, Category: notify.CategorySession,
		Title:   agenttext.T(loc, "permission.notice_lost.title", nil),
		Body:    agenttext.T(loc, bodyKey, agenttext.P{"name": textx.SanitizeForNotify(a.sessionDisplayTitle(session), 48)}),
		Payload: jsonx.Must(map[string]any{"sessionId": session.ID, "machineId": session.MachineID}), DedupeKey: "kite:" + dedupe}); err != nil {
		a.log.Warn("换档提示未送达的提醒没能写入通知中心", zap.String("session", session.ID), zap.Error(err))
	}
}

// publishPermissionSwitchResult 发这次切换的终态帧；同一次切换只发第一次（I3）。
func (a *App) publishPermissionSwitchResult(owner, sid string, switching *permissionSwitch, state, code string) {
	a.permissionSwitchMu.Lock()
	settled := switching.settled
	switching.settled = true
	a.permissionSwitchMu.Unlock()
	if !settled {
		a.broadcastPermissionSwitch(owner, sid, switching, state, code)
	}
}

func (a *App) broadcastPermissionSwitch(owner, sid string, switching *permissionSwitch, state, code string) {
	if a.hub == nil || owner == "" {
		return
	}
	view := switching.view(sid)
	view.State, view.Code, view.At = state, code, time.Now().UnixMilli()
	f, err := wire.NewFrame(wire.TypeSessionPermissionSwitch, view)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(f, func(actor string) bool { return actor == owner || isDevEscapeActor(owner) })
}

func (s *permissionSwitch) view(sid string) wire.SessionPermissionSwitch {
	return wire.SessionPermissionSwitch{SessionID: sid, SwitchID: s.killID, Mode: s.mode, From: s.original,
		State: wire.PermissionSwitchSwitching, At: s.at}
}

// permissionSwitchView 是会话快照里密钥卡的切换中状态：只在还没有结论时出现。
func (a *App) permissionSwitchView(sid string) *wire.SessionPermissionSwitch {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	switching := a.permissionSwitching[sid]
	if switching == nil || switching.user || switching.settled || switching.step < permissionStepStopping {
		return nil
	}
	view := switching.view(sid)
	return &view
}

// resumeForPermission 用给定的档续接一次。每次续接前先在锁外写好 stage，重启后靠它判结果。
func (a *App) resumeForPermission(ph *permissionSwitch, mode wire.PermissionMode, stage string) (resumeRunState, bool) {
	if a.permissionShuttingDown() {
		return resumeRunUnconfirmed, false // 不改阶段、不发续接
	}
	if a.markPermissionStage(ph, stage) != nil {
		return resumeRunTerminal, false // 按续接没起来走现有出口
	}
	ctx, cancel := a.withPermissionSwitchTimeout(ph.ctx, permissionSwitchResumeBudget)
	defer cancel()
	// 电脑断线：这段期限内连回来就继续。
	for !a.hub.DaemonOnline(ph.machineID) {
		select {
		case <-ph.reconciled:
		case <-ctx.Done():
			return resumeRunUnconfirmed, false
		}
	}
	var dispatch resumeDispatch
	if code := a.reopenSessionAsWithDispatch(ctx, ph.owner, ph.sid, "permission_switch", mode, &dispatch); code != "" {
		return resumeRunTerminal, false
	}
	state := a.resumeRuns.await(ctx, ph.sid, dispatch.runID)
	if state == resumeRunUnknown {
		want := mode
		if ph.resolve {
			want = "" // 默认档由电脑端解析，退回默认会直接报续接失败
		}
		state = a.legacyWaitResume(ctx, ph.sid, want, dispatch.runID)
	}
	if state == resumeRunEstablished {
		state = a.settlePermissionRun(ph)
	}
	return state, dispatch.runCancelCap
}

// settlePermissionRun 在续接就绪后等这次运行结束，最多等一个观察期；不持任何锁。用户关对话会提前叫醒它，
// 由调用方先按关闭收口。上一次运行迟到的结束事件在入口按运行编号丢弃，到不了这里。
func (a *App) settlePermissionRun(ph *permissionSwitch) resumeRunState {
	gen := a.hub.DaemonGen(ph.machineID)
	ctx, cancel := a.withPermissionSwitchTimeout(ph.ctx, permissionSettleWindow)
	defer cancel()
	ended := func(s Session, found bool) bool { return !found || s.EndedAt != nil }
	_, _, _ = a.waitSessionSB(ctx, ph.sid, ended)
	s, found := a.sessions.Get(ph.sid)
	switch {
	case a.permissionShuttingDown():
		return permissionRunUnseen
	case ended(s, found):
		return resumeRunTerminal
	// 重连先让电脑变回在线，对账和补发的结束事件随后才到：没结束不等于还活着。
	case s.SuspendedAt != nil, gen == 0, a.hub.DaemonGen(ph.machineID) != gen:
		return permissionRunUnseen
	}
	return resumeRunEstablished
}

// markPermissionStage 在发续接之前记下这次起的是哪一档；重启后靠它判换成还是退回，记不下就不能发。
func (a *App) markPermissionStage(ph *permissionSwitch, stage string) error {
	a.permissionRequestMu.Lock()
	defer a.permissionRequestMu.Unlock()
	s, ok := a.sessions.Get(ph.sid)
	if !ok || s.PermissionRecord == nil || s.PermissionRecord.Pending == nil || s.PermissionRecord.Pending.RequestID != ph.requestID {
		return errors.New("request_unavailable")
	}
	record := *s.PermissionRecord
	pending := *record.Pending
	pending.Stage = stage
	record.Pending = &pending
	var err error
	for range 3 {
		if err = a.sessions.SetPermissionRecord(ph.sid, &record); err == nil {
			return nil
		}
	}
	a.log.Warn("换权限阶段落库失败，这次不续接", zap.String("session", ph.sid), zap.Error(err))
	return err
}

func (a *App) legacyWaitResume(ctx context.Context, sid string, mode wire.PermissionMode, runID string) resumeRunState {
	session, found, err := a.waitSessionSB(ctx, sid, func(current Session, found bool) bool {
		return found && (current.EndedAt != nil || current.Running && current.Phase != wire.PhasePreparing)
	})
	if err != nil {
		if a.permissionShuttingDown() {
			return resumeRunUnconfirmed // 等待是被关停打断的，不能当续接失败把对话结束掉
		}
		unlock := a.lockSessionLifecycle(sid)
		defer unlock()
		sess, found := a.sessions.Get(sid)
		if found && sess.RunID == runID && sess.Phase == wire.PhasePreparing {
			_ = a.failPreparingResume(sess.MachineID, sid, sess.PendingResumeRequestID)
			a.resumeInflight.clear(sid)
			_, _ = a.sessions.ClearPendingResume(sid, "")
			if ended, ok := a.sessions.Get(sid); ok && ended.EndedAt != nil {
				if state := a.resumeRuns.closeWithoutDone(sid, runID); state != resumeRunUnknown {
					return state
				}
			}
		}
		return resumeRunTerminal
	}
	if found && session.RunID == runID && session.EndedAt == nil && (mode == "" || session.PermissionMode == string(mode)) {
		return resumeRunEstablished
	}
	return resumeRunTerminal
}

// concludePermissionSwitch 按固定顺序收口：写结局 → 去占位 → 唤醒等启动的消息 → 执行记下的出队操作。
func (a *App) concludePermissionSwitch(ph *permissionSwitch, state, reason string) {
	if a.permissionShuttingDown() {
		return // 占位和记录原样留着，重启后按对账结果判
	}
	a.settlePermissionSwitch(ph.sid, ph.requestID, state, reason)
	s, found := a.sessions.Get(ph.sid)
	a.releasePermissionSwitch(ph, func() {
		a.permissionSwitchMu.Lock()
		announced := ph.announced
		a.permissionSwitchMu.Unlock()
		if ph.user || !found {
			return
		}
		frameState, code := wire.PermissionSwitchSwitched, ""
		if state != wire.PermissionRequestApplied {
			frameState, code = wire.PermissionSwitchFailed, orDefault(reason, "switch_timeout")
		}
		a.auditPermissionSwitch(ph.owner, s, ph.mode, code)
		if announced {
			a.publishPermissionSwitchResult(ph.owner, ph.sid, ph, frameState, code)
		}
	})
}

// permissionShuttingDown：服务端正在关停。流程里的等待随根 ctx 返回、电脑连接也会断，这些都不是换权限的结局。
func (a *App) permissionShuttingDown() bool { return a.backgroundParent().Err() != nil }

// releasePermissionSwitch 去占位并放行。停过旧进程而对话停在结束状态时，补做被压下的结束收尾。
func (a *App) releasePermissionSwitch(ph *permissionSwitch, publish func()) {
	step, closing, owned := a.ownsPermissionHold(ph)
	if s, ok := a.sessions.Get(ph.sid); owned && step >= permissionStepHolding && !closing && ok && s.Running && s.EndedAt == nil {
		a.flushPermissionWakes(ph.sid) // 放行前按原定时刻建送达记录，与消息一起按时间排
	}
	unlock := a.lockSessionLifecycle(ph.sid)
	a.permissionSwitchMu.Lock()
	owned = a.permissionSwitching[ph.sid] == ph
	step = ph.step
	var turnOp *stagedq.Op
	if owned {
		turnOp = ph.turnOp
		delete(a.permissionSwitching, ph.sid)
	}
	a.permissionSwitchMu.Unlock()
	s, found := a.sessions.Get(ph.sid)
	ended := found && s.EndedAt != nil
	if owned && ended && step >= permissionStepStopping {
		a.replaySuppressedEndEffectsLocked(s)
	}
	unlock()
	if publish != nil {
		publish()
	}
	a.broadcastFleet()
	if !owned || step < permissionStepHolding {
		return
	}
	if ended {
		a.failStartingDeliveries(ph.sid, "resume_not_started")
		return
	}
	a.resumePermissionTraffic(ph, turnOp)
}

func (a *App) resumePermissionTraffic(ph *permissionSwitch, turnOp *stagedq.Op) {
	a.wakeSessionDeliveries(ph.sid)
	if turnOp == nil {
		a.stagedKick(ph.sid, "permission:"+ph.requestID, false)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	unlock := a.stagedGate(ph.sid)
	defer unlock()
	_, _ = a.stagedDo(ctx, ph.sid, *turnOp, nil)
}

// replaySuppressedEndEffectsLocked 补做换档期间压下的结束收尾。调用方持会话生命周期锁、占位已经摘掉。
func (a *App) replaySuppressedEndEffectsLocked(session Session) {
	a.stagedSessionEnded(session.ID)
	a.handleActionSessionEnded(session)
	a.hnRecipientEnded(session.ID)
	a.observeSessionEnded(session)
	a.noteLoopSessionEnded(session)
	settle, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.finalizeAndConvergeEndedSessionLocked(settle, session.ID, session.Code, "", notifySessionOwner); err != nil {
		a.log.Warn("换档失败后保存会话结束状态失败", zap.Error(err))
	}
}

// dropPermissionCards 在旧进程停下后撤掉它没答完的卡，各端按「已取消」收起。长期有效的评审卡不受影响。
func (a *App) dropPermissionCards(sid string) {
	dropped, err := a.approvals.DropSession(sid)
	if err != nil {
		a.log.Warn("换档时清审批卡失败", zap.String("session", sid), zap.Error(err))
	}
	if dropped {
		a.broadcastApproval()
	}
	a.nativeQuestionWaits.Delete(sid)
	a.sessionQuestions.Delete(sid)
	a.sessionMenus.Delete(sid)
	a.streamToWeb(sid, wire.TypeTermQuestions, wire.TermQuestions{SessionID: sid})
	a.streamToWeb(sid, wire.TypeTermMenu, wire.TermMenu{SessionID: sid})
	a.refreshPhaseWaiting(sid)
	for _, pending := range a.reviews.DropSession(sid) {
		a.streamToWeb(sid, wire.TypeReviewResolved, wire.ReviewResolved{
			ReqID: pending.Req.ReqID, SessionID: sid, Status: wire.ReviewStatusCancelled,
		})
	}
}

// closePermissionSwitch：用户关对话。排着的当场收 session_ended；已经开始换的标上 closing，由流程收，不再续接、不回滚。
func (a *App) closePermissionSwitch(sid string) {
	unlock := a.lockSessionLifecycle(sid)
	a.permissionSwitchMu.Lock()
	ph := a.permissionSwitching[sid]
	if ph == nil {
		a.permissionSwitchMu.Unlock()
		unlock()
		return
	}
	ph.closing = true // 一轮结束、后台任务清零都不再启动它
	queued, cancel := ph.step == permissionStepQueued, ph.cancel
	a.permissionSwitchMu.Unlock()
	if cancel != nil {
		cancel(errPermissionClosed)
	}
	unlock()
	if queued {
		a.concludePermissionSwitch(ph, wire.PermissionRequestFailed, errSwitchSessionEnded)
	}
}

// permissionReopenBlock：换权限期间只有那条流程自己能续接；用户关了对话就谁也不续。
func (a *App) permissionReopenBlock(sid, auditExtra string) string {
	ph := a.permissionSwitchOf(sid)
	if ph == nil {
		return ""
	}
	step, closing, _ := a.ownsPermissionHold(ph)
	switch {
	case closing:
		return errSwitchSessionEnded
	case step >= permissionStepHolding && auditExtra != "permission_switch":
		return "resuming"
	}
	return ""
}

// permissionResumeResolves：换权限的续接让电脑端按解析出的档位起，电脑端认得才带。
func (a *App) permissionResumeResolves(machineID, auditExtra string) bool {
	conn, online := a.hub.DaemonConn(machineID)
	return auditExtra == "permission_switch" && online && conn.sessionResumeModeV2Cap
}

// toolTargetRunning：智能体工具能不能写这个对话。换权限占位期间旧进程可能停了、新进程还没起：
// 发消息和「整段文字并提交」照常受理、排队送达；其余按键一律拒绝，不能写进旧进程。
func (a *App) toolTargetRunning(method string, s Session, p sessionToolArgs) bool {
	if !a.permissionHeld(s.ID) {
		return s.Running
	}
	switch method {
	case sessiontools.Send:
		return true
	case sessiontools.Input:
		return p.Text != "" && p.Submit && len(p.Keys) == 0 && p.BatchID == ""
	}
	return s.Running
}

// permissionProcessEnded：换权限期间进程结束落库之后，推一次列表并叫醒等着按结果判的流程。
func (a *App) permissionProcessEnded(sid string) {
	a.broadcastFleet()
	if ph := a.permissionSwitchOf(sid); ph != nil {
		select {
		case ph.reconciled <- struct{}{}:
		default:
		}
	}
}
