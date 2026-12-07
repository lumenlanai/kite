package relay

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
)

const storageCleanupMaxAttempts = ext.StorageCleanupMaxAttempts

var storageRetryNever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// Attempts include the initial failed call. Delays are 10,20,40,80,160,300,300s.
func storageCleanupRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt >= 6 {
		return 5 * time.Minute
	}
	return (10 * time.Second) << uint(attempt-1)
}
func storageResultKey(r storageCleanupResult) string {
	return storageItemKey(storageFileItem{Kind: r.Kind, ID: r.ID, Path: r.Path, Version: r.Version})
}
func storageFailResult(r *storageCleanupResult, now time.Time, err error) {
	r.State = "failed"
	var domain *storageFileError
	r.Error = "storage_delete_failed"
	if errors.As(err, &domain) {
		r.Error = domain.Code
	}
	r.Exhausted = r.Attempts >= storageCleanupMaxAttempts
	r.NextAttemptAt = nil
	if !r.Exhausted {
		next := now.Add(storageCleanupRetryDelay(r.Attempts))
		r.NextAttemptAt = &next
	}
}
func storageResultState(results []storageCleanupResult) string {
	complete, failed := 0, 0
	for _, r := range results {
		if r.State == "purged" || r.State == "trashed" {
			complete++
		}
		if r.State == "failed" {
			failed++
		}
	}
	if complete == len(results) {
		return "done"
	}
	if failed == len(results) {
		return "failed"
	}
	if failed > 0 {
		return "partially_failed"
	}
	return "executing"
}
func (p *trashStore) storageSaveResults(ctx context.Context, t storageCleanup, results []storageCleanupResult, now time.Time) error {
	state := storageResultState(results)
	next := storageRetryNever
	for _, r := range results {
		if r.State == "purged" || r.State == "trashed" || r.Exhausted {
			continue
		}
		due := now
		if r.NextAttemptAt != nil {
			due = *r.NextAttemptAt
		}
		if due.Before(next) {
			next = due
		}
	}
	raw, err := json.Marshal(results)
	if err != nil {
		return err
	}
	tx, err := p.connection(ctx).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var prior string
	if err = tx.QueryRowContext(ctx, "SELECT state FROM storage_cleanup_tickets WHERE owner=? AND id=? FOR UPDATE", t.Owner, t.ID).Scan(&prior); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state=?,job=?,updated_at=? WHERE owner=? AND id=? AND confirmed_by=?", state, raw, next.UTC(), t.Owner, t.ID, t.Owner); err != nil {
		return err
	}
	if state != prior {
		if err = p.fileAudit(ctx, tx, t.Owner, "system", "cleanup_state", t.ID, state); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Use the maintenance connection when already inside a round: borrowing another
// one would deadlock a one-connection pool. The lock serializes project/file drivers.
func (p *trashStore) storageTicketLock(ctx context.Context, owner, id string, fn func(context.Context) error) error {
	name := "cleanup_" + storageHash([]string{owner, id})[:40]
	conn, ok := ctx.Value(storageConnectionKey{}).(*sql.Conn)
	if !ok {
		_, err := p.maintenanceLock(ctx, name, fn)
		return err
	}
	var acquired int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", "ksm_"+name).Scan(&acquired); err != nil {
		return err
	}
	if acquired != 1 {
		return nil
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := conn.ExecContext(c, "DO RELEASE_LOCK(?)", "ksm_"+name); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn(ctx)
}
