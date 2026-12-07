package relay

import (
	"context"
	"database/sql"
)

// The caller holds the owner file lock and the selected row lock. Keep these
// locks through reference lookup, physical deletion, and source-row retirement,
// so two tickets cannot both observe the other purging row and leak the object.
func (p *trashStore) purgeArchiveItemTx(ctx context.Context, tx *sql.Tx, owner, ticket string, item storageFileItem) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,machine_id,session_id,key_jsonl,key_md,key_meta
 FROM session_archives WHERE account_id=? AND id<>? AND status<>'deleted' AND state<>'purged'
 ORDER BY id FOR UPDATE`, owner, item.ID)
	if err != nil {
		return err
	}
	referenced := map[string]bool{}
	for rows.Next() {
		var row SessionArchive
		row.AccountID = owner
		if err = rows.Scan(&row.ID, &row.MachineID, &row.SessionID, &row.KeyJSONL, &row.KeyMD, &row.KeyMeta); err != nil {
			break
		}
		for _, key := range []string{row.KeyJSONL, row.KeyMD, row.KeyMeta, recordKeyOf(row)} {
			referenced[key] = true
		}
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	var keys []string
	for _, key := range item.Keys {
		if referenced[key] {
			continue
		}
		// Durable byte-removal claims must precede DELETE, even if the source
		// transaction rolls back. Use a separate connection: the ticket may
		// already pin a connection with the source transaction active on it.
		if _, err = p.db.ExecContext(ctx, "INSERT IGNORE INTO storage_purge_objects(object_hash,owner,project_id,object_key,next_at) VALUES(?,?,?,?,'9999-01-01')", storagePurgeHash(owner, key), owner, "ticket:"+ticket, key); err != nil {
			return err
		}
		keys = append(keys, key)
	}
	// purgeObject owns its independent object lock / inventory transaction.
	// It must not reuse the connection carrying our archive reference locks.
	objectCtx := context.WithValue(ctx, storageConnectionKey{}, struct{}{})
	for _, key := range keys {
		var expected []storageHead
		for _, o := range item.Objects {
			if o.ID == storageHash(storageObject{Bucket: p.bucket, Key: key}) {
				expected = append(expected, storageHead{Bytes: o.Bytes, ETag: o.ETag, Present: true})
			}
		}
		if err = p.deleteClaimedObject(objectCtx, storagePurgeHash(owner, key), key, expected...); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM session_record_text WHERE owner=? AND archive_id=?", owner, item.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE session_archives SET state='purged',status='deleted',deleted_at=UTC_TIMESTAMP(6) WHERE account_id=? AND id=? AND state='purging'", owner, item.ID); err != nil {
		return err
	}
	if err = p.fileAudit(ctx, tx, owner, owner, "purge", storageItemKey(item), "purged"); err != nil {
		return err
	}
	return tx.Commit()
}
