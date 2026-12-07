package relay

import (
	"context"
	"fmt"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
)

func (a *App) saDecisionJobs() []schedule.Job {
	budget := schedule.Budget{Reads: 20000, Writes: 10000, Tx: 4000, RowsWritten: 20000}
	makeJob := func(name string, every time.Duration, probe schedule.ProbeFunc, run func(context.Context)) schedule.Job {
		return saJobSpec(name, every, budget, probe, saWorked(run))
	}
	viewsExpiry := makeJob("views.expiry", 30*time.Second, a.saViewsReady, a.sweepDueViews)
	viewsExpiry.Spec.LogErrorDetail = true
	return []schedule.Job{
		makeJob("action.members.waiting_host", time.Minute, func(ctx context.Context) (bool, error) {
			now := time.Now()
			rows, err := a.agentEvents.ListAgentEventsInWindow(ctx, AgentEventWindowQuery{Kinds: []string{sessiontools.EventSubmissionRequested, sessiontools.EventSessionStatus}, From: now.Add(-memberWaitingWindow), To: now.Add(-memberWaitingAfter), After: AgentEventWindowCursor{At: now.Add(-memberWaitingWindow)}, Limit: 1})
			return len(rows) > 0, err
		}, func(ctx context.Context) { a.sweepMembersWaitingHost(ctx, time.Now()) }),
		makeJob("decisions.expiry", 30*time.Second, func(ctx context.Context) (bool, error) {
			if a.decisions == nil {
				return false, nil
			}
			rows, err := a.decisions.DueDecisions(ctx, time.Now(), 1)
			return len(rows) > 0, err
		}, func(ctx context.Context) { a.sweepDueDecisions(ctx, time.Now()) }),
		viewsExpiry,
		makeJob("proposals.expiry", 30*time.Second, func(ctx context.Context) (bool, error) {
			if a.dossier == nil {
				return false, nil
			}
			rows, err := a.dossier.DueCriteriaProposals(ctx, time.Now(), 1)
			return len(rows) > 0, err
		}, a.sweepDueProposals),
		makeJob("action.approvals.reconcile", 30*time.Second, func(ctx context.Context) (bool, error) {
			if a.actionGrants == nil || a.decisions == nil {
				return false, nil
			}
			rows, err := a.actionGrants.unsettledApprovals(ctx, time.Now().Add(-approvalSweepAfter), time.Time{}, "", 1)
			return len(rows) > 0, err
		}, a.sweepApprovals),
		makeJob("action.reservations.reconcile", 30*time.Second, func(ctx context.Context) (bool, error) {
			if a.actionGrants == nil {
				return false, nil
			}
			rows, err := a.actionGrants.expiredReservations(ctx, time.Now(), 1)
			if err != nil || len(rows) > 0 {
				return len(rows) > 0, err
			}
			return a.saReservationRetentionReady(ctx)
		}, a.reclaimReservations),
		makeJob("action.dependencies.reconcile", dependencySweepEvery, func(ctx context.Context) (bool, error) {
			if a.dossier == nil || a.tasks == nil {
				return false, nil
			}
			a.dependencySweepMu.Lock()
			defer a.dependencySweepMu.Unlock()
			if time.Since(a.dependencySweepLast) < dependencySweepEvery {
				return false, nil
			}
			rows, err := a.dossier.ListWaitingDependencyTasks(ctx, a.dependencySweepCursor, 1)
			if err == nil && len(rows) == 0 && a.dependencySweepCursor != (DependencyTaskRef{}) {
				// The original sweep resets an exhausted cursor in Run. Work
				// inserted behind that cursor must still make this probe ready.
				rows, err = a.dossier.ListWaitingDependencyTasks(ctx, DependencyTaskRef{}, 1)
			}
			return len(rows) > 0, err
		}, a.sweepActionDependencies),
		makeJob("agent.events.retention", time.Hour, a.saAgentEventsRetentionReady, func(ctx context.Context) {
			_, err := a.agentEvents.PurgeAgentEventsBefore(ctx, time.Now().Add(-agentEventRetention))
			if err != nil {
				a.log.Warn("relay: 清理过期事件失败")
			}
		}),
	}
}

func (a *App) saViewsReady(ctx context.Context) (bool, error) {
	if a.viewReviews != nil {
		keys, e := a.viewReviews.store.due(ctx, a.viewReviews.now())
		if e != nil || len(keys) > 0 {
			return len(keys) > 0, e
		}
	}
	switch s := a.views.(type) {
	case *mysqlAgentViewStore:
		return saExists(ctx, s.pg.db, `SELECT 1 FROM agent_view_requests WHERE status='pending' AND expires_at<=UTC_TIMESTAMP(6) AND (open_attempt IS NULL OR open_attempt_until<UTC_TIMESTAMP(6)) LIMIT 1`)
	case *memAgentViewStore:
		s.mu.Lock()
		defer s.mu.Unlock()
		now := s.clock()
		for _, v := range s.rows {
			if v.Status == decisionPending && !v.ExpiresAt.After(now) && (v.OpenAttempt == "" || v.OpenAttemptTill == nil || v.OpenAttemptTill.Before(now)) {
				return true, nil
			}
		}
	default:
		if a.views != nil {
			return false, fmt.Errorf("sa: unsupported saViewsReady backend %T", a.views)
		}
	}
	return false, nil
}
func (a *App) saAgentEventsRetentionReady(ctx context.Context) (bool, error) {
	ctx = dbpolicy.WithCrossCut(ctx, "schedule_decisions_sa.go", dbpolicy.CrossPurge)
	cutoff := time.Now().Add(-agentEventRetention)
	switch s := a.agentEvents.(type) {
	case *mysqlAgentEventLog:
		return saExists(ctx, s.pg.db, `SELECT 1 FROM agent_events WHERE created_at<? LIMIT 1`, cutoff)
	case *memAgentEventLog:
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, rows := range s.events {
			for _, ev := range rows {
				if ev.CreatedAt.Before(cutoff) {
					return true, nil
				}
			}
		}
	default:
		if a.agentEvents != nil {
			return false, fmt.Errorf("sa: unsupported saAgentEventsRetentionReady backend %T", a.agentEvents)
		}
	}
	return false, nil
}
func (a *App) saReservationRetentionReady(ctx context.Context) (bool, error) {
	s := a.actionGrants
	if s == nil {
		return false, nil
	}
	cutoff := time.Now().Add(-reservationKeep)
	if s.db != nil {
		return saExists(ctx, s.db, `SELECT 1 FROM action_member_reservations WHERE state IN ('consumed','released') AND tombstone=0 AND settled_at<? LIMIT 1`, cutoff)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.reservations {
		if (r.State == reservationConsumed || r.State == reservationReleased) && !r.Tombstone && r.CreatedAt.Before(cutoff) {
			return true, nil
		}
	}
	return false, nil
}
