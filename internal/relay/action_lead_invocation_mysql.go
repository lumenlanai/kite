package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
)

// 领队调用记录的持久实现。
//
// 幂等键是「同一批次只问一次」的锚：重放、崩溃恢复、两个协程同时推进同一场行动，
// 都不该变成第二次调用——那是真金白银。

const actionLeadInvocationCols = `owner, project_id, seq, purpose, node_ids_json, plan_revision,
	attempts, duration_ms, outcome, reason_code, error_text, idempotency_key, created_at,
	deadline, finished_at, body_received, raw_result`

func scanLeadInvocation(scan func(...any) error) (LeadInvocation, error) {
	var invocation LeadInvocation
	var nodesRaw []byte
	var errorText sql.NullString
	var deadline, finishedAt sql.NullTime
	var rawResult sql.NullString
	if err := scan(
		&invocation.Owner, &invocation.ProjectID, &invocation.Seq, &invocation.Purpose,
		&nodesRaw, &invocation.PlanRevision, &invocation.Attempts, &invocation.DurationMs,
		&invocation.Outcome, &invocation.ReasonCode, &errorText,
		&invocation.IdempotencyKey, &invocation.CreatedAt,
		&deadline, &finishedAt, &invocation.BodyReceived, &rawResult,
	); err != nil {
		return LeadInvocation{}, err
	}
	invocation.Error = errorText.String
	invocation.RawResult = rawResult.String
	if deadline.Valid {
		invocation.Deadline = deadline.Time.UTC()
	}
	if finishedAt.Valid {
		invocation.FinishedAt = finishedAt.Time.UTC()
	}
	if len(nodesRaw) > 0 {
		if err := json.Unmarshal(nodesRaw, &invocation.NodeIDs); err != nil {
			return LeadInvocation{}, err
		}
	}
	invocation.CreatedAt = invocation.CreatedAt.UTC()
	return invocation, nil
}

func (r *mysqlActionRuntimeRepo) AppendLeadInvocation(
	ctx context.Context,
	invocation LeadInvocation,
) (LeadInvocation, bool, error) {
	if !normalizeLeadInvocation(&invocation) {
		return LeadInvocation{}, false, errActionRuntimeInvalid
	}
	nodesRaw, err := encodeActionJSON(invocation.NodeIDs)
	if err != nil {
		return LeadInvocation{}, false, err
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return LeadInvocation{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanLeadInvocation(tx.QueryRowContext(ctx,
		`SELECT `+actionLeadInvocationCols+` FROM action_lead_invocations
		  WHERE owner=? AND project_id=? AND idempotency_key=?`,
		invocation.Owner, invocation.ProjectID, invocation.IdempotencyKey,
	).Scan)
	if err == nil {
		return existing, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return LeadInvocation{}, false, err
	}

	// 序号在同一事务里取：两个协程同时推进同一场行动时，不会都以为自己是第 n 次。
	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM action_lead_invocations WHERE owner=? AND project_id=? FOR UPDATE`,
		invocation.Owner, invocation.ProjectID,
	).Scan(&maxSeq); err != nil {
		return LeadInvocation{}, false, err
	}
	invocation.Seq = 1
	if maxSeq.Valid && maxSeq.Int64 > 0 {
		invocation.Seq = uint64(maxSeq.Int64) + 1
	}
	if invocation.CreatedAt.IsZero() {
		invocation.CreatedAt = time.Now().UTC()
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO action_lead_invocations (`+actionLeadInvocationCols+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		invocation.Owner, invocation.ProjectID, invocation.Seq, invocation.Purpose,
		nodesRaw, invocation.PlanRevision, invocation.Attempts, invocation.DurationMs,
		invocation.Outcome, invocation.ReasonCode, nullableActionString(invocation.Error),
		invocation.IdempotencyKey, invocation.CreatedAt,
		sqlx.TimeOrNull(timePointer(invocation.Deadline)), sqlx.TimeOrNull(timePointer(invocation.FinishedAt)),
		invocation.BodyReceived, nullableActionString(invocation.RawResult),
	); err != nil {
		if actionRuntimeDuplicate(err) {
			return LeadInvocation{}, false, errActionRuntimeConflict
		}
		return LeadInvocation{}, false, err
	}
	return invocation, true, tx.Commit()
}

func (r *mysqlActionRuntimeRepo) CompleteLeadInvocation(
	ctx context.Context,
	invocation LeadInvocation,
) (LeadInvocation, error) {
	if !normalizeLeadInvocation(&invocation) || invocation.Outcome == LeadInvocationOutcomeRunning {
		return LeadInvocation{}, errActionRuntimeInvalid
	}
	result, err := r.pg.db.ExecContext(ctx, `UPDATE action_lead_invocations SET
		attempts=?, duration_ms=?, outcome=?, reason_code=?, error_text=?,
		finished_at=?, body_received=?, raw_result=?
		WHERE owner=? AND project_id=? AND idempotency_key=? AND outcome=?`,
		invocation.Attempts, invocation.DurationMs, invocation.Outcome, invocation.ReasonCode,
		nullableActionString(invocation.Error), sqlx.TimeOrNull(timePointer(invocation.FinishedAt)),
		invocation.BodyReceived, nullableActionString(invocation.RawResult),
		invocation.Owner, invocation.ProjectID, invocation.IdempotencyKey, LeadInvocationOutcomeRunning,
	)
	if err != nil {
		return LeadInvocation{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return LeadInvocation{}, err
	}
	if changed == 0 {
		existing, loadErr := scanLeadInvocation(r.pg.db.QueryRowContext(ctx,
			`SELECT `+actionLeadInvocationCols+` FROM action_lead_invocations
			 WHERE owner=? AND project_id=? AND idempotency_key=?`,
			invocation.Owner, invocation.ProjectID, invocation.IdempotencyKey,
		).Scan)
		if loadErr == nil && existing.Outcome != LeadInvocationOutcomeRunning {
			return existing, nil
		}
		if loadErr != nil && !errors.Is(loadErr, sql.ErrNoRows) {
			return LeadInvocation{}, loadErr
		}
		return LeadInvocation{}, errActionRuntimeNotFound
	}
	return scanLeadInvocation(r.pg.db.QueryRowContext(ctx,
		`SELECT `+actionLeadInvocationCols+` FROM action_lead_invocations
		 WHERE owner=? AND project_id=? AND idempotency_key=?`,
		invocation.Owner, invocation.ProjectID, invocation.IdempotencyKey,
	).Scan)
}

func (r *mysqlActionRuntimeRepo) ListLeadInvocations(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]LeadInvocation, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	// 🔴 取**最新**的 N 条，不是最旧的。
	//
	// 取最旧的后果是这道防重问的门在调用变多之后自己失效：窗口里全是远古记录，
	// 当前这一批既看不到「问过了」也看不到「失败过」，于是每一轮都重新问一次领队——
	// 无上界、无退避，而且用户在界面上看到的还是几百次之前那些。
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionLeadInvocationCols+` FROM action_lead_invocations
		  WHERE owner=? AND project_id=? ORDER BY seq DESC LIMIT ?`,
		owner, projectID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]LeadInvocation, 0, limit)
	for rows.Next() {
		invocation, scanErr := scanLeadInvocation(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, invocation)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 倒着取、正着还：界面按「第几次」顺序列，判据只关心集合。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
