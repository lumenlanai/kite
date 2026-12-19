package relay

import (
	"context"
	"database/sql"
	"slices"
)

// The caller holds the owner file lock and the selected row lock. Reference
// lookup and source-row retirement happen in one pass under these locks, so two
// tickets cannot both observe the other purging row and leak the object. No
// object is touched under the locks: keys still to delete are claimed, the pass
// commits its purging state and returns them for deletion outside, and a later
// pass that finds none left retires the row. crossRefs reports other accounts'
// rows for the same session, which keep its stream.
func (p *trashStore) purgeArchiveItemTx(ctx context.Context, tx *sql.Tx, owner, ticket string, item storageFileItem, deleted map[string]bool, crossRefs bool) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,machine_id,session_id,key_jsonl,key_md,key_meta
 FROM session_archives WHERE account_id=? AND id<>? AND status<>'deleted' AND state<>'purged'
 ORDER BY id FOR UPDATE`, owner, item.ID)
	if err != nil {
		return nil, err
	}
	referenced := map[string]bool{}
	sharedSession := crossRefs
	for rows.Next() {
		var row SessionArchive
		row.AccountID = owner
		if err = rows.Scan(&row.ID, &row.MachineID, &row.SessionID, &row.KeyJSONL, &row.KeyMD, &row.KeyMeta); err != nil {
			break
		}
		for _, key := range []string{row.KeyJSONL, row.KeyMD, row.KeyMeta, recordKeyOf(row)} {
			referenced[key] = true
		}
		sharedSession = sharedSession || row.SessionID == item.Path
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	var machine string
	if err = tx.QueryRowContext(ctx, `SELECT machine_id FROM session_archives WHERE account_id=? AND id=?`, owner, item.ID).Scan(&machine); err != nil {
		return nil, err
	}
	stream, match, err := archiveStreamTx(ctx, tx, item.Path, machine, " FOR UPDATE")
	if err != nil {
		return nil, err
	}
	if match == streamMismatch {
		// A stream on another lineage is never deleted, and the item is not reported purged.
		return nil, storageErr("storage_archive_unverified")
	}
	purgeStream := stream.ID != "" && !sharedSession
	if stream.ID != "" {
		running, err := convArchiveSessionRunning(ctx, tx, stream.ID)
		if err != nil {
			return nil, err
		}
		purgeStream = purgeStream && !running
		objects, err := convSessionObjectKeys(ctx, tx, stream, true)
		if err != nil {
			return nil, err
		}
		for _, key := range objects {
			if purgeStream && !slices.Contains(item.Keys, key) {
				return nil, storageErr("storage_preview_stale")
			}
			if !purgeStream {
				referenced[key] = true
			}
		}
	}
	var keys []string
	for _, key := range item.Keys {
		if referenced[key] || deleted[key] {
			continue
		}
		// Durable byte-removal claims must precede DELETE, even if the source
		// transaction rolls back. Use a separate connection: the ticket may
		// already pin a connection with the source transaction active on it.
		if _, err = p.db.ExecContext(ctx, "INSERT IGNORE INTO storage_purge_objects(object_hash,owner,project_id,object_key,next_at) VALUES(?,?,?,?,'9999-01-01')", storagePurgeHash(owner, key), owner, "ticket:"+ticket, key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if len(keys) > 0 {
		// The purging state persists with the claims; the objects go after the locks.
		return keys, tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM session_record_text WHERE owner=? AND archive_id=?", owner, item.ID); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE session_archives SET state='purged',status='deleted',deleted_at=UTC_TIMESTAMP(6) WHERE account_id=? AND id=? AND state='purging'", owner, item.ID); err != nil {
		return nil, err
	}
	if purgeStream {
		if err := purgeConvStreamTx(ctx, tx, stream.ID); err != nil {
			return nil, err
		}
	}
	if err = p.fileAudit(ctx, tx, owner, owner, "purge", storageItemKey(item), "purged"); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// deleteArchiveObjects deletes claimed archive objects with no row lock held.
// purgeObject owns its independent object lock / inventory transaction.
func (p *trashStore) deleteArchiveObjects(ctx context.Context, owner string, item storageFileItem, keys []string) error {
	objectCtx := context.WithValue(ctx, storageConnectionKey{}, struct{}{})
	for _, key := range keys {
		var expected []storageHead
		for _, o := range item.Objects {
			if o.ID == storageHash(storageObject{Bucket: p.bucket, Key: key}) {
				expected = append(expected, storageHead{Bytes: o.Bytes, ETag: o.ETag, Present: true})
			}
		}
		if err := p.deleteClaimedObject(objectCtx, storagePurgeHash(owner, key), key, expected...); err != nil {
			return err
		}
	}
	return nil
}
