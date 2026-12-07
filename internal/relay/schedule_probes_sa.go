package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func saExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, query, args...).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (a *App) wakeSAAt(name string, at time.Time) {
	s := &a.infSAState
	s.scheduleMu.Lock()
	h := s.handles[name]
	s.scheduleMu.Unlock()
	if h != nil {
		h.WakeAt(at)
	}
}

func (a *App) saPushReady(ctx context.Context) (bool, error) {
	now := time.Now()
	switch r := a.terminalPushOutbox.(type) {
	case *mysqlTerminalPushOutbox:
		return saExists(ctx, r.pg.db, `SELECT 1 FROM terminal_push_outbox WHERE (status='pending' AND available_at<=?) OR (status='processing' AND lease_until<=?) LIMIT 1`, now, now)
	case *memTerminalPushOutbox:
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, in := range r.intents {
			if in.Status == terminalPushPending && !in.AvailableAt.After(now) || in.Status == terminalPushProcessing && !in.LeaseUntil.After(now) {
				return true, nil
			}
		}
	default:
		if a.terminalPushOutbox != nil {
			return false, fmt.Errorf("sa: unsupported saPushReady backend %T", a.terminalPushOutbox)
		}
	}
	return false, nil
}
func (a *App) saFinalizationReady(ctx context.Context) (bool, error) {
	now := time.Now()
	switch r := a.terminalFinalizationOutbox.(type) {
	case *mysqlTerminalFinalizationOutbox:
		return saExists(ctx, r.pg.db, `SELECT 1 FROM terminal_session_finalization WHERE (status='pending' AND available_at<=?) OR (status='processing' AND lease_until<=?) LIMIT 1`, now, now)
	case *memTerminalFinalizationOutbox:
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, in := range r.intents {
			if in.Status == "pending" && !in.AvailableAt.After(now) || in.Status == "processing" && !in.LeaseUntil.After(now) {
				return true, nil
			}
		}
	default:
		if a.terminalFinalizationOutbox != nil {
			return false, fmt.Errorf("sa: unsupported saFinalizationReady backend %T", a.terminalFinalizationOutbox)
		}
	}
	return false, nil
}
func (a *App) saFinalizationReconcileReady(ctx context.Context) (bool, error) {
	if a.terminalFinalizationOutbox == nil || a.sessions == nil {
		return false, nil
	}
	a.terminalFinalizationHandoffMu.Lock()
	pending := len(a.terminalFinalizationHandoffs) > 0
	a.terminalFinalizationHandoffMu.Unlock()
	if pending {
		return true, nil
	}
	cutoff, err := a.terminalFinalizationOutbox.ActivationTime(ctx)
	if err != nil {
		return false, err
	}
	for _, s := range a.sessions.List() {
		if s.EndedAt == nil || s.EndedAt.Before(cutoff) {
			continue
		}
		has, err := a.terminalFinalizationOutbox.HasSession(ctx, s.ID)
		if err != nil {
			return false, err
		}
		if !has {
			return true, nil
		}
		historyDone, err := a.sessions.HasSessionDoneInCurrentLifecycle(s.ID)
		if err != nil {
			return false, err
		}
		if !historyDone {
			return true, nil
		}
	}
	return false, nil
}
func (a *App) saSSOTReady(ctx context.Context) (bool, error) {
	if a.writebackWorker == nil {
		return false, nil
	}
	now := time.Now().UTC()
	switch r := a.ssotSync.(type) {
	case *mysqlLifecycleRepo:
		return saExists(ctx, r.pg.db, `SELECT 1 FROM deerlight_sync_obligations WHERE state='pending' AND available_at<=? LIMIT 1`, now)
	case *memLifecycleRepo:
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, in := range r.ssot {
			if in.State == SSOTSyncPending && !in.AvailableAt.After(now) {
				return true, nil
			}
		}
	default:
		if a.ssotSync != nil {
			return false, fmt.Errorf("sa: unsupported saSSOTReady backend %T", a.ssotSync)
		}
	}
	return false, nil
}
func (a *App) saLifecycleReady(ctx context.Context, kind string) (bool, error) {
	now := time.Now().UTC()
	switch r := a.lifecycle.(type) {
	case *mysqlLifecycleRepo:
		if kind == "reconcile" {
			return saExists(ctx, r.pg.db, `SELECT 1 FROM lifecycle_actions WHERE (state IN ('pending','leased','running') AND authorization_expires_at<=?) OR (state IN ('leased','running') AND lease_until<=?) LIMIT 1`, now, now)
		}
		return saExists(ctx, r.pg.db, `SELECT 1 FROM lifecycle_actions a WHERE a.state='succeeded' AND a.updated_at<? AND NOT EXISTS (SELECT 1 FROM lifecycle_actions d WHERE d.owner=a.owner AND JSON_CONTAINS(d.depends_on_json,JSON_QUOTE(a.id))) LIMIT 1`, now.Add(-lifecycleSuccessRetention))
	case *memLifecycleRepo:
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, in := range r.actions {
			if kind == "reconcile" {
				active := in.State == LifecycleActionPending || in.State == LifecycleActionLeased || in.State == LifecycleActionRunning
				if active && !in.Authorization.ExpiresAt.IsZero() && !in.Authorization.ExpiresAt.After(now) {
					return true, nil
				}
				if (in.State == LifecycleActionLeased || in.State == LifecycleActionRunning) && !in.LeaseUntil.IsZero() && !in.LeaseUntil.After(now) {
					return true, nil
				}
			} else if in.State == LifecycleActionSucceeded && in.UpdatedAt.Before(now.Add(-lifecycleSuccessRetention)) {
				needed := false
				for _, other := range r.actions {
					if other.Owner == in.Owner {
						for _, dep := range other.DependsOn {
							if dep == in.ID {
								needed = true
							}
						}
					}
				}
				if !needed {
					return true, nil
				}
			}
		}
	default:
		if a.lifecycle != nil {
			return false, fmt.Errorf("sa: unsupported saLifecycleReady backend %T", a.lifecycle)
		}
	}
	return false, nil
}
func (a *App) saUnconfirmedReady(ctx context.Context) (bool, error) {
	s := a.deliveries
	if s == nil {
		return false, nil
	}
	rows, err := s.expiredUnconfirmed(ctx, s.timeNow().Add(-sessionDeliveryReplayWindow))
	if err != nil || len(rows) > 0 {
		return len(rows) > 0, err
	}
	legacy, err := s.legacyWrittenSessions(ctx)
	if err != nil || len(legacy) > 0 {
		return len(legacy) > 0, err
	}
	cutoff := s.timeNow().Add(-pendingDispatchTTL)
	pending, err := s.pendingInitialStarts(ctx, "", "", &cutoff)
	return len(pending) > 0, err
}

func (a *App) saFailedDeliveryTextReady(ctx context.Context) (bool, error) {
	if ready, err := a.saFailedDeliveryTextOnlyReady(ctx); ready || err != nil {
		return ready, err
	}
	if a.noticeRefs == nil {
		return false, nil
	}
	return a.noticeRefs.hasExpired(ctx, a.noticeRefs.timeNow().UTC().Add(-sessionDeliveryFailedTextKeep))
}

func (a *App) saFailedDeliveryTextOnlyReady(ctx context.Context) (bool, error) {
	s := a.deliveries
	if s == nil {
		return false, nil
	}
	cutoff := s.timeNow().UTC().Add(-sessionDeliveryFailedTextKeep)
	if s.db != nil {
		return saExists(ctx, s.db, `SELECT 1 FROM session_deliveries WHERE (state='failed' OR (state='done' AND outcome IN ('written','not_confirmed'))) AND (text<>'' OR mention_text IS NOT NULL OR answer_shown IS NOT NULL) AND updated_at<? LIMIT 1`, cutoff)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.deliveries {
		if (d.State == "failed" || d.State == "done" && (d.Outcome == "written" || d.Outcome == "not_confirmed")) && (d.Text != "" || d.MentionText != "" || d.AnswerShown != "") && d.UpdatedAt.Before(cutoff) {
			return true, nil
		}
	}
	return false, nil
}
func (a *App) saMemberNoticeReady(ctx context.Context) (bool, error) {
	if a.memberQueue == nil || a.memberPrefs == nil {
		return false, nil
	}
	q := a.memberQueue
	q.mu.Lock()
	collect := q.replay || len(q.collect) != 0
	q.mu.Unlock()
	if collect {
		return true, nil
	}
	if db := a.memberPrefs.db; db != nil {
		return saExists(ctx, db, `SELECT 1 FROM agent_member_notice_queue WHERE status IN ('pending','busy','draft','unknown_screen','outdated','failed') LIMIT 1`)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, row := range q.rows {
		if memberNoticeOpen(row.Status) || row.Status == "failed" {
			return true, nil
		}
	}
	return false, nil
}
