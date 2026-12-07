package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (p *trashStore) purgeDBImages(ctx context.Context, owner, project string) (int, error) {
	tx, err := p.connection(ctx).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	query := "SELECT id,project_id,OCTET_LENGTH(bytes),SHA2(bytes,256),created_at FROM action_images WHERE owner=?"
	args := []any{owner}
	if project != "" {
		query += " AND project_id=?"
		args = append(args, project)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY id LIMIT 100 FOR UPDATE", args...)
	if err != nil {
		return 0, err
	}
	var events []storageEvent
	var ids []string
	for rows.Next() {
		var i ActionImage
		var n int64
		var sha string
		i.Owner = owner
		if err = rows.Scan(&i.ID, &i.ProjectID, &n, &sha, &i.CreatedAt); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ev := storageImageEvent(i)
		ev.Bytes, ev.ETag = n, sha
		events = append(events, ev)
		ids = append(ids, i.ID)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	for i, ev := range events {
		if err = recordStorageTx(ctx, tx, ev); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM action_images WHERE owner=? AND id=?", owner, ids[i]); err != nil {
			return 0, err
		}
		var remains bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM action_images WHERE owner=? AND id=?)", owner, ids[i]).Scan(&remains); err != nil {
			return 0, err
		}
		if remains {
			return 0, errors.New("storage_image_delete_not_absent")
		}
		ev.Present = false
		ev.ObservedAt = time.Now()
		if err = recordStorageTx(ctx, tx, ev); err != nil {
			return 0, err
		}
	}
	if len(events) > 0 {
		earliest := events[0].ObservedAt
		for _, ev := range events {
			if ev.ObservedAt.Before(earliest) {
				earliest = ev.ObservedAt
			}
		}
		if err = storageActualDeletedTx(ctx, tx, "kite-action-images-v1", owner, earliest); err != nil {
			return 0, err
		}
	}
	return len(events), tx.Commit()
}

// Owner purge reads at most 100 immutable versions. Preserve metadata-only events
// until platform delivery; actual blob deletion and both events commit atomically.
func (p *trashStore) purgeDBDocs(ctx context.Context, owner string) (int, error) {
	tx, err := p.connection(ctx).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT task_id,path,version,OCTET_LENGTH(content),sha256,created_at FROM agent_task_docs WHERE owner=? ORDER BY task_id,path,version LIMIT 100 FOR UPDATE", owner)
	if err != nil {
		return 0, err
	}
	type item struct {
		d    ActionDocPut
		v    int
		size int64
		sha  string
	}
	var items []item
	for rows.Next() {
		var v item
		v.d.Owner = owner
		if err = rows.Scan(&v.d.TaskID, &v.d.Path, &v.v, &v.size, &v.sha, &v.d.Now); err != nil {
			_ = rows.Close()
			return 0, err
		}
		items = append(items, v)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	for _, v := range items {
		e := storageDocEvent(v.d, v.v)
		e.Bytes, e.ETag = v.size, v.sha
		if err = recordStorageTx(ctx, tx, e); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM agent_task_docs WHERE owner=? AND task_id=? AND path=? AND version=?", owner, v.d.TaskID, v.d.Path, v.v); err != nil {
			return 0, err
		}
		var remains bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_task_docs WHERE owner=? AND task_id=? AND path=? AND version=?)", owner, v.d.TaskID, v.d.Path, v.v).Scan(&remains); err != nil {
			return 0, err
		}
		if remains {
			return 0, errors.New("storage_doc_delete_not_absent")
		}
		e.Present = false
		e.ObservedAt = time.Now()
		if err = recordStorageTx(ctx, tx, e); err != nil {
			return 0, err
		}
	}
	if len(items) > 0 {
		earliest := items[0].d.Now
		for _, item := range items {
			if item.d.Now.Before(earliest) {
				earliest = item.d.Now
			}
		}
		if err = storageActualDeletedTx(ctx, tx, "kite-dossier-v1", owner, earliest); err != nil {
			return 0, err
		}
	}
	return len(items), tx.Commit()
}

func storageActualDeletedTx(ctx context.Context, tx *sql.Tx, registry, owner string, earliestDeleted time.Time) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO storage_actual_deletions(owner_hash,registry_id,source_created_at,created_at) VALUES(?,?,?,UTC_TIMESTAMP(6))", storageHash(owner), registry, earliestDeleted.UTC())
	return err
}
