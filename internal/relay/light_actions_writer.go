package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

var errLightWritersActive = errors.New("light_action_relay_writers_active")
var errLightWriterLost = errors.New("light_action_writer_lease_lost")

// errLightWriterConfirmedLost is a loss the database itself reported (a
// maintenance marker or a lease row that is gone). Unlike the local deadline,
// the lease is already not ours, so shutdown gets no grace period.
var errLightWriterConfirmedLost = fmt.Errorf("%w: confirmed by the database", errLightWriterLost)

// Leases use database time and ordinary short-lived pool queries. No idle
// connection or server wait_timeout controls whether a live relay is protected.
type lightActionWriter struct {
	db     *sql.DB
	id     string
	ttl    time.Duration
	cancel context.CancelFunc
	done   chan struct{}
	lost   chan error
	log    *zap.Logger
}

const lightWriterTTL = 90 * time.Second

// One retry and its two-second database timeout fit before the shutdown margin.
const lightWriterHeartbeat = lightWriterTTL / 4

// Startup waits for a maintenance owner to finish (or a crashed owner's marker
// to expire). A cancellation or bounded timeout returns an error before serving.
func waitLightActionWriter(ctx context.Context, db *sql.DB, loggers ...*zap.Logger) (*lightActionWriter, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var writer *lightActionWriter
	err := schedule.Retry(waitCtx, "sb.writer.acquire", schedule.RetryPolicy{Budget: 2 * time.Minute, InitialInterval: 250 * time.Millisecond, MaxInterval: 250 * time.Millisecond}, func(attemptCtx context.Context) (bool, error) {
		var err error
		writer, err = startLightActionWriter(attemptCtx, ctx, db, lightWriterTTL, lightWriterHeartbeat, loggers...)
		return errors.Is(err, errLightWritersActive) || lightWriterLockTimeout(err), err
	})
	if err != nil && waitCtx.Err() != nil {
		return nil, waitCtx.Err()
	}
	return writer, err
}
func startLightActionWriter(acquireCtx, lifetime context.Context, db *sql.DB, ttl, interval time.Duration, loggers ...*zap.Logger) (*lightActionWriter, error) {
	if ttl <= 0 || interval <= 0 || interval > ttl/3 {
		return nil, errors.New("invalid writer lease renewal interval")
	}

	tx, err := db.BeginTx(acquireCtx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var maintenance bool
	if err = tx.QueryRowContext(acquireCtx, `SELECT maintenance_owner<>'' AND maintenance_until>UTC_TIMESTAMP(6) FROM light_action_writer_gate WHERE id=1 FOR UPDATE`).Scan(&maintenance); err != nil {
		return nil, err
	}
	if maintenance {
		return nil, errLightWritersActive
	}
	id := newTaskID()
	lastOK := time.Now() // Before the DB establishes the lease; monotonic and conservative.
	if _, err = tx.ExecContext(acquireCtx, `INSERT INTO light_action_writer_leases (id,lease_until) VALUES (?,TIMESTAMPADD(MICROSECOND,?,UTC_TIMESTAMP(6)))`, id, ttl.Microseconds()); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	// The heartbeat must outlive the relay's root cancellation: during a graceful
	// shutdown the process still writes, so the lease stays renewed until
	// stopHeartbeat() says the relay has stopped starting writes.
	ctx, cancel := context.WithCancel(context.WithoutCancel(lifetime))
	w := &lightActionWriter{db: db, id: id, ttl: ttl, cancel: cancel, done: make(chan struct{}), lost: make(chan error, 1)}
	w.log = zap.NewNop()
	if len(loggers) > 0 && loggers[0] != nil {
		w.log = loggers[0]
	}
	go w.heartbeat(ctx, interval, lastOK, w.renew)
	return w, nil
}
func lightWriterLockTimeout(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1205
}

// Stop before the database lease can expire, leaving time for the relay's
// checkpoint and HTTP shutdown. Transient errors cannot erase a valid lease.
func (w *lightActionWriter) heartbeat(ctx context.Context, interval time.Duration, lastOK time.Time, renew func(context.Context) error) {
	w.heartbeatSB(ctx, interval, lastOK, renew)
}

func (w *lightActionWriter) renew(ctx context.Context) error {
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var maintenance bool
	if err = tx.QueryRowContext(ctx, `SELECT maintenance_owner<>'' AND maintenance_until>UTC_TIMESTAMP(6) FROM light_action_writer_gate WHERE id=1 FOR UPDATE`).Scan(&maintenance); err != nil {
		return err
	}
	if maintenance {
		return errLightWriterConfirmedLost
	}
	result, err := tx.ExecContext(ctx, `UPDATE light_action_writer_leases SET lease_until=TIMESTAMPADD(MICROSECOND,?,UTC_TIMESTAMP(6)) WHERE id=? AND lease_until>UTC_TIMESTAMP(6)`, w.ttl.Microseconds(), w.id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errLightWriterConfirmedLost
	}
	return tx.Commit()
}

// stopHeartbeat ends renewal but keeps the lease row: it is called once the
// relay has stopped starting writes, so the lease covers every write the
// process can still be finishing up to that point.
func (w *lightActionWriter) stopHeartbeat() {
	w.cancel()
	<-w.done
}

// releaseLease deletes the lease row. The row only says "this process may
// write", so it is deleted only once the pool has no connection in use (see
// finishLightWriterShutdown); otherwise it is left to expire.
func (w *lightActionWriter) releaseLease(db *sql.DB) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = db.ExecContext(ctx, `DELETE FROM light_action_writer_leases WHERE id=?`, w.id)
}

// lightWriterDrainWait bounds how long shutdown waits for in-use connections
// before giving up the early lease release. It is one stage of a shutdown whose
// stages are each bounded but whose worst-case sum (checkpoint, HTTP drain,
// heartbeat stop, this wait, the lease delete) can exceed the 20s hard limit
// (lightWriterShutdownGrace). The limit is a backstop: crossing it exits the
// process non-zero and leaves the lease row to expire, which is the safe side.
const lightWriterDrainWait = 5 * time.Second

// finishLightWriterShutdown is the tail of a graceful shutdown, in this order:
//
//  1. stop renewing the lease (the row stays);
//  2. wait, at most drainWait, for the pool to have no connection in use;
//  3. close the pool;
//  4. check again that nothing is in use, then delete the lease row, but only if
//     steps 2 and 4 both saw the pool idle.
//
// Step 4 closes a gap: between the idle reading of step 2 and the close, another
// goroutine can still take an idle connection and open a transaction. After
// Close no new connection can be taken, so what is in use then is exactly what
// can still commit.
//
// Closing a sql.DB does not wait for connections that are in use, and the
// relay does not join every worker or hijacked connection, so a transaction
// can still be open when the wait ends. Deleting the lease then would let
// maintenance start while that transaction can still commit. Instead the row is
// left to expire (at most ttl) and a warning says so. Reports whether the lease
// was deleted.
func finishLightWriterShutdown(log *zap.Logger, drainWait time.Duration, stopHeartbeat func(), inUse func() int, closePool, release func()) bool {
	stopHeartbeat()
	// poll-ok: database/sql 不发连接归还事件，Stats().InUse 是唯一信号；5 秒上限
	drained := waitLightPoolDrained(inUse, drainWait)
	closePool()
	if drained {
		drained = inUse() == 0
	}
	if !drained {
		log.Warn("relay: connections still in use at shutdown; leaving the writer lease to expire", zap.Duration("waited", drainWait), zap.Int("inUse", inUse()))
		return false
	}
	release()
	return true
}

func waitLightPoolDrained(inUse func() int, wait time.Duration) bool {
	if wait <= 0 {
		return inUse() == 0
	}
	return retryConditionSB(context.Background(), "sb.writer.pool.drain", wait, 25*time.Millisecond, func(context.Context) bool { return inUse() == 0 }) == nil
}

// releaseLightWriterLeaseAfterClose removes the lease row once the main pool is
// closed: a short-lived single connection does it. Failure is harmless (the row
// expires on its own within the ttl).
func releaseLightWriterLeaseAfterClose(dsn string, w *lightActionWriter, log *zap.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, err := OpenMySQLRawWithPool(ctx, dsn, log, DBPool{MaxOpenConns: 1, MaxIdleConns: 1})
	if err != nil {
		log.Warn("relay: could not release writer lease after pool close; it will expire", zap.Error(err))
		return
	}
	defer store.Close()
	w.releaseLease(store.db)
}

// Claim a durable maintenance marker, then hold its row lock throughout the
// rollback transaction. Even if the marker's crash-recovery TTL elapses during
// a long rollback, a writer must wait for that transaction to commit/roll back.
func beginLightActionMaintenance(ctx context.Context, db *sql.DB, durations ...time.Duration) (*sql.Tx, func(), error) {
	ttl := lightWriterTTL
	if len(durations) > 0 {
		ttl = durations[0]
	}
	claim, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = claim.Rollback() }()
	var maintenance bool
	if err = claim.QueryRowContext(ctx, `SELECT maintenance_owner<>'' AND maintenance_until>UTC_TIMESTAMP(6) FROM light_action_writer_gate WHERE id=1 FOR UPDATE`).Scan(&maintenance); err != nil {
		return nil, nil, err
	}
	var live int
	if err = claim.QueryRowContext(ctx, `SELECT COUNT(*) FROM light_action_writer_leases WHERE lease_until>UTC_TIMESTAMP(6)`).Scan(&live); err != nil {
		return nil, nil, err
	}
	if maintenance || live > 0 {
		return nil, nil, errLightWritersActive
	}
	id := newTaskID()
	if _, err = claim.ExecContext(ctx, `UPDATE light_action_writer_gate SET maintenance_owner=?,maintenance_until=TIMESTAMPADD(MICROSECOND,?,UTC_TIMESTAMP(6)) WHERE id=1`, id, ttl.Microseconds()); err != nil {
		return nil, nil, err
	}
	if err = claim.Commit(); err != nil {
		return nil, nil, err
	}
	release := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = db.ExecContext(cleanup, `UPDATE light_action_writer_gate SET maintenance_owner='',maintenance_until=NULL WHERE id=1 AND maintenance_owner=?`, id)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		release()
		return nil, nil, err
	}
	var owned bool
	if err = tx.QueryRowContext(ctx, `SELECT maintenance_owner=? AND maintenance_until>UTC_TIMESTAMP(6) FROM light_action_writer_gate WHERE id=1 FOR UPDATE`, id).Scan(&owned); err != nil || !owned {
		_ = tx.Rollback()
		release()
		if err == nil {
			err = errLightWriterLost
		}
		return nil, nil, err
	}
	return tx, release, nil
}

// Shutdown timeline, with lastOK the start of the last successful renewal:
//
//	local deadline (lease about to lapse)  lastOK + ttl*2/3  = +60s
//	forced exit (this watchdog)            deadline + 20s    = +80s at the latest
//	database lease expiry                  >= lastOK + ttl   = +90s
//
// so the process is gone at least 10s before its lease can lapse, whatever the
// shutdown path was stuck on. The graceful budgets (5s checkpoint, 10s HTTP)
// are not additive with the lease margin; the watchdog bounds the whole thing.
// A SIGTERM shutdown gets the same 20s limit from the moment it starts, and
// the lease keeps being renewed until the process stops writing (see
// stopHeartbeat), so a slow but live shutdown never races its own expiry.
const lightWriterShutdownGrace = 20 * time.Second

// watchShutdown starts a hard deadline when the relay begins to stop, either
// because the lease was lost (the callback cancels the root context) or because
// the root context was cancelled by a signal. If the process has not finished
// within grace (hijacked connections, an unbounded wait, a slow database), it
// exits instead of writing past expiry. A loss the database confirmed leaves
// no grace at all.
func (w *lightActionWriter) watchShutdown(ctx context.Context, processDone <-chan struct{}, grace time.Duration, onLost func(error), exit func(int)) {
	reason := "shutdown"
	var lostErr error
	var timer *time.Timer
	var timerC <-chan time.Time
	var deadline time.Time
	var armed time.Duration
	// The process finishing only matters once a shutdown has started: before
	// that, a closed processDone must not end the watch (a loss may still come).
	var finished <-chan struct{}
	// arm only ever pulls the deadline earlier: a SIGTERM shutdown already under
	// way is not postponed by a later, less severe signal.
	arm := func(d time.Duration) {
		if at := time.Now().Add(d); timer == nil || at.Before(deadline) {
			if timer != nil {
				timer.Stop()
			}
			deadline, armed = at, d
			timer = time.NewTimer(d)
			timerC = timer.C
			finished = processDone
		}
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	lost := w.lost
	done := ctx.Done()
	for {
		select {
		case <-finished:
			return
		case <-timerC:
			w.log.Error("relay: shutdown exceeded its hard limit; forcing exit", zap.String("reason", reason), zap.Duration("grace", armed), zap.Error(lostErr))
			exit(1)
			return
		case <-done:
			done = nil // a closed channel would fire forever
			arm(grace)
		case err := <-lost:
			// Both signals can be ready together; whichever select picks first,
			// the other is still honoured here.
			lost = nil
			lostErr, reason = err, "writer lease loss"
			g := grace
			if errors.Is(err, errLightWriterConfirmedLost) {
				g = 0
				// The forced exit may beat onLost's own log line.
				w.log.Error("relay: writer lease lost (confirmed by the database); exiting", zap.Error(err))
			}
			arm(g)
			// onLost may block (it normally cancels the root context and returns,
			// but the deadline must hold even when it does not).
			go onLost(err)
		}
	}
}
