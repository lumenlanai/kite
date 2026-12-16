package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type mysqlTerminalEventInbox struct {
	pg *MySQLStore
	// Zero selects the production budget. Tests lower it to exercise server abort.
	claimExecutionMS uint32
	watermarkOnly    atomic.Bool
	snapshotsMu      sync.Mutex
	snapshots        map[string]terminalInboxSnapshot
	expiredMachines  func(time.Time) []string
}

func NewMysqlTerminalEventInbox(pg *MySQLStore) *mysqlTerminalEventInbox {
	return &mysqlTerminalEventInbox{pg: pg}
}

var _ TerminalEventInbox = (*mysqlTerminalEventInbox)(nil)

func (*mysqlTerminalEventInbox) Durable() bool { return true }

func (r *mysqlTerminalEventInbox) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 10*time.Second)
}

func (r *mysqlTerminalEventInbox) LookupDelivery(ctx context.Context, machineID, deliveryID string) (*TerminalInboxEvent, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	// One consistent statement sees either the inbox row or the committed tombstone.
	event, err := scanTerminalInboxEvent(r.pg.db.QueryRowContext(ctx, `SELECT `+terminalInboxSelectColumns+`
		FROM terminal_event_inbox i WHERE i.machine_id=? AND i.delivery_id=?
		UNION ALL
		SELECT machine_id, delivery_id, session_id, session_seq, type, '{}', payload_sha,
		status, 0, moved_at, NULL, NULL, last_error, moved_at, moved_at, NULL
		FROM terminal_event_tombstones WHERE machine_id=? AND delivery_id=? LIMIT 1`, machineID, deliveryID, machineID, deliveryID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup terminal inbox delivery: %w", err)
	}
	return event, nil
}

func (r *mysqlTerminalEventInbox) Put(ctx context.Context, event TerminalInboxEvent) (terminalInboxPutResult, error) {
	return r.putWatermark(ctx, event)
}

func scanTerminalInboxEvent(scanner interface{ Scan(...any) error }) (*TerminalInboxEvent, error) {
	var event TerminalInboxEvent
	var typ string
	var frame []byte
	var leaseOwner, lastError sql.NullString
	var leaseUntil, appliedAt sql.NullTime
	if err := scanner.Scan(&event.MachineID, &event.DeliveryID, &event.SessionID, &event.SessionSeq,
		&typ, &frame, &event.PayloadSHA, &event.Status, &event.Attempts, &event.AvailableAt,
		&leaseOwner, &leaseUntil, &lastError, &event.ReceivedAt, &event.UpdatedAt, &appliedAt); err != nil {
		return nil, err
	}
	event.Type = wire.Type(typ)
	event.LeaseOwner = leaseOwner.String
	event.LeaseUntil = leaseUntil.Time
	event.LastError = lastError.String
	if appliedAt.Valid {
		t := appliedAt.Time
		event.AppliedAt = &t
	}
	if err := json.Unmarshal(frame, &event.Frame); err != nil {
		return nil, fmt.Errorf("decode terminal inbox frame: %w", err)
	}
	event.OutboxEpoch = event.Frame.OutboxEpoch
	return &event, nil
}

const terminalInboxSelectColumns = `i.machine_id, i.delivery_id, i.session_id, i.session_seq,
	i.type, i.frame, i.payload_sha, i.status, i.attempts, i.available_at,
	i.lease_owner, i.lease_until, i.last_error, i.received_at, i.updated_at, i.applied_at`

// First take one indexed minimum per unfinished status/session, then one
// minimum across statuses. Loose index scans skip the rest of a blocked
// session instead of evaluating every queued delivery's predecessor probes.
// Eligibility is checked only on these heads. Only key/order metadata is sorted.
const terminalInboxReadyKeys = `i.machine_id,i.delivery_id FROM (
 SELECT machine_id,session_id,MIN(session_seq) AS session_seq FROM (
  SELECT machine_id,session_id,status,MIN(session_seq) AS session_seq
  FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_heads)
  WHERE status IN ('barrier','pending','processing')
  GROUP BY status,machine_id,session_id
 ) status_heads GROUP BY machine_id,session_id
 ) heads JOIN terminal_event_inbox i
 ON i.machine_id=heads.machine_id AND i.session_id=heads.session_id AND i.session_seq=heads.session_seq
 WHERE ((i.status='pending' AND i.available_at<=?) OR (i.status='processing' AND i.lease_until<=?)
  OR (i.status='barrier' AND i.available_at<=?))
 ORDER BY i.received_at,i.delivery_id LIMIT 32`

const terminalInboxClaimExecutionMS = 1000

// mysqlServerExecutionTimeout is ER_QUERY_TIMEOUT: MySQL stopped a SELECT at its
// MAX_EXECUTION_TIME budget. The statement is gone from the server, so the claim
// is simply retried on a later round; nothing was leased and nothing is ACKed.
const mysqlServerExecutionTimeout = 3024

func isTerminalInboxServerTimeout(err error) bool {
	var serverErr *mysqldriver.MySQLError
	return errors.As(err, &serverErr) && serverErr.Number == mysqlServerExecutionTimeout
}

func (r *mysqlTerminalEventInbox) executionMS() uint32 {
	if r.claimExecutionMS != 0 {
		return r.claimExecutionMS
	}
	return terminalInboxClaimExecutionMS
}

// claimSelect bounds a claim-path SELECT inside MySQL as well as in Go: when the
// caller gives up, the server stops the statement too instead of leaving it
// running against the inbox. The budget never exceeds the caller's 10s deadline.
func (r *mysqlTerminalEventInbox) claimSelect(body string) string {
	return fmt.Sprintf("SELECT /*+ MAX_EXECUTION_TIME(%d) */ ", r.executionMS()) + body
}

type terminalInboxClaimKey struct{ machine, delivery string }

func (r *mysqlTerminalEventInbox) readClaimKeys(ctx context.Context, body string, args ...any) (keys []terminalInboxClaimKey, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ms := r.executionMS()
	// Do not abandon a SELECT in the server when the caller cancels. Let MySQL
	// finish/abort it and retain the store-wide single-flight gate until then.
	// A transport failure still has a finite server budget, independent of Go.
	queryStart := time.Now()
	queryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	// Query/row-stream transport errors are not proof that MySQL stopped.
	// Hold the guard for the remaining server budget on every partial-read path.
	completed := false
	defer func() {
		var serverErr *mysqldriver.MySQLError
		if !completed && !errors.As(err, &serverErr) {
			if remaining := time.Duration(ms)*time.Millisecond - time.Since(queryStart); remaining > 0 {
				timer := time.NewTimer(remaining)
				<-timer.C
			}
		}
	}()
	rows, err := r.pg.db.QueryContext(queryCtx, r.claimSelect(body), args...)
	if err != nil {
		return nil, fmt.Errorf("select terminal inbox claim keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key terminalInboxClaimKey
		if err := rows.Scan(&key.machine, &key.delivery); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read terminal inbox claim keys: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	completed = true
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

func (r *mysqlTerminalEventInbox) ClaimReady(ctx context.Context, worker string, now time.Time, lease time.Duration) (*TerminalInboxEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A concurrent drain/barrier call does not queue a second expensive SELECT.
	// The guard belongs to the store, including multiple repository wrappers.
	if !r.pg.terminalInboxClaimMu.TryLock() {
		return nil, nil
	}
	defer r.pg.terminalInboxClaimMu.Unlock()
	keys, err := r.readClaimKeys(ctx, terminalInboxReadyKeys, now, now, now)
	if err != nil {
		return nil, err
	}
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	for _, key := range keys {
		var res sql.Result
		err := retryTerminalInboxDeadlock(ctx, func() (err error) {
			res, err = r.pg.db.ExecContext(ctx, `UPDATE terminal_event_inbox
   SET status='processing',attempts=attempts+1,lease_owner=?,lease_until=?,updated_at=?
   WHERE machine_id=? AND delivery_id=? AND
   ((status='pending' AND available_at<=?) OR (status='processing' AND lease_until<=?) OR (status='barrier' AND available_at<=?))`,
				worker, now.Add(lease), now, key.machine, key.delivery, now, now, now)
			return err
		})
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}
		// Fetch the large payload only after the primary-key CAS wins the lease.
		return scanTerminalInboxEvent(r.pg.db.QueryRowContext(ctx, r.claimSelect(terminalInboxSelectColumns+`
   FROM terminal_event_inbox i WHERE i.machine_id=? AND i.delivery_id=? AND i.status='processing' AND i.lease_owner=?`), key.machine, key.delivery, worker))
	}
	return nil, nil
}

// terminalInboxClaimRetryable is the single classification of claim failures
// that lease nothing and are safe to retry: lock wait timeout (1205), deadlock
// victim (1213), NOWAIT conflict (3572), server execution stop (3024) and the
// caller's own deadline.
func terminalInboxClaimRetryable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var serverErr *mysqldriver.MySQLError
	if !errors.As(err, &serverErr) {
		return false
	}
	switch serverErr.Number {
	case 1205, mysqlDeadlockVictim, 3572, mysqlServerExecutionTimeout:
		return true
	}
	return false
}

const mysqlDeadlockVictim = 1213

// terminalInboxDeadlockRetries bounds the in-place retries of a claim step that
// InnoDB rolled back as a deadlock victim. Only 1213 is retried in place: the
// victim's locks are already released, so a short backoff normally succeeds.
// Slow-query stops (3024) and lock waits are left to the next round instead of
// re-issuing the same statement immediately.
const terminalInboxDeadlockRetries = 3

func retryTerminalInboxDeadlock(ctx context.Context, step func() error) error {
	var last error
	err := schedule.Retry(ctx, "terminal.inbox.deadlock", schedule.RetryPolicy{
		MaxAttempts:     terminalInboxDeadlockRetries + 1,
		InitialInterval: 5 * time.Millisecond, Multiplier: 2, MaxInterval: 20 * time.Millisecond,
	}, func(context.Context) (bool, error) {
		last = step()
		var serverErr *mysqldriver.MySQLError
		return errors.As(last, &serverErr) && serverErr.Number == mysqlDeadlockVictim, last
	})
	// Preserve the server error on cancellation, as the original helper did.
	if ctx.Err() != nil && last != nil {
		return last
	}
	return err
}

func terminalInboxBarrierClaimError(err error) error {
	if terminalInboxClaimRetryable(err) {
		return fmt.Errorf("%w: %v", errTerminalInboxClaimBusy, err)
	}
	return err
}

func (r *mysqlTerminalEventInbox) ClaimDelivery(ctx context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) (claim terminalInboxClaim, err error) {
	// The synchronous session.started barrier must never share the background
	// scan gate. Lock only this identity and the earlier sequence ranges.
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	defer func() {
		if err != nil {
			err = terminalInboxBarrierClaimError(err)
		}
	}()
	err = retryTerminalInboxDeadlock(ctx, func() (err error) {
		claim, err = r.claimDeliveryTx(ctx, machineID, deliveryID, worker, now, lease)
		return err
	})
	return claim, err
}

// claimDeliveryTx is one attempt; a deadlock victim rolls back and is retried whole.
func (r *mysqlTerminalEventInbox) claimDeliveryTx(ctx context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) (terminalInboxClaim, error) {
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return terminalInboxClaim{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var session, status string
	var seq int64
	var until sql.NullTime
	err = tx.QueryRowContext(ctx, r.claimSelect(`session_id,session_seq,status,lease_until FROM terminal_event_inbox
 WHERE machine_id=? AND delivery_id=? FOR UPDATE NOWAIT`), machineID, deliveryID).Scan(&session, &seq, &status, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return terminalInboxClaim{}, nil
	}
	if err != nil {
		return terminalInboxClaim{}, err
	}
	if status == terminalInboxProcessing && (!until.Valid || until.Time.After(now)) {
		return terminalInboxClaim{Wait: terminalInboxWaitLeased}, nil
	}
	if status != terminalInboxBarrier && status != terminalInboxPending && status != terminalInboxProcessing {
		return terminalInboxClaim{}, nil
	}
	for _, earlierStatus := range []string{terminalInboxBarrier, terminalInboxPending, terminalInboxProcessing} {
		var blocker terminalInboxClaim
		var blockerType string
		// A current locking range read sees in-flight replays and locks empty gaps
		// until commit. RR is explicit, independent of the pool's default isolation.
		err = tx.QueryRowContext(ctx, r.claimSelect(`session_seq,type,status FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_session_status)
   WHERE machine_id=? AND session_id=? AND status=? AND session_seq<? ORDER BY session_seq LIMIT 1 FOR UPDATE NOWAIT`), machineID, session, earlierStatus, seq).Scan(&blocker.BlockerSeq, &blockerType, &blocker.BlockerStatus)
		if err == nil {
			blocker.Wait = terminalInboxWaitPredecessor
			blocker.BlockerType = wire.Type(blockerType)
			return blocker, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return terminalInboxClaim{}, err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE terminal_event_inbox SET status='processing',attempts=attempts+1,lease_owner=?,lease_until=?,updated_at=?
 WHERE machine_id=? AND delivery_id=? AND (status IN ('barrier','pending') OR (status='processing' AND lease_until<=?))`, worker, now.Add(lease), now, machineID, deliveryID, now)
	if err != nil {
		return terminalInboxClaim{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return terminalInboxClaim{}, err
	}
	if err = tx.Commit(); err != nil {
		return terminalInboxClaim{}, err
	}
	return terminalInboxClaim{Claimed: n == 1}, nil
}

func (r *mysqlTerminalEventInbox) MarkApplied(ctx context.Context, machineID, deliveryID, worker string, now time.Time) error {
	return r.finishWatermark(ctx, machineID, deliveryID, worker, "", now)
}

func (r *mysqlTerminalEventInbox) RenewLease(ctx context.Context, machineID, deliveryID, worker string, now time.Time, lease time.Duration) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_event_inbox SET lease_until=?, updated_at=?
		WHERE machine_id=? AND delivery_id=? AND status='processing' AND lease_owner=?`,
		now.Add(lease), now, machineID, deliveryID, worker)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTerminalInboxLeaseLost
	}
	return nil
}

func (r *mysqlTerminalEventInbox) MarkDead(ctx context.Context, machineID, deliveryID, worker, reason string, now time.Time) error {
	return r.finishWatermark(ctx, machineID, deliveryID, worker, reason, now)
}

func (r *mysqlTerminalEventInbox) Release(ctx context.Context, machineID, deliveryID, worker, reason string, retryAt time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_event_inbox SET status='pending', lease_owner=NULL,
		lease_until=NULL, last_error=?, available_at=?, updated_at=NOW(6)
		WHERE machine_id=? AND delivery_id=? AND status='processing' AND lease_owner=?`,
		reason, retryAt, machineID, deliveryID, worker)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTerminalInboxLeaseLost
	}
	return nil
}

// ReleaseBarrier 与 Release 一样只用一条带 lease_owner 条件的 UPDATE，不开事务、不取
// watermark 锁；行回到 barrier，retryAt 之前后台 worker 不抢。
func (r *mysqlTerminalEventInbox) ReleaseBarrier(ctx context.Context, machineID, deliveryID, worker, reason string, retryAt time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	res, err := r.pg.db.ExecContext(ctx, `UPDATE terminal_event_inbox SET status='barrier', lease_owner=NULL,
		lease_until=NULL, last_error=?, available_at=?, updated_at=NOW(6)
		WHERE machine_id=? AND delivery_id=? AND status='processing' AND lease_owner=?`,
		reason, retryAt, machineID, deliveryID, worker)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTerminalInboxLeaseLost
	}
	return nil
}

func (r *mysqlTerminalEventInbox) PendingCount(ctx context.Context) (int64, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	var count int64
	if err := r.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM terminal_event_inbox WHERE status IN ('barrier','pending','processing')`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (r *mysqlTerminalEventInbox) StalePendingCount(ctx context.Context, before time.Time) (int64, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	var count int64
	err := r.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM terminal_event_inbox
		WHERE status IN ('barrier','pending','processing') AND received_at<?`, before).Scan(&count)
	return count, err
}

func (r *mysqlTerminalEventInbox) Counts(ctx context.Context) (terminalInboxCounts, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	var counts terminalInboxCounts
	// Capacity metrics only: bound the aggregate in the server too.
	rows, err := r.pg.db.QueryContext(ctx, `SELECT /*+ MAX_EXECUTION_TIME(5000) */ status, COUNT(*) FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_ready) GROUP BY status`)
	if err != nil {
		return counts, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return counts, err
		}
		counts.Total += count
		switch status {
		case terminalInboxBarrier, terminalInboxPending, terminalInboxProcessing:
			counts.Pending += count
		case terminalInboxApplied:
			counts.Applied += count
		case terminalInboxDead:
			counts.Dead += count
		}
	}
	return counts, rows.Err()
}

// Prune moves only finished rows, atomically preserving both replay identities.
// A database-wide advisory lock and indexed moved_at window bound the rate across
// relay instances and restarts. The transaction deadline bounds lock duration.
func (r *mysqlTerminalEventInbox) Prune(ctx context.Context, appliedBefore, deadBefore time.Time, limit int) (int64, error) {
	return r.pruneWatermarks(ctx, appliedBefore, deadBefore, limit)
}
