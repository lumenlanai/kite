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

// 持久生命周期队列的 MySQL 实现。
//
// 与内存版逐条同语义。差别只在并发原语：内存靠一把互斥锁，这里靠**行锁 + CAS revision**。
// 领取一条动作必须是原子的——状态、租约、尝试次数三者要么一起变，要么都不变；否则两个 relay
// 副本会同时认为自己拥有同一条动作，把"至少一次"变成"每次都两次"。

type mysqlLifecycleRepo struct {
	pg                   *MySQLStore
	lookupWorkOrderState workOrderStateLookup
}

var (
	_ LifecycleActionRepo = (*mysqlLifecycleRepo)(nil)
	_ ArtifactRepo        = (*mysqlLifecycleRepo)(nil)
	_ writebackRepository = (*mysqlLifecycleRepo)(nil)
)

func NewMysqlLifecycleRepo(pg *MySQLStore, lookup workOrderStateLookup) *mysqlLifecycleRepo {
	return &mysqlLifecycleRepo{pg: pg, lookupWorkOrderState: lookup}
}

const lifecycleActionCols = `id, owner, project_id, work_order_id, run_id, stage_id, kind,
	target_app, target_tool, params_json, depends_on_json, condition_json, input_json, output_json,
	idempotency_key, authorization_json, max_attempts, attempt, backoff_seconds, state,
	lease_owner, lease_until, available_at, last_error, receipt_json, revision, created_at, updated_at`

func scanLifecycleAction(row interface{ Scan(...any) error }) (LifecycleAction, error) {
	var action LifecycleAction
	var projectID, workOrderID sql.NullString
	var leaseUntil sql.NullTime
	var paramsJSON, dependsJSON, conditionJSON, inputJSON, outputJSON, authJSON, receiptJSON []byte
	if err := row.Scan(
		&action.ID, &action.Owner, &projectID, &workOrderID, &action.RunID, &action.StageID,
		&action.Kind, &action.TargetApp, &action.TargetTool, &paramsJSON, &dependsJSON, &conditionJSON,
		&inputJSON, &outputJSON, &action.IdempotencyKey, &authJSON, &action.MaxAttempts,
		&action.Attempt, &action.BackoffSeconds, &action.State, &action.LeaseOwner, &leaseUntil,
		&action.AvailableAt, &action.LastError, &receiptJSON, &action.Revision,
		&action.CreatedAt, &action.UpdatedAt,
	); err != nil {
		return LifecycleAction{}, err
	}
	action.ProjectID = projectID.String
	action.WorkOrderID = workOrderID.String
	if leaseUntil.Valid {
		action.LeaseUntil = leaseUntil.Time.UTC()
	}
	action.CreatedAt = action.CreatedAt.UTC()
	action.UpdatedAt = action.UpdatedAt.UTC()
	action.AvailableAt = action.AvailableAt.UTC()
	for _, decode := range []struct {
		raw []byte
		dst any
		who string
	}{
		{paramsJSON, &action.Params, "params"},
		{dependsJSON, &action.DependsOn, "dependsOn"},
		{conditionJSON, &action.Condition, "condition"},
		{inputJSON, &action.Input, "input"},
		{outputJSON, &action.Output, "output"},
		{authJSON, &action.Authorization, "authorization"},
		{receiptJSON, &action.Receipt, "receipt"},
	} {
		if err := json.Unmarshal(decode.raw, decode.dst); err != nil {
			return LifecycleAction{}, fmt.Errorf("decode lifecycle %s: %w", decode.who, err)
		}
	}
	if action.Revision == 0 || !validLifecycleAction(action) {
		return LifecycleAction{}, errLifecycleInvalid
	}
	return action, nil
}

func lifecycleNullable(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func encodeLifecycleAction(action LifecycleAction) ([7][]byte, error) {
	var out [7][]byte
	for i, value := range []any{
		action.DependsOn, action.Condition, action.Input,
		action.Output, action.Authorization, action.Receipt, action.Params,
	} {
		raw, err := json.Marshal(value)
		if err != nil {
			return out, fmt.Errorf("encode lifecycle action JSON: %w", err)
		}
		out[i] = raw
	}
	return out, nil
}

func (r *mysqlLifecycleRepo) EnqueueLifecycleAction(
	ctx context.Context,
	action LifecycleAction,
) (LifecycleAction, bool, error) {
	normalizeLifecycleAction(&action)
	if action.State == "" {
		action.State = LifecycleActionPending
	}
	now := time.Now().UTC()
	if action.CreatedAt.IsZero() {
		action.CreatedAt = now
	}
	if action.UpdatedAt.IsZero() {
		action.UpdatedAt = action.CreatedAt
	}
	if action.AvailableAt.IsZero() {
		action.AvailableAt = action.CreatedAt
	}
	action.Revision = 1
	if action.State != LifecycleActionPending || !validLifecycleAction(action) {
		return LifecycleAction{}, false, errLifecycleInvalid
	}
	blobs, err := encodeLifecycleAction(action)
	if err != nil {
		return LifecycleAction{}, false, err
	}
	action.CreatedAt = sqlx.CanonicalTime(action.CreatedAt)
	action.UpdatedAt = sqlx.CanonicalTime(action.UpdatedAt)
	action.AvailableAt = sqlx.CanonicalTime(action.AvailableAt)

	var authExpiry any
	if !action.Authorization.ExpiresAt.IsZero() {
		authExpiry = sqlx.CanonicalTime(action.Authorization.ExpiresAt)
	}
	_, err = r.pg.db.ExecContext(ctx, `INSERT INTO lifecycle_actions (`+lifecycleActionCols+`,
		authorization_expires_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		action.ID, action.Owner, lifecycleNullable(action.ProjectID), lifecycleNullable(action.WorkOrderID),
		action.RunID, action.StageID, action.Kind, action.TargetApp, action.TargetTool,
		blobs[6], blobs[0], blobs[1], blobs[2], blobs[3], action.IdempotencyKey, blobs[4],
		action.MaxAttempts, action.Attempt, action.BackoffSeconds, action.State,
		action.LeaseOwner, nil, action.AvailableAt, action.LastError, blobs[5],
		action.Revision, action.CreatedAt, action.UpdatedAt, authExpiry,
	)
	if err != nil {
		if !actionRuntimeDuplicate(err) {
			return LifecycleAction{}, false, err
		}
		// 幂等键撞上：返回既有那一条，不产生第二条副作用记录。
		existing, found, getErr := r.getByIdempotency(ctx, action.Owner, action.IdempotencyKey)
		if getErr != nil {
			return LifecycleAction{}, false, getErr
		}
		if !found {
			// 撞的是主键而不是幂等键：同一个 id 被两个不同的动作用了。
			return LifecycleAction{}, false, errLifecycleConflict
		}
		return existing, false, nil
	}
	return action, true, nil
}

func (r *mysqlLifecycleRepo) getByIdempotency(
	ctx context.Context,
	owner, key string,
) (LifecycleAction, bool, error) {
	row := r.pg.db.QueryRowContext(ctx,
		`SELECT `+lifecycleActionCols+` FROM lifecycle_actions WHERE owner = ? AND idempotency_key = ?`,
		owner, key)
	action, err := scanLifecycleAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return LifecycleAction{}, false, nil
	}
	if err != nil {
		return LifecycleAction{}, false, err
	}
	return action, true, nil
}

func (r *mysqlLifecycleRepo) GetLifecycleAction(
	ctx context.Context,
	owner, id string,
) (LifecycleAction, bool, error) {
	row := r.pg.db.QueryRowContext(ctx,
		`SELECT `+lifecycleActionCols+` FROM lifecycle_actions WHERE id = ? AND owner = ?`,
		strings.TrimSpace(id), strings.TrimSpace(owner))
	action, err := scanLifecycleAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return LifecycleAction{}, false, nil
	}
	if err != nil {
		return LifecycleAction{}, false, err
	}
	return action, true, nil
}

func (r *mysqlLifecycleRepo) ListLifecycleActions(
	ctx context.Context,
	owner, projectID string,
	states []string,
	limit int,
) ([]LifecycleAction, error) {
	query := `SELECT ` + lifecycleActionCols + ` FROM lifecycle_actions WHERE owner = ?`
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
	query += ` ORDER BY created_at, id`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LifecycleAction, 0, 16)
	for rows.Next() {
		action, err := scanLifecycleAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, action)
	}
	return out, rows.Err()
}

func (r *mysqlLifecycleRepo) ListOwnersWithPendingActions(
	ctx context.Context,
	now time.Time,
	limit int,
) ([]string, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT DISTINCT owner FROM lifecycle_actions
		 WHERE state = ? AND available_at <= ? ORDER BY owner LIMIT ?`,
		LifecycleActionPending, sqlx.CanonicalTime(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owners := make([]string, 0, limit)
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, err
		}
		owners = append(owners, owner)
	}
	return owners, rows.Err()
}

// LeaseLifecycleActions 逐条领取：候选查询取出可能可领的，再对每一条开事务做行锁 + CAS。
// 不用一条大 UPDATE 是因为依赖与条件判定要跨表，而把它们塞进 SQL 会让"为什么这条没被领走"
// 变成没人能回答的问题。
func (r *mysqlLifecycleRepo) LeaseLifecycleActions(
	ctx context.Context,
	owner string,
	leaseOwner string,
	leaseFor time.Duration,
	limit int,
	now time.Time,
) ([]LifecycleLease, error) {
	owner = strings.TrimSpace(owner)
	leaseOwner = strings.TrimSpace(leaseOwner)
	if leaseOwner == "" || leaseFor <= 0 || limit <= 0 {
		return nil, errLifecycleInvalid
	}
	now = sqlx.CanonicalTime(now)
	// 多取一些候选：其中一部分会因依赖未完成 / 条件不成立 / 授权过期被淘汰。
	candidates, err := r.pendingCandidates(ctx, owner, now, limit*4)
	if err != nil {
		return nil, err
	}
	leases := make([]LifecycleLease, 0, limit)
	for _, candidate := range candidates {
		if len(leases) >= limit {
			break
		}
		satisfied, err := r.dependenciesSatisfied(ctx, candidate)
		if err != nil {
			return nil, err
		}
		if !satisfied {
			continue
		}
		ok, err := r.conditionSatisfied(ctx, candidate, now)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		leased, taken, err := r.tryLeaseOne(ctx, candidate, leaseOwner, leaseFor, now)
		if err != nil {
			return nil, err
		}
		if !taken {
			continue
		}
		leases = append(leases, LifecycleLease{
			Action: leased, LeaseOwner: leaseOwner, LeaseUntil: leased.LeaseUntil,
		})
	}
	return leases, nil
}

func (r *mysqlLifecycleRepo) pendingCandidates(
	ctx context.Context,
	owner string,
	now time.Time,
	limit int,
) ([]LifecycleAction, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+lifecycleActionCols+` FROM lifecycle_actions
		 WHERE owner = ? AND state = ? AND available_at <= ?
		 ORDER BY available_at, id LIMIT ?`,
		owner, LifecycleActionPending, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LifecycleAction, 0, limit)
	for rows.Next() {
		action, err := scanLifecycleAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, action)
	}
	return out, rows.Err()
}

func (r *mysqlLifecycleRepo) dependenciesSatisfied(
	ctx context.Context,
	action LifecycleAction,
) (bool, error) {
	if len(action.DependsOn) == 0 {
		return true, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(action.DependsOn)), ",")
	args := make([]any, 0, len(action.DependsOn)+2)
	args = append(args, action.Owner)
	for _, dep := range action.DependsOn {
		args = append(args, dep)
	}
	args = append(args, LifecycleActionSucceeded)
	var succeeded int
	if err := r.pg.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM lifecycle_actions
		 WHERE owner = ? AND id IN (`+placeholders+`) AND state = ?`, args...,
	).Scan(&succeeded); err != nil {
		return false, err
	}
	// 依赖缺失（被清理 / 跨 owner）同样算不满足：宁可不动，也不要在依赖真相不明时往下走。
	return succeeded == len(action.DependsOn), nil
}

func (r *mysqlLifecycleRepo) conditionSatisfied(
	ctx context.Context,
	action LifecycleAction,
	now time.Time,
) (bool, error) {
	if !action.Condition.NotBefore.IsZero() && now.Before(action.Condition.NotBefore) {
		return false, nil
	}
	if action.Condition.RequireWorkOrderState == "" {
		return true, nil
	}
	if r.lookupWorkOrderState == nil || action.WorkOrderID == "" {
		return false, nil
	}
	state, found, err := r.lookupWorkOrderState(ctx, action.Owner, action.WorkOrderID)
	if err != nil {
		return false, err
	}
	return found && state == action.Condition.RequireWorkOrderState, nil
}

func (r *mysqlLifecycleRepo) tryLeaseOne(
	ctx context.Context,
	candidate LifecycleAction,
	leaseOwner string,
	leaseFor time.Duration,
	now time.Time,
) (LifecycleAction, bool, error) {
	// 授权过期的动作在这里终结而不是被领出去：只要它被领走，就有被执行的可能。
	if !lifecycleAuthorizationValidAt(candidate.Authorization, now) {
		_, err := r.pg.db.ExecContext(ctx,
			`UPDATE lifecycle_actions SET state = ?, last_error = ?, lease_owner = '', lease_until = NULL,
			 revision = revision + 1, updated_at = ?
			 WHERE id = ? AND owner = ? AND revision = ? AND state = ?`,
			LifecycleActionExpired, "authorization_expired", now,
			candidate.ID, candidate.Owner, candidate.Revision, LifecycleActionPending)
		return LifecycleAction{}, false, err
	}
	leaseUntil := sqlx.CanonicalTime(now.Add(leaseFor))
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE lifecycle_actions SET state = ?, lease_owner = ?, lease_until = ?,
		 attempt = attempt + 1, revision = revision + 1, updated_at = ?
		 WHERE id = ? AND owner = ? AND revision = ? AND state = ?`,
		LifecycleActionLeased, leaseOwner, leaseUntil, now,
		candidate.ID, candidate.Owner, candidate.Revision, LifecycleActionPending)
	if err != nil {
		return LifecycleAction{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return LifecycleAction{}, false, err
	}
	if affected == 0 {
		// 另一个副本先领走了。不是错误，只是这一轮轮空。
		return LifecycleAction{}, false, nil
	}
	leased := candidate
	leased.State = LifecycleActionLeased
	leased.LeaseOwner = leaseOwner
	leased.LeaseUntil = leaseUntil
	leased.Attempt++
	leased.Revision++
	leased.UpdatedAt = now
	return leased, true, nil
}

func (r *mysqlLifecycleRepo) RenewLifecycleLease(
	ctx context.Context,
	owner, id, leaseOwner string,
	leaseUntil, now time.Time,
) (LifecycleAction, bool, error) {
	// 租约已过期就不再续：此刻它可能已被 reconcile 放回队列、被别人接手。
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE lifecycle_actions SET lease_until = ?, revision = revision + 1, updated_at = ?
		 WHERE id = ? AND owner = ? AND lease_owner = ? AND state IN (?,?) AND lease_until > ?`,
		sqlx.CanonicalTime(leaseUntil), sqlx.CanonicalTime(now),
		strings.TrimSpace(id), strings.TrimSpace(owner), strings.TrimSpace(leaseOwner),
		LifecycleActionLeased, LifecycleActionRunning, sqlx.CanonicalTime(now))
	if err != nil {
		return LifecycleAction{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected == 0 {
		return LifecycleAction{}, false, err
	}
	action, found, err := r.GetLifecycleAction(ctx, owner, id)
	if err != nil || !found {
		return LifecycleAction{}, false, err
	}
	return action, true, nil
}

func (r *mysqlLifecycleRepo) MarkLifecycleRunning(
	ctx context.Context,
	owner, id, leaseOwner string,
	now time.Time,
) (LifecycleAction, error) {
	return r.updateHeld(ctx, owner, id, leaseOwner, now, func(action *LifecycleAction) error {
		if !lifecycleStateTransitionAllowed(action.State, LifecycleActionRunning) {
			return errLifecycleConflict
		}
		action.State = LifecycleActionRunning
		return nil
	})
}

func (r *mysqlLifecycleRepo) CompleteLifecycleAction(
	ctx context.Context,
	owner, id, leaseOwner string,
	receipt LifecycleActionReceipt,
	output []LifecycleActionRef,
	now time.Time,
) (LifecycleAction, error) {
	return r.updateHeld(ctx, owner, id, leaseOwner, now, func(action *LifecycleAction) error {
		action.State = LifecycleActionSucceeded
		action.LeaseOwner = ""
		action.LeaseUntil = time.Time{}
		action.LastError = ""
		if receipt.CompletedAt.IsZero() {
			receipt.CompletedAt = now.UTC()
		}
		action.Receipt = receipt
		if output != nil {
			action.Output = output
		}
		return nil
	})
}

func (r *mysqlLifecycleRepo) FailLifecycleAction(
	ctx context.Context,
	owner, id, leaseOwner string,
	reason string,
	now time.Time,
) (LifecycleAction, error) {
	return r.updateHeld(ctx, owner, id, leaseOwner, now, func(action *LifecycleAction) error {
		action.LeaseOwner = ""
		action.LeaseUntil = time.Time{}
		action.LastError = truncateLifecycleReason(reason)
		if action.Attempt >= action.MaxAttempts {
			action.State = LifecycleActionDead
			return nil
		}
		action.State = LifecycleActionPending
		action.AvailableAt = now.UTC().Add(lifecycleBackoffFor(action.BackoffSeconds, action.Attempt))
		return nil
	})
}

// updateHeld 在一个事务里做「校验持有 → 应用变更 → CAS 写回」。
// 持有校验与写回必须同事务，否则一条刚过期的租约会在两次查询之间被别人接手。
func (r *mysqlLifecycleRepo) updateHeld(
	ctx context.Context,
	owner, id, leaseOwner string,
	now time.Time,
	apply func(*LifecycleAction) error,
) (LifecycleAction, error) {
	now = sqlx.CanonicalTime(now)
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return LifecycleAction{}, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx,
		`SELECT `+lifecycleActionCols+` FROM lifecycle_actions WHERE id = ? AND owner = ? FOR UPDATE`,
		strings.TrimSpace(id), strings.TrimSpace(owner))
	action, err := scanLifecycleAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return LifecycleAction{}, errLifecycleNotFound
	}
	if err != nil {
		return LifecycleAction{}, err
	}
	if action.LeaseOwner == "" || action.LeaseOwner != strings.TrimSpace(leaseOwner) {
		return LifecycleAction{}, errLifecycleConflict
	}
	if action.State != LifecycleActionLeased && action.State != LifecycleActionRunning {
		return LifecycleAction{}, errLifecycleConflict
	}
	if !action.LeaseUntil.After(now) {
		return LifecycleAction{}, errLifecycleConflict
	}
	if err := apply(&action); err != nil {
		return LifecycleAction{}, err
	}
	action.Revision++
	action.UpdatedAt = now
	normalizeLifecycleAction(&action)
	if !validLifecycleAction(action) {
		return LifecycleAction{}, errLifecycleInvalid
	}
	if err := writeLifecycleAction(ctx, tx, action); err != nil {
		return LifecycleAction{}, err
	}
	if err := tx.Commit(); err != nil {
		return LifecycleAction{}, err
	}
	return action, nil
}

type lifecycleExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func writeLifecycleAction(ctx context.Context, ex lifecycleExecer, action LifecycleAction) error {
	blobs, err := encodeLifecycleAction(action)
	if err != nil {
		return err
	}
	var leaseUntil any
	if !action.LeaseUntil.IsZero() {
		leaseUntil = sqlx.CanonicalTime(action.LeaseUntil)
	}
	var authExpiry any
	if !action.Authorization.ExpiresAt.IsZero() {
		authExpiry = sqlx.CanonicalTime(action.Authorization.ExpiresAt)
	}
	_, err = ex.ExecContext(ctx,
		`UPDATE lifecycle_actions SET output_json = ?, receipt_json = ?, authorization_json = ?,
		 authorization_expires_at = ?, attempt = ?, state = ?, lease_owner = ?, lease_until = ?,
		 available_at = ?, last_error = ?, revision = ?, updated_at = ?
		 WHERE id = ? AND owner = ?`,
		blobs[3], blobs[5], blobs[4], authExpiry, action.Attempt, action.State,
		action.LeaseOwner, leaseUntil, sqlx.CanonicalTime(action.AvailableAt),
		action.LastError, action.Revision, sqlx.CanonicalTime(action.UpdatedAt),
		action.ID, action.Owner)
	return err
}

func (r *mysqlLifecycleRepo) CancelLifecycleAction(
	ctx context.Context,
	owner, id, reason string,
	now time.Time,
) (LifecycleAction, error) {
	now = sqlx.CanonicalTime(now)
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return LifecycleAction{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx,
		`SELECT `+lifecycleActionCols+` FROM lifecycle_actions WHERE id = ? AND owner = ? FOR UPDATE`,
		strings.TrimSpace(id), strings.TrimSpace(owner))
	action, err := scanLifecycleAction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return LifecycleAction{}, errLifecycleNotFound
	}
	if err != nil {
		return LifecycleAction{}, err
	}
	// 已经结束的动作不能被"取消"改写：把 succeeded 改成 canceled 会让已经发生的副作用在账上消失。
	if lifecycleTerminalState(action.State) {
		return LifecycleAction{}, errLifecycleConflict
	}
	action.State = LifecycleActionCanceled
	action.LeaseOwner = ""
	action.LeaseUntil = time.Time{}
	action.LastError = truncateLifecycleReason(reason)
	action.Revision++
	action.UpdatedAt = now
	if err := writeLifecycleAction(ctx, tx, action); err != nil {
		return LifecycleAction{}, err
	}
	if err := tx.Commit(); err != nil {
		return LifecycleAction{}, err
	}
	return action, nil
}

// ReconcileLifecycleLeases 是重启恢复的入口。三类各一条 UPDATE：
// 授权过期的终结、超上限的进死信、其余回队列退避重试。
func (r *mysqlLifecycleRepo) ReconcileLifecycleLeases(
	ctx context.Context,
	now time.Time,
	limit int,
) (int, error) {
	now = sqlx.CanonicalTime(now)
	if limit <= 0 {
		limit = 256
	}
	total := 0
	// ① 授权已过期：无论在队列里还是在租约中，一律终结。等到有人来领再判就晚了——
	// 排队的动作可能永远等不到人来领，那它就永远显示成"待执行"。
	expired, err := r.pg.db.ExecContext(ctx,
		`UPDATE lifecycle_actions SET state = ?, last_error = ?, lease_owner = '', lease_until = NULL,
		 revision = revision + 1, updated_at = ?
		 WHERE state IN (?,?,?) AND authorization_expires_at IS NOT NULL AND authorization_expires_at <= ?
		 LIMIT ?`,
		LifecycleActionExpired, "authorization_expired", now,
		LifecycleActionPending, LifecycleActionLeased, LifecycleActionRunning, now, limit)
	if err != nil {
		return total, err
	}
	if affected, err := expired.RowsAffected(); err == nil {
		total += int(affected)
	}
	// ② 租约过期且已到尝试上限：进死信，不再被领取。
	dead, err := r.pg.db.ExecContext(ctx,
		`UPDATE lifecycle_actions SET state = ?, last_error = ?, lease_owner = '', lease_until = NULL,
		 revision = revision + 1, updated_at = ?
		 WHERE state IN (?,?) AND lease_until IS NOT NULL AND lease_until <= ? AND attempt >= max_attempts
		 LIMIT ?`,
		LifecycleActionDead, "lease_expired_max_attempts", now,
		LifecycleActionLeased, LifecycleActionRunning, now, limit)
	if err != nil {
		return total, err
	}
	if affected, err := dead.RowsAffected(); err == nil {
		total += int(affected)
	}
	// ③ 其余租约过期：回队列，按尝试次数退避。
	// 退避在 SQL 里算成"基数 × 尝试次数"的线性形式而不是指数——这里只求一个不立刻重打的间隔，
	// 精确的指数退避由 FailLifecycleAction 那条路负责；两处都封顶。
	requeued, err := r.pg.db.ExecContext(ctx,
		`UPDATE lifecycle_actions SET state = ?, last_error = ?, lease_owner = '', lease_until = NULL,
		 available_at = DATE_ADD(?, INTERVAL LEAST(GREATEST(backoff_seconds,1) * GREATEST(attempt,1), ?) SECOND),
		 revision = revision + 1, updated_at = ?
		 WHERE state IN (?,?) AND lease_until IS NOT NULL AND lease_until <= ? AND attempt < max_attempts
		 LIMIT ?`,
		LifecycleActionPending, "lease_expired", now, lifecycleMaxBackoffSeconds, now,
		LifecycleActionLeased, LifecycleActionRunning, now, limit)
	if err != nil {
		return total, err
	}
	if affected, err := requeued.RowsAffected(); err == nil {
		total += int(affected)
	}
	return total, nil
}

func (r *mysqlLifecycleRepo) DeleteAccountLifecycleActions(ctx context.Context, owner string) error {
	_, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM lifecycle_actions WHERE owner = ?`, strings.TrimSpace(owner))
	return err
}

func (r *mysqlLifecycleRepo) PruneSucceededLifecycleActions(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	if limit > lifecyclePruneBatch {
		limit = lifecyclePruneBatch
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// Keep dependency receipts, including those needed to investigate failed actions.
	rows, err := tx.QueryContext(ctx, `SELECT a.id FROM lifecycle_actions a
 WHERE a.state = ? AND a.updated_at < ? AND NOT EXISTS (
 SELECT 1 FROM lifecycle_actions d WHERE d.owner=a.owner AND JSON_CONTAINS(d.depends_on_json, JSON_QUOTE(a.id)))
 ORDER BY a.updated_at, a.id LIMIT ? FOR UPDATE`, LifecycleActionSucceeded, before.UTC(), limit)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err = tx.ExecContext(ctx, `DELETE FROM lifecycle_actions WHERE id=? AND state=?`, id, LifecycleActionSucceeded); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return len(ids), nil
}
