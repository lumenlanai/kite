package relay

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
)

// Candidate reads are part of the purge boundary. Normalize caller provenance
// here so a caller's unrelated cross-cut marker cannot leak into these reads.
func legacyQueryReadySB(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error) {
	if db == nil {
		return false, nil
	}
	ctx = dbpolicy.WithCrossCut(ctx, "retention_legacy_sb.go", dbpolicy.CrossPurge)
	var ready bool
	err := db.QueryRowContext(ctx, query, args...).Scan(&ready)
	return ready, err
}
func (a *App) retentionDBSB() *sql.DB {
	if pg, ok := a.db.(*MySQLStore); ok && pg != nil {
		return pg.db
	}
	return nil
}
func sbCountRun(n int64, err error) (schedule.Outcome, error) {
	if err != nil {
		return schedule.Failed, err
	}
	if n == 0 {
		return schedule.Idle, nil
	}
	return schedule.Worked, nil
}
func (a *App) legacyRetentionJobsSB() []schedule.Job {
	budget := schedule.Budget{Reads: 1000, Writes: 1000, Tx: 1000, RowsWritten: 1000000}
	every := max(a.cfg.RetentionSweepInterval, time.Second)
	notifyEvery := max(a.cfg.NotifyRetentionSweepInterval, time.Second)
	cutoffs := func() (time.Time, time.Time) {
		readDays, unreadDays := a.cfg.NotifyReadRetentionDays, a.cfg.NotifyUnreadRetentionDays
		if readDays <= 0 {
			readDays = 90
		}
		if unreadDays <= 0 {
			unreadDays = 180
		}
		now := time.Now()
		return now.AddDate(0, 0, -readDays), now.AddDate(0, 0, -unreadDays)
	}
	return []schedule.Job{
		sbSpec("sb.retention.derived", every, budget, func(ctx context.Context) (bool, error) {
			r := &a.derivedKeys
			if a.cfg.RetentionSweepInterval <= 0 {
				return false, nil
			}
			cutoff := r.now().Add(-derivedKeyWindow)
			if r.pg != nil {
				return legacyQueryReadySB(ctx, r.pg.db, `SELECT EXISTS(SELECT 1 FROM mcp_derived_keys WHERE created_at<=? LIMIT 1)`, cutoff)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, record := range r.records {
				if !record.CreatedAt.After(cutoff) {
					return true, nil
				}
			}
			return false, nil
		}, func(ctx context.Context) (schedule.Outcome, error) { return sbResult(1, a.derivedKeys.prune(ctx)) }),
		sbSpec("sb.retention.commands", every, budget, func(ctx context.Context) (bool, error) {
			j := a.sessionCommands
			if a.cfg.RetentionSweepInterval <= 0 || j == nil || j.pg == nil {
				return false, nil
			}
			return legacyQueryReadySB(ctx, j.pg.db, `SELECT EXISTS(SELECT 1 FROM session_tool_commands WHERE created_at<? LIMIT 1)`, time.Now().Add(-sessionCommandRetention))
		}, func(ctx context.Context) (schedule.Outcome, error) {
			return sbResult(1, a.sessionCommands.prune(ctx, time.Now().UTC()))
		}),
		sbSpec("sb.retention.audit", every, budget, func(ctx context.Context) (bool, error) {
			if a.cfg.RetentionSweepInterval <= 0 || a.cfg.AuditRetentionDays <= 0 || a.retentionAudit == nil {
				return false, nil
			}
			now := time.Now()
			if audit, ok := a.retentionAudit.(*mysqlAudit); ok {
				now = audit.now()
			}
			return legacyQueryReadySB(ctx, a.retentionDBSB(), `SELECT EXISTS(SELECT 1 FROM audit_log WHERE at<? LIMIT 1)`, now.Add(-time.Duration(a.cfg.AuditRetentionDays)*24*time.Hour))
		}, func(ctx context.Context) (schedule.Outcome, error) {
			return sbCountRun(pruneAuditContextSB(ctx, a.retentionAudit, a.cfg.AuditRetentionDays))
		}),
		sbSpec("sb.retention.events", every, budget, func(ctx context.Context) (bool, error) {
			if a.cfg.RetentionSweepInterval <= 0 || a.cfg.EventRetentionDays <= 0 || a.retentionEvents == nil {
				return false, nil
			}
			return legacyQueryReadySB(ctx, a.retentionDBSB(), `SELECT EXISTS(SELECT 1 FROM session_events e JOIN sessions s ON s.id=e.session_id WHERE s.running=0 AND s.ended_at IS NOT NULL AND s.ended_at<NOW(6)-INTERVAL ? DAY AND e.type NOT IN ('session.runtime_options','session.switch_slot','session.dsh_asks') LIMIT 1)`, a.cfg.EventRetentionDays)
		}, func(ctx context.Context) (schedule.Outcome, error) {
			return sbCountRun(pruneEventsContextSB(ctx, a.retentionEvents, a.cfg.EventRetentionDays))
		}),
		sbSpec("sb.retention.notifications", notifyEvery, budget, func(ctx context.Context) (bool, error) {
			if a.cfg.NotifyRetentionSweepInterval <= 0 || a.notifyStore == nil {
				return false, nil
			}
			if store, ok := a.notifyStore.(*mysqlNotifyStore); ok {
				read, unread := cutoffs()
				return legacyQueryReadySB(ctx, store.pg.db, `SELECT EXISTS(SELECT 1 FROM notifications WHERE (read_at IS NOT NULL AND read_at<?) OR (read_at IS NULL AND created_at<?) LIMIT 1)`, read, unread)
			}
			return true, nil // opaque in-memory store: Run has no SQL effects
		}, func(ctx context.Context) (schedule.Outcome, error) {
			read, unread := cutoffs()
			return sbCountRun(a.notifyStore.PurgeExpired(ctx, read, unread))
		}),
		sbSpec("sb.retention.stream", notifyEvery, budget, func(ctx context.Context) (bool, error) {
			if a.cfg.NotifyRetentionSweepInterval <= 0 || a.notifyStore == nil || a.notificationLog == nil {
				return false, nil
			}
			before := time.Now().Add(-notificationStreamWindow(a.cfg.NotifyReadRetentionDays, a.cfg.NotifyUnreadRetentionDays))
			switch store := a.notificationLog.(type) {
			case *mysqlNotificationStreamLog:
				return legacyQueryReadySB(ctx, store.pg.db, `SELECT EXISTS(SELECT 1 FROM notification_stream_events WHERE created_at<? LIMIT 1)`, before)
			case *memNotificationStreamLog:
				store.mu.RLock()
				defer store.mu.RUnlock()
				for _, rows := range store.events {
					for _, row := range rows {
						if row.CreatedAt.Before(before) {
							return true, nil
						}
					}
				}
			}
			return false, nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			before := time.Now().Add(-notificationStreamWindow(a.cfg.NotifyReadRetentionDays, a.cfg.NotifyUnreadRetentionDays))
			return sbCountRun(a.notificationLog.PurgeNotificationStreamBefore(ctx, before))
		}),
		sbSpec("sb.retention.announcements", notifyEvery, budget, func(ctx context.Context) (bool, error) {
			if a.cfg.NotifyRetentionSweepInterval <= 0 || a.notifyStore == nil {
				return false, nil
			}
			if store, ok := a.notifyStore.(*mysqlNotifyStore); ok {
				read, _ := cutoffs()
				return legacyQueryReadySB(ctx, store.pg.db, `SELECT EXISTS(SELECT 1 FROM announcements WHERE ends_at IS NOT NULL AND ends_at<? LIMIT 1) OR EXISTS(SELECT 1 FROM announcement_reads WHERE announcement_id NOT IN (SELECT id FROM announcements) LIMIT 1)`, read)
			}
			return true, nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			read, _ := cutoffs()
			// A candidate can consist only of orphan reads; the owner store returns
			// the number of announcements, so a successful purge is still work.
			_, err := a.notifyStore.PurgeExpiredAnnouncements(ctx, read)
			return sbResult(1, err)
		}),
	}
}
