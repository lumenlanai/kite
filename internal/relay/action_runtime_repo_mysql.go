package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/sqlx"
	"github.com/lumenlanai/kite/wire"
)

type mysqlActionRuntimeRepo struct {
	pg                  *MySQLStore
	trash               *trashStore
	beforeAccountDelete func(context.Context, string) error
	terminalHook        atomic.Pointer[func(owner, projectID string)]
}

func (r *mysqlActionRuntimeRepo) setProjectTerminalHook(fn func(owner, projectID string)) {
	r.terminalHook.Store(&fn)
}

var _ ActionRuntimeRepo = (*mysqlActionRuntimeRepo)(nil)

// nullableActionTime 把「零值 = 没有这回事」的时间落成 SQL NULL，而不是 0001-01-01。
// 存 NULL 才能和 0064 之前的存量行取同一种语义，读回来也才落回零值。
// nullableActionString 把空串写成 NULL：这些列对存量行本就是 NULL，两种写法在读侧
// 都落成零值，别在库里留下「空串」与 NULL 两种表示同一件事的形态。
func nullableActionString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableActionTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return sqlx.CanonicalTime(value)
}

func actionRuntimeDuplicate(err error) bool {
	var mysqlErr *mysqldriver.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

func encodeActionJSON(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode action runtime JSON: %w", err)
	}
	return raw, nil
}

const actionProjectCols = `id, owner, title, objective, context_refs_json, contract_ref_json,
	orchestrator_snapshot_json, limits_snapshot_json, orchestrator_session_id, state, revision, created_at, updated_at,
	quota_paused_at, quota_resume_at,
	resource_wait_since, resource_wait_reason, resource_wait_detail, resource_wait_attempts,
	delegate_app_id, delegate_display_name, delegate_mode, brief, caller_skill, final_answer,
	field_notes`

func scanActionProject(row interface{ Scan(...any) error }) (ActionProject, error) {
	var project ActionProject
	var contextJSON, contractJSON, orchestratorJSON, limitsJSON []byte
	// 额度暂停两列对存量行是 NULL（见 0064）：走 sql.NullTime 读，NULL 落成零值 =「不是额度暂停」。
	var quotaPausedAt, quotaResumeAt sql.NullTime
	// 等待名额四列对存量行是 NULL / 0（见 0069）：读成零值 =「没有在等名额」。
	var resourceWaitSince sql.NullTime
	var resourceWaitReason, resourceWaitDetail sql.NullString
	var delegateAppID, delegateDisplayName, delegateMode sql.NullString
	// brief 对存量行是 NULL（见 0074）：读成空串 =「委托方没给人话，渲染层自己收敛」。
	var brief, callerSkill sql.NullString
	// final_answer 对存量行是 NULL（见 0093）：读成空串 =「领队没给终局结论」，界面不编。
	var finalAnswer sql.NullString
	// field_notes 对存量行是 NULL（见 0095）：读成空串 =「还没有现场速记」，
	// 那时提示词里那一段整个不出现，不摆一个空壳。
	var fieldNotes sql.NullString
	if err := row.Scan(
		&project.ID,
		&project.Owner,
		&project.Title,
		&project.Objective,
		&contextJSON,
		&contractJSON,
		&orchestratorJSON,
		&limitsJSON,
		&project.OrchestratorSessionID,
		&project.State,
		&project.Revision,
		&project.CreatedAt,
		&project.UpdatedAt,
		&quotaPausedAt,
		&quotaResumeAt,
		&resourceWaitSince,
		&resourceWaitReason,
		&resourceWaitDetail,
		&project.ResourceWaitAttempts,
		&delegateAppID,
		&delegateDisplayName,
		&delegateMode,
		&brief,
		&callerSkill,
		&finalAnswer,
		&fieldNotes,
	); err != nil {
		return ActionProject{}, err
	}
	project.Brief = brief.String
	project.CallerSkill = callerSkill.String
	project.FinalAnswer = finalAnswer.String
	project.FieldNotes = fieldNotes.String
	if quotaPausedAt.Valid {
		project.QuotaPausedAt = quotaPausedAt.Time.UTC()
	}
	if quotaResumeAt.Valid {
		project.QuotaResumeAt = quotaResumeAt.Time.UTC()
	}
	if resourceWaitSince.Valid {
		project.ResourceWaitSince = resourceWaitSince.Time.UTC()
	}
	project.ResourceWaitReason = resourceWaitReason.String
	project.ResourceWaitDetail = resourceWaitDetail.String
	project.DelegateSource.AppID = delegateAppID.String
	project.DelegateSource.DisplayName = delegateDisplayName.String
	project.DelegateMode = delegateMode.String
	if err := json.Unmarshal(contextJSON, &project.ContextRefs); err != nil {
		return ActionProject{}, fmt.Errorf("decode action project context refs: %w", err)
	}
	if err := json.Unmarshal(contractJSON, &project.ContractRef); err != nil {
		return ActionProject{}, fmt.Errorf("decode action project contract ref: %w", err)
	}
	if err := json.Unmarshal(orchestratorJSON, &project.OrchestratorSnapshot); err != nil {
		return ActionProject{}, fmt.Errorf("decode action project orchestrator snapshot: %w", err)
	}
	if err := json.Unmarshal(limitsJSON, &project.LimitsSnapshot); err != nil {
		return ActionProject{}, fmt.Errorf("decode action project limits snapshot: %w", err)
	}
	if project.Revision == 0 || !validActionProject(project) {
		return ActionProject{}, errActionRuntimeInvalid
	}
	return project, nil
}

func encodeActionProjectJSON(project ActionProject) ([]byte, []byte, []byte, []byte, error) {
	contextJSON, err := encodeActionJSON(project.ContextRefs)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	contractJSON, err := encodeActionJSON(project.ContractRef)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	orchestratorJSON, err := encodeActionJSON(project.OrchestratorSnapshot)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	limitsJSON, err := encodeActionJSON(project.LimitsSnapshot)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return contextJSON, contractJSON, orchestratorJSON, limitsJSON, nil
}

func (r *mysqlActionRuntimeRepo) CreateProject(
	ctx context.Context,
	project ActionProject,
) (ActionProject, error) {
	normalizeActionProject(&project)
	if project.Revision != 0 || !validActionProject(project) {
		return ActionProject{}, errActionRuntimeInvalid
	}
	now := sqlx.CanonicalTime(time.Now())
	if project.CreatedAt.IsZero() {
		project.CreatedAt = now
	} else {
		project.CreatedAt = sqlx.CanonicalTime(project.CreatedAt)
	}
	project.UpdatedAt = project.CreatedAt
	project.Revision = 1
	contextJSON, contractJSON, orchestratorJSON, limitsJSON, err := encodeActionProjectJSON(project)
	if err != nil {
		return ActionProject{}, err
	}
	_, err = r.pg.db.ExecContext(ctx,
		`INSERT INTO action_projects
		   (id, owner, title, objective, context_refs_json, contract_ref_json,
		    orchestrator_snapshot_json, limits_snapshot_json, orchestrator_session_id,
		    state, revision, created_at, updated_at, quota_paused_at, quota_resume_at,
		    resource_wait_since, resource_wait_reason, resource_wait_detail, resource_wait_attempts,
		    delegate_app_id, delegate_display_name, delegate_mode, brief, caller_skill,
		    final_answer, field_notes)
		 VALUES (?,?,?,?,?,?,?,?,?,?,1,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		project.ID, project.Owner, project.Title, project.Objective, contextJSON, contractJSON,
		orchestratorJSON, limitsJSON, project.OrchestratorSessionID,
		project.State, project.CreatedAt, project.UpdatedAt,
		nullableActionTime(project.QuotaPausedAt), nullableActionTime(project.QuotaResumeAt),
		nullableActionTime(project.ResourceWaitSince),
		nullableActionString(project.ResourceWaitReason), nullableActionString(project.ResourceWaitDetail),
		project.ResourceWaitAttempts,
		nullableActionString(project.DelegateSource.AppID),
		nullableActionString(project.DelegateSource.DisplayName),
		nullableActionString(project.DelegateMode),
		nullableActionString(project.Brief),
		nullableActionString(project.CallerSkill),
		nullableActionString(project.FinalAnswer),
		nullableActionString(project.FieldNotes),
	)
	if actionRuntimeDuplicate(err) {
		return ActionProject{}, errActionRuntimeConflict
	}
	if err != nil {
		return ActionProject{}, err
	}
	return project, nil
}

func (r *mysqlActionRuntimeRepo) GetProject(
	ctx context.Context,
	owner, id string,
) (ActionProject, bool, error) {
	project, err := scanActionProject(r.pg.db.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE owner=? AND id=? AND storage_deleting=0`,
		owner, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ActionProject{}, false, nil
	}
	if err != nil {
		return ActionProject{}, false, err
	}
	return project, true, nil
}

func (r *mysqlActionRuntimeRepo) FindProjectBySession(
	ctx context.Context,
	owner, sessionID string,
) (ActionProject, bool, error) {
	if owner == "" || sessionID == "" {
		return ActionProject{}, false, nil
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionProjectCols+`
		   FROM action_projects
		  WHERE owner=? AND orchestrator_session_id=? AND storage_deleting=0
		  ORDER BY id LIMIT 2`,
		owner, sessionID,
	)
	if err != nil {
		return ActionProject{}, false, err
	}
	defer rows.Close()
	var project ActionProject
	count := 0
	for rows.Next() {
		project, err = scanActionProject(rows)
		if err != nil {
			return ActionProject{}, false, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return ActionProject{}, false, err
	}
	if count > 1 {
		return ActionProject{}, false, errActionRuntimeConflict
	}
	return project, count == 1, nil
}

func (r *mysqlActionRuntimeRepo) UpdateProject(
	ctx context.Context,
	project ActionProject,
) (ActionProject, error) {
	normalizeActionProject(&project)
	if !validActionProject(project) || project.Revision == 0 {
		return ActionProject{}, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionProject{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanActionProject(tx.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		project.ID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && current.Owner != project.Owner) {
		return ActionProject{}, errActionRuntimeNotFound
	}
	if err != nil {
		return ActionProject{}, err
	}
	if current.Revision != project.Revision {
		return ActionProject{}, errActionRuntimeConflict
	}
	if !current.CreatedAt.Equal(project.CreatedAt) ||
		!reflect.DeepEqual(current.OrchestratorSnapshot, project.OrchestratorSnapshot) ||
		current.LimitsSnapshot != project.LimitsSnapshot ||
		current.CallerSkill != project.CallerSkill ||
		!actionProjectDelegateModeTransitionAllowed(current.DelegateMode, project.DelegateMode) ||
		(current.OrchestratorSessionID != "" &&
			current.OrchestratorSessionID != project.OrchestratorSessionID) ||
		!actionProjectStateTransitionAllowed(current.State, project.State) {
		return ActionProject{}, errActionRuntimeInvalid
	}
	contextJSON, contractJSON, orchestratorJSON, limitsJSON, err := encodeActionProjectJSON(project)
	if err != nil {
		return ActionProject{}, err
	}
	project.Revision++
	project.UpdatedAt = time.Now().UTC()
	result, err := tx.ExecContext(ctx,
		`UPDATE action_projects
		    SET title=?, objective=?, context_refs_json=?, contract_ref_json=?,
		        orchestrator_snapshot_json=?, limits_snapshot_json=?, orchestrator_session_id=?, state=?,
		        revision=?, updated_at=?, quota_paused_at=?, quota_resume_at=?,
		        resource_wait_since=?, resource_wait_reason=?, resource_wait_detail=?,
		        resource_wait_attempts=?,
		        delegate_app_id=?, delegate_display_name=?, delegate_mode=?, brief=?, caller_skill=?,
		        final_answer=?, field_notes=?
		  WHERE id=? AND owner=? AND revision=?`,
		project.Title, project.Objective, contextJSON, contractJSON, orchestratorJSON, limitsJSON,
		project.OrchestratorSessionID, project.State, project.Revision, project.UpdatedAt,
		nullableActionTime(project.QuotaPausedAt), nullableActionTime(project.QuotaResumeAt),
		nullableActionTime(project.ResourceWaitSince),
		nullableActionString(project.ResourceWaitReason), nullableActionString(project.ResourceWaitDetail),
		project.ResourceWaitAttempts,
		nullableActionString(project.DelegateSource.AppID),
		nullableActionString(project.DelegateSource.DisplayName),
		nullableActionString(project.DelegateMode),
		nullableActionString(project.Brief),
		nullableActionString(project.CallerSkill),
		nullableActionString(project.FinalAnswer),
		nullableActionString(project.FieldNotes),
		project.ID, project.Owner, current.Revision,
	)
	if err != nil {
		return ActionProject{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return ActionProject{}, err
	}
	if affected != 1 {
		return ActionProject{}, errActionRuntimeConflict
	}
	if err := tx.Commit(); err != nil {
		return ActionProject{}, err
	}
	if !actionProjectTerminal(current.State) && actionProjectTerminal(project.State) {
		fireActionProjectTerminalHook(&r.terminalHook, project.Owner, project.ID)
	}
	return project, nil
}

func (r *mysqlActionRuntimeRepo) RetargetProject(
	ctx context.Context,
	owner, id string,
	snapshot ActionOrchestratorSnapshot,
	expectedRevision uint64,
) (ActionProject, error) {
	if expectedRevision == 0 {
		return ActionProject{}, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionProject{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanActionProject(tx.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`, id,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && current.Owner != owner) {
		return ActionProject{}, errActionRuntimeNotFound
	}
	if err != nil {
		return ActionProject{}, err
	}
	if current.Revision != expectedRevision {
		return ActionProject{}, errActionRuntimeConflict
	}
	next, err := retargetedActionProject(current, snapshot)
	if err != nil {
		return ActionProject{}, err
	}
	orchestratorJSON, err := encodeActionJSON(next.OrchestratorSnapshot)
	if err != nil {
		return ActionProject{}, err
	}
	next.Revision++
	next.UpdatedAt = sqlx.CanonicalTime(time.Now())
	result, err := tx.ExecContext(ctx,
		`UPDATE action_projects
		    SET orchestrator_snapshot_json=?, revision=?, updated_at=?
		  WHERE id=? AND owner=? AND revision=?`,
		orchestratorJSON, next.Revision, next.UpdatedAt, next.ID, next.Owner, current.Revision,
	)
	if err != nil {
		return ActionProject{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return ActionProject{}, err
	}
	if affected != 1 {
		return ActionProject{}, errActionRuntimeConflict
	}
	if err := tx.Commit(); err != nil {
		return ActionProject{}, err
	}
	return next, nil
}

func (r *mysqlActionRuntimeRepo) DeleteProject(
	ctx context.Context,
	owner, id string,
	expectedRevision uint64,
) error {
	owner = strings.TrimSpace(owner)
	id = strings.TrimSpace(id)
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(id, 64) || expectedRevision == 0 {
		return errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var currentOwner, state string
	var revision uint64
	err = tx.QueryRowContext(ctx,
		`SELECT owner, state, revision FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`, id,
	).Scan(&currentOwner, &state, &revision)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && currentOwner != owner) {
		return errActionRuntimeNotFound
	}
	if err != nil {
		return err
	}
	if revision != expectedRevision {
		return errActionRuntimeConflict
	}
	if !actionProjectTerminal(state) {
		return errActionRuntimeInvalid
	}
	var hasBytes bool
	query := `SELECT EXISTS(SELECT 1 FROM action_images WHERE owner=? AND project_id=?)
 OR EXISTS(SELECT 1 FROM work_orders WHERE owner=? AND project_id=?)
 OR EXISTS(SELECT 1 FROM artifact_refs WHERE owner=? AND project_id=?)`
	args := []any{owner, id, owner, id, owner, id}
	if r.trash != nil && r.trash.handlers["project_purge"].Stage != nil {
		query += " OR EXISTS(SELECT 1 FROM storage_purge_jobs WHERE owner=? AND project_id=?)"
		args = append(args, owner, id)
	}
	if err = tx.QueryRowContext(ctx, query, args...).Scan(&hasBytes); err != nil {
		return err
	}
	if hasBytes {
		if _, err = tx.ExecContext(ctx, "UPDATE action_projects SET storage_deleting=1 WHERE owner=? AND id=?", owner, id); err != nil {
			return err
		}
		if r.trash == nil {
			return storageErr("storage_invalid_request")
		}
		if _, err = r.trash.previewStorageTx(ctx, tx, owner, "user", owner, "purge", []storageSelection{{Kind: "project_purge", ID: id}}, false); err != nil {
			return err
		}
		// Hide the project as before, retaining source rows until its separate
		// permanent-deletion decision is confirmed. No physical purge is queued.
	} else {
		if _, err = tx.ExecContext(ctx, "DELETE FROM action_projects WHERE id=? AND owner=? AND revision=?", id, owner, expectedRevision); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (r *mysqlActionRuntimeRepo) ListProjects(ctx context.Context, owner string, limit int) ([]ActionProject, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	page, err := r.ListProjectPage(ctx, owner, ActionProjectPageQuery{Limit: limit})
	return page.Projects, err
}

// ListProjectsAwaitingLeadSettlement：id 是主键，键集游标 `id > ?` 走主键范围扫描；状态与领队会话号在库里粗筛，
// 终态行动不进候选。没有为此加索引或迁移——候选表是按 id 顺序读的小表，且每轮只读一页。
func (r *mysqlActionRuntimeRepo) ListProjectsAwaitingLeadSettlement(
	ctx context.Context,
	afterID string,
	limit int,
) ([]ActionProject, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionProjectCols+`
		   FROM action_projects
		  WHERE id > ?
		    AND state IN (?, ?, ?)
		    AND orchestrator_session_id <> ''
		    AND LEFT(orchestrator_session_id, ?) <> ?
		  ORDER BY id LIMIT ?`,
		afterID, ActionProjectRunning, ActionProjectWaitingDecision, ActionProjectPaused,
		len(delegateDecisionSessionPrefix), delegateDecisionSessionPrefix, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActionProject, 0)
	for rows.Next() {
		project, scanErr := scanActionProject(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, project)
	}
	return out, rows.Err()
}

// workOrderScanFields 是 workOrderCols 的列数。
//
// 🔴 ListQueuedWorkOrders 里手写了一份 scan（它要多扫一个 last_dispatched_at），
// 加列时那一份不会自动跟上。这个常量与下面那条守卫让不同步在**跑到那一行之前**就暴露，
// 而不是等真库门——不带 DSN 的本地全量对这类错误一路全绿（2026-09-03 实撞）。
const workOrderScanFields = 38

const workOrderCols = `id, owner, project_id, plan_node_id, parent_id, dependency_ids_json, delegated_task_id,
	objective, caller_skill, scope_json, acceptance_criteria_json, target_machine, target_agent,
	model, effort, attended, unapplied_options, action_scopes_json,
	plan_revision, planned_machine, planned_agent, workspace, workspace_source, resource_plan_json, caller_intent_json, mode,
	session_id, attempt, manual_retries, state, cancel_reason, result_schema, result_contract, result_required, idempotency_key, revision, created_at, updated_at`

// actionSQLColumnCount 数一段列清单里有几列。
func actionSQLColumnCount(cols string) int {
	return strings.Count(cols, ",") + 1
}

// unappliedOptionsDBValue 把「没生效的可选项」编成可空 JSON：没有就是 NULL，
// 不写一个空数组——「跑完了，没有任何一项没生效」与「还没跑」在库里要看得出区别。
func unappliedOptionsDBValue(order WorkOrder) any {
	if len(order.UnappliedOptions) == 0 {
		return nil
	}
	raw, err := json.Marshal(order.UnappliedOptions)
	if err != nil {
		return nil
	}
	return raw
}

func decodeUnappliedOptions(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// actionScopesDBValue 把动作面编成可空 JSON。
//
// 与 unappliedOptionsDBValue 同样的取舍：没声明就是 NULL，不写空数组——
// 「领队说了这一步只读」与「领队没说」在库里要看得出区别，前者可以据此校验，后者得回落推断。
func actionScopesDBValue(order WorkOrder) any {
	scopes := wire.NormalizeActionScopes(order.ActionScopes)
	if len(scopes) == 0 {
		return nil
	}
	raw, err := json.Marshal(scopes)
	if err != nil {
		return nil
	}
	return raw
}

// callerIntentDBValue 把调用方声明编成可空 JSON。
//
// 与 actionScopesDBValue 同样的取舍：没声明就是 NULL，不写一个空对象——
// 「调用方说了这一步不做关键动作」与「调用方没说」在库里要看得出区别。
func callerIntentDBValue(order WorkOrder) any {
	if emptyWorkOrderCallerIntent(order.CallerIntent) {
		return nil
	}
	raw, err := json.Marshal(order.CallerIntent)
	if err != nil {
		return nil
	}
	return raw
}

// workspaceSourceOrCaller 把库里的空值读成 caller。
//
// 存量工单此列为 NULL，路径由调用方固定。
// 读成空串会让「本版之前的工单」和「本版某处忘了写来源」在库里长得一样。
func workspaceSourceOrCaller(raw sql.NullString) string {
	if value := strings.TrimSpace(raw.String); value != "" {
		return value
	}
	return WorkspaceSourceCaller
}

func resultContractDBValue(order WorkOrder) any {
	if !order.ResultDeclared {
		return nil
	}
	return order.ResultContract
}

func qualifyActionColumns(columns, alias string) string {
	parts := strings.Split(columns, ",")
	for i := range parts {
		parts[i] = alias + "." + strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, ", ")
}

func scanWorkOrder(row interface{ Scan(...any) error }) (WorkOrder, error) {
	var order WorkOrder
	var planNodeID, parentID, delegatedTaskID, callerSkill, resultContract, cancelReason sql.NullString
	var workspaceSource sql.NullString
	var dependencyJSON, scopeJSON, acceptanceJSON, resourcePlanJSON, unappliedRaw, actionScopesRaw []byte
	var callerIntentJSON []byte
	if err := row.Scan(
		&order.ID,
		&order.Owner,
		&order.ProjectID,
		&planNodeID,
		&parentID,
		&dependencyJSON,
		&delegatedTaskID,
		&order.Objective,
		&callerSkill,
		&scopeJSON,
		&acceptanceJSON,
		&order.TargetMachine,
		&order.TargetAgent,
		&order.Model, &order.Effort, &order.Attended, &unappliedRaw, &actionScopesRaw,
		&order.PlanRevision, &order.PlannedMachine, &order.PlannedAgent,
		&order.Workspace, &workspaceSource,
		&resourcePlanJSON,
		&callerIntentJSON,
		&order.Mode,
		&order.SessionID,
		&order.Attempt,
		&order.ManualRetries,
		&order.State,
		&cancelReason,
		&order.ResultSchema,
		&resultContract,
		&order.ResultRequired,
		&order.IdempotencyKey,
		&order.Revision,
		&order.CreatedAt,
		&order.UpdatedAt,
	); err != nil {
		return WorkOrder{}, err
	}
	order.PlanNodeID = planNodeID.String
	order.ParentID = parentID.String
	order.DelegatedTaskID = delegatedTaskID.String
	order.CallerSkill = callerSkill.String
	order.CancelReason = cancelReason.String
	// 存量工单没有这一列：它们确实都是调用方给的路径，读成 caller 而不是空串——
	// 空串在校验里合法，会让「历史数据」与「本版某处忘了写」看起来一模一样。
	order.WorkspaceSource = workspaceSourceOrCaller(workspaceSource)
	order.ResultDeclared = resultContract.Valid
	order.ResultContract = resultContract.String
	if err := json.Unmarshal(dependencyJSON, &order.DependencyIDs); err != nil {
		return WorkOrder{}, fmt.Errorf("decode work order dependencies: %w", err)
	}
	if err := json.Unmarshal(scopeJSON, &order.Scope); err != nil {
		return WorkOrder{}, fmt.Errorf("decode work order scope: %w", err)
	}
	if err := json.Unmarshal(acceptanceJSON, &order.AcceptanceCriteria); err != nil {
		return WorkOrder{}, fmt.Errorf("decode work order acceptance criteria: %w", err)
	}
	if len(resourcePlanJSON) > 0 {
		if err := json.Unmarshal(resourcePlanJSON, &order.ResourcePlan); err != nil {
			return WorkOrder{}, fmt.Errorf("decode work order resource plan: %w", err)
		}
	}
	// 存量工单这一列是 NULL：读回来就是空声明，与「本版收到一条没带声明的委托」同形。
	// 两者本来就该同形——它们都表示「调用方没说这一步会做哪些关键动作」。
	if len(callerIntentJSON) > 0 {
		if err := json.Unmarshal(callerIntentJSON, &order.CallerIntent); err != nil {
			return WorkOrder{}, fmt.Errorf("decode work order caller intent: %w", err)
		}
	}
	order.UnappliedOptions = decodeUnappliedOptions(unappliedRaw)
	order.ActionScopes = wire.NormalizeActionScopes(decodeUnappliedOptions(actionScopesRaw))
	if order.Revision == 0 || !validWorkOrder(order) {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	return order, nil
}

func encodeWorkOrderJSON(order WorkOrder) ([]byte, []byte, []byte, []byte, error) {
	dependencyJSON, err := encodeActionJSON(order.DependencyIDs)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	scopeJSON, err := encodeActionJSON(order.Scope)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	acceptanceJSON, err := encodeActionJSON(order.AcceptanceCriteria)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	resourcePlanJSON, err := encodeActionJSON(order.ResourcePlan)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return dependencyJSON, scopeJSON, acceptanceJSON, resourcePlanJSON, nil
}

func nullableActionID(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (r *mysqlActionRuntimeRepo) CreateWorkOrder(
	ctx context.Context,
	order WorkOrder,
) (WorkOrder, bool, error) {
	if !normalizeWorkOrder(&order) ||
		order.Revision != 0 ||
		order.Attempt != 0 ||
		order.State != WorkOrderQueued ||
		order.SessionID != "" ||
		!validWorkOrder(order) {
		return WorkOrder{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var projectOwner string
	if err := tx.QueryRowContext(ctx,
		`SELECT owner FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		order.ProjectID,
	).Scan(&projectOwner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WorkOrder{}, false, errActionRuntimeInvalid
		}
		return WorkOrder{}, false, err
	}
	if projectOwner != order.Owner {
		return WorkOrder{}, false, errActionRuntimeInvalid
	}

	existing, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+`
		   FROM work_orders WHERE owner=? AND project_id=? AND idempotency_key=? FOR UPDATE`,
		order.Owner, order.ProjectID, order.IdempotencyKey,
	))
	switch {
	case err == nil:
		if !workOrderIdempotentIntentEqual(existing, order) {
			return WorkOrder{}, false, errActionRuntimeConflict
		}
		return existing, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return WorkOrder{}, false, err
	}

	checkOrderRef := func(id string) error {
		var owner, projectID string
		err := tx.QueryRowContext(ctx,
			`SELECT owner, project_id FROM work_orders WHERE id=? FOR UPDATE`,
			id,
		).Scan(&owner, &projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return errActionRuntimeInvalid
		}
		if err != nil {
			return err
		}
		if owner != order.Owner || projectID != order.ProjectID {
			return errActionRuntimeInvalid
		}
		return nil
	}
	if order.ParentID != "" {
		if err := checkOrderRef(order.ParentID); err != nil {
			return WorkOrder{}, false, err
		}
	}
	for _, dependencyID := range order.DependencyIDs {
		if err := checkOrderRef(dependencyID); err != nil {
			return WorkOrder{}, false, err
		}
	}
	if order.DelegatedTaskID != "" {
		var delegatedOwner string
		if err := tx.QueryRowContext(ctx,
			`SELECT owner FROM delegated_task WHERE id=? FOR UPDATE`,
			order.DelegatedTaskID,
		).Scan(&delegatedOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return WorkOrder{}, false, errActionRuntimeInvalid
			}
			return WorkOrder{}, false, err
		}
		if delegatedOwner != order.Owner {
			return WorkOrder{}, false, errActionRuntimeInvalid
		}
	}

	dependencyJSON, scopeJSON, acceptanceJSON, resourcePlanJSON, err := encodeWorkOrderJSON(order)
	if err != nil {
		return WorkOrder{}, false, err
	}
	now := sqlx.CanonicalTime(time.Now())
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	} else {
		order.CreatedAt = sqlx.CanonicalTime(order.CreatedAt)
	}
	order.UpdatedAt = order.CreatedAt
	order.Revision = 1
	_, err = tx.ExecContext(ctx,
		`INSERT INTO work_orders
		   (id, owner, project_id, plan_node_id, parent_id, dependency_ids_json, delegated_task_id,
		    objective, caller_skill, scope_json, acceptance_criteria_json, target_machine, target_agent,
		    model, effort, attended, unapplied_options, action_scopes_json,
		    plan_revision, planned_machine, planned_agent, workspace, workspace_source,
		    resource_plan_json, caller_intent_json,
		    mode, session_id, attempt, manual_retries, state, result_schema, result_contract, result_required,
		    idempotency_key, revision, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0,?,?,?,?,?,1,?,?)`,
		order.ID, order.Owner, order.ProjectID, nullableActionID(order.PlanNodeID),
		nullableActionID(order.ParentID), dependencyJSON,
		nullableActionID(order.DelegatedTaskID), order.Objective, nullableActionString(order.CallerSkill), scopeJSON, acceptanceJSON,
		order.TargetMachine, order.TargetAgent,
		order.Model, order.Effort, order.Attended, unappliedOptionsDBValue(order),
		actionScopesDBValue(order),
		order.PlanRevision, order.PlannedMachine, order.PlannedAgent,
		order.Workspace, nullableActionString(order.WorkspaceSource), resourcePlanJSON,
		callerIntentDBValue(order), order.Mode, order.SessionID,
		order.State, order.ResultSchema, resultContractDBValue(order), order.ResultRequired,
		order.IdempotencyKey, order.CreatedAt, order.UpdatedAt,
	)
	if actionRuntimeDuplicate(err) {
		return WorkOrder{}, false, errActionRuntimeConflict
	}
	if err != nil {
		return WorkOrder{}, false, err
	}
	if err := bindPlanNodeTx(ctx, tx, order, order.CreatedAt); err != nil {
		return WorkOrder{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, false, err
	}
	return order, true, nil
}

func (r *mysqlActionRuntimeRepo) CreatePlannedWorkOrder(
	ctx context.Context,
	order WorkOrder,
	expectedProjectRevision uint64,
) (WorkOrder, bool, uint64, error) {
	if !normalizeWorkOrder(&order) ||
		order.Revision != 0 ||
		order.Attempt != 0 ||
		order.State != WorkOrderQueued ||
		order.SessionID != "" ||
		expectedProjectRevision == 0 ||
		!validWorkOrder(order) {
		return WorkOrder{}, false, 0, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var projectOwner, projectState string
	var projectRevision uint64
	if err := tx.QueryRowContext(ctx,
		`SELECT owner, state, revision
		   FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		order.ProjectID,
	).Scan(&projectOwner, &projectState, &projectRevision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WorkOrder{}, false, 0, errActionRuntimeInvalid
		}
		return WorkOrder{}, false, 0, err
	}
	if projectOwner != order.Owner {
		return WorkOrder{}, false, 0, errActionRuntimeInvalid
	}

	existing, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+`
		   FROM work_orders
		  WHERE owner=? AND project_id=? AND idempotency_key=?
		  FOR UPDATE`,
		order.Owner, order.ProjectID, order.IdempotencyKey,
	))
	switch {
	case err == nil:
		if !workOrderIdempotentIntentEqual(existing, order) {
			return WorkOrder{}, false, 0, errActionRuntimeConflict
		}
		return existing, false, projectRevision, tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return WorkOrder{}, false, 0, err
	}
	if projectState != ActionProjectRunning ||
		projectRevision != expectedProjectRevision {
		return WorkOrder{}, false, 0, errActionRuntimeConflict
	}

	checkOrderRef := func(id string) error {
		var owner, projectID string
		err := tx.QueryRowContext(ctx,
			`SELECT owner, project_id FROM work_orders WHERE id=? FOR UPDATE`,
			id,
		).Scan(&owner, &projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return errActionRuntimeInvalid
		}
		if err != nil {
			return err
		}
		if owner != order.Owner || projectID != order.ProjectID {
			return errActionRuntimeInvalid
		}
		return nil
	}
	if order.ParentID != "" {
		if err := checkOrderRef(order.ParentID); err != nil {
			return WorkOrder{}, false, 0, err
		}
	}
	for _, dependencyID := range order.DependencyIDs {
		if err := checkOrderRef(dependencyID); err != nil {
			return WorkOrder{}, false, 0, err
		}
	}
	if order.DelegatedTaskID != "" {
		var delegatedOwner string
		if err := tx.QueryRowContext(ctx,
			`SELECT owner FROM delegated_task WHERE id=? FOR UPDATE`,
			order.DelegatedTaskID,
		).Scan(&delegatedOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return WorkOrder{}, false, 0, errActionRuntimeInvalid
			}
			return WorkOrder{}, false, 0, err
		}
		if delegatedOwner != order.Owner {
			return WorkOrder{}, false, 0, errActionRuntimeInvalid
		}
	}

	dependencyJSON, scopeJSON, acceptanceJSON, resourcePlanJSON, err := encodeWorkOrderJSON(order)
	if err != nil {
		return WorkOrder{}, false, 0, err
	}
	now := sqlx.CanonicalTime(time.Now())
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	} else {
		order.CreatedAt = sqlx.CanonicalTime(order.CreatedAt)
	}
	order.UpdatedAt = order.CreatedAt
	order.Revision = 1
	_, err = tx.ExecContext(ctx,
		`INSERT INTO work_orders
		   (id, owner, project_id, plan_node_id, parent_id, dependency_ids_json, delegated_task_id,
		    objective, caller_skill, scope_json, acceptance_criteria_json, target_machine, target_agent,
		    model, effort, attended, unapplied_options, action_scopes_json,
		    plan_revision, planned_machine, planned_agent, workspace, workspace_source,
		    resource_plan_json, caller_intent_json,
		    mode, session_id, attempt, manual_retries, state, result_schema, result_contract, result_required,
		    idempotency_key, revision, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0,?,?,?,?,?,1,?,?)`,
		order.ID, order.Owner, order.ProjectID, nullableActionID(order.PlanNodeID),
		nullableActionID(order.ParentID), dependencyJSON,
		nullableActionID(order.DelegatedTaskID), order.Objective, nullableActionString(order.CallerSkill), scopeJSON, acceptanceJSON,
		order.TargetMachine, order.TargetAgent,
		order.Model, order.Effort, order.Attended, unappliedOptionsDBValue(order),
		actionScopesDBValue(order),
		order.PlanRevision, order.PlannedMachine, order.PlannedAgent,
		order.Workspace, nullableActionString(order.WorkspaceSource), resourcePlanJSON,
		callerIntentDBValue(order), order.Mode, order.SessionID,
		order.State, order.ResultSchema, resultContractDBValue(order), order.ResultRequired,
		order.IdempotencyKey, order.CreatedAt, order.UpdatedAt,
	)
	if actionRuntimeDuplicate(err) {
		return WorkOrder{}, false, 0, errActionRuntimeConflict
	}
	if err != nil {
		return WorkOrder{}, false, 0, err
	}
	if err := bindPlanNodeTx(ctx, tx, order, order.CreatedAt); err != nil {
		return WorkOrder{}, false, 0, err
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE action_projects
		    SET revision=revision+1, updated_at=?
		  WHERE id=? AND owner=? AND revision=? AND state=?`,
		now, order.ProjectID, order.Owner,
		expectedProjectRevision, ActionProjectRunning,
	)
	if err != nil {
		return WorkOrder{}, false, 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return WorkOrder{}, false, 0, err
	}
	if affected != 1 {
		return WorkOrder{}, false, 0, errActionRuntimeConflict
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, false, 0, err
	}
	return order, true, expectedProjectRevision + 1, nil
}

func (r *mysqlActionRuntimeRepo) GetWorkOrder(
	ctx context.Context,
	owner, id string,
) (WorkOrder, bool, error) {
	order, err := scanWorkOrder(r.pg.db.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE owner=? AND id=?`,
		owner, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkOrder{}, false, nil
	}
	if err != nil {
		return WorkOrder{}, false, err
	}
	return order, true, nil
}

func (r *mysqlActionRuntimeRepo) FindWorkOrderBySession(
	ctx context.Context,
	owner, sessionID string,
) (WorkOrder, bool, error) {
	if owner == "" || sessionID == "" {
		return WorkOrder{}, false, nil
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+workOrderCols+`
		   FROM work_orders
		  WHERE owner=? AND session_id=?
		  ORDER BY id LIMIT 2`,
		owner, sessionID,
	)
	if err != nil {
		return WorkOrder{}, false, err
	}
	defer rows.Close()
	var order WorkOrder
	count := 0
	for rows.Next() {
		order, err = scanWorkOrder(rows)
		if err != nil {
			return WorkOrder{}, false, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return WorkOrder{}, false, err
	}
	if count > 1 {
		return WorkOrder{}, false, errActionRuntimeConflict
	}
	return order, count == 1, nil
}

func (r *mysqlActionRuntimeRepo) UpdateWorkOrder(
	ctx context.Context,
	order WorkOrder,
) (WorkOrder, error) {
	if !normalizeWorkOrder(&order) || !validWorkOrder(order) || order.Revision == 0 {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		order.ID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && current.Owner != order.Owner) {
		return WorkOrder{}, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, err
	}
	if current.Revision != order.Revision {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if !workOrderImmutableEqual(current, order) ||
		!workOrderResourcePlanTransitionAllowed(current.ResourcePlan, order.ResourcePlan) ||
		!workOrderStateTransitionAllowed(current.State, order.State) ||
		!validWorkOrderAttemptTransition(current, order) ||
		!validWorkOrderSessionTransition(current, order) ||
		!validWorkOrderTargetTransition(current, order) ||
		!validWorkOrderCancelReasonTransition(current, order) {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	order.Revision++
	order.UpdatedAt = time.Now().UTC()
	_, _, _, resourcePlanJSON, err := encodeWorkOrderJSON(order)
	if err != nil {
		return WorkOrder{}, err
	}
	result, err := tx.ExecContext(ctx,
		// target_machine / target_agent / workspace 此前**不在这条 UPDATE 里**。
		// 上面那道 validWorkOrderTargetTransition 认认真真校验了「派发前可以改派」，
		// 校验完却没有一列被写下去：route 选出的目标只活在返回的那个内存对象里，
		// 库里那一行还是建单时的默认目标。当次派发因此看起来是对的，而公平队列续跑、
		// 崩溃恢复、任何从库里重读工单的路径拿到的都是旧目标——
		// 「改派成功」与「改派被静默丢掉」在库里长得一模一样。
		`UPDATE work_orders
		    SET resource_plan_json=?, caller_intent_json=?, session_id=?, attempt=?, state=?, cancel_reason=?,
		        model=?, effort=?, attended=?, unapplied_options=?, action_scopes_json=?,
		        target_machine=?, target_agent=?, workspace=?, workspace_source=?,
		        revision=?, updated_at=?
		  WHERE id=? AND owner=? AND revision=?`,
		resourcePlanJSON, callerIntentDBValue(order), order.SessionID, order.Attempt, order.State,
		nullableActionString(order.CancelReason),
		order.Model, order.Effort, order.Attended, unappliedOptionsDBValue(order),
		actionScopesDBValue(order),
		order.TargetMachine, order.TargetAgent, order.Workspace,
		nullableActionString(order.WorkspaceSource),
		order.Revision, order.UpdatedAt,
		order.ID, order.Owner, current.Revision,
	)
	if err != nil {
		return WorkOrder{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return WorkOrder{}, err
	}
	if affected != 1 {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if err := syncBoundPlanNodeTx(ctx, tx, order, order.UpdatedAt); err != nil {
		return WorkOrder{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, err
	}
	return order, nil
}

func (r *mysqlActionRuntimeRepo) RequeueWorkOrder(
	ctx context.Context,
	owner, id string,
	expectedRevision uint64,
	now time.Time,
) (WorkOrder, error) {
	if owner == "" || id == "" || expectedRevision == 0 || now.IsZero() {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, err
	}
	defer func() { _ = tx.Rollback() }()
	order, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		id,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && order.Owner != owner) {
		return WorkOrder{}, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, err
	}
	if order.Revision != expectedRevision {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if order.State != WorkOrderDispatching {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	var activeClaimID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM resource_claims
		  WHERE owner=? AND work_order_id=? AND attempt=? AND lease_until>?
		  LIMIT 1 FOR UPDATE`,
		owner, id, order.Attempt, now,
	).Scan(&activeClaimID)
	if err == nil {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return WorkOrder{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM resource_claims
		  WHERE owner=? AND work_order_id=? AND attempt=? AND lease_until<=?`,
		owner, id, order.Attempt, now,
	); err != nil {
		return WorkOrder{}, err
	}
	order.State = WorkOrderQueued
	order.SessionID = ""
	order.Revision++
	order.UpdatedAt = now.UTC()
	result, err := tx.ExecContext(ctx,
		`UPDATE work_orders SET state=?, session_id=?, revision=?, updated_at=?
		  WHERE id=? AND owner=? AND revision=? AND state=?`,
		order.State, order.SessionID, order.Revision, order.UpdatedAt,
		order.ID, order.Owner, expectedRevision, WorkOrderDispatching,
	)
	if err != nil {
		return WorkOrder{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return WorkOrder{}, err
	}
	if affected != 1 {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if err := syncBoundPlanNodeTx(ctx, tx, order, order.UpdatedAt); err != nil {
		return WorkOrder{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, err
	}
	return order, nil
}

func (r *mysqlActionRuntimeRepo) RetryWorkOrder(
	ctx context.Context,
	owner, id string,
	expectedRevision uint64,
	now time.Time,
	manual bool,
) (WorkOrder, error) {
	if owner == "" || id == "" || expectedRevision == 0 || now.IsZero() {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, err
	}
	defer func() { _ = tx.Rollback() }()
	order, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		id,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && order.Owner != owner) {
		return WorkOrder{}, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, err
	}
	if order.Revision != expectedRevision {
		return WorkOrder{}, errActionRuntimeConflict
	}
	switch order.State {
	case WorkOrderChangesRequested, WorkOrderNeedsReview, WorkOrderBlocked, WorkOrderFailed:
	default:
		return WorkOrder{}, errActionRuntimeInvalid
	}
	var activeClaimID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM resource_claims
		  WHERE owner=? AND work_order_id=? AND attempt=? AND lease_until>?
		  LIMIT 1 FOR UPDATE`,
		owner, id, order.Attempt, now,
	).Scan(&activeClaimID)
	if err == nil {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return WorkOrder{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM resource_claims
		  WHERE owner=? AND work_order_id=? AND attempt=? AND lease_until<=?`,
		owner, id, order.Attempt, now,
	); err != nil {
		return WorkOrder{}, err
	}
	order.State = WorkOrderQueued
	order.SessionID = ""
	if manual {
		order.ManualRetries++
	}
	order.Revision++
	order.UpdatedAt = now.UTC()
	result, err := tx.ExecContext(ctx,
		`UPDATE work_orders SET state=?, session_id=?, manual_retries=?, revision=?, updated_at=?
		  WHERE id=? AND owner=? AND revision=?`,
		order.State, order.SessionID, order.ManualRetries, order.Revision, order.UpdatedAt,
		order.ID, order.Owner, expectedRevision,
	)
	if err != nil {
		return WorkOrder{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return WorkOrder{}, err
	}
	if affected != 1 {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if err := syncBoundPlanNodeTx(ctx, tx, order, order.UpdatedAt); err != nil {
		return WorkOrder{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, err
	}
	return order, nil
}

func (r *mysqlActionRuntimeRepo) ListWorkOrders(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]WorkOrder, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+workOrderCols+`
		   FROM work_orders
		  WHERE owner=? AND project_id=?
		  ORDER BY created_at, id LIMIT ?`,
		owner, projectID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, order)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) ListQueuedWorkOrders(
	ctx context.Context,
	owner string,
	limit int,
) ([]WorkOrder, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	if got := actionSQLColumnCount(workOrderCols); got != workOrderScanFields {
		// 加了列却没同步下面那份手写 scan：宁可在这里说清楚，也不要交出一个
		// 「公平队列永远读不出来」的运行时错误。
		return nil, fmt.Errorf(
			"work order columns changed to %d but the queued-list scan still reads %d",
			got, workOrderScanFields,
		)
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`WITH ranked_queue AS (
		   SELECT `+qualifyActionColumns(workOrderCols, "w")+`,
		          p.last_dispatched_at,
		          ROW_NUMBER() OVER (
		            PARTITION BY w.project_id ORDER BY w.created_at, w.id
		          ) AS queue_round,
		          MIN(w.created_at) OVER (PARTITION BY w.project_id) AS project_oldest
		     FROM work_orders w
		     JOIN action_projects p ON p.id=w.project_id
		    WHERE w.owner=? AND w.state=?
		 )
		 SELECT `+workOrderCols+`, last_dispatched_at
		   FROM ranked_queue
		  ORDER BY queue_round,
		           CASE WHEN last_dispatched_at IS NULL THEN 0 ELSE 1 END,
		           last_dispatched_at,
		           project_oldest,
		           project_id
		  LIMIT ?`,
		owner, WorkOrderQueued, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]WorkOrder, 0)
	for rows.Next() {
		var order WorkOrder
		var last sql.NullTime
		// scanWorkOrder cannot consume the trailing last_dispatched_at, so scan the order fields
		// into a small adapter that appends one destination.
		//
		// 🔴 这是 workOrderCols 的**手写副本**，加列时它不会自动跟上。
		// 2026-09-03 真库门实撞： 给工单加了 manual_retries，这里少扫一个，
		// 公平队列整个读不出来（`expected 36 destination arguments in Scan, not 35`），
		// 而不带 DSN 的本地全量一路全绿——上面那条列数守卫就是为了让它在**第一次跑**就炸。
		var planNodeID, parentID, delegatedTaskID, callerSkill, resultContract, cancelReason sql.NullString
		var workspaceSource sql.NullString
		var dependencyJSON, scopeJSON, acceptanceJSON, resourcePlanJSON, unappliedRaw, actionScopesRaw []byte
		var callerIntentJSON []byte
		if err := rows.Scan(
			&order.ID, &order.Owner, &order.ProjectID, &planNodeID, &parentID, &dependencyJSON, &delegatedTaskID,
			&order.Objective, &callerSkill, &scopeJSON, &acceptanceJSON, &order.TargetMachine, &order.TargetAgent,
			&order.Model, &order.Effort, &order.Attended, &unappliedRaw, &actionScopesRaw,
			&order.PlanRevision, &order.PlannedMachine, &order.PlannedAgent,
			&order.Workspace, &workspaceSource, &resourcePlanJSON, &callerIntentJSON,
			&order.Mode, &order.SessionID, &order.Attempt,
			&order.ManualRetries, &order.State, &cancelReason,
			&order.ResultSchema, &resultContract, &order.ResultRequired,
			&order.IdempotencyKey, &order.Revision, &order.CreatedAt, &order.UpdatedAt,
			&last,
		); err != nil {
			return nil, err
		}
		order.PlanNodeID = planNodeID.String
		order.ParentID = parentID.String
		order.DelegatedTaskID = delegatedTaskID.String
		order.CallerSkill = callerSkill.String
		order.CancelReason = cancelReason.String
		order.WorkspaceSource = workspaceSourceOrCaller(workspaceSource)
		order.ResultDeclared = resultContract.Valid
		order.ResultContract = resultContract.String
		if err := json.Unmarshal(dependencyJSON, &order.DependencyIDs); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(scopeJSON, &order.Scope); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(acceptanceJSON, &order.AcceptanceCriteria); err != nil {
			return nil, err
		}
		if len(resourcePlanJSON) > 0 {
			if err := json.Unmarshal(resourcePlanJSON, &order.ResourcePlan); err != nil {
				return nil, err
			}
		}
		if len(callerIntentJSON) > 0 {
			if err := json.Unmarshal(callerIntentJSON, &order.CallerIntent); err != nil {
				return nil, err
			}
		}
		order.UnappliedOptions = decodeUnappliedOptions(unappliedRaw)
		order.ActionScopes = wire.NormalizeActionScopes(decodeUnappliedOptions(actionScopesRaw))
		if !validWorkOrder(order) || order.Revision == 0 {
			return nil, errActionRuntimeInvalid
		}
		orders = append(orders, order)
		_ = last // selected for deterministic SQL ordering; the public WorkOrder does not expose it.
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return orders, nil
}

const resourceClaimCols = `id, owner, project_id, work_order_id, attempt, lease_owner,
	lease_until, created_at, updated_at`

const directResourceClaimCols = `id, owner, delegated_task_id, attempt, lease_owner,
	lease_until, created_at, updated_at`

func scanResourceClaim(row interface{ Scan(...any) error }) (ResourceClaim, error) {
	var claim ResourceClaim
	if err := row.Scan(
		&claim.ID,
		&claim.Owner,
		&claim.ProjectID,
		&claim.WorkOrderID,
		&claim.Attempt,
		&claim.LeaseOwner,
		&claim.LeaseUntil,
		&claim.CreatedAt,
		&claim.UpdatedAt,
	); err != nil {
		return ResourceClaim{}, err
	}
	return claim, nil
}

func scanDirectResourceClaim(row interface{ Scan(...any) error }) (ResourceClaim, error) {
	var claim ResourceClaim
	if err := row.Scan(
		&claim.ID,
		&claim.Owner,
		&claim.DelegatedTaskID,
		&claim.Attempt,
		&claim.LeaseOwner,
		&claim.LeaseUntil,
		&claim.CreatedAt,
		&claim.UpdatedAt,
	); err != nil {
		return ResourceClaim{}, err
	}
	return claim, nil
}

func loadResourceClaimDemands(
	ctx context.Context,
	queryer interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	},
	claimID string,
) ([]ResourceDemand, error) {
	rows, err := queryer.QueryContext(ctx,
		`SELECT resource_key, mode, units, capacity, cooldown_seconds
		   FROM resource_claim_demands WHERE claim_id=? ORDER BY resource_key`,
		claimID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ResourceDemand, 0)
	for rows.Next() {
		var demand ResourceDemand
		if err := rows.Scan(
			&demand.Key, &demand.Mode, &demand.Units, &demand.Capacity,
			&demand.CooldownSeconds,
		); err != nil {
			return nil, err
		}
		out = append(out, demand)
	}
	return out, rows.Err()
}

func loadDirectResourceClaimDemands(
	ctx context.Context,
	queryer interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	},
	claimID string,
) ([]ResourceDemand, error) {
	rows, err := queryer.QueryContext(ctx,
		`SELECT resource_key, mode, units, capacity, cooldown_seconds
		   FROM direct_resource_claim_demands WHERE claim_id=? ORDER BY resource_key`,
		claimID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ResourceDemand, 0)
	for rows.Next() {
		var demand ResourceDemand
		if err := rows.Scan(
			&demand.Key, &demand.Mode, &demand.Units, &demand.Capacity,
			&demand.CooldownSeconds,
		); err != nil {
			return nil, err
		}
		out = append(out, demand)
	}
	return out, rows.Err()
}

func loadActiveResourceDemandConflicts(
	ctx context.Context,
	tx *sql.Tx,
	owner string,
	now time.Time,
	excludeActionClaimID, excludeDirectClaimID string,
	demands []ResourceDemand,
) ([]ResourceClaim, error) {
	active := make([]ResourceClaim, 0)
	load := func(claimsTable, demandsTable, excludeID string) error {
		args := make([]any, 0, len(demands)+3)
		args = append(args, owner, now)
		exclude := ""
		if excludeID != "" {
			exclude = " AND c.id<>?"
			args = append(args, excludeID)
		}
		for _, demand := range demands {
			args = append(args, demand.Key)
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT d.resource_key, d.mode, d.units, d.capacity, d.cooldown_seconds
			   FROM `+claimsTable+` c
			   JOIN `+demandsTable+` d ON d.claim_id=c.id
			  WHERE c.owner=? AND c.lease_until>?`+exclude+`
			    AND d.resource_key IN (`+actionPlaceholders(len(demands))+`)
			  ORDER BY d.resource_key FOR UPDATE`,
			args...,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var demand ResourceDemand
			if err := rows.Scan(
				&demand.Key, &demand.Mode, &demand.Units, &demand.Capacity,
				&demand.CooldownSeconds,
			); err != nil {
				return err
			}
			active = append(active, ResourceClaim{Demands: []ResourceDemand{demand}})
		}
		return rows.Err()
	}
	if err := load("resource_claims", "resource_claim_demands", excludeActionClaimID); err != nil {
		return nil, err
	}
	if err := load("direct_resource_claims", "direct_resource_claim_demands", excludeDirectClaimID); err != nil {
		return nil, err
	}
	return active, nil
}

func loadResourceClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	query string,
	args ...any,
) (ResourceClaim, error) {
	claim, err := scanResourceClaim(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		return ResourceClaim{}, err
	}
	claim.Demands, err = loadResourceClaimDemands(ctx, tx, claim.ID)
	return claim, err
}

func actionPlaceholders(count int) string {
	return strings.TrimRight(strings.Repeat("?,", count), ",")
}

func (r *mysqlActionRuntimeRepo) TryAcquireClaim(
	ctx context.Context,
	claim ResourceClaim,
	now time.Time,
) (ResourceClaim, bool, error) {
	claim = cloneJSON(claim)
	for attempt := 0; ; attempt++ {
		acquired, ok, err := r.tryAcquireClaimOnce(ctx, claim, now)
		if err == nil || attempt >= 2 ||
			(!isMySQLErrorNumber(err, 1213) && !isMySQLErrorNumber(err, 1205)) {
			return acquired, ok, err
		}
	}
}

func (r *mysqlActionRuntimeRepo) TryAcquireSubjectClaim(ctx context.Context, claim ResourceClaim, now time.Time) (bool, error) {
	claim = cloneJSON(claim)
	if !normalizeResourceClaim(&claim) || !validResourceClaim(claim, now) || claim.DelegatedTaskID == "" {
		return false, errActionRuntimeInvalid
	}
	for attempt := 0; ; attempt++ {
		ok, err := r.tryAcquireSubjectClaimOnce(ctx, claim, now)
		if attempt >= 2 || (!isMySQLErrorNumber(err, 1213) && !isMySQLErrorNumber(err, 1205)) {
			return ok, err
		}
	}
}

func (r *mysqlActionRuntimeRepo) tryAcquireSubjectClaimOnce(ctx context.Context, claim ResourceClaim, now time.Time) (bool, error) {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	available, err := lockResourceClaimDemands(ctx, tx, claim, now)
	if err != nil || !available {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM direct_resource_claims
		WHERE owner=? AND delegated_task_id=? AND lease_until<=?`, claim.Owner, claim.DelegatedTaskID, now); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO direct_resource_claims
		(id,owner,delegated_task_id,attempt,lease_owner,lease_until,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?)`, claim.ID, claim.Owner, claim.DelegatedTaskID, claim.Attempt, claim.LeaseOwner, claim.LeaseUntil, now, now)
	if actionRuntimeDuplicate(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, demand := range claim.Demands {
		if _, err := tx.ExecContext(ctx, `INSERT INTO direct_resource_claim_demands
			(claim_id,resource_key,mode,units,capacity,cooldown_seconds) VALUES (?,?,?,?,?,?)`,
			claim.ID, demand.Key, demand.Mode, demand.Units, demand.Capacity, demand.CooldownSeconds); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE action_resource_locks SET last_acquired_at=? WHERE owner=? AND resource_key=?",
			now, claim.Owner, demand.Key); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func (r *mysqlActionRuntimeRepo) ReleaseSubjectClaim(ctx context.Context, owner, id string) error {
	_, err := r.pg.db.ExecContext(ctx, "DELETE FROM direct_resource_claims WHERE owner=? AND id=?", owner, id)
	return err
}

func lockResourceClaimDemands(ctx context.Context, tx *sql.Tx, claim ResourceClaim, now time.Time) (bool, error) {
	for _, demand := range claim.Demands {
		if _, err := tx.ExecContext(ctx,
			`INSERT IGNORE INTO action_resource_locks(owner, resource_key, created_at) VALUES(?,?,?)`,
			claim.Owner, demand.Key, now,
		); err != nil {
			return false, err
		}
	}
	keys := make([]any, 0, len(claim.Demands)+1)
	keys = append(keys, claim.Owner)
	for _, demand := range claim.Demands {
		keys = append(keys, demand.Key)
	}
	lockRows, err := tx.QueryContext(ctx,
		`SELECT resource_key, last_acquired_at FROM action_resource_locks
		  WHERE owner=? AND resource_key IN (`+actionPlaceholders(len(claim.Demands))+`)
		  ORDER BY resource_key FOR UPDATE`,
		keys...,
	)
	if err != nil {
		return false, err
	}
	locked := 0
	lastAcquired := make(map[string]sql.NullTime, len(claim.Demands))
	for lockRows.Next() {
		var key string
		var acquired sql.NullTime
		if err := lockRows.Scan(&key, &acquired); err != nil {
			_ = lockRows.Close()
			return false, err
		}
		lastAcquired[key] = acquired
		locked++
	}
	if closeErr := lockRows.Close(); closeErr != nil {
		return false, closeErr
	}
	if locked != len(claim.Demands) {
		return false, errActionRuntimeConflict
	}
	for _, demand := range claim.Demands {
		acquired := lastAcquired[demand.Key]
		if demand.CooldownSeconds > 0 && acquired.Valid &&
			now.Before(acquired.Time.Add(time.Duration(demand.CooldownSeconds)*time.Second)) {
			return false, nil
		}
	}

	active, err := loadActiveResourceDemandConflicts(
		ctx, tx, claim.Owner, now, "", "", claim.Demands,
	)
	if err != nil {
		return false, err
	}
	if resourceDemandsConflict(claim, active) {
		return false, nil
	}

	return true, nil
}

func (r *mysqlActionRuntimeRepo) tryAcquireClaimOnce(
	ctx context.Context,
	claim ResourceClaim,
	now time.Time,
) (ResourceClaim, bool, error) {
	if !normalizeResourceClaim(&claim) || !validResourceClaim(claim, now) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock order is project → work order → sorted resource keys. Besides validating owner before
	// any claim write, taking the project row first prevents two WorkOrders in one project from
	// deadlocking when the winner later advances last_dispatched_at while the loser waits on the
	// same resource sentinel.
	var projectOwner, projectState string
	if err := tx.QueryRowContext(ctx,
		`SELECT owner, state FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		claim.ProjectID,
	).Scan(&projectOwner, &projectState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResourceClaim{}, false, errActionRuntimeInvalid
		}
		return ResourceClaim{}, false, err
	}
	// 「等待名额」与 running 一样是活跃状态：认领只拒暂停与终态。
	if projectOwner != claim.Owner || !actionProjectDispatchable(projectState) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}

	var orderOwner, orderProject, orderState string
	var orderPlanNode sql.NullString
	var orderAttempt uint32
	var orderRevision uint64
	if err := tx.QueryRowContext(ctx,
		`SELECT owner, project_id, plan_node_id, attempt, state, revision FROM work_orders WHERE id=? FOR UPDATE`,
		claim.WorkOrderID,
	).Scan(&orderOwner, &orderProject, &orderPlanNode, &orderAttempt, &orderState, &orderRevision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResourceClaim{}, false, errActionRuntimeInvalid
		}
		return ResourceClaim{}, false, err
	}
	if orderOwner != claim.Owner || orderProject != claim.ProjectID {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}

	existing, err := loadResourceClaimTx(ctx, tx,
		`SELECT `+resourceClaimCols+` FROM resource_claims WHERE id=? FOR UPDATE`,
		claim.ID,
	)
	switch {
	case err == nil && existing.LeaseUntil.After(now):
		if resourceClaimIdentityEqual(existing, claim) &&
			orderAttempt == claim.Attempt &&
			(orderState == WorkOrderDispatching || orderState == WorkOrderRunning) {
			return existing, true, tx.Commit()
		}
		return ResourceClaim{}, false, errActionRuntimeConflict
	case err == nil:
		if _, err := tx.ExecContext(ctx, `DELETE FROM resource_claims WHERE id=?`, claim.ID); err != nil {
			return ResourceClaim{}, false, err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return ResourceClaim{}, false, err
	}
	if orderState != WorkOrderQueued || claim.Attempt != orderAttempt+1 {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}

	var activeAttemptClaim string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM resource_claims
		  WHERE work_order_id=? AND attempt=? AND lease_until>?
		  LIMIT 1 FOR UPDATE`,
		claim.WorkOrderID, claim.Attempt, now,
	).Scan(&activeAttemptClaim)
	if err == nil {
		return ResourceClaim{}, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ResourceClaim{}, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM resource_claims
		  WHERE work_order_id=? AND attempt=? AND lease_until<=?`,
		claim.WorkOrderID, claim.Attempt, now,
	); err != nil {
		return ResourceClaim{}, false, err
	}

	available, err := lockResourceClaimDemands(ctx, tx, claim, now)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	if !available {
		return ResourceClaim{}, false, tx.Commit()
	}

	claim.CreatedAt = now.UTC()
	claim.UpdatedAt = claim.CreatedAt
	_, err = tx.ExecContext(ctx,
		`INSERT INTO resource_claims
		   (id, owner, project_id, work_order_id, attempt, lease_owner, lease_until, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		claim.ID, claim.Owner, claim.ProjectID, claim.WorkOrderID, claim.Attempt,
		claim.LeaseOwner, claim.LeaseUntil, claim.CreatedAt, claim.UpdatedAt,
	)
	if actionRuntimeDuplicate(err) {
		return ResourceClaim{}, false, tx.Commit()
	}
	if err != nil {
		return ResourceClaim{}, false, err
	}
	for _, demand := range claim.Demands {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO resource_claim_demands
			   (claim_id, resource_key, mode, units, capacity, cooldown_seconds)
			 VALUES (?,?,?,?,?,?)`,
			claim.ID, demand.Key, demand.Mode, demand.Units, demand.Capacity,
			demand.CooldownSeconds,
		); err != nil {
			return ResourceClaim{}, false, err
		}
	}
	for _, demand := range claim.Demands {
		if _, err := tx.ExecContext(ctx,
			`UPDATE action_resource_locks
			    SET last_acquired_at=?
			  WHERE owner=? AND resource_key=?`,
			now, claim.Owner, demand.Key,
		); err != nil {
			return ResourceClaim{}, false, err
		}
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE work_orders
		    SET state=?, attempt=?, revision=revision+1, updated_at=?
		  WHERE id=? AND owner=? AND revision=? AND state=?`,
		WorkOrderDispatching, claim.Attempt, now,
		claim.WorkOrderID, claim.Owner, orderRevision, WorkOrderQueued,
	)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return ResourceClaim{}, false, err
	}
	if affected != 1 {
		return ResourceClaim{}, false, errActionRuntimeConflict
	}
	if err := syncBoundPlanNodeTx(ctx, tx, WorkOrder{
		ID: claim.WorkOrderID, Owner: claim.Owner, ProjectID: claim.ProjectID,
		PlanNodeID: orderPlanNode.String, State: WorkOrderDispatching,
	}, now); err != nil {
		return ResourceClaim{}, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE action_projects SET last_dispatched_at=? WHERE id=? AND owner=?`,
		now, claim.ProjectID, claim.Owner,
	); err != nil {
		return ResourceClaim{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ResourceClaim{}, false, err
	}
	return claim, true, nil
}

func (r *mysqlActionRuntimeRepo) RenewClaim(
	ctx context.Context,
	owner, claimID string,
	attempt uint32,
	leaseOwner string,
	leaseUntil, now time.Time,
) (ResourceClaim, bool, error) {
	for retry := 0; ; retry++ {
		claim, renewed, err := r.renewClaimOnce(
			ctx, owner, claimID, attempt, leaseOwner, leaseUntil, now,
		)
		if err == nil || retry >= 2 ||
			(!isMySQLErrorNumber(err, 1213) && !isMySQLErrorNumber(err, 1205)) {
			return claim, renewed, err
		}
	}
}

func (r *mysqlActionRuntimeRepo) renewClaimOnce(
	ctx context.Context,
	owner, claimID string,
	attempt uint32,
	leaseOwner string,
	leaseUntil, now time.Time,
) (ResourceClaim, bool, error) {
	if owner == "" || claimID == "" || attempt == 0 || leaseOwner == "" ||
		!leaseUntil.After(now) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	snapshot, err := scanResourceClaim(r.pg.db.QueryRowContext(ctx,
		`SELECT `+resourceClaimCols+` FROM resource_claims WHERE id=?`,
		claimID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ResourceClaim{}, false, nil
	}
	if err != nil {
		return ResourceClaim{}, false, err
	}
	snapshot.Demands, err = loadResourceClaimDemands(ctx, r.pg.db, snapshot.ID)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	if len(snapshot.Demands) == 0 {
		return ResourceClaim{}, false, nil
	}
	if snapshot.Owner != owner ||
		snapshot.Attempt != attempt ||
		snapshot.LeaseOwner != leaseOwner {
		return ResourceClaim{}, false, nil
	}

	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var projectOwner string
	if err := tx.QueryRowContext(ctx,
		`SELECT owner FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		snapshot.ProjectID,
	).Scan(&projectOwner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResourceClaim{}, false, nil
		}
		return ResourceClaim{}, false, err
	}
	var orderOwner, orderProject, orderState string
	var orderAttempt uint32
	if err := tx.QueryRowContext(ctx,
		`SELECT owner, project_id, attempt, state
		   FROM work_orders WHERE id=? FOR UPDATE`,
		snapshot.WorkOrderID,
	).Scan(&orderOwner, &orderProject, &orderAttempt, &orderState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResourceClaim{}, false, nil
		}
		return ResourceClaim{}, false, err
	}
	if projectOwner != owner ||
		orderOwner != owner ||
		orderProject != snapshot.ProjectID ||
		orderAttempt != attempt ||
		(orderState != WorkOrderDispatching &&
			orderState != WorkOrderRunning &&
			orderState != WorkOrderCancelled) {
		return ResourceClaim{}, false, nil
	}

	keys := make([]any, 0, len(snapshot.Demands)+1)
	keys = append(keys, owner)
	for _, demand := range snapshot.Demands {
		keys = append(keys, demand.Key)
	}
	lockRows, err := tx.QueryContext(ctx,
		`SELECT resource_key FROM action_resource_locks
		  WHERE owner=? AND resource_key IN (`+actionPlaceholders(len(snapshot.Demands))+`)
		  ORDER BY resource_key FOR UPDATE`,
		keys...,
	)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	locked := 0
	for lockRows.Next() {
		var key string
		if err := lockRows.Scan(&key); err != nil {
			_ = lockRows.Close()
			return ResourceClaim{}, false, err
		}
		locked++
	}
	if err := lockRows.Close(); err != nil {
		return ResourceClaim{}, false, err
	}
	if locked != len(snapshot.Demands) {
		return ResourceClaim{}, false, errActionRuntimeConflict
	}

	claim, err := loadResourceClaimTx(ctx, tx,
		`SELECT `+resourceClaimCols+` FROM resource_claims WHERE id=? FOR UPDATE`,
		claimID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ResourceClaim{}, false, nil
	}
	if err != nil {
		return ResourceClaim{}, false, err
	}
	if claim.Owner != owner ||
		claim.Attempt != attempt ||
		claim.LeaseOwner != leaseOwner ||
		!resourceClaimIdentityEqual(claim, snapshot) {
		return ResourceClaim{}, false, nil
	}
	if !leaseUntil.After(claim.LeaseUntil) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}

	active, err := loadActiveResourceDemandConflicts(
		ctx, tx, owner, now, claim.ID, "", claim.Demands,
	)
	if err != nil {
		return ResourceClaim{}, false, err
	}
	if resourceDemandsConflict(claim, active) {
		return ResourceClaim{}, false, nil
	}

	claim.LeaseUntil = leaseUntil.UTC()
	claim.UpdatedAt = now.UTC()
	if _, err := tx.ExecContext(ctx,
		`UPDATE resource_claims SET lease_until=?, updated_at=? WHERE id=?`,
		claim.LeaseUntil, claim.UpdatedAt, claim.ID,
	); err != nil {
		return ResourceClaim{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ResourceClaim{}, false, err
	}
	return claim, true, nil
}

func (r *mysqlActionRuntimeRepo) ReleaseClaim(
	ctx context.Context,
	owner, claimID string,
	attempt uint32,
	leaseOwner string,
) (bool, error) {
	if owner == "" || claimID == "" || attempt == 0 || leaseOwner == "" {
		return false, errActionRuntimeInvalid
	}
	result, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM resource_claims WHERE id=? AND owner=? AND attempt=? AND lease_owner=?`,
		claimID, owner, attempt, leaseOwner,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (r *mysqlActionRuntimeRepo) ListActiveClaims(
	ctx context.Context,
	owner string,
	now time.Time,
) ([]ResourceClaim, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+resourceClaimCols+`
		   FROM resource_claims
		  WHERE owner=? AND lease_until>?
		  ORDER BY created_at, id`,
		owner, now,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	claims := make([]ResourceClaim, 0)
	for rows.Next() {
		claim, scanErr := scanResourceClaim(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		claims = append(claims, claim)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range claims {
		claims[i].Demands, err = loadResourceClaimDemands(ctx, r.pg.db, claims[i].ID)
		if err != nil {
			return nil, err
		}
	}
	directRows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+directResourceClaimCols+`
		   FROM direct_resource_claims
		  WHERE owner=? AND lease_until>?
		  ORDER BY created_at, id`,
		owner, now,
	)
	if err != nil {
		return nil, err
	}
	direct := make([]ResourceClaim, 0)
	for directRows.Next() {
		claim, scanErr := scanDirectResourceClaim(directRows)
		if scanErr != nil {
			_ = directRows.Close()
			return nil, scanErr
		}
		direct = append(direct, claim)
	}
	if err := directRows.Close(); err != nil {
		return nil, err
	}
	for i := range direct {
		direct[i].Demands, err = loadDirectResourceClaimDemands(ctx, r.pg.db, direct[i].ID)
		if err != nil {
			return nil, err
		}
	}
	claims = append(claims, direct...)
	sort.Slice(claims, func(i, j int) bool {
		if claims[i].CreatedAt.Equal(claims[j].CreatedAt) {
			return claims[i].ID < claims[j].ID
		}
		return claims[i].CreatedAt.Before(claims[j].CreatedAt)
	})
	return claims, nil
}

func (r *mysqlActionRuntimeRepo) ListClaims(
	ctx context.Context,
	owner string,
	limit int,
) ([]ResourceClaim, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+resourceClaimCols+`
		   FROM resource_claims
		  WHERE owner=?
		  ORDER BY lease_until, id
		  LIMIT ?`,
		owner, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ResourceClaim, 0)
	for rows.Next() {
		claim, scanErr := scanResourceClaim(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, claim)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Demands, err = loadResourceClaimDemands(ctx, r.pg.db, out[i].ID)
		if err != nil {
			return nil, err
		}
	}
	directRows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+directResourceClaimCols+`
		   FROM direct_resource_claims
		  WHERE owner=?
		  ORDER BY lease_until, id
		  LIMIT ?`,
		owner, limit,
	)
	if err != nil {
		return nil, err
	}
	direct := make([]ResourceClaim, 0)
	for directRows.Next() {
		claim, scanErr := scanDirectResourceClaim(directRows)
		if scanErr != nil {
			_ = directRows.Close()
			return nil, scanErr
		}
		direct = append(direct, claim)
	}
	if err := directRows.Close(); err != nil {
		return nil, err
	}
	for i := range direct {
		direct[i].Demands, err = loadDirectResourceClaimDemands(ctx, r.pg.db, direct[i].ID)
		if err != nil {
			return nil, err
		}
	}
	out = append(out, direct...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].LeaseUntil.Equal(out[j].LeaseUntil) {
			return out[i].ID < out[j].ID
		}
		return out[i].LeaseUntil.Before(out[j].LeaseUntil)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *mysqlActionRuntimeRepo) DeleteAccount(ctx context.Context, owner string) error {
	if r.beforeAccountDelete != nil {
		if err := r.beforeAccountDelete(ctx, owner); err != nil {
			return err
		}
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// action_projects cascades through WorkOrder and ResourceClaim. The lock rows are durable
	// serialization sentinels rather than user data, so remove them explicitly on account purge.
	if _, err := tx.ExecContext(ctx, `DELETE FROM action_projects WHERE owner=?`, owner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM direct_resource_claims WHERE owner=?`, owner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM action_resource_locks WHERE owner=?`, owner); err != nil {
		return err
	}
	return tx.Commit()
}
