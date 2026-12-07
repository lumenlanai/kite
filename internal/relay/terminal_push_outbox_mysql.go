package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

type mysqlTerminalPushOutbox struct{ pg *MySQLStore }

func newMySQLTerminalPushOutbox(pg *MySQLStore) *mysqlTerminalPushOutbox {
	return &mysqlTerminalPushOutbox{pg: pg}
}

var _ terminalPushOutbox = (*mysqlTerminalPushOutbox)(nil)

func (r *mysqlTerminalPushOutbox) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 10*time.Second)
}

func (r *mysqlTerminalPushOutbox) Put(ctx context.Context, intent terminalPushIntent) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	raw, err := json.Marshal(intent.Event)
	if err != nil {
		return err
	}
	_, err = r.pg.db.ExecContext(ctx, `INSERT INTO terminal_push_outbox
		(dedupe_key,event,payload_sha,status,attempts,available_at,created_at,updated_at)
		VALUES (?,?,?,'pending',0,?,?,?)`, intent.DedupeKey, raw, intent.PayloadSHA,
		intent.AvailableAt, intent.CreatedAt, intent.UpdatedAt)
	if err == nil {
		return nil
	}
	var mysqlErr *mysqldriver.MySQLError
	if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1062 {
		return err
	}
	var sha string
	if err := r.pg.db.QueryRowContext(ctx, `SELECT payload_sha FROM terminal_push_outbox WHERE dedupe_key=?`,
		intent.DedupeKey).Scan(&sha); err != nil {
		return fmt.Errorf("read duplicate terminal push intent: %w", err)
	}
	if sha != intent.PayloadSHA {
		return errors.New("terminal push dedupe key payload conflict")
	}
	return nil
}

const terminalPushSelectColumns = `dedupe_key,event,payload_sha,status,attempts,available_at,
	lease_owner,lease_until,last_error,created_at,updated_at,applied_at`

func scanTerminalPushIntent(scanner interface{ Scan(...any) error }) (*terminalPushIntent, error) {
	var intent terminalPushIntent
	var raw []byte
	var leaseOwner, lastError sql.NullString
	var leaseUntil, appliedAt sql.NullTime
	if err := scanner.Scan(&intent.DedupeKey, &raw, &intent.PayloadSHA, &intent.Status,
		&intent.Attempts, &intent.AvailableAt, &leaseOwner, &leaseUntil, &lastError,
		&intent.CreatedAt, &intent.UpdatedAt, &appliedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &intent.Event); err != nil {
		return nil, fmt.Errorf("decode terminal push event: %w", err)
	}
	intent.LeaseOwner = leaseOwner.String
	intent.LeaseUntil = leaseUntil.Time
	intent.LastError = lastError.String
	if appliedAt.Valid {
		t := appliedAt.Time
		intent.AppliedAt = &t
	}
	return &intent, nil
}

func (r *mysqlTerminalPushOutbox) Claim(ctx context.Context, worker string, now time.Time, lease time.Duration) (*terminalPushIntent, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `SELECT `+terminalPushSelectColumns+` FROM terminal_push_outbox
		WHERE (status='pending' AND available_at<=?) OR (status='processing' AND lease_until<=?)
		ORDER BY created_at,dedupe_key LIMIT 32`, now, now)
	if err != nil {
		return nil, err
	}
	var candidates []*terminalPushIntent
	for rows.Next() {
		intent, scanErr := scanTerminalPushIntent(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		candidates = append(candidates, intent)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, intent := range candidates {
		res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_push_outbox
			SET status='processing',attempts=attempts+1,lease_owner=?,lease_until=?,updated_at=?
			WHERE dedupe_key=? AND ((status='pending' AND available_at<=?) OR
			(status='processing' AND lease_until<=?))`, worker, now.Add(lease), now,
			intent.DedupeKey, now, now)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != 1 {
			continue
		}
		intent.Status = terminalPushProcessing
		intent.Attempts++
		intent.LeaseOwner = worker
		intent.LeaseUntil = now.Add(lease)
		intent.UpdatedAt = now
		return intent, nil
	}
	return nil, nil
}

func (r *mysqlTerminalPushOutbox) Renew(ctx context.Context, key, worker string, now time.Time, lease time.Duration) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_push_outbox SET lease_until=?,updated_at=?
		WHERE dedupe_key=? AND status='processing' AND lease_owner=?`, now.Add(lease), now, key, worker)
	return terminalPushMutationResult(res, err)
}

func (r *mysqlTerminalPushOutbox) MarkApplied(ctx context.Context, key, worker string, now time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_push_outbox SET status='applied',lease_owner=NULL,
		lease_until=NULL,last_error=NULL,event=JSON_OBJECT(),applied_at=?,updated_at=?
		WHERE dedupe_key=? AND status='processing' AND lease_owner=?`, now, now, key, worker)
	return terminalPushMutationResult(res, err)
}

func (r *mysqlTerminalPushOutbox) Release(ctx context.Context, key, worker, reason string, retryAt time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_push_outbox SET status='pending',lease_owner=NULL,
		lease_until=NULL,last_error=?,available_at=?,updated_at=NOW(6)
		WHERE dedupe_key=? AND status='processing' AND lease_owner=?`, reason, retryAt, key, worker)
	return terminalPushMutationResult(res, err)
}

func terminalPushMutationResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTerminalPushLease
	}
	return nil
}

func (r *mysqlTerminalPushOutbox) PruneApplied(ctx context.Context, before time.Time, limit int) (int64, error) {
	return 0, nil
}

func (r *mysqlTerminalPushOutbox) PendingCount(ctx context.Context) (int64, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	var count int64
	err := r.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM terminal_push_outbox
		WHERE status IN ('pending','processing')`).Scan(&count)
	return count, err
}
