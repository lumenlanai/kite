package relay

import (
	"context"
	"strconv"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/updatepolicy"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// autoUpgradeResume records one upgrade outcome in sessions.auto_upgrade_resume_json.
// A ListKey identifies recovery entries. Legacy pending attempts and exclusions have no ListKey.
type autoUpgradeResume struct {
	At        time.Time       `json:"at"`
	Result    string          `json:"result"`
	Code      string          `json:"code,omitempty"`
	AttemptID string          `json:"attemptId,omitempty"`
	ListSize  int             `json:"listSize,omitempty"`
	RunID     string          `json:"runId,omitempty"`
	Owner     string          `json:"owner,omitempty"`
	Shells    int             `json:"shells,omitempty"`
	ListKey   string          `json:"listKey,omitempty"`
	From      string          `json:"from,omitempty"`
	To        string          `json:"to,omitempty"`
	DecidedAt time.Time       `json:"decidedAt,omitempty"`
	Kind      string          `json:"kind,omitempty"`  // host | solo | member
	State     string          `json:"state,omitempty"` // idle | interrupted | waiting
	Members   []upgradeMember `json:"members,omitempty"`
	Outcome   string          `json:"outcome,omitempty"` // updated | rolled_back | not_run
}

func (s *SessionStore) finishAutoUpgradeResume(id, result, code string) (*autoUpgradeResume, error) {
	var finished *autoUpgradeResume
	_, err := s.updateSession(id, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
		if next.AutoUpgradeResume == nil || next.AutoUpgradeResume.Result != upgradeResumePending {
			return false
		}
		attempt := *next.AutoUpgradeResume
		attempt.Result, attempt.Code = result, code
		next.AutoUpgradeResume = &attempt
		finished = &attempt
		return true
	})
	return finished, err
}

// resumeUpgradeActionSessions 只结算旧形态的续接（没有 ListKey 的记录，relay 重启前发起、还没落定的）。
// 有关停名单的记录由 resumeFromShutdownList / watchUpgradeActionResume 自己推进，这里不再插手。
func (a *App) resumeUpgradeActionSessions(candidates []Session) {
	for _, session := range candidates {
		if session.AutoUpgradeResume == nil || session.AutoUpgradeResume.Result != "pending" || session.AutoUpgradeResume.ListKey != "" {
			continue
		}
		if session.Running && session.Phase != wire.PhasePreparing {
			a.finishUpgradeActionResume(session.ID, "ok", "")
		} else {
			a.watchUpgradeActionResume(session.ID, session.AutoUpgradeResume.At)
		}
	}
}

// watchUpgradeActionResume 在续接未收到启动结果时，用确认窗口给 pending 记录结案。
func (a *App) watchUpgradeActionResume(id string, at time.Time) {
	delay := time.Until(at.Add(a.upgradeActionResumeConfirm))
	if delay < 0 {
		delay = 0
	}
	// poll-ok: this one-shot deadline reports an unresolved async result.
	time.AfterFunc(delay, func() { a.finishUpgradeActionResume(id, "failed", "resume_unconfirmed") })
}

// finishUpgradeActionResume 只结算续接结果，对会话生命周期没有影响。
func (a *App) finishUpgradeActionResume(id, result, code string) {
	if result == "failed" {
		code = sanitizeReasonCode(code)
		if code == "" {
			code = "resume_failed"
		}
	}
	record, err := a.sessions.finishAutoUpgradeResume(id, result, code)
	if err != nil {
		a.log.Error("自动续接结果保存失败", zap.String("session", id), zap.Error(err))
		return
	}
	if record == nil || code == "action_ended" {
		return
	}
	session, ok := a.sessions.Get(id)
	if !ok {
		return
	}
	if record.ListKey != "" && isACPSession(session) && !session.TUI {
		if result == "ok" {
			a.stagedKick(id, "upgrade:"+record.ListKey, false)
			// ACP can report resume failure until it is ready. Only the winner of
			// pending → ok can send the success explanation.
			if owner, owned, err := lookupMachineOwner(a.authn, session.MachineID); err == nil && owned {
				go a.enqueueUpgradeResumeNotice(owner, id, *record, record.Outcome)
			}
		} else {
			_ = a.notifyUpgradeResumeFailedForSession(session, code, record.DecidedAt)
		}
		return
	}
	if result != "failed" {
		return
	}
	task, ok := a.upgradeActionOfSession(session)
	if !ok {
		return
	}
	_ = a.notifyUpgradeResumeFailed(task.Owner, id, code, time.Time{})
}

func (a *App) notifyUpgradeResumeFailedForSession(session Session, code string, decidedAt time.Time) error {
	owner, allowed, err := a.sessionNotificationRecipient(session)
	if err != nil || !allowed || owner == "" {
		return err
	}
	return a.notifyUpgradeResumeFailed(owner, session.ID, code, decidedAt)
}

func (a *App) notifyUpgradeResumeFailed(owner, sessionID, code string, decidedAt time.Time) error {
	a.log.Warn("更新后对话未能自动续接", zap.String("session", sessionID), zap.String("reason", code))
	if a.notifyEnabled() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		loc := a.agentLocaleOf(sessionID)
		bodyKey := "upgrade.resume_failed_body"
		switch code {
		case "machine_offline", "machine_upgrading", "execution_denied", "not_resumable", "not_found", "session_not_ended", "lifecycle_converging", "workspace_jail_unavailable", "resume_unconfirmed":
			bodyKey = "upgrade.resume_failed." + code
		}
		key := "kite:auto-upgrade-resume-failed:" + sessionID
		if !decidedAt.IsZero() {
			key += ":" + strconv.FormatInt(decidedAt.UnixMilli(), 10)
		}
		_, _, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: owner, Type: TypeUpgradeWaiting, Category: notify.CategorySession, Title: agenttext.T(loc, "upgrade.resume_failed_title", nil), Body: agenttext.T(loc, bodyKey, nil), Payload: jsonx.Must(map[string]any{"sessionId": sessionID, "reason": code}), DedupeKey: key})
		if err != nil {
			a.log.Warn("自动续接失败提醒未送达", zap.String("session", sessionID), zap.Error(err))
		}
		return err
	}
	return nil
}

// Reuse the durable outcome slot without a ListKey, so an exclusion can survive
// relay restart and can never be selected for automatic resume.
func (a *App) trackUpgradeExclusion(id, to string, now time.Time) error {
	_, err := a.sessions.updateSession(id, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
		if !next.Running || next.EndedAt != nil {
			return false
		}
		if old := next.AutoUpgradeResume; old != nil {
			switch old.Result {
			case upgradeResumePlanned, upgradeResumePending:
				return false
			case upgradeResumeExcluded:
				if old.To == to && now.Sub(old.DecidedAt) <= updatepolicy.UpgradeShutdownListTTL {
					return false
				}
			}
		}
		next.AutoUpgradeResume = &autoUpgradeResume{Result: upgradeResumeExcluded, Code: "not_resumable", To: to, At: now, DecidedAt: now}
		return true
	})
	return err
}

// Settle only when the excluded conversation has durably ended and the device
// provides evidence of the same upgrade. An ordinary close must never be attributed to it.
func (a *App) settleUpgradeExclusion(id string, now time.Time, healthyVersion string) {
	unlock := a.lockSessionLifecycle(id)
	defer unlock()
	s, ok := a.sessions.Get(id)
	if !ok || s.AutoUpgradeResume == nil || s.AutoUpgradeResume.Result != upgradeResumeExcluded {
		return
	}
	record := s.AutoUpgradeResume
	result := upgradeResumeExpired
	if now.Sub(record.DecidedAt) <= updatepolicy.UpgradeShutdownListTTL {
		if s.EndedAt == nil || s.EndedAt.Before(record.DecidedAt) {
			return
		}
		switch s.Code {
		case wire.DSRErrorDaemonUpgrading:
			result = "failed"
		case reconcileAbsentCode, "ended_no_resume", "daemon_restart":
			if !a.upgradeExclusionConfirmed(s.MachineID, record.To, healthyVersion, now) {
				return
			}
			result = "failed"
		}
	}
	if result == "failed" {
		if err := a.notifyUpgradeResumeFailedForSession(s, record.Code, record.DecidedAt); err != nil {
			a.log.Warn("升级未入名单提醒将重试", zap.String("session", s.ID), zap.Error(err))
			return
		}
	}
	_, err := a.sessions.updateSession(s.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
		if current := next.AutoUpgradeResume; current == nil || current.Result != upgradeResumeExcluded ||
			current.To != record.To || !current.DecidedAt.Equal(record.DecidedAt) {
			return false
		}
		settled := *record
		settled.Result = result
		next.AutoUpgradeResume = &settled
		return true
	})
	if err != nil {
		a.log.Warn("升级未入名单结果保存失败", zap.String("session", s.ID), zap.Error(err))
	}
}

func (a *App) upgradeExclusionConfirmed(machineID, target, healthyVersion string, now time.Time) bool {
	if healthyVersion != "" && release.IsAtTarget(release.Baseline(healthyVersion), healthyVersion, target) {
		return true
	}
	machine, ok := a.registry.Get(machineID)
	hello, reported := a.upgradeScheduler.candidate(machineID)
	return ok && machine.Online && reported && now.Sub(machine.ConnectedAt) >= updatepolicy.UpgradeHealthBackstop &&
		(release.IsAtTarget(release.Baseline(hello.Version), daemonBuildID(hello), target) || containsStr(hello.FailedVersions, target))
}

func (a *App) upgradeActionOfSession(session Session) (AgentTask, bool) {
	if session.TaskID == "" {
		return AgentTask{}, false
	}
	task, ok := a.taskOf(session.TaskID)
	if !ok || task.DeletedAt != nil || task.EndedAt != nil || task.State == actionStateEnded || task.State == actionStateDraft {
		return AgentTask{}, false
	}
	return task, true
}
