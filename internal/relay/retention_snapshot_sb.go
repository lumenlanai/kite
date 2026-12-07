package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

// Settled attempt identities may be replay evidence while their log/build is
// retained. Purge only after both references disappear, with one page per turn.
const snapshotAttemptsDueSB = `SELECT EXISTS(SELECT 1 FROM storage_snapshot_attempts a WHERE a.budget_day<? AND a.outcome<>'' AND NOT EXISTS(SELECT 1 FROM storage_snapshot_log l WHERE l.snapshot_id=a.snapshot_id) AND NOT EXISTS(SELECT 1 FROM storage_snapshot_builds b WHERE b.owner=a.owner AND b.registry_id=a.registry_id AND b.snapshot_id=a.snapshot_id) LIMIT 1)`

func (a *App) snapshotAttemptRetentionJobSB() schedule.Job {
	return sbSpec("sb.retention.snapshot.attempts", time.Minute, schedule.Budget{Reads: 1, Writes: 1, RowsWritten: sbRetentionBatch}, func(ctx context.Context) (bool, error) {
		if a.sqlDB() == nil {
			return false, nil
		}
		return sbExists(ctx, a.sqlDB(), snapshotAttemptsDueSB, time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02"))
	}, func(ctx context.Context) (schedule.Outcome, error) {
		result, err := a.sqlDB().ExecContext(ctx, `DELETE FROM storage_snapshot_attempts WHERE budget_day<? AND outcome<>'' AND NOT EXISTS(SELECT 1 FROM storage_snapshot_log l WHERE l.snapshot_id=storage_snapshot_attempts.snapshot_id) AND NOT EXISTS(SELECT 1 FROM storage_snapshot_builds b WHERE b.owner=storage_snapshot_attempts.owner AND b.registry_id=storage_snapshot_attempts.registry_id AND b.snapshot_id=storage_snapshot_attempts.snapshot_id) LIMIT ?`, time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02"), sbRetentionBatch)
		if err != nil {
			return schedule.Failed, err
		}
		return sbCountRun(result.RowsAffected())
	})
}
