package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type terminalInboxSnapshot struct {
	at      time.Time
	pending map[string]bool
}

func (a *App) noteInboxHello(machine string, h wire.Hello, at time.Time) {
	r, ok := a.terminalInbox.(*mysqlTerminalEventInbox)
	if !ok {
		return
	}
	r.snapshotsMu.Lock()
	defer r.snapshotsMu.Unlock()
	// A newer unknown snapshot invalidates the previous proof too.
	delete(r.snapshots, machine)
	if !h.EventOutboxPendingKnown || len(h.EventOutboxPendingSessions) > 512 || !validTerminalOutboxEpoch(h.EventOutboxEpoch) {
		return
	}
	pending := make(map[string]bool, len(h.EventOutboxPendingSessions))
	for _, id := range h.EventOutboxPendingSessions {
		if id == "" || len(id) > 191 {
			return
		}
		pending[id] = true
	}
	if r.snapshots == nil {
		r.snapshots = make(map[string]terminalInboxSnapshot)
	}
	r.snapshots[machine] = terminalInboxSnapshot{at: at.UTC().Truncate(time.Microsecond), pending: pending}
}

func (r *mysqlTerminalEventInbox) pruneWatermarks(ctx context.Context, appliedBefore, deadBefore time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	quota := terminalInboxPruneQuotaIN(r.pg.db)
	if !quota.mu.TryLock() {
		return 0, nil
	}
	defer quota.mu.Unlock()
	now := time.Now()
	if quota.at.IsZero() || now.Sub(quota.at) >= time.Minute {
		quota.at = now
		quota.rows = 0
	}
	limit = min(limit, terminalInboxPrunePerMinute-quota.rows)
	if limit <= 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var legacyMoved int64
	if !r.watermarkOnly.Load() {
		var legacyErr error
		legacyMoved, legacyErr = r.pruneLegacyTombstoneBatch(ctx, appliedBefore, deadBefore, limit)
		quota.rows += int(legacyMoved)
		if legacyErr != nil {
			return legacyMoved, legacyErr
		}
		limit -= int(legacyMoved)
		if limit <= 0 {
			return legacyMoved, nil
		}
	}
	r.snapshotsMu.Lock()
	snapshots := make(map[string]terminalInboxSnapshot, len(r.snapshots))
	for m, s := range r.snapshots {
		snapshots[m] = s
	}
	r.snapshotsMu.Unlock()
	limit = min(limit, terminalInboxPruneBatch)
	conn, err := r.pg.db.Conn(ctx)
	if err != nil {
		return legacyMoved, err
	}
	defer conn.Close()
	var database string
	if err = conn.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&database); err != nil {
		return legacyMoved, err
	}
	key := fmt.Sprintf("p0i:%x", sha256.Sum256([]byte(database)))[:60]
	var locked sql.NullInt64
	if err = conn.QueryRowContext(ctx, `SELECT GET_LOCK(?,0)`, key).Scan(&locked); err != nil {
		return legacyMoved, err
	}
	if !locked.Valid || locked.Int64 != 1 {
		return legacyMoved, nil
	}
	defer func() {
		release, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_, _ = conn.ExecContext(release, `SELECT RELEASE_LOCK(?)`, key)
	}()
	// Probe outside transactions. Candidates are rechecked after locking the watermark.
	type candidate struct {
		machine, session, epoch, delivery string
		cutoff                            time.Time
		report                            bool
		expireBefore                      time.Time
	}
	var candidates []candidate
	var rows *sql.Rows
	var rowErr error
	if r.watermarkOnly.Load() {
		for _, scan := range []struct {
			query  string
			before time.Time
		}{
			{`SELECT machine_id,session_id,outbox_epoch,delivery_id FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_applied_retention) WHERE status='applied' AND applied_at<? ORDER BY applied_at LIMIT ?`, appliedBefore},
			{`SELECT machine_id,session_id,outbox_epoch,delivery_id FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_dead_retention) WHERE status='dead' AND updated_at<? ORDER BY updated_at LIMIT ?`, deadBefore},
		} {
			if len(candidates) >= limit {
				break
			}
			rows, err = conn.QueryContext(ctx, scan.query, scan.before, limit-len(candidates))
			if err != nil {
				return legacyMoved, err
			}
			for rows.Next() {
				var c candidate
				if err = rows.Scan(&c.machine, &c.session, &c.epoch, &c.delivery); err != nil {
					break
				}
				candidates = append(candidates, c)
			}
			rowErr = rows.Err()
			_ = rows.Close()
			if err != nil {
				return legacyMoved, err
			}
			if rowErr != nil {
				return legacyMoved, rowErr
			}
		}
	}
	machines := make([]string, 0, len(snapshots))
	for m := range snapshots {
		machines = append(machines, m)
	}
	sort.Strings(machines)
	for _, machine := range machines {
		if len(candidates) >= limit {
			break
		}
		snap := snapshots[machine]
		// Include sessions with only tombstones or only a watermark, across every epoch.
		excluded := ""
		extra := []any{}
		if len(snap.pending) > 0 {
			keys := make([]string, 0, len(snap.pending))
			for id := range snap.pending {
				keys = append(keys, id)
			}
			sort.Strings(keys)
			excluded = " AND session_id NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + ")"
			for _, id := range keys {
				extra = append(extra, id)
			}
		}
		args := []any{machine, snap.at, snap.at.Add(-24 * time.Hour)}
		args = append(args, extra...)
		args = append(args, machine, snap.at)
		args = append(args, extra...)
		args = append(args, machine, snap.at)
		args = append(args, extra...)
		args = append(args, limit-len(candidates))
		rows, err = conn.QueryContext(ctx, `SELECT session_id,outbox_epoch FROM terminal_inbox_watermarks w WHERE machine_id=? AND updated_at<? AND (session_done=1 OR updated_at<?) AND NOT EXISTS(SELECT 1 FROM terminal_event_inbox i WHERE i.machine_id=w.machine_id AND i.session_id=w.session_id AND i.status IN ('barrier','pending','processing'))`+excluded+` UNION SELECT session_id,outbox_epoch FROM terminal_event_inbox WHERE machine_id=? AND updated_at<? AND status IN ('applied','dead')`+excluded+` UNION SELECT session_id,outbox_epoch FROM terminal_event_tombstones WHERE machine_id=? AND moved_at<?`+excluded+` LIMIT ?`, args...)

		if err != nil {
			return legacyMoved, err
		}
		found := false
		for rows.Next() {
			found = true
			c := candidate{machine: machine, cutoff: snap.at, report: true}
			if err = rows.Scan(&c.session, &c.epoch); err != nil {
				break
			}
			if !snap.pending[c.session] {
				candidates = append(candidates, c)
			}
		}
		rowErr = rows.Err()
		_ = rows.Close()
		if err != nil {
			return legacyMoved, err
		}
		if rowErr != nil {
			return legacyMoved, rowErr
		}
		if !found {
			// A fixed-H proof cannot make a future write eligible. Consume it once its
			// eligible set is empty, preserving a newer hello that raced this scan.
			r.snapshotsMu.Lock()
			if current, ok := r.snapshots[machine]; ok && current.at.Equal(snap.at) {
				delete(r.snapshots, machine)
			}
			r.snapshotsMu.Unlock()
		}
	}
	// SQL filters ended/offline eligibility before LIMIT; live old heads cannot
	// hide eligible sessions behind the first candidate page.
	if len(candidates) < limit {
		at := time.Now().UTC()
		cutoff := at.Add(-90 * 24 * time.Hour)
		eligibility := "session_done=1"
		args := []any{cutoff}
		if r.expiredMachines != nil {
			ids := r.expiredMachines(cutoff)
			if len(ids) > 0 {
				eligibility += " OR machine_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
				for _, id := range ids {
					args = append(args, id)
				}
			}
		}
		args = append(args, limit-len(candidates))
		rows, err = conn.QueryContext(ctx, `SELECT machine_id,session_id,outbox_epoch FROM terminal_inbox_watermarks WHERE updated_at<? AND (`+eligibility+`) ORDER BY updated_at,machine_id,session_id,outbox_epoch LIMIT ?`, args...)
		if err != nil {
			return legacyMoved, err
		}
		for rows.Next() {
			c := candidate{cutoff: at, report: true, expireBefore: cutoff}
			if err = rows.Scan(&c.machine, &c.session, &c.epoch); err != nil {
				break
			}
			candidates = append(candidates, c)
		}
		rowErr = rows.Err()
		_ = rows.Close()
		if err != nil {
			return legacyMoved, err
		}
		if rowErr != nil {
			return legacyMoved, rowErr
		}
	}
	if len(candidates) == 0 {
		return legacyMoved, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		return a.machine+"\x00"+a.session+"\x00"+a.epoch+"\x00"+a.delivery < b.machine+"\x00"+b.session+"\x00"+b.epoch+"\x00"+b.delivery
	})
	deleted := legacyMoved
	reportLimit := limit
	// Each short transaction follows watermark -> inbox -> tombstone order. No
	// candidate scan holds an inbox lock while acquiring a watermark lock.
	for _, c := range candidates {
		if int(deleted-legacyMoved) >= reportLimit {
			break
		}
		n, stepErr := r.pruneWatermarkCandidate(ctx, conn, c.machine, c.session, c.epoch, c.delivery, c.cutoff, c.report, appliedBefore, deadBefore, reportLimit-int(deleted-legacyMoved), c.expireBefore)
		deleted += n
		quota.rows += int(n) // Account each committed candidate, including partial rounds.
		if stepErr != nil {
			return deleted, stepErr
		}
	}
	return deleted, nil
}

func (r *mysqlTerminalEventInbox) pruneWatermarkCandidate(ctx context.Context, conn *sql.Conn, machine, session, epoch, delivery string, h time.Time, report bool, appliedBefore, deadBefore time.Time, limit int, expireBefore ...time.Time) (int64, error) {
	unlock := terminalWatermarkLock(machine, session)
	defer unlock()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	w, err := scanTerminalWatermark(tx.QueryRowContext(ctx, `SELECT `+terminalWatermarkColumns+` FROM terminal_inbox_watermarks WHERE machine_id=? AND session_id=? AND outbox_epoch=? FOR UPDATE`, machine, session, epoch))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	exists := err == nil
	if exists && len(expireBefore) > 0 && !expireBefore[0].IsZero() && !w.updated.Before(expireBefore[0]) {
		return 0, nil
	}
	if report && exists && !w.updated.Before(h) {
		return 0, nil
	}
	if !report && !exists {
		// Seed before compacting any old head, so a concurrent new Put cannot miss it.
		w, _, err = r.lockWatermark(ctx, tx, TerminalInboxEvent{MachineID: machine, SessionID: session, OutboxEpoch: epoch, UpdatedAt: time.Now().UTC()})
		if err != nil {
			return 0, err
		}
	}
	where := `machine_id=? AND session_id=? AND outbox_epoch=? AND status IN ('applied','dead')`
	args := []any{machine, session, epoch}
	if report {
		where += ` AND updated_at<? AND ((status='applied' AND applied_at<?) OR (status='dead' AND updated_at<?))`
		args = append(args, h, appliedBefore, deadBefore)
	} else {
		where += ` AND delivery_id=? AND ((status='applied' AND applied_at<?) OR (status='dead' AND updated_at<?))`
		args = append(args, delivery, appliedBefore, deadBefore)
	}
	rows, err := tx.QueryContext(ctx, `SELECT delivery_id,session_seq,type,payload_sha,status,COALESCE(last_error,'') FROM terminal_event_inbox WHERE `+where+` LIMIT ? FOR UPDATE SKIP LOCKED`, append(args, limit)...)
	if err != nil {
		return 0, err
	}
	type finished struct {
		e      TerminalInboxEvent
		reason string
	}
	var events []finished
	for rows.Next() {
		f := finished{e: TerminalInboxEvent{MachineID: machine, SessionID: session, OutboxEpoch: epoch}}
		if err = rows.Scan(&f.e.DeliveryID, &f.e.SessionSeq, &f.e.Type, &f.e.PayloadSHA, &f.e.Status, &f.reason); err != nil {
			break
		}
		events = append(events, f)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	if rowErr != nil {
		return 0, rowErr
	}
	for _, f := range events {
		if !report && !r.watermarkOnly.Load() {
			if err = r.writeTerminalTombstone(ctx, tx, f.e, f.reason, time.Now().UTC()); err != nil {
				return 0, err
			}
		}
	}
	var deleted int64
	for _, f := range events {
		res, delErr := tx.ExecContext(ctx, `DELETE FROM terminal_event_inbox WHERE machine_id=? AND delivery_id=? AND status IN ('applied','dead')`, machine, f.e.DeliveryID)
		if delErr != nil {
			return 0, delErr
		}
		n, delErr := res.RowsAffected()
		if delErr != nil {
			return 0, delErr
		}
		deleted += n
	}
	if report {
		res, delErr := tx.ExecContext(ctx, `DELETE FROM terminal_event_tombstones WHERE machine_id=? AND session_id=? AND outbox_epoch=? AND moved_at<? LIMIT ?`, machine, session, epoch, h, limit-int(deleted))
		if delErr != nil {
			return 0, delErr
		}
		n, delErr := res.RowsAffected()
		if delErr != nil {
			return 0, delErr
		}
		deleted += n
		// Never remove an anchor while any work in its session is still active.
		if exists && int(deleted) < limit && (w.done || w.updated.Before(h.Add(-24*time.Hour))) {
			res, delErr = tx.ExecContext(ctx, `DELETE FROM terminal_inbox_watermarks WHERE machine_id=? AND session_id=? AND outbox_epoch=? AND updated_at<? AND NOT EXISTS(SELECT 1 FROM terminal_event_inbox WHERE machine_id=? AND session_id=?)`, machine, session, epoch, h, machine, session)
			if delErr != nil {
				return 0, delErr
			}
			n, delErr = res.RowsAffected()
			if delErr != nil {
				return 0, delErr
			}
			deleted += n
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}
