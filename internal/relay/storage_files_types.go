package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

const storageFileMaxBytes = ext.StorageFileMaxBytes
const decisionKindStorage = "storage_cleanup"

func storageErr(code string, fields ...map[string]any) error {
	return ext.NewStorageFileError(code, fields...)
}
func storageFileCode(err error) string {
	var e *storageFileError
	if errors.As(err, &e) {
		return e.Code
	}
	return "storage_usage_unavailable"
}
func storageNewID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.NewString(), "-", "")
}

type storageSelection = ext.StorageSelection
type storageFileRef = ext.StorageFileRef
type storageObjectPreview = ext.StorageObjectPreview
type storageFileItem = ext.StorageFileItem
type storageCleanupJob = ext.StorageCleanupJob

type storageCleanup = ext.StorageCleanup
type storageCleanupResult = ext.StorageCleanupResult
type storageCleanupRetry = ext.StorageCleanupRetry

type storageFileActorKey struct{}

func (p *trashStore) fileAudit(ctx context.Context, tx *sql.Tx, owner, actor, op, target, result string) error {
	if actual, ok := ctx.Value(storageFileActorKey{}).(string); ok && actual != "" {
		actor = actual
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO storage_file_audit(owner,actor,operation,target,result,created_at) VALUES(?,?,?,?,?,UTC_TIMESTAMP(6))", owner, actor, op, target, result)
	return err
}

// One per-owner lock serializes namespace edits, preview validation, confirmation and restore.
// It never participates in system byte writes, which retain their existing independent locks.
func storageFileLock(ctx context.Context, tx *sql.Tx, owner string) error {
	_, err := tx.ExecContext(ctx, "INSERT IGNORE INTO storage_file_keys(owner,op,idem_key,args_sha,result,created_at) VALUES(?,'lock','','',JSON_OBJECT(),UTC_TIMESTAMP(6))", owner)
	if err != nil {
		return err
	}
	var ignored string
	return tx.QueryRowContext(ctx, "SELECT args_sha FROM storage_file_keys WHERE owner=? AND op='lock' AND idem_key='' FOR UPDATE", owner).Scan(&ignored)
}
func storageKeyReplay(ctx context.Context, tx *sql.Tx, owner, op, key string, args any, out any) (bool, error) {
	if !ids.ValidIdemKey(key) {
		return false, storageErr("storage_invalid_request")
	}
	var hash string
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT args_sha,result FROM storage_file_keys WHERE owner=? AND op=? AND idem_key=?", owner, op, key).Scan(&hash, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if hash != storageHash(args) {
		return false, storageErr("storage_idempotency_conflict")
	}
	return true, json.Unmarshal(raw, out)
}
func storageKeySave(ctx context.Context, tx *sql.Tx, owner, op, key string, args, out any) error {
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO storage_file_keys(owner,op,idem_key,args_sha,result,created_at) VALUES(?,?,?,?,?,UTC_TIMESTAMP(6))", owner, op, key, storageHash(args), b)
	return err
}
func (a *App) storageReady() error {
	if a.storage == nil || a.storage.db == nil {
		return storageErr("storage_usage_unavailable")
	}
	return nil
}

// Job aggregates durable per-item execution results, never the preview total.
func storageCleanupJobOf(_ context.Context, _ queryRower, t storageCleanup) (*storageCleanupJob, error) {
	if t.ConfirmedAt == nil {
		return nil, nil
	}
	job := &storageCleanupJob{ID: t.ID, Failed: len(t.Items), State: "executing"}
	switch t.State {
	case "done":
		job.State = "done"
	case "partially_failed":
		job.State = "partially_failed"
	case "failed":
		job.State = "failed"
	}
	results := map[string]storageCleanupResult{}
	for _, r := range t.Results {
		results[storageResultKey(r)] = r
	}
	for _, item := range t.Items {
		r := results[storageItemKey(item)]
		done := r.State == "trashed" || r.State == "purged"
		if done {
			job.Count++
			job.Failed--
		}
		if t.Mode == "purge" {
			job.FreedBytes += r.FreedBytes
		}
	}
	return job, nil
}
