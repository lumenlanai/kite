package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

const convPruneBatch = 2000

func init() {
	registerScheduleGroup("conv", func(a *App, s *schedule.Scheduler) {
		if a.sqlDB() == nil || !a.cfg.SessionArchiveEnable || a.archiveStore == nil || a.archiveStore.Backend() == "noop" {
			return
		}
		for _, task := range []struct {
			name  string
			every time.Duration
			run   schedule.RunFunc
		}{
			{"conv.archive", time.Minute, a.convArchive},
			{"conv.prune", 10 * time.Minute, a.convPrune},
		} {
			if _, err := s.Register(schedule.Spec{Name: task.name, Every: task.every, FixedInterval: true,
				Scope: schedule.Global, Timeout: 30 * time.Second,
				Budget: schedule.Budget{Reads: 64, Writes: 64, Tx: 64, RowsWritten: convPruneBatch + 64}}, task.run); err != nil {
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
	if db == nil || a.archiveStore == nil || a.archiveStore.Backend() == "noop" || !a.cfg.SessionArchiveEnable {
		return schedule.Idle, nil
	}
	recovered, err := a.reapConvWrites(ctx)
	if err != nil {
		return schedule.Failed, err
	}
	outcome := schedule.Idle
	if recovered {
		outcome = schedule.Worked
	}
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
			result, err := a.pruneConvStream(ctx, db, id)
			if err != nil || result == schedule.Worked {
				return result, err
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

func (a *App) reapConvWrites(ctx context.Context) (bool, error) {
	db := a.sqlDB()
	rows, err := db.QueryContext(ctx, `SELECT session_id, part_no, writer_id, object_key, index_key
		FROM conv_archive_parts WHERE state='writing' AND reserved_at < DATE_SUB(NOW(6),INTERVAL 1 HOUR)
		ORDER BY reserved_at,session_id,part_no LIMIT 8`)
	if err != nil {
		return false, err
	}
	type reservation struct {
		session, writer string
		part            convArchivePart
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
		return false, err
	}
	for _, r := range parts {
		for _, key := range []string{r.part.ObjectKey, r.part.IndexKey} {
			if err := a.archiveStore.Delete(ctx, key); err != nil {
				return false, err
			}
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM conv_archive_parts WHERE session_id=? AND part_no=? AND writer_id=?
			AND state='writing' AND reserved_at < DATE_SUB(NOW(6),INTERVAL 1 HOUR)`, r.session, r.part.Part, r.writer); err != nil {
			return false, err
		}
	}
	blobs, err := a.reapConvBlobWrites(ctx)
	return len(parts) > 0 || blobs, err
}
