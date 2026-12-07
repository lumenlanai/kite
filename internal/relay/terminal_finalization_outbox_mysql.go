package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/sqlx"

	"github.com/lumenlanai/kite/relay/cache"

	mysqldriver "github.com/go-sql-driver/mysql"
)

var errTerminalFinalizationOwnershipUnknown = errors.New("terminal finalization insert ownership unknown")

type mysqlTerminalFinalizationOutbox struct {
	fence             ext.AccountFenceWriter
	trafficFinalMuCA2 sync.Mutex
	trafficFinalCA2   *cache.Ledger
	pg                *MySQLStore
	// Narrow failpoints keep the ambiguous-commit branch deterministic in unit tests.
	// Production always uses database/sql below.
	putExec     func(context.Context, terminalFinalizationIntent, []byte, any, any, any) error
	putReadback func(context.Context, string) (sha, sessionID, machineID string, err error)
}

func newMySQLTerminalFinalizationOutbox(pg *MySQLStore) *mysqlTerminalFinalizationOutbox {
	return &mysqlTerminalFinalizationOutbox{pg: pg, fence: openAccountOperations{}}
}

var _ terminalFinalizationOutbox = (*mysqlTerminalFinalizationOutbox)(nil)

func (r *mysqlTerminalFinalizationOutbox) ActivationTime(ctx context.Context) (time.Time, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	var applied time.Time
	err := r.pg.db.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations
		WHERE version='0044_terminal_session_finalization.sql'`).Scan(&applied)
	return applied, err
}

func (r *mysqlTerminalFinalizationOutbox) HasSession(ctx context.Context, sessionID string) (bool, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	var exists bool
	err := r.pg.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM terminal_session_finalization WHERE session_id=? LIMIT 1)`, sessionID).Scan(&exists)
	return exists, err
}

func (r *mysqlTerminalFinalizationOutbox) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 10*time.Second)
}

func (r *mysqlTerminalFinalizationOutbox) Put(ctx context.Context, intent terminalFinalizationIntent) (terminalFinalizationPutResult, error) {
	opsRaw, err := json.Marshal(intent.Ops)
	if err != nil {
		return terminalFinalizationPutResult{}, err
	}
	var trafficRaw any
	if intent.Traffic != nil {
		raw, marshalErr := json.Marshal(intent.Traffic)
		if marshalErr != nil {
			return terminalFinalizationPutResult{}, marshalErr
		}
		trafficRaw = raw
	}
	var shellAuditRaw any
	if intent.ShellAudit != nil {
		raw, marshalErr := json.Marshal(intent.ShellAudit)
		if marshalErr != nil {
			return terminalFinalizationPutResult{}, marshalErr
		}
		shellAuditRaw = raw
	}
	var notificationRaw any
	if intent.Notification != nil {
		raw, marshalErr := json.Marshal(intent.Notification)
		if marshalErr != nil {
			return terminalFinalizationPutResult{}, marshalErr
		}
		notificationRaw = raw
	}
	putCtx, cancel := r.queryCtx(ctx)
	defer cancel()
	err = r.execPut(putCtx, intent, opsRaw, trafficRaw, shellAuditRaw, notificationRaw)
	if err == nil {
		return terminalFinalizationPutResult{Inserted: true}, nil
	}
	var mysqlErr *mysqldriver.MySQLError
	duplicate := errors.As(err, &mysqlErr) && mysqlErr.Number == 1062

	// INSERT can commit on MySQL and still return a network/deadline error while the
	// acknowledgement is lost.  Read back on a fresh, bounded context; reusing the
	// canceled Exec context would systematically turn that case into a false restore
	// and double-count the detached traffic when ApplyTraffic later runs.
	readCtx, readCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer readCancel()
	sha, sessionID, machineID, readErr := r.readPut(readCtx, intent.Key)
	if errors.Is(readErr, sql.ErrNoRows) {
		if duplicate {
			return terminalFinalizationPutResult{}, fmt.Errorf("duplicate terminal finalization row disappeared during readback: %w", readErr)
		}
		return terminalFinalizationPutResult{}, err // confirmed absent: caller may safely restore the meter delta.
	}
	if readErr != nil {
		return terminalFinalizationPutResult{}, fmt.Errorf("%w: insert=%v; readback=%v",
			errTerminalFinalizationOwnershipUnknown, err, readErr)
	}
	if sessionID != intent.SessionID {
		return terminalFinalizationPutResult{}, errors.New("terminal finalization key identity conflict")
	}
	if machineID != intent.MachineID {
		// 机器合并把已结束的会话改挂到新机器（UPDATE sessions SET machine_id=…），这一行仍记着旧机器。
		// 同一生命周期，先落的那一条照旧生效；此前每轮对账都报一次 identity conflict（生产 30 分钟 145 条）。
		return terminalFinalizationPutResult{}, nil
	}
	if sha != intent.PayloadSHA {
		// Same session incarnation may first be finalized synthetically and later be
		// refined by the daemon's exact done.  Preserve the first once-only intent.
		return terminalFinalizationPutResult{}, nil
	}
	if duplicate {
		return terminalFinalizationPutResult{ExistingExact: true}, nil
	}
	// Non-duplicate Exec error + exact row proves the server committed our INSERT.
	// Report ownership transferred so TakeForget is not restored into periodic usage accounting.
	return terminalFinalizationPutResult{Inserted: true}, nil
}

func (r *mysqlTerminalFinalizationOutbox) execPut(ctx context.Context, intent terminalFinalizationIntent,
	opsRaw []byte, trafficRaw, shellAuditRaw, notificationRaw any,
) error {
	if r.putExec != nil {
		return r.putExec(ctx, intent, opsRaw, trafficRaw, shellAuditRaw, notificationRaw)
	}
	_, err := r.pg.db.ExecContext(ctx, `INSERT INTO terminal_session_finalization
		(finalization_key,session_id,machine_id,code,ops_event,traffic_event,shell_audit,session_notification,payload_sha,
		 status,attempts,available_at,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,'pending',0,?,?,?)`, intent.Key, intent.SessionID,
		intent.MachineID, intent.Code, opsRaw, trafficRaw, shellAuditRaw, notificationRaw, intent.PayloadSHA,
		intent.AvailableAt, intent.CreatedAt, intent.UpdatedAt)
	return err
}

func (r *mysqlTerminalFinalizationOutbox) readPut(ctx context.Context, key string) (sha, sessionID, machineID string, err error) {
	if r.putReadback != nil {
		return r.putReadback(ctx, key)
	}
	err = r.pg.db.QueryRowContext(ctx, `SELECT payload_sha,session_id,machine_id
		FROM terminal_session_finalization WHERE finalization_key=?`, key).
		Scan(&sha, &sessionID, &machineID)
	return
}

const terminalFinalizationSelectColumns = `finalization_key,session_id,machine_id,code,
	ops_event,traffic_event,shell_audit,session_notification,payload_sha,status,attempts,available_at,lease_owner,lease_until,
	last_error,traffic_applied_at,ops_applied_at,created_at,updated_at,applied_at`

func scanTerminalFinalizationIntent(scanner interface{ Scan(...any) error }) (*terminalFinalizationIntent, error) {
	var intent terminalFinalizationIntent
	var opsRaw []byte
	var trafficRaw []byte
	var shellAuditRaw []byte
	var notificationRaw []byte
	var leaseOwner, lastError sql.NullString
	var leaseUntil, trafficApplied, opsApplied, appliedAt sql.NullTime
	if err := scanner.Scan(&intent.Key, &intent.SessionID, &intent.MachineID, &intent.Code,
		&opsRaw, &trafficRaw, &shellAuditRaw, &notificationRaw, &intent.PayloadSHA, &intent.Status, &intent.Attempts,
		&intent.AvailableAt, &leaseOwner, &leaseUntil, &lastError, &trafficApplied,
		&opsApplied, &intent.CreatedAt, &intent.UpdatedAt, &appliedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(opsRaw, &intent.Ops); err != nil {
		return nil, fmt.Errorf("decode terminal finalization ops event: %w", err)
	}
	if len(trafficRaw) > 0 {
		var traffic terminalTrafficFinalization
		if err := json.Unmarshal(trafficRaw, &traffic); err != nil {
			return nil, fmt.Errorf("decode terminal finalization traffic event: %w", err)
		}
		intent.Traffic = &traffic
	}
	if len(shellAuditRaw) > 0 {
		var audit terminalShellAudit
		if err := json.Unmarshal(shellAuditRaw, &audit); err != nil {
			return nil, fmt.Errorf("decode terminal finalization shell audit: %w", err)
		}
		intent.ShellAudit = &audit
	}
	if len(notificationRaw) > 0 {
		var notification terminalSessionNotification
		if err := json.Unmarshal(notificationRaw, &notification); err != nil {
			return nil, fmt.Errorf("decode terminal finalization session notification: %w", err)
		}
		intent.Notification = &notification
	}
	intent.LeaseOwner = leaseOwner.String
	intent.LeaseUntil = leaseUntil.Time
	intent.LastError = lastError.String
	intent.TrafficAppliedAt = sqlx.NullTimePtr(trafficApplied)
	intent.OpsAppliedAt = sqlx.NullTimePtr(opsApplied)
	intent.AppliedAt = sqlx.NullTimePtr(appliedAt)
	return &intent, nil
}

func (r *mysqlTerminalFinalizationOutbox) Claim(ctx context.Context, worker string, now time.Time, lease time.Duration) (*terminalFinalizationIntent, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `SELECT `+terminalFinalizationSelectColumns+`
		FROM terminal_session_finalization
		WHERE (status='pending' AND available_at<=?) OR (status='processing' AND lease_until<=?)
		ORDER BY created_at,finalization_key LIMIT 32`, now, now)
	if err != nil {
		return nil, err
	}
	var candidates []*terminalFinalizationIntent
	for rows.Next() {
		intent, scanErr := scanTerminalFinalizationIntent(rows)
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
		res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_session_finalization
			SET status='processing',attempts=attempts+1,lease_owner=?,lease_until=?,updated_at=?
			WHERE finalization_key=? AND ((status='pending' AND available_at<=?) OR
			(status='processing' AND lease_until<=?))`, worker, now.Add(lease), now,
			intent.Key, now, now)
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
		intent.Status = terminalFinalizationProcessing
		intent.Attempts++
		intent.LeaseOwner = worker
		intent.LeaseUntil = now.Add(lease)
		intent.UpdatedAt = now
		return intent, nil
	}
	return nil, nil
}

func (r *mysqlTerminalFinalizationOutbox) Renew(ctx context.Context, key, worker string, now time.Time, lease time.Duration) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_session_finalization SET lease_until=?,updated_at=?
		WHERE finalization_key=? AND status='processing' AND lease_owner=?`, now.Add(lease), now, key, worker)
	return terminalFinalizationMutationResult(res, err)
}

// ApplyTraffic holds the outbox row lock while applying both traffic ledgers and
// traffic_applied_at in one transaction.  A process crash therefore commits all three
// writes or none, eliminating increment duplication on lease replay.
func (r *mysqlTerminalFinalizationOutbox) ApplyTraffic(ctx context.Context, key, worker string, now time.Time) error {
	return r.fence.Wrap(ctx, func(ctx context.Context) error {
		ctx, cancel := r.queryCtx(ctx)
		defer cancel()
		tx, err := r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var raw []byte
		var applied sql.NullTime
		var status, owner string
		var afterCommit func(context.Context) error
		if err := tx.QueryRowContext(ctx, `SELECT traffic_event,traffic_applied_at,status,COALESCE(lease_owner,'')
		FROM terminal_session_finalization WHERE finalization_key=? FOR UPDATE`, key).
			Scan(&raw, &applied, &status, &owner); err != nil {
			return err
		}
		if status != terminalFinalizationProcessing || owner != worker {
			return errTerminalFinalizationLease
		}
		if !applied.Valid && len(raw) > 0 {
			var traffic terminalTrafficFinalization
			if err := json.Unmarshal(raw, &traffic); err != nil {
				return err
			}
			row := traffic.Row
			// This locking read also orders an in-flight flush before the fence insert:
			// the account purge cannot complete before an older traffic write commits.
			fenced, err := r.fence.FencedTx(ctx, tx, row.AccountID)
			if err != nil {
				return err
			}
			if !fenced && (row.Down > 0 || row.Up > 0) {
				afterCommit, err = r.writeFinalTrafficCA2(ctx, tx, key, traffic)
				if err != nil {
					return err
				}
			}
		}
		if !applied.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE terminal_session_finalization
			SET traffic_applied_at=?,updated_at=? WHERE finalization_key=?`, now, now, key); err != nil {
				return err
			}
		}
		return r.commitFinalTrafficCA2(ctx, tx, afterCommit)
	})
}

func (r *mysqlTerminalFinalizationOutbox) MarkOpsApplied(ctx context.Context, key, worker string, now time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_session_finalization SET ops_applied_at=?,updated_at=?
		WHERE finalization_key=? AND status='processing' AND lease_owner=?`, now, now, key, worker)
	return terminalFinalizationMutationResult(res, err)
}

func (r *mysqlTerminalFinalizationOutbox) MarkApplied(ctx context.Context, key, worker string, now time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_session_finalization SET status='applied',
		lease_owner=NULL,lease_until=NULL,last_error=NULL,code='',ops_event=JSON_OBJECT(),
		traffic_event=NULL,shell_audit=NULL,session_notification=NULL,applied_at=?,updated_at=?
		WHERE finalization_key=? AND status='processing' AND lease_owner=?
		AND traffic_applied_at IS NOT NULL AND ops_applied_at IS NOT NULL`, now, now, key, worker)
	return terminalFinalizationMutationResult(res, err)
}

func (r *mysqlTerminalFinalizationOutbox) Release(ctx context.Context, key, worker, reason string, retryAt time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_session_finalization SET status='pending',
		lease_owner=NULL,lease_until=NULL,last_error=?,available_at=?,updated_at=NOW(6)
		WHERE finalization_key=? AND status='processing' AND lease_owner=?`, reason, retryAt, key, worker)
	return terminalFinalizationMutationResult(res, err)
}

func terminalFinalizationMutationResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTerminalFinalizationLease
	}
	return nil
}

func (r *mysqlTerminalFinalizationOutbox) PruneApplied(ctx context.Context, before time.Time, limit int) (int64, error) {
	// Permanent lifecycle-key tombstone; see the memory implementation.
	return 0, nil
}
