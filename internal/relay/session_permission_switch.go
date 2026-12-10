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

type permissionSwitch struct {
	machineID string
	killID    string
	original  wire.PermissionMode
	killError context.CancelCauseFunc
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
	return a.permissionSwitchOf(sid) != nil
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
	if switching == nil || machine != switching.machineID || request != switching.killID {
		return false
	}
	switching.killError(errors.New(orDefault(code, "permission_mode_unavailable")))
	return true
}

func (a *App) switchSessionPermission(ctx context.Context, owner, sid string, mode wire.PermissionMode) (switchErr error) {
	unlock := a.lockSessionLifecycle(sid)
	session, found := a.sessions.Get(sid)
	if !found || session.StartedBy != owner || !session.Running || session.EndedAt != nil || !a.sessionAccessibleTo(owner, sid) {
		unlock()
		return errors.New("session_not_found")
	}
	defer func() {
		result := "ok"
		if switchErr != nil {
			result = sanitizeReasonCode(switchErr.Error())
		}
		a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: session.MachineID, SessionID: sid,
			Actor: owner, Result: result, Detail: "permission_switch mode=" + string(mode)})
	}()
	conn, online := a.hub.DaemonConn(session.MachineID)
	if !online {
		unlock()
		return errors.New("machine_offline")
	}
	caps := a.reportedDispatchCaps(session.MachineID, session.Agent)
	if !conn.sessionResumeModeCap || caps == nil || !caps.Resume || session.PermissionMode == "" {
		unlock()
		return errors.New("resume_unsupported")
	}
	if !permissionModeReceivesSecrets(caps, mode) || !wire.PermissionModeReviewed(session.Vendor, string(mode)) {
		unlock()
		return errors.New("mode_not_receivable")
	}
	// Once the stop has been sent, finish or roll it back even if the browser disconnected.
	ctx = context.WithoutCancel(ctx)
	killDeadline, cancelDeadline := a.withPermissionSwitchTimeout(ctx, permissionSwitchStopBudget)
	defer cancelDeadline()
	killCtx, cancelKill := context.WithCancelCause(killDeadline)
	defer cancelKill(nil)
	switching := &permissionSwitch{
		machineID: session.MachineID, killID: uuid.NewString(),
		original: wire.PermissionMode(session.PermissionMode), killError: cancelKill,
	}
	if !a.beginPermissionSwitch(sid, switching) {
		unlock()
		return errors.New("switch_in_progress")
	}
	backgroundRollback := false
	defer func() {
		if !backgroundRollback {
			a.endPermissionSwitch(sid, switching)
		}
	}()
	command := wire.SessionKill{
		RequestID: switching.killID, SessionID: sid, Reason: "permission_switch", PreflightMode: mode,
	}
	if conn.eventAckCap && conn.runCancelCap && !session.PhaseLegacy {
		command.RunID = session.RunID
	}
	frame, err := wire.NewFrame(wire.TypeSessionKill, command)
	sent := err == nil && a.hub.sendToDaemonConn(conn, frame)
	unlock()
	if !sent {
		return errors.New("machine_offline")
	}
	_, _, err = a.waitSessionSB(killCtx, sid, func(current Session, found bool) bool {
		return found && current.EndedAt != nil
	})
	if err != nil {
		if cause := context.Cause(killCtx); cause != nil && !errors.Is(cause, context.DeadlineExceeded) {
			a.replaySuppressedEndEffects(ctx, sid, switching)
			return cause
		}
		backgroundRollback = true
		go a.resumeOriginalAfterSwitchTimeout(ctx, owner, sid, switching)
		return errors.New("switch_timeout")
	}
	state, runCancelCap := a.resumeWithPermissionMode(ctx, owner, sid, mode)
	if state == resumeRunEstablished {
		name, _ := ctx.Value(ext.PermissionSwitchSecretNameKey{}).(string)
		loc := agenttext.Normalize(session.AgentLocale)
		text := agenttext.T(loc, "secret.notice.mode_switched", agenttext.P{"mode": mode, "name": name})
		noticeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		if _, err := a.queueNoticeDelivery(noticeCtx, owner, sid, "permission-switch:"+switching.killID, noticeText{Body: text, Refs: []wire.NoticeRef{{Kind: wire.NoticeRefSession, ID: sid, Label: noticeLabel(session.Title)}}}, "decision", noticeSourceDecision, deliveryOpts{WhenBusy: "queue"}); err != nil {
			a.log.Warn("会话已换档，发送换档提示失败", zap.Error(err))
		}
		return nil
	}
	if state != resumeRunUnconfirmed || runCancelCap {
		if restored, _ := a.resumeWithPermissionMode(ctx, owner, sid, switching.original); restored == resumeRunEstablished {
			return errors.New("switch_reverted")
		}
	}
	a.replaySuppressedEndEffects(ctx, sid, switching)
	return errors.New("switch_failed_ended")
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
