package relay

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 占位分步，密钥卡与用户换档共用，只在内存里。后两步才算「正在换」。
type permissionSwitchStep uint8

const (
	permissionStepQueued  permissionSwitchStep = iota + 1
	permissionStepHolding                      // 消息先存着，还没停
	permissionStepStopping
	permissionStepResuming
)

type permissionSwitch struct {
	step      permissionSwitchStep
	requestID string // 用户换档的请求编号；密钥卡为空
	machineID string
	killID    string
	original  wire.PermissionMode
	mode      wire.PermissionMode
	at        int64
	killError context.CancelCauseFunc
	settled   bool // 已发终态帧；由 permissionSwitchMu 保护
}

// Includes the daemon's 15-second preflight, process termination and delivery margin.
const permissionSwitchStopBudget = 45 * time.Second

func (a *App) withPermissionSwitchTimeout(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if a.permissionSwitchTimeout != nil {
		return a.permissionSwitchTimeout(ctx, budget)
	}
	return context.WithTimeout(ctx, budget)
}

func (a *App) isPermissionSwitching(sid string) bool {
	s := a.permissionSwitchOf(sid)
	return s != nil && (s.requestID == "" || s.step >= permissionStepStopping)
}

// holdPermissionSwitch 登记或改写用户换档的占位。换模型还排着、或占位属于别的请求时回 false。
// 在 switches.mu 内确认换模型的槽，与 requestSessionSwitch 看占位用同一把锁。
func (a *App) holdPermissionSwitch(sid string, request *permissionRequest, step permissionSwitchStep) (previous *permissionSwitch, ok bool) {
	a.switches.mu.Lock()
	defer a.switches.mu.Unlock()
	if s, found := a.sessions.Get(sid); !found || s.SwitchSlot != nil && s.SwitchSlot.Pending != nil {
		return nil, false
	}
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	previous = a.permissionSwitching[sid]
	if previous != nil && previous.requestID != request.RequestID {
		return nil, false
	}
	if a.permissionSwitching == nil {
		a.permissionSwitching = make(map[string]*permissionSwitch)
	}
	a.permissionSwitching[sid] = &permissionSwitch{step: step, requestID: request.RequestID,
		mode: request.Mode, original: request.From, at: request.At.UnixMilli()}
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

func (a *App) dropPermissionHold(sid, requestID string) {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	if s := a.permissionSwitching[sid]; s != nil && s.requestID == requestID {
		delete(a.permissionSwitching, sid)
	}
}

func (a *App) permissionSwitchOf(sid string) *permissionSwitch {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	return a.permissionSwitching[sid]
}

func (a *App) beginPermissionSwitch(sid string, switching *permissionSwitch) bool {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	if a.permissionSwitching[sid] != nil {
		return false
	}
	if a.permissionSwitching == nil {
		a.permissionSwitching = make(map[string]*permissionSwitch)
	}
	a.permissionSwitching[sid] = switching
	return true
}

func (a *App) endPermissionSwitch(sid string, switching *permissionSwitch) {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	if a.permissionSwitching[sid] == switching {
		delete(a.permissionSwitching, sid)
	}
}

func (a *App) notePermissionSwitchKillFailure(machine, sid, request, code string) bool {
	switching := a.permissionSwitchOf(sid)
	if switching == nil || switching.requestID != "" || machine != switching.machineID || request != switching.killID {
		return false
	}
	switching.killError(errors.New(orDefault(code, "permission_mode_unavailable")))
	return true
}

// switchSessionPermission 只做受理：校验、占槽位、把停止指令送到 daemon 连接，然后立即返回。
// 返回 nil 表示已受理，不表示已切换成功；结论由 finishPermissionSwitch 在后台得出，
// 经 session.permission_switch 帧与对话自身的状态体现。
func (a *App) switchSessionPermission(ctx context.Context, owner, sid string, mode wire.PermissionMode) error {
	unlock := a.lockSessionLifecycle(sid)
	session, found := a.sessions.Get(sid)
	if !found || session.StartedBy != owner || !session.Running || session.EndedAt != nil || !a.sessionAccessibleTo(owner, sid) {
		unlock()
		return errors.New("session_not_found")
	}
	reject := func(code string) error {
		unlock()
		a.auditPermissionSwitch(owner, session, mode, code)
		return errors.New(code)
	}
	conn, online := a.hub.DaemonConn(session.MachineID)
	if !online {
		return reject("machine_offline")
	}
	caps := a.reportedDispatchCaps(session.MachineID, session.Agent)
	if !conn.sessionResumeModeCap || caps == nil || !caps.Resume || session.PermissionMode == "" {
		return reject("resume_unsupported")
	}
	if !permissionModeReceivesSecrets(caps, mode) || !wire.PermissionModeReviewed(session.Vendor, string(mode)) {
		return reject("mode_not_receivable")
	}
	// Once the stop has been sent, finish or roll it back even if the browser disconnected.
	ctx = context.WithoutCancel(ctx)
	killDeadline, cancelDeadline := a.withPermissionSwitchTimeout(ctx, permissionSwitchStopBudget)
	killCtx, cancelKill := context.WithCancelCause(killDeadline)
	release := func() {
		cancelKill(nil)
		cancelDeadline()
	}
	switching := &permissionSwitch{
		step: permissionStepStopping, machineID: session.MachineID, killID: uuid.NewString(), mode: mode, at: time.Now().UnixMilli(),
		original: wire.PermissionMode(session.PermissionMode), killError: cancelKill,
	}
	if !a.beginPermissionSwitch(sid, switching) {
		release()
		return reject("switch_in_progress")
	}
	command := wire.SessionKill{
		RequestID: switching.killID, SessionID: sid, Reason: "permission_switch", PreflightMode: mode,
	}
	if conn.eventAckCap && conn.runCancelCap && !session.PhaseLegacy {
		command.RunID = session.RunID
	}
	frame, err := wire.NewFrame(wire.TypeSessionKill, command)
	sent := err == nil && a.hub.sendToDaemonConn(conn, frame)
	if !sent {
		release()
		a.endPermissionSwitch(sid, switching)
		return reject("machine_offline")
	}
	unlock()
	a.broadcastPermissionSwitch(owner, sid, switching, wire.PermissionSwitchSwitching, "")
	name, _ := ctx.Value(ext.PermissionSwitchSecretNameKey{}).(string)
	go func() {
		defer release()
		a.finishPermissionSwitch(ctx, killCtx, owner, session, switching, name)
	}()
	return nil
}

// finishPermissionSwitch 走完受理后的切换：等停止 → 用新模式续接 → 不成就回原模式。
// 每个出口恰好调用一次 publishPermissionSwitchResult。
func (a *App) finishPermissionSwitch(ctx, killCtx context.Context, owner string, session Session, switching *permissionSwitch, name string) {
	sid, mode := session.ID, switching.mode
	defer a.endPermissionSwitch(sid, switching)
	finish := func(code string) {
		state := wire.PermissionSwitchSwitched
		if code != "" {
			state, code = wire.PermissionSwitchFailed, orDefault(sanitizeReasonCode(code), "permission_mode_unavailable")
		}
		a.auditPermissionSwitch(owner, session, mode, code)
		a.publishPermissionSwitchResult(owner, sid, switching, state, code)
	}
	_, _, err := a.waitSessionSB(killCtx, sid, func(current Session, found bool) bool {
		return found && current.EndedAt != nil
	})
	if err != nil {
		if cause := context.Cause(killCtx); cause != nil && !errors.Is(cause, context.DeadlineExceeded) {
			a.replaySuppressedEndEffects(ctx, sid, switching)
			finish(cause.Error())
			return
		}
		finish("switch_timeout")
		a.resumeOriginalAfterSwitchTimeout(ctx, owner, sid, switching)
		return
	}
	state, runCancelCap := a.resumeWithPermissionMode(ctx, owner, sid, mode)
	if state == resumeRunEstablished {
		a.queuePermissionSwitchNotice(ctx, owner, session, switching, "secret.notice.mode_switched", name)
		finish("")
		return
	}
	if state != resumeRunUnconfirmed || runCancelCap {
		if restored, _ := a.resumeWithPermissionMode(ctx, owner, sid, switching.original); restored == resumeRunEstablished {
			a.queuePermissionSwitchNotice(ctx, owner, session, switching, "secret.notice.mode_reverted", name)
			finish("switch_reverted")
			return
		}
	}
	a.replaySuppressedEndEffects(ctx, sid, switching)
	finish("switch_failed_ended")
}

func (a *App) auditPermissionSwitch(owner string, session Session, mode wire.PermissionMode, code string) {
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: session.MachineID, SessionID: session.ID,
		Actor: owner, Result: orDefault(code, "ok"), Detail: "permission_switch mode=" + string(mode)})
}

func (a *App) queuePermissionSwitchNotice(ctx context.Context, owner string, session Session, switching *permissionSwitch, key, name string) {
	text := agenttext.T(agenttext.Normalize(session.AgentLocale), key, agenttext.P{"mode": switching.mode, "name": name})
	noticeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if _, err := a.queueNoticeDelivery(noticeCtx, owner, session.ID, "permission-switch:"+switching.killID, noticeText{Body: text, Refs: []wire.NoticeRef{{Kind: wire.NoticeRefSession, ID: session.ID, Label: noticeLabel(session.Title)}}}, "decision", noticeSourceDecision, deliveryOpts{WhenBusy: "queue"}); err != nil {
		a.log.Warn("换档结束后发送提示失败", zap.String("key", key), zap.Error(err))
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

// permissionSwitchView 是会话快照里的切换中状态：只在还没有结论时出现。
func (a *App) permissionSwitchView(sid string) *wire.SessionPermissionSwitch {
	a.permissionSwitchMu.Lock()
	defer a.permissionSwitchMu.Unlock()
	switching := a.permissionSwitching[sid]
	if switching == nil || switching.requestID != "" || switching.settled {
		return nil
	}
	view := switching.view(sid)
	return &view
}

func (a *App) resumeOriginalAfterSwitchTimeout(ctx context.Context, owner, sid string, switching *permissionSwitch) {
	defer a.endPermissionSwitch(sid, switching)
	wait, cancel := a.withPermissionSwitchTimeout(ctx, resumeAdmitBudgetTerm)
	defer cancel()
	if _, _, err := a.waitSessionSB(wait, sid, func(current Session, found bool) bool {
		return found && current.EndedAt != nil
	}); err != nil {
		return
	}
	if state, _ := a.resumeWithPermissionMode(ctx, owner, sid, switching.original); state != resumeRunEstablished {
		a.replaySuppressedEndEffects(ctx, sid, switching)
	}
}

func (a *App) resumeWithPermissionMode(ctx context.Context, owner, sid string, mode wire.PermissionMode) (resumeRunState, bool) {
	var dispatch resumeDispatch
	if code := a.reopenSessionAsWithDispatch(ctx, owner, sid, "permission_switch", mode, &dispatch); code != "" {
		return resumeRunTerminal, false
	}
	if state := a.resumeRuns.await(ctx, sid, dispatch.runID); state != resumeRunUnknown {
		return state, dispatch.runCancelCap
	}
	return a.legacyWaitResume(ctx, sid, mode, dispatch.runID), dispatch.runCancelCap
}

func (a *App) legacyWaitResume(ctx context.Context, sid string, mode wire.PermissionMode, runID string) resumeRunState {
	attempt, cancel := a.withPermissionSwitchTimeout(ctx, 90*time.Second)
	defer cancel()
	session, found, err := a.waitSessionSB(attempt, sid, func(current Session, found bool) bool {
		return found && (current.EndedAt != nil || current.Running && current.Phase != wire.PhasePreparing)
	})
	if err != nil {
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
	if found && session.RunID == runID && session.EndedAt == nil && session.PermissionMode == string(mode) {
		return resumeRunEstablished
	}
	return resumeRunTerminal
}

func (a *App) replaySuppressedEndEffects(ctx context.Context, sid string, switching *permissionSwitch) {
	unlock := a.lockSessionLifecycle(sid)
	defer unlock()
	a.endPermissionSwitch(sid, switching)
	session, found := a.sessions.Get(sid)
	if !found || session.EndedAt == nil {
		return
	}
	a.stagedSessionEnded(sid)
	a.handleActionSessionEnded(session)
	a.hnRecipientEnded(sid)
	a.observeSessionEnded(session)
	a.noteLoopSessionEnded(session)
	settle, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.finalizeAndConvergeEndedSessionLocked(settle, sid, session.Code, "", notifySessionOwner); err != nil {
		a.log.Warn("换档失败后保存会话结束状态失败", zap.Error(err))
	}
	a.broadcastFleet()
}
