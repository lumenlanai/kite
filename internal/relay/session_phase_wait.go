package relay

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// Caller holds the session write lock. This tracks age without modifying the
// wait item or answering it.
func (s *SessionStore) setPhaseWaitingLocked(id string) error {
	s.mu.RLock()
	current := s.sessions[id]
	if current == nil {
		s.mu.RUnlock()
		return nil
	}
	snap := *current
	s.mu.RUnlock()
	waiting := snap.Blocked || s.phaseOtherWaiting != nil && s.phaseOtherWaiting(id)
	if waiting && snap.Phase != wire.PhaseTurnRunning {
		return nil
	}
	if waiting && snap.PhaseWaitStartedAt == nil {
		now := s.now()
		snap.PhaseWaitStartedAt = &now
		snap.PhaseWaitNotifiedAt = nil
	} else if !waiting && snap.PhaseWaitStartedAt != nil {
		snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt = nil, nil
	} else {
		return nil
	}
	snap.PhaseWaiting = snap.Phase == wire.PhaseTurnRunning && snap.PhaseWaitStartedAt != nil
	if err := s.saveSession(snap); err != nil {
		return err
	}
	s.mu.Lock()
	if current = s.sessions[id]; current != nil {
		stampPhaseAt(current, &snap, s.now())
		current.PhaseAt = snap.PhaseAt
		current.PhaseWaitStartedAt, current.PhaseWaitNotifiedAt = snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt
		current.PhaseWaiting = snap.PhaseWaiting
	}
	s.mu.Unlock()
	return nil
}

func phaseWaitReminderDue(s Session, now time.Time) bool {
	if s.Phase != wire.PhaseTurnRunning || s.PhaseWaitStartedAt == nil || now.Sub(*s.PhaseWaitStartedAt) <= 10*time.Minute {
		return false
	}
	return s.PhaseWaitNotifiedAt == nil || now.Sub(*s.PhaseWaitNotifiedAt) >= 30*time.Minute
}

// The established session-waiting event routes through the existing dispatcher
// channel. A stable time bucket makes retries of one notice idempotent.
func (a *App) sweepPhaseWaitReminders() {
	now := a.sessions.now()
	for _, candidate := range a.sessions.List() {
		a.refreshPhaseWaiting(candidate.ID)
		candidate, _ = a.sessions.Get(candidate.ID)
		if !phaseWaitReminderDue(candidate, now) {
			continue
		}
		if err := a.deliverPhaseWaitReminder(candidate.ID, now); err != nil {
			a.log.Warn("relay: 等待提醒未完成", zap.Error(err))
		}
	}
}

func (a *App) phaseOtherWaiting(id string) bool {
	if a.approvals != nil && a.approvals.PendingSessionIDs()[id] {
		return true
	}
	if v, ok := a.sessionQuestions.Load(id); ok {
		if q, ok := v.(wire.TermQuestions); ok && q.BatchID != "" && q.Count > 0 {
			return true
		}
	}
	if s, ok := a.sessions.Get(id); ok && isACPSession(s) {
		if _, err := a.restoreDSHAsks(id); err != nil {
			// An unavailable snapshot is not evidence that a wait ended.
			return s.PhaseWaitStartedAt != nil
		}
	}
	return len(a.dshAsks.open(id)) != 0
}

func (a *App) refreshPhaseWaiting(id string) {
	lock := a.sessions.sessionWriteLock(id)
	lock.Lock()
	before, found := a.sessions.Get(id)
	err := a.sessions.setPhaseWaitingLocked(id)
	after, stillFound := a.sessions.Get(id)
	lock.Unlock()
	if err != nil {
		a.log.Warn("relay: 保存等待状态失败", zap.Error(err))
		return
	}
	if found && stillFound && before.PhaseWaiting != after.PhaseWaiting {
		_ = a.publishCurrentPhase(id)
		a.broadcastFleet()
	}
}

func (a *App) deliverPhaseWaitReminder(id string, now time.Time) error {
	lock := a.sessions.sessionWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	s, ok := a.sessions.Get(id)
	if !ok || !phaseWaitReminderDue(s, now) || (s.TaskRole != taskRoleMember && s.ActionRole != wire.ActionRoleWorker) {
		return nil
	}
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	started := *s.PhaseWaitStartedAt
	var previous int64
	if s.PhaseWaitNotifiedAt != nil {
		previous = s.PhaseWaitNotifiedAt.UnixNano()
	}
	key := fmt.Sprintf("wait-reminder:%s:%d:%d", s.ID, started.UnixNano(), previous)
	if err := a.sendPhaseWaitNotice(owner, s, key, now); err != nil {
		return err
	}
	s.PhaseWaitNotifiedAt = &now
	if err := a.sessions.saveSession(s); err != nil {
		return err
	}
	a.sessions.mu.Lock()
	if current := a.sessions.sessions[id]; current != nil {
		current.PhaseWaitNotifiedAt = s.PhaseWaitNotifiedAt
	}
	a.sessions.mu.Unlock()
	return nil
}

func (a *App) sendPhaseWaitNotice(owner string, s Session, key string, now time.Time) error {
	if s.DispatchedBySession != "" || s.DispatchedByCredential != "" {
		return a.storeLoopEvent(owner, sessiontools.EventSessionWaiting, &s, "", "", map[string]any{"reason": "waiting_too_long"}, key)
	}
	if s.ActionRole != wire.ActionRoleWorker || a.actionRuntime == nil || s.ActionProjectID == "" || s.ActionWorkOrderID == "" || s.ActionAttempt == 0 {
		return fmt.Errorf("waiting member has no dispatcher")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	event, created, err := a.actionRuntime.AppendWorkerSignal(ctx, WorkerSignal{
		Owner: owner, ProjectID: s.ActionProjectID, WorkOrderID: s.ActionWorkOrderID,
		Attempt: s.ActionAttempt, SessionID: s.ID, Type: InboxWorkerBlocked,
		Reason: "worker_waiting_on_a_person", IdempotencyKey: key, Now: now.UTC(),
	})
	if err == nil && created {
		a.notifyActionInbox(event)
	}
	return err
}
