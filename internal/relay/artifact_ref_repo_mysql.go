package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/kit/sqlx"
)

// ArtifactRepo 的 MySQL 实现，与内存版逐条同语义。

const artifactRefCols = `id, owner, project_id, work_order_id, attempt, kind, sha256, size_bytes,
	mime, producer, run_id, storage_ref, created_at`

func scanArtifactRef(row interface{ Scan(...any) error }) (ArtifactRef, error) {
	var ref ArtifactRef
	if err := row.Scan(
		&ref.ID, &ref.Owner, &ref.ProjectID, &ref.WorkOrderID, &ref.Attempt, &ref.Kind, &ref.SHA256,
		&ref.SizeBytes, &ref.MIME, &ref.Producer, &ref.RunID,
		&ref.StorageRef, &ref.CreatedAt,
	); err != nil {
		return ArtifactRef{}, err
	}
	ref.CreatedAt = ref.CreatedAt.UTC()
	if !validArtifactRef(ref) {
		return ArtifactRef{}, errArtifactInvalid
	}
	return ref, nil
}

func (r *mysqlLifecycleRepo) PutArtifactRef(
	ctx context.Context,
	ref ArtifactRef,
) (ArtifactRef, bool, error) {
	normalizeArtifactRef(&ref)
	if ref.ID == "" {
		ref.ID = "art_" + uuid.NewString()
	}
	if ref.CreatedAt.IsZero() {
		ref.CreatedAt = time.Now().UTC()
	}
	if !validArtifactRef(ref) {
		return ArtifactRef{}, false, errArtifactInvalid
	}
	ref.CreatedAt = sqlx.CanonicalTime(ref.CreatedAt)
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ArtifactRef{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Project-bound byte references serialize with its deletion claim.
	deleting, err := storageArtifactProjectTx(ctx, tx, ref)
	if err != nil {
		return ArtifactRef{}, false, err
	}
	if deleting {
		if err = tx.Commit(); err != nil {
			return ArtifactRef{}, false, err
		}
		return ArtifactRef{}, false, errActionRuntimeNotFound
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO artifact_refs (`+artifactRefCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		// 不走 lifecycleNullable：空串必须原样落库并参与去重唯一键（见 0065 里那条注释）。
		ref.ID, ref.Owner, ref.ProjectID, ref.WorkOrderID,
		ref.Attempt, ref.Kind, ref.SHA256, ref.SizeBytes, ref.MIME, ref.Producer,
		ref.RunID, ref.StorageRef, ref.CreatedAt)
	if err != nil {
		_ = tx.Rollback()
		if !actionRuntimeDuplicate(err) {
			return ArtifactRef{}, false, err
		}
		// 同一份东西交两次不该变成两份。
		row := r.pg.db.QueryRowContext(ctx,
			`SELECT `+artifactRefCols+` FROM artifact_refs
			 WHERE owner = ? AND work_order_id = ? AND attempt = ? AND sha256 = ?`,
			ref.Owner, ref.WorkOrderID, ref.Attempt, ref.SHA256)
		existing, scanErr := scanArtifactRef(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ArtifactRef{}, false, errArtifactConflict
		}
		if scanErr != nil {
			return ArtifactRef{}, false, scanErr
		}
		return existing, false, nil
	}
	if err = tx.Commit(); err != nil {
		return ArtifactRef{}, false, err
	}
	return ref, true, nil
}

func (r *mysqlLifecycleRepo) GetArtifactRef(
	ctx context.Context,
	owner, id string,
) (ArtifactRef, bool, error) {
	row := r.pg.db.QueryRowContext(ctx,
		`SELECT `+artifactRefCols+` FROM artifact_refs WHERE id = ? AND owner = ?`,
		strings.TrimSpace(id), strings.TrimSpace(owner))
	ref, err := scanArtifactRef(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactRef{}, false, nil
	}
	if err != nil {
		return ArtifactRef{}, false, err
	}
	return ref, true, nil
}

func (r *mysqlLifecycleRepo) ListArtifactRefs(
	ctx context.Context,
	owner, workOrderID string,
	attempt uint32,
) ([]ArtifactRef, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+artifactRefCols+` FROM artifact_refs
		 WHERE owner = ? AND work_order_id = ? AND attempt = ? ORDER BY created_at, id`,
		strings.TrimSpace(owner), strings.TrimSpace(workOrderID), attempt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtifactRef, 0, 8)
	for rows.Next() {
		ref, err := scanArtifactRef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func (r *mysqlLifecycleRepo) ListArtifactRefsBatch(
	ctx context.Context,
	owner string,
	keys []ArtifactBatchKey,
) (map[string][]ArtifactRef, error) {
	out := make(map[string][]ArtifactRef, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	orderIDs := make([]string, 0, len(keys))
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		orderIDs = append(orderIDs, key.WorkOrderID)
		wanted[actionReportIndex(key.WorkOrderID, key.Attempt)] = struct{}{}
	}
	args := make([]any, 0, len(orderIDs)+1)
	args = append(args, strings.TrimSpace(owner))
	for _, id := range orderIDs {
		args = append(args, id)
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+artifactRefCols+` FROM artifact_refs
		 WHERE owner = ? AND work_order_id IN (`+actionSQLPlaceholders(len(orderIDs))+`)
		 ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		ref, scanErr := scanArtifactRef(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		index := actionReportIndex(ref.WorkOrderID, ref.Attempt)
		if _, ok := wanted[index]; ok {
			out[index] = append(out[index], ref)
		}
	}
	return out, rows.Err()
}

func actionSQLPlaceholders(count int) string {
	if count <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}
