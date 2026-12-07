package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/lib/archivestore"
)

type storageEvent = ext.StorageEvent

func storageEventForKey(bucket, key string) (storageEvent, error) {
	p := strings.SplitN(key, "/", 5)
	if len(p) != 5 || p[0] != "kite" || p[1] != "u" || p[2] == "" || p[4] == "" {
		return storageEvent{}, errors.New("storage_invalid_key")
	}
	id := map[string]string{"view-shots": "kite-view-shots-v1", "custom": "kite-custom-v1", "dsh-workspace": "kite-dsh-workspace-v1", "sessions": "kite-sessions-v1", "action-results": "kite-action-results-v1", "artifacts": "kite-artifacts-v1", "dossier": "kite-dossier-v1", "action-images": "kite-action-images-v1", "filexfer": "kite-filexfer-v1", "session-files": "kite-session-files-v1"}[p[3]]
	if id == "" {
		return storageEvent{}, errors.New("storage_unregistered_key")
	}
	return storageEvent{AccountID: p[2], RegistryID: id, Object: storageObject{Bucket: bucket, Key: key}, Present: true}, nil
}

func storageDocEvent(p ActionDocPut, version int) storageEvent {
	pathHash := sha256.Sum256([]byte(p.Path))
	ph := hex.EncodeToString(pathHash[:16])
	key := archivestore.UserKey(archiveUserID(p.Owner), "dossier", p.TaskID, ph, strconv.Itoa(version))
	e, _ := storageEventForKey("kite-db", key)
	e.Bytes = int64(len(p.Content))
	e.ETag = digest.Bytes(p.Content)
	e.ResourceRef = "action:" + p.TaskID + ":doc:" + ph + ":" + strconv.Itoa(version)
	e.ObservedAt = p.Now
	return e
}

func storageImageEvent(i ActionImage) storageEvent {
	key := archivestore.UserKey(archiveUserID(i.Owner), "action-images", i.ID)
	e, _ := storageEventForKey("kite-db", key)
	e.Bytes = int64(len(i.Bytes))
	e.ETag = digest.Bytes(i.Bytes)
	e.ResourceRef = "action:" + i.ProjectID + ":image:" + i.ID
	e.ObservedAt = i.CreatedAt
	return e
}

// Stream lock serializes object changes, stream watermark and both journal writes.
// Platform availability is never consulted by a product write transaction.
func recordStorageTx(ctx context.Context, tx *sql.Tx, e storageEvent) error {
	if e.AccountID == "" || e.RegistryID == "" || e.Bytes < 0 || len(e.ResourceRef) > 256 {
		return errors.New("storage_invalid_event")
	}
	if !e.Present {
		e.Bytes = 0
		e.ETag = ""
	}
	if err := ensureStorageAccountTx(ctx, tx, e.AccountID); err != nil {
		return err
	}
	hash := storageHash(e.Object)
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage_streams(owner,registry_id,seq) VALUES(?,?,0) ON DUPLICATE KEY UPDATE seq=seq`, e.AccountID, e.RegistryID); err != nil {
		return err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM storage_streams WHERE owner=? AND registry_id=? FOR UPDATE`, e.AccountID, e.RegistryID).Scan(&seq); err != nil {
		return err
	}
	var old storageEvent
	var oldOwner, oldRegistry, oldBucket, oldKey, oldVersion string
	err := tx.QueryRowContext(ctx, `SELECT owner,registry_id,bucket,object_key,version_id,revision,present,size_bytes,etag,resource_ref,observed_at FROM storage_inventory WHERE object_hash=?`, hash).Scan(&oldOwner, &oldRegistry, &oldBucket, &oldKey, &oldVersion, &old.Revision, &old.Present, &old.Bytes, &old.ETag, &old.ResourceRef, &old.ObservedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if oldOwner != e.AccountID || oldRegistry != e.RegistryID || oldBucket != e.Object.Bucket || oldKey != e.Object.Key || oldVersion != e.Object.VersionID {
			return errors.New("storage_object_conflict")
		}
		if old.Present == e.Present && old.Bytes == e.Bytes && old.ETag == e.ETag && old.ResourceRef == e.ResourceRef {
			return nil
		}
		if !old.Present && e.Present {
			return errors.New("storage_object_tombstoned")
		}
	} else if !e.Present {
		return nil
	}
	e.Revision = old.Revision + 1
	e.ID = storageEventID(e)
	e.ObservedAt = e.ObservedAt.UTC().Truncate(time.Microsecond)
	if e.ObservedAt.IsZero() {
		e.ObservedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	seq++
	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO storage_inventory(object_hash,owner,registry_id,bucket,object_key,version_id,revision,present,size_bytes,etag,resource_ref,observed_at,seq) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE revision=VALUES(revision),present=VALUES(present),size_bytes=VALUES(size_bytes),etag=VALUES(etag),resource_ref=VALUES(resource_ref),observed_at=VALUES(observed_at),seq=VALUES(seq)`, hash, e.AccountID, e.RegistryID, e.Object.Bucket, e.Object.Key, e.Object.VersionID, e.Revision, e.Present, e.Bytes, e.ETag, e.ResourceRef, e.ObservedAt, seq)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE storage_streams SET seq=? WHERE owner=? AND registry_id=?`, seq, e.AccountID, e.RegistryID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO storage_inventory_history(object_hash,revision,owner,registry_id,seq,observed_at,payload,repair_checked) VALUES(?,?,?,?,?,?,?,1)`, hash, e.Revision, e.AccountID, e.RegistryID, seq, e.ObservedAt, payload); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO storage_outbox(event_id,object_hash,revision,owner,registry_id,seq,payload,next_at) VALUES(?,?,?,?,?,?,?,?)`, e.ID, hash, e.Revision, e.AccountID, e.RegistryID, seq, payload, e.ObservedAt)
	return err
}

func storageEventID(e storageEvent) string {
	h := sha256.Sum256([]byte(strings.Join([]string{e.RegistryID, e.Object.Bucket, e.Object.Key, e.Object.VersionID, strconv.FormatInt(e.Revision, 10)}, "|")))
	return "e" + hex.EncodeToString(h[:])[:31]
}

// New accounts have no pre-activation objects. Existing accounts cannot bypass import.
func ensureStorageAccountTx(ctx context.Context, tx *sql.Tx, owner string) error {
	_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO storage_import_progress(owner,source,cursor_value,updated_at)
 SELECT ?,'complete','',UTC_TIMESTAMP(6) FROM DUAL WHERE NOT EXISTS(SELECT 1 FROM storage_import_progress WHERE owner=? AND source='required')`, owner, owner)
	return err
}
