package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
)

// 文档应用 outbox 的 MySQL 实现。与内存版逐条同语义。

const ssotSyncCols = `seq, id, owner, project_id, work_order_id, event_id, event_type, document_id,
	expected_version, payload_json, state, attempt, available_at, receipt_version, last_error,
	revision, created_at, updated_at`

func scanSSOTSync(row interface{ Scan(...any) error }) (writebackObligation, error) {
	var item writebackObligation
	var projectID, workOrderID sql.NullString
	var receiptVersion sql.NullInt64
	var payloadJSON []byte
	if err := row.Scan(
		&item.Seq, &item.ID, &item.Owner, &projectID, &workOrderID, &item.EventID,
		&item.EventType, &item.DocumentID, &item.ExpectedVersion, &payloadJSON, &item.State,
		&item.Attempt, &item.AvailableAt, &receiptVersion, &item.LastError,
		&item.Revision, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return writebackObligation{}, err
	}
	item.ProjectID = projectID.String
	item.WorkOrderID = workOrderID.String
	if receiptVersion.Valid && receiptVersion.Int64 > 0 {
		item.ReceiptVersion = uint64(receiptVersion.Int64)
	}
	item.AvailableAt = item.AvailableAt.UTC()
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	if err := json.Unmarshal(payloadJSON, &item.Payload); err != nil {
		return writebackObligation{}, fmt.Errorf("decode deerlight sync payload: %w", err)
	}
	if item.Revision == 0 || !validSSOTSyncObligation(item) {
		return writebackObligation{}, errSSOTSyncInvalid
	}
	return item, nil
}

func (r *mysqlLifecycleRepo) EnqueueSSOTSync(
	ctx context.Context,
	item writebackObligation,
) (writebackObligation, bool, error) {
	normalizeSSOTSyncObligation(&item)
	if item.State == "" {
		item.State = SSOTSyncPending
	}
	now := time.Now().UTC()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	}
	if item.UpdatedAt.IsZero() {
		item.UpdatedAt = item.CreatedAt
	}
	if item.AvailableAt.IsZero() {
		item.AvailableAt = item.CreatedAt
	}
	item.Revision = 1
	if item.State != SSOTSyncPending || !validSSOTSyncObligation(item) {
		return writebackObligation{}, false, errSSOTSyncInvalid
	}
	payloadJSON, err := json.Marshal(item.Payload)
	if err != nil {
		return writebackObligation{}, false, err
	}
	item.CreatedAt = sqlx.CanonicalTime(item.CreatedAt)
	item.UpdatedAt = sqlx.CanonicalTime(item.UpdatedAt)
	item.AvailableAt = sqlx.CanonicalTime(item.AvailableAt)

	result, err := r.pg.db.ExecContext(ctx,
		`INSERT INTO deerlight_sync_obligations (id, owner, project_id, work_order_id, event_id,
		 event_type, document_id, expected_version, payload_json, state, attempt, available_at,
		 receipt_version, last_error, revision, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		item.ID, item.Owner, lifecycleNullable(item.ProjectID), lifecycleNullable(item.WorkOrderID),
		item.EventID, item.EventType, item.DocumentID, item.ExpectedVersion, payloadJSON,
		item.State, item.Attempt, item.AvailableAt, nil, item.LastError,
		item.Revision, item.CreatedAt, item.UpdatedAt)
	if err != nil {
		if !actionRuntimeDuplicate(err) {
			return writebackObligation{}, false, err
		}
		// 同一件正式事实不会因为重复投递而在文档应用里长出第二个版本。
		row := r.pg.db.QueryRowContext(ctx,
			`SELECT `+ssotSyncCols+` FROM deerlight_sync_obligations WHERE owner = ? AND event_id = ?`,
			item.Owner, item.EventID)
		existing, scanErr := scanSSOTSync(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return writebackObligation{}, false, errSSOTSyncConflict
		}
		if scanErr != nil {
			return writebackObligation{}, false, scanErr
		}
		return existing, false, nil
	}
	if seq, err := result.LastInsertId(); err == nil && seq > 0 {
		item.Seq = uint64(seq)
	}
	return item, true, nil
}

// LeaseSSOTSync 按 seq 顺序取：正式事实的写回顺序要与它们发生的顺序一致，
// 否则文档应用上会看到「结论先于依据」。
func (r *mysqlLifecycleRepo) LeaseSSOTSync(
	ctx context.Context,
	limit int,
	now time.Time,
) ([]writebackObligation, error) {
	if limit <= 0 {
		return nil, errSSOTSyncInvalid
	}
	now = sqlx.CanonicalTime(now)
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+ssotSyncCols+` FROM deerlight_sync_obligations
		 WHERE state = ? AND available_at <= ? ORDER BY seq LIMIT ?`,
		SSOTSyncPending, now, limit)
	if err != nil {
		return nil, err
	}
	candidates := make([]writebackObligation, 0, limit)
	for rows.Next() {
		item, err := scanSSOTSync(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]writebackObligation, 0, len(candidates))
	for _, candidate := range candidates {
		result, err := r.pg.db.ExecContext(ctx,
			`UPDATE deerlight_sync_obligations SET state = ?, attempt = attempt + 1,
			 revision = revision + 1, updated_at = ?
			 WHERE id = ? AND owner = ? AND revision = ? AND state = ?`,
			SSOTSyncSyncing, now, candidate.ID, candidate.Owner, candidate.Revision, SSOTSyncPending)
		if err != nil {
			return nil, err
		}
		if affected, err := result.RowsAffected(); err != nil || affected == 0 {
			continue // 另一个副本先取走了
		}
		candidate.State = SSOTSyncSyncing
		candidate.Attempt++
		candidate.Revision++
		candidate.UpdatedAt = now
		out = append(out, candidate)
	}
	return out, nil
}

func (r *mysqlLifecycleRepo) CompleteSSOTSync(
	ctx context.Context,
	owner, id string,
	receiptVersion uint64,
	now time.Time,
) (writebackObligation, error) {
	// 没有版本回执就不算写进去了：文档应用返回的新版本号是唯一能证明写入落地的东西。
	if receiptVersion == 0 {
		return writebackObligation{}, errSSOTSyncInvalid
	}
	return r.mutateSSOT(ctx, owner, id, now, func(item *writebackObligation) error {
		if !ssotSyncTransitionAllowed(item.State, SSOTSyncSynced) {
			return errSSOTSyncConflict
		}
		item.State = SSOTSyncSynced
		item.ReceiptVersion = receiptVersion
		item.LastError = ""
		return nil
	})
}

func (r *mysqlLifecycleRepo) FailSSOTSync(
	ctx context.Context,
	owner, id, nextState, reason string,
	now time.Time,
) (writebackObligation, error) {
	nextState = strings.TrimSpace(nextState)
	return r.mutateSSOT(ctx, owner, id, now, func(item *writebackObligation) error {
		target := nextState
		switch target {
		case SSOTSyncConflict, SSOTSyncNeedsReview:
			// 终局判断，不做重试计数：再试一次只会再冲突一次。
		case SSOTSyncPending, "":
			if item.Attempt >= maxSSOTAttempts {
				target = SSOTSyncFailed
			} else {
				target = SSOTSyncPending
				item.AvailableAt = now.UTC().Add(lifecycleBackoffFor(5, item.Attempt))
			}
		case SSOTSyncFailed:
		default:
			return errSSOTSyncInvalid
		}
		if !ssotSyncTransitionAllowed(item.State, target) {
			return errSSOTSyncConflict
		}
		item.State = target
		item.LastError = truncateLifecycleReason(reason)
		return nil
	})
}

func (r *mysqlLifecycleRepo) RequeueSSOTSync(
	ctx context.Context,
	owner, id string,
	expectedVersion uint64,
	now time.Time,
) (writebackObligation, error) {
	return r.mutateSSOT(ctx, owner, id, now, func(item *writebackObligation) error {
		if !ssotSyncTransitionAllowed(item.State, SSOTSyncPending) {
			return errSSOTSyncConflict
		}
		item.State = SSOTSyncPending
		item.ExpectedVersion = expectedVersion
		// 人已经看过并给了新的基准版本，不该继承上一轮的失败额度。
		item.Attempt = 0
		item.AvailableAt = now.UTC()
		item.LastError = ""
		return nil
	})
}

func (r *mysqlLifecycleRepo) mutateSSOT(
	ctx context.Context,
	owner, id string,
	now time.Time,
	apply func(*writebackObligation) error,
) (writebackObligation, error) {
	now = sqlx.CanonicalTime(now)
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return writebackObligation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx,
		`SELECT `+ssotSyncCols+` FROM deerlight_sync_obligations WHERE id = ? AND owner = ? FOR UPDATE`,
		strings.TrimSpace(id), strings.TrimSpace(owner))
	item, err := scanSSOTSync(row)
	if errors.Is(err, sql.ErrNoRows) {
		return writebackObligation{}, errSSOTSyncNotFound
	}
	if err != nil {
		return writebackObligation{}, err
	}
	if err := apply(&item); err != nil {
		return writebackObligation{}, err
	}
	item.Revision++
	item.UpdatedAt = now
	var receiptVersion any
	if item.ReceiptVersion > 0 {
		receiptVersion = item.ReceiptVersion
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE deerlight_sync_obligations SET expected_version = ?, state = ?, attempt = ?,
		 available_at = ?, receipt_version = ?, last_error = ?, revision = ?, updated_at = ?
		 WHERE id = ? AND owner = ?`,
		item.ExpectedVersion, item.State, item.Attempt,
		sqlx.CanonicalTime(item.AvailableAt), receiptVersion, item.LastError,
		item.Revision, item.UpdatedAt, item.ID, item.Owner,
	); err != nil {
		return writebackObligation{}, err
	}
	if err := tx.Commit(); err != nil {
		return writebackObligation{}, err
	}
	return item, nil
}

func (r *mysqlLifecycleRepo) ListSSOTSync(
	ctx context.Context,
	owner, projectID string,
	states []string,
	limit int,
) ([]writebackObligation, error) {
	query := `SELECT ` + ssotSyncCols + ` FROM deerlight_sync_obligations WHERE owner = ?`
	args := []any{strings.TrimSpace(owner)}
	if projectID = strings.TrimSpace(projectID); projectID != "" {
		query += ` AND project_id = ?`
		args = append(args, projectID)
	}
	if len(states) > 0 {
		query += ` AND state IN (` + strings.TrimRight(strings.Repeat("?,", len(states)), ",") + `)`
		for _, state := range states {
			args = append(args, strings.TrimSpace(state))
		}
	}
	query += ` ORDER BY seq`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]writebackObligation, 0, 16)
	for rows.Next() {
		item, err := scanSSOTSync(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *mysqlLifecycleRepo) CountUnsyncedSSOT(
	ctx context.Context,
	owner, projectID string,
) (int, error) {
	query := `SELECT COUNT(*) FROM deerlight_sync_obligations WHERE owner = ? AND state <> ?`
	args := []any{strings.TrimSpace(owner), SSOTSyncSynced}
	if projectID = strings.TrimSpace(projectID); projectID != "" {
		query += ` AND project_id = ?`
		args = append(args, projectID)
	}
	var count int
	if err := r.pg.db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (r *mysqlLifecycleRepo) DeleteAccountSSOTSync(ctx context.Context, owner string) error {
	_, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM deerlight_sync_obligations WHERE owner = ?`, strings.TrimSpace(owner))
	return err
}
