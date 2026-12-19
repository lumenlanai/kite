package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

const (
	convPruneBatch = 2000
	// One conv.prune run reaps at most convReapPerRun archive parts and as many
	// bodies, then deletes at most convPruneBatchesPerRun batches. Each of the
	// three has its own share of the run, so a backlog in one cannot starve the
	// others; together they stay inside the task timeout.
	convPruneBatchesPerRun = 10
	convReapPartsWork      = 8 * time.Second
	convReapBodiesWork     = 8 * time.Second
	convPruneWork          = 10 * time.Second
	convReapRound          = 16
	convReapPerRun         = 128
	// A reservation whose object delete failed is retried after this delay, so
	// one stuck object cannot hold back the reservations behind it.
	convReapRetry = 10 * time.Minute
)

var convV1StageReapWork = 3 * time.Second

func init() {
	registerScheduleGroup("conv", func(a *App, s *schedule.Scheduler) {
		if a.sqlDB() == nil {
			return
		}
		// Reservations left from a time when archiving was on are reaped after it is turned off.
		for _, task := range []struct {
			name   string
			every  time.Duration
			run    schedule.RunFunc
			budget schedule.Budget
		}{
			// convThawFrozen reads 1 + convReapRound*8 at most a round, a stream
			// reading its accounts 2, its row 1, the recheck 2, tickets 1, the
			// first named archive 1 and whether the session runs 1.
			{"conv.archive", time.Minute, a.convArchive, schedule.Budget{Reads: 64 + 1 + convReapRound*8, Writes: 64, Tx: 64, RowsWritten: convPruneBatch + 64}},
			{"conv.v1.convert", time.Minute, a.convertConvV1, schedule.Budget{Reads: 20 * 64, Writes: 20 * 2000, Tx: 20 * 64, RowsWritten: 20 * 4000}},
			{"conv.prune", 10 * time.Minute, a.convPrune, schedule.Budget{Reads: 64 + 4*convReapPerRun + 1 + 2*convV1Batch,
				Writes: 64 + 4*convReapPerRun + 4*convV1Batch, Tx: 64 + convPruneBatchesPerRun + convV1Batch,
				RowsWritten: convPruneBatchesPerRun*convPruneBatch + 4*convReapPerRun + 20*2000}},
		} {
			if task.name != "conv.prune" && (a.archiveStore == nil || a.archiveStore.Backend() == "noop" || !a.cfg.SessionArchiveEnable) {
				continue
			}
			if _, err := s.Register(schedule.Spec{Name: task.name, Every: task.every, FixedInterval: true,
				Scope: schedule.Global, Timeout: 30 * time.Second, Budget: task.budget}, task.run); err != nil {
				panic(err)
			}
		}
	})
}

func (a *App) convSealOverdue(ctx context.Context) (schedule.Outcome, error) {
	db := a.sqlDB()
	if db == nil || a.archiveStore == nil || a.archiveStore.Backend() == "noop" || !a.cfg.SessionArchiveEnable {
		return schedule.Idle, nil
	}
	var id string
	err := db.QueryRowContext(ctx, `SELECT c.session_id FROM conv_streams c JOIN sessions s ON s.id=c.session_id
		WHERE c.state IN ('live','backfilling') AND s.ended_at IS NOT NULL AND s.ended_at <= DATE_SUB(NOW(6),INTERVAL 30 MINUTE)
		ORDER BY s.ended_at,c.session_id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return schedule.Idle, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return schedule.Failed, err
	}
	defer func() { _ = tx.Rollback() }()
	stream, err := lockConvStream(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && stream.State != convLive && stream.State != convBackfilling {
		return schedule.Idle, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	var ended time.Time
	err = tx.QueryRowContext(ctx, `SELECT ended_at FROM sessions WHERE id=? AND ended_at <= DATE_SUB(NOW(6),INTERVAL 30 MINUTE)`, id).Scan(&ended)
	if errors.Is(err, sql.ErrNoRows) {
		return schedule.Idle, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	stream.State, stream.EndedAt = convSealed, sql.NullTime{Time: ended, Valid: true}
	stream.Meta.EndedAt, stream.Meta.Complete = ended.UnixMilli(), false
	if err := (mysqlConvTx{ctx: ctx, tx: tx, stream: &stream}).bumpStatePending(); err != nil {
		return schedule.Failed, err
	}
	if err := saveConvStream(ctx, tx, stream); err != nil {
		return schedule.Failed, err
	}
	if err := tx.Commit(); err != nil {
		return schedule.Failed, err
	}
	return schedule.Worked, nil
}

func (a *App) convPrune(ctx context.Context) (schedule.Outcome, error) {
	db := a.sqlDB()
	if db == nil {
		return schedule.Idle, nil
	}
	// compat: T-07
	stageWorked, stageErr := cleanAbandonedConvV1(ctx, db, time.Now().Add(convV1StageReapWork))
	outcome, err := a.convReapAndPrune(ctx, db)
	if err = errors.Join(stageErr, err); err != nil {
		return schedule.Failed, err
	}
	if stageWorked || outcome == schedule.Worked {
		return schedule.Worked, nil
	}
	return schedule.Idle, nil
}

func (a *App) convReapAndPrune(ctx context.Context, db *sql.DB) (schedule.Outcome, error) {
	if a.archiveStore == nil || a.archiveStore.Backend() == "noop" {
		return schedule.Idle, nil
	}
	start := time.Now()
	recovered, err := a.reapConvWrites(ctx, start.Add(convReapPartsWork), start.Add(convReapPartsWork+convReapBodiesWork))
	if err != nil {
		return schedule.Failed, err
	}
	outcome := schedule.Idle
	if recovered {
		outcome = schedule.Worked
	}
	if !a.cfg.SessionArchiveEnable {
		return outcome, nil
	}
	until := time.Now().Add(convPruneWork)
	batches := 0
	for after := ""; ; {
		rows, err := db.QueryContext(ctx, `SELECT session_id FROM conv_streams
			WHERE state='archived' AND ended_at < DATE_SUB(NOW(6),INTERVAL 7 DAY)
				AND pruned_through < archived_through AND session_id>?
			ORDER BY session_id LIMIT 32`, after)
		if err != nil {
			return schedule.Failed, err
		}
		var page []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			page = append(page, id)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return schedule.Failed, err
		}
		for _, id := range page {
			// Keep deleting this stream's archived items until it is done or the run is spent.
			for {
				if batches >= convPruneBatchesPerRun || !time.Now().Before(until) {
					return outcome, nil
				}
				result, err := a.pruneConvStream(ctx, db, id)
				if err != nil {
					return result, err
				}
				if result != schedule.Worked {
					break
				}
				batches++
				outcome = schedule.Worked
			}
			after = id
		}
		if len(page) < 32 {
			return outcome, nil
		}
	}
}

func (a *App) pruneConvStream(ctx context.Context, db *sql.DB, id string) (schedule.Outcome, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return schedule.Failed, err
	}
	defer func() { _ = tx.Rollback() }()
	s, err := lockConvStream(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil &&
		(s.State != convArchived || !s.EndedAt.Valid || time.Since(s.EndedAt.Time) < 7*24*time.Hour || s.PrunedThrough >= s.ArchivedThrough) {
		return schedule.Idle, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	parts, err := tx.QueryContext(ctx, `SELECT from_seq,to_seq FROM conv_archive_parts
		WHERE session_id=? AND state='ready' AND to_seq>? ORDER BY from_seq,to_seq`, id, s.PrunedThrough)
	if err != nil {
		return schedule.Failed, err
	}
	covered := s.PrunedThrough
	for parts.Next() {
		var from, to int64
		if err = parts.Scan(&from, &to); err != nil || from-1 > covered {
			break
		}
		covered = max(covered, to)
	}
	if err == nil {
		err = parts.Err()
	}
	parts.Close()
	if err != nil {
		return schedule.Failed, err
	}
	if covered < s.ArchivedThrough {
		if a.log != nil {
			a.log.Info("跳过归档段不齐的对话", zap.String("session", id), zap.String("reason", "archive_coverage_gap"))
		}
		return schedule.Idle, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM conv_items WHERE session_id=? AND seq<=? ORDER BY seq LIMIT ?`, id, s.ArchivedThrough, convPruneBatch)
	if err != nil {
		return schedule.Failed, err
	}
	var through int64
	n := 0
	for rows.Next() {
		if err = rows.Scan(&through); err != nil {
			rows.Close()
			return schedule.Failed, err
		}
		n++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return schedule.Failed, err
	}
	if n < convPruneBatch {
		through = s.ArchivedThrough
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM conv_items WHERE session_id=? AND seq<=? ORDER BY seq LIMIT 2000`, id, through); err != nil {
		return schedule.Failed, err
	}
	// A reader may use the archive as soon as this chunk disappears.
	s.PrunedThrough = max(s.PrunedThrough, through)
	if err := saveConvStream(ctx, tx, s); err != nil {
		return schedule.Failed, err
	}
	if err := tx.Commit(); err != nil {
		return schedule.Failed, err
	}
	return schedule.Worked, nil
}

// convReapDue selects expired reservations; convReapClaimed takes one of them.
// The claim moves the row to 'reaping' and to the back of the queue in one
// conditional UPDATE, so a publish that commits first keeps its object, a
// publish that comes later fails its own condition, and a failed object delete
// only delays this row by convReapRetry.
const convReapDue = `state IN ('writing','reaping') AND reserved_at < DATE_SUB(NOW(6),INTERVAL 1 HOUR)`

func convReapClaimed(ctx context.Context, db *sql.DB, table, where string, args ...any) (bool, error) {
	args = append([]any{int((time.Hour - convReapRetry) / time.Second)}, args...)
	res, err := db.ExecContext(ctx, `UPDATE `+table+` SET state='reaping', reserved_at=DATE_SUB(NOW(6),INTERVAL ? SECOND)
		WHERE `+where+` AND `+convReapDue, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// reapConvWrites reaps archive parts until partsUntil, then bodies until
// bodiesUntil; bodies get at least their own share however long parts took.
func (a *App) reapConvWrites(ctx context.Context, partsUntil, bodiesUntil time.Time) (bool, error) {
	db := a.sqlDB()
	type reservation struct {
		session, writer string
		part            convArchivePart
	}
	worked := false
	for seen := 0; seen < convReapPerRun && time.Now().Before(partsUntil); {
		rows, err := db.QueryContext(ctx, `SELECT session_id, part_no, writer_id, object_key, index_key
			FROM conv_archive_parts WHERE `+convReapDue+`
			ORDER BY reserved_at,session_id,part_no LIMIT ?`, convReapRound)
		if err != nil {
			return worked, err
		}
		var parts []reservation
		for rows.Next() {
			var r reservation
			if err = rows.Scan(&r.session, &r.part.Part, &r.writer, &r.part.ObjectKey, &r.part.IndexKey); err != nil {
				break
			}
			parts = append(parts, r)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return worked, err
		}
		if len(parts) == 0 {
			break
		}
		for _, r := range parts {
			seen++
			claimed, err := convReapClaimed(ctx, db, "conv_archive_parts", `session_id=? AND part_no=? AND writer_id=?`, r.session, r.part.Part, r.writer)
			if err != nil {
				return worked, err
			}
			if !claimed {
				continue
			}
			if err := a.deleteConvObjects(ctx, r.part.ObjectKey, r.part.IndexKey); err != nil {
				a.log.Warn("回收对话归档段失败，稍后重试", zap.String("session", r.session), zap.Int("part", r.part.Part), zap.Error(err))
				continue
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM conv_archive_parts WHERE session_id=? AND part_no=? AND writer_id=? AND state='reaping'`,
				r.session, r.part.Part, r.writer); err != nil {
				return worked, err
			}
			worked = true
		}
	}
	if own := time.Now().Add(convReapBodiesWork); bodiesUntil.Before(own) {
		bodiesUntil = own
	}
	blobs, err := a.reapConvBlobWrites(ctx, bodiesUntil)
	return worked || blobs, err
}

func (a *App) deleteConvObjects(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		if err := a.archiveStore.Delete(ctx, key); err != nil {
			return err
		}
	}
	return nil
}
