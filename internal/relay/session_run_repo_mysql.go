package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/kit/textx"
)

type mysqlSessionRunRepo struct{ pg *MySQLStore }

func NewMysqlSessionRunRepo(pg *MySQLStore) *mysqlSessionRunRepo {
	return &mysqlSessionRunRepo{pg: pg}
}

var _ SessionRunRepo = (*mysqlSessionRunRepo)(nil)

func (r *mysqlSessionRunRepo) StartRun(ctx context.Context, run SessionRun) (bool, error) {
	run, err := normalizeSessionRun(run)
	if err != nil {
		return false, err
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE session_runs SET state='ended',updated_at=NOW(6)
		WHERE session_id=? AND state='suspended'`, run.SessionID); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_runs
		(run_id,account_id,machine_id,session_id,agent,vendor,session_type,start_reason,state,started_at,active_session_id,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,NOW(6),NOW(6))`,
		run.RunID, run.AccountID, run.MachineID, run.SessionID, run.Agent, run.Vendor,
		run.SessionType, run.StartReason, run.State, run.StartedAt, run.SessionID)
	if err != nil {
		var mysqlErr *mysqldriver.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return false, nil
		}
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (r *mysqlSessionRunRepo) TransitionCurrent(ctx context.Context, sessionID string, endedAt time.Time, reason, state string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || !textx.Bounded(sessionID, maxIDLen) || endedAt.IsZero() ||
		(state != sessionRunStateSuspended && state != sessionRunStateEnded) {
		return false, errors.New("session run: invalid close")
	}
	result, err := r.pg.db.ExecContext(ctx, `UPDATE session_runs
		SET ended_at=GREATEST(started_at,?),end_reason=?,state=?,active_session_id=NULL,updated_at=NOW(6)
		WHERE active_session_id=? AND ended_at IS NULL`, endedAt.UTC(), normalizeSessionRunEndReason(reason), state, sessionID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n > 0 || state != sessionRunStateEnded {
		return n > 0, err
	}
	// A suspended session can be terminalized later without opening another
	// run. Close only its current-state marker and retain the interval's actual
	// suspension timestamp/reason.
	result, err = r.pg.db.ExecContext(ctx, `UPDATE session_runs
		SET state='ended',updated_at=NOW(6)
		WHERE session_id=? AND state='suspended'
		ORDER BY started_at DESC,run_id DESC LIMIT 1`, sessionID)
	if err != nil {
		return false, err
	}
	n, err = result.RowsAffected()
	return n > 0, err
}

func (r *mysqlSessionRunRepo) Query(ctx context.Context, q SessionRunQuery) ([]SessionRun, error) {
	q = normalizeSessionRunQuery(q)
	var where []string
	var args []any
	if !q.ActiveOnly && !q.CurrentOnly && !q.From.IsZero() {
		where = append(where, "(ended_at IS NULL OR ended_at>?)")
		args = append(args, q.From.UTC())
	}
	if !q.To.IsZero() {
		where = append(where, "started_at<?")
		args = append(args, q.To.UTC())
	}
	if !q.CursorAt.IsZero() {
		where = append(where, "(started_at<? OR (started_at=? AND run_id<?))")
		args = append(args, q.CursorAt.UTC(), q.CursorAt.UTC(), q.CursorID)
	}
	if q.AccountID != "" {
		where = append(where, "account_id=?")
		args = append(args, q.AccountID)
	}
	if q.MachineID != "" {
		where = append(where, "machine_id=?")
		args = append(args, q.MachineID)
	}
	if q.SessionID != "" {
		where = append(where, "session_id=?")
		args = append(args, q.SessionID)
	}
	if q.ActiveOnly {
		where = append(where, "state='active'")
	} else if q.CurrentOnly {
		where = append(where, "state IN ('active','suspended')")
	}
	query := `SELECT run_id,account_id,machine_id,session_id,agent,vendor,session_type,start_reason,state,started_at,ended_at,end_reason FROM session_runs`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY started_at DESC,run_id DESC LIMIT ?"
	args = append(args, q.Limit)
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := make([]SessionRun, 0)
	for rows.Next() {
		var run SessionRun
		var ended sql.NullTime
		if err := rows.Scan(&run.RunID, &run.AccountID, &run.MachineID, &run.SessionID, &run.Agent,
			&run.Vendor, &run.SessionType, &run.StartReason, &run.State, &run.StartedAt, &ended, &run.EndReason); err != nil {
			return nil, err
		}
		run.StartedAt = run.StartedAt.UTC()
		if ended.Valid {
			value := ended.Time.UTC()
			run.EndedAt = &value
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}
