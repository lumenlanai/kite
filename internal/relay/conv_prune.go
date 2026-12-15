package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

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
			{"conv.archive", time.Minute, a.convSealOverdue},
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
		WHERE c.state='live' AND s.ended_at IS NOT NULL AND s.ended_at <= DATE_SUB(NOW(6),INTERVAL 30 MINUTE)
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
	defer tx.Rollback()
	stream, err := lockConvStream(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && stream.State != convLive {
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
	var id string
	err := db.QueryRowContext(ctx, `SELECT session_id FROM conv_streams
		WHERE state='archived' AND ended_at < DATE_SUB(NOW(6),INTERVAL 7 DAY) AND pruned_through < archived_through
		ORDER BY ended_at,session_id LIMIT 1`).Scan(&id)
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
	defer tx.Rollback()
	s, err := lockConvStream(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil &&
		(s.State != convArchived || !s.EndedAt.Valid || time.Since(s.EndedAt.Time) < 7*24*time.Hour || s.PrunedThrough >= s.ArchivedThrough) {
		return schedule.Idle, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	var covered bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_archive_parts WHERE session_id=? AND to_seq>=?)`, id, s.ArchivedThrough).Scan(&covered); err != nil {
		return schedule.Failed, err
	}
	if !covered {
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
