package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// R1 keeps the bounded, set-based historical mover. It never locks a watermark;
// the tombstone remains the legacy seed until a Put creates that session head.
// Prune moves only finished rows, atomically preserving both replay identities.
// A database advisory lock serializes batches. The caller accounts only actual
// compaction in its shared process budget; new business receipts consume none.
func (r *mysqlTerminalEventInbox) pruneLegacyTombstoneBatch(ctx context.Context, appliedBefore, deadBefore time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	limit = min(limit, terminalInboxPruneBatch)
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := r.pg.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	var eligible int
	err = conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_applied_retention) WHERE status='applied' AND applied_at<? LIMIT 1) OR EXISTS(SELECT 1 FROM terminal_event_inbox FORCE INDEX (idx_terminal_inbox_dead_retention) WHERE status='dead' AND updated_at<? LIMIT 1)`, appliedBefore, deadBefore).Scan(&eligible)
	if err != nil || eligible == 0 {
		return 0, err
	}
	var database string
	if err := conn.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&database); err != nil {
		return 0, err
	}
	key := fmt.Sprintf("p0i:%x", sha256.Sum256([]byte(database)))[:60]
	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, 0)`, key).Scan(&locked); err != nil {
		return 0, err
	}
	if !locked.Valid || locked.Int64 != 1 {
		return 0, nil
	}
	defer func() {
		releaseCtx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_, _ = conn.ExecContext(releaseCtx, `SELECT RELEASE_LOCK(?)`, key)
	}()
	// READ COMMITTED: the candidate rows are locked explicitly FOR UPDATE, so no
	// next-key/gap locks are needed. Under REPEATABLE READ the range scans also
	// locked the first unfinished row past each retention range, which a
	// concurrent claim UPDATE must modify in that index: a lock-order deadlock.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	type identity struct{ machine, delivery string }
	var ids []identity
	for _, candidate := range []struct {
		status, index, column string
		cutoff                time.Time
	}{
		{"applied", "idx_terminal_inbox_applied_retention", "applied_at", appliedBefore},
		{"dead", "idx_terminal_inbox_dead_retention", "updated_at", deadBefore},
	} {
		remaining := limit - len(ids)
		if remaining == 0 {
			break
		}
		query := `SELECT machine_id, delivery_id FROM terminal_event_inbox FORCE INDEX (` + candidate.index + `) WHERE status=? AND ` + candidate.column + `<? ORDER BY ` + candidate.column + ` LIMIT ? FOR UPDATE SKIP LOCKED`
		rows, err := tx.QueryContext(ctx, query, candidate.status, candidate.cutoff, remaining)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var id identity
			if err = rows.Scan(&id.machine, &id.delivery); err != nil {
				rows.Close()
				return 0, err
			}
			ids = append(ids, id)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return 0, err
		}
		if err = rows.Close(); err != nil {
			return 0, err
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	conditions := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids)*2)
	for _, id := range ids {
		conditions = append(conditions, "(machine_id=? AND delivery_id=?)")
		args = append(args, id.machine, id.delivery)
	}
	where := strings.Join(conditions, " OR ")
	res, err := tx.ExecContext(ctx, `INSERT INTO terminal_event_tombstones (machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,payload_sha,status,last_error,moved_at)
		SELECT machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,payload_sha,status,CASE WHEN last_error LIKE 'acknowledged terminal rejection: %' THEN last_error ELSE NULL END,UTC_TIMESTAMP(6)
		FROM terminal_event_inbox WHERE (`+where+`) AND status IN ('applied','dead')`, args...)
	if err != nil {
		return 0, err
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if inserted != int64(len(ids)) {
		return 0, fmt.Errorf("inbox tombstone insert count %d, expected %d", inserted, len(ids))
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM terminal_event_inbox WHERE (`+where+`) AND status IN ('applied','dead')`, args...)
	if err != nil {
		return 0, err
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if deleted != inserted {
		return 0, fmt.Errorf("inbox deletion count %d, expected %d", deleted, inserted)
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}
