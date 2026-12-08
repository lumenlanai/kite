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

func (a *App) switchSessionPermission(ctx context.Context, owner, sid string, mode wire.PermissionMode) error {
	unlock := a.lockSessionLifecycle(sid)
	session, found := a.sessions.Get(sid)
	if !found || session.StartedBy != owner || !session.Running || session.EndedAt != nil || !a.sessionAccessibleTo(owner, sid) {
		unlock()
		return errors.New("session_not_found")
	}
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
	killDeadline, cancelDeadline := context.WithTimeout(ctx, 30*time.Second)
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
	defer a.endPermissionSwitch(sid, switching)
	frame, err := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{
		RequestID: switching.killID, SessionID: sid, Reason: "permission_switch", PreflightMode: mode,
	})
	sent := err == nil && a.hub.sendToDaemonConn(conn, frame)
	unlock()
	if !sent {
		return errors.New("machine_offline")
	}
	_, _, err = a.waitSessionSB(killCtx, sid, func(current Session, found bool) bool {
		return found && current.EndedAt != nil
	})
	if err != nil {
		a.replaySuppressedEndEffects(ctx, sid, switching)
		if cause := context.Cause(killCtx); cause != nil && !errors.Is(cause, context.DeadlineExceeded) {
			return cause
		}
		return errors.New("switch_timeout")
	}
	if a.resumeWithPermissionMode(ctx, owner, sid, mode) {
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
	if a.resumeWithPermissionMode(ctx, owner, sid, switching.original) {
		return errors.New("switch_reverted")
	}
	a.replaySuppressedEndEffects(ctx, sid, switching)
	return errors.New("switch_failed_ended")
}

func (a *App) resumeWithPermissionMode(ctx context.Context, owner, sid string, mode wire.PermissionMode) bool {
	attempt, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if code := a.reopenSessionAs(attempt, owner, sid, "permission_switch", mode); code != "" {
		return false
	}
	session, found, err := a.waitSessionSB(attempt, sid, func(current Session, found bool) bool {
		return found && (current.EndedAt != nil || current.Running && current.Phase != wire.PhasePreparing)
	})
	if err != nil {
		unlock := a.lockSessionLifecycle(sid)
		defer unlock()
		sess, found := a.sessions.Get(sid)
		if found && sess.Phase == wire.PhasePreparing {
			_ = a.failPreparingResume(sess.MachineID, sid, sess.PendingResumeRequestID)
			a.resumeInflight.clear(sid)
			_, _ = a.sessions.ClearPendingResume(sid, "")
		}
		return false
	}
	return found && session.EndedAt == nil && session.PermissionMode == string(mode)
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
