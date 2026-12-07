package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func storageArtifactProjectTx(ctx context.Context, tx *sql.Tx, ref ArtifactRef) (bool, error) {
	if ref.ProjectID == "" {
		return false, nil
	}
	var deleting bool
	err := tx.QueryRowContext(ctx, "SELECT storage_deleting FROM action_projects WHERE owner=? AND id=? FOR UPDATE", ref.Owner, ref.ProjectID).Scan(&deleting)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var claimed bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM storage_purge_jobs WHERE owner=? AND project_id=?)", ref.Owner, ref.ProjectID).Scan(&claimed); err != nil {
		return false, err
	}
	if !deleting && !claimed {
		return false, nil
	}
	if strings.HasPrefix(ref.StorageRef, "archive://") {
		key := strings.TrimPrefix(ref.StorageRef, "archive://")
		ev, e := storageEventForKey("", key)
		if e != nil {
			return true, e
		}
		if ev.AccountID != ref.Owner {
			return true, errors.New("storage_purge_owner_denied")
		}
		_, err = tx.ExecContext(ctx, "INSERT IGNORE INTO storage_project_object_refs(owner,project_id,object_hash,object_key) VALUES(?,?,?,?)", ref.Owner, ref.ProjectID, storageHash(key), key)
	}
	return true, err
}

// Pre-publication compensation may remove an empty task only. Materialized tasks
// keep their ownership index; account purge uses the separate byte-removal workflow.
func storageTaskHasBytesTx(ctx context.Context, tx *sql.Tx, owner, id string) (bool, error) {
	actual, err := lockedTaskOwnerCA2(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if actual != owner {
		return false, nil
	}
	var exists bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_task_docs WHERE owner=? AND task_id=?)", owner, id).Scan(&exists)
	return exists, err
}
