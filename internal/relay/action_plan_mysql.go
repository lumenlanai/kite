package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 计划与节点的持久实现。
//
// 修订链的存法是「每次修订一整份快照」：计划头一行 + 该修订下的全部节点行。读最新用
// `MAX(revision)`，读历史给具体号。一次行动的修订次数是个位数到几十，这点冗余换来的是
// 「那一版当时长什么样」永远说得清——diff 式存储省下的字节不值这个代价。

const actionPlanCols = `owner, project_id, revision, objective, origin, origin_detail, created_at,
	no_work_reason, op_notes_json`

const actionPlanNodeCols = `owner, project_id, plan_revision, node_id, title, objective,
	acceptance_criteria_json, concurrency_safe, model, effort, attended, action_scopes_json, task_kind, code_project_id, independent_review,
	recommended_targets_json, fallback_targets_json,
	depends_on_json, state, work_order_id, created_at, updated_at`

func scanActionPlan(scan func(...any) error) (ActionPlan, error) {
	var plan ActionPlan
	var originDetail sql.NullString
	var notes []byte
	if err := scan(
		&plan.Owner, &plan.ProjectID, &plan.Revision, &plan.Objective,
		&plan.Origin, &originDetail, &plan.CreatedAt, &plan.NoWorkReason, &notes,
	); err != nil {
		return ActionPlan{}, err
	}
	if len(notes) > 0 {
		if err := json.Unmarshal(notes, &plan.OpNotes); err != nil {
			return ActionPlan{}, err
		}
	}
	plan.OriginDetail = originDetail.String
	plan.CreatedAt = plan.CreatedAt.UTC()
	return plan, nil
}

// actionScopesNodeDBValue 把计划节点的动作面编成可空 JSON。
// 与工单那一侧同口径：没声明就是 NULL，不写空数组。
func actionScopesNodeDBValue(node ActionPlanNode) any {
	scopes := wire.NormalizeActionScopes(node.ActionScopes)
	if len(scopes) == 0 {
		return nil
	}
	raw, err := json.Marshal(scopes)
	if err != nil {
		return nil
	}
	return raw
}

func scanActionPlanNode(scan func(...any) error) (ActionPlanNode, error) {
	var node ActionPlanNode
	var acceptanceRaw, recommendedRaw, fallbackRaw, dependsRaw, actionScopesRaw []byte
	var workOrderID sql.NullString
	if err := scan(
		&node.Owner, &node.ProjectID, &node.PlanRevision, &node.ID, &node.Title, &node.Objective,
		&acceptanceRaw, &node.ConcurrencySafe, &node.Model, &node.Effort, &node.Attended,
		&actionScopesRaw, &node.TaskKind, &node.CodeProjectID, &node.IndependentReview,
		&recommendedRaw, &fallbackRaw,
		&dependsRaw, &node.State, &workOrderID, &node.CreatedAt, &node.UpdatedAt,
	); err != nil {
		return ActionPlanNode{}, err
	}
	node.WorkOrderID = workOrderID.String
	// 存量行的名字由迁移按 objective 首行补过一次；那一行本身就是空的（objective 以换行开头）
	// 时补不出东西来，读出来仍是空。界面上一个没有名字的步骤是读不懂的，就地兜一次。
	if node.Title == "" {
		node.Title = actionPlanNodeFallbackTitle(node.Objective)
	}
	for _, decode := range []struct {
		raw []byte
		dst any
	}{
		{acceptanceRaw, &node.AcceptanceCriteria},
		{recommendedRaw, &node.RecommendedTargets},
		{fallbackRaw, &node.FallbackTargets},
		{dependsRaw, &node.DependsOn},
		{actionScopesRaw, &node.ActionScopes},
	} {
		if len(decode.raw) == 0 {
			continue
		}
		if err := json.Unmarshal(decode.raw, decode.dst); err != nil {
			return ActionPlanNode{}, err
		}
	}
	node.ActionScopes = wire.NormalizeActionScopes(node.ActionScopes)
	node.CreatedAt = node.CreatedAt.UTC()
	node.UpdatedAt = node.UpdatedAt.UTC()
	return node, nil
}

func (r *mysqlActionRuntimeRepo) SaveActionPlanRevision(
	ctx context.Context,
	plan ActionPlan,
	nodes []ActionPlanNode,
	expectedRevision uint64,
) (ActionPlan, []ActionPlanNode, error) {
	if !normalizeActionPlan(&plan) {
		return ActionPlan{}, nil, errActionPlanInvalid
	}
	normalized, ok := normalizeActionPlanNodes(plan.Owner, plan.ProjectID, nodes)
	if !ok {
		return ActionPlan{}, nil, errActionPlanInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionPlan{}, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var projectOwner string
	err = tx.QueryRowContext(ctx,
		`SELECT owner FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`, plan.ProjectID,
	).Scan(&projectOwner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && projectOwner != plan.Owner) {
		return ActionPlan{}, nil, errActionRuntimeNotFound
	}
	if err != nil {
		return ActionPlan{}, nil, err
	}

	// 当前修订号在同一事务里取，配合上面的项目行锁——两个并发修订不会都以为自己是后续调整。
	var current sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=?`,
		plan.Owner, plan.ProjectID,
	).Scan(&current); err != nil {
		return ActionPlan{}, nil, err
	}
	currentRevision := uint64(0)
	if current.Valid && current.Int64 > 0 {
		currentRevision = uint64(current.Int64)
	}
	if currentRevision != expectedRevision {
		return ActionPlan{}, nil, errActionRuntimeConflict
	}

	now := time.Now().UTC()
	plan.Revision = currentRevision + 1
	plan.CreatedAt = now
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO action_plans (`+actionPlanCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		plan.Owner, plan.ProjectID, plan.Revision, plan.Objective,
		plan.Origin, nullableActionString(plan.OriginDetail), plan.CreatedAt,
		plan.NoWorkReason, planOpNotesJSON(plan.OpNotes),
	); err != nil {
		if actionRuntimeDuplicate(err) {
			return ActionPlan{}, nil, errActionRuntimeConflict
		}
		return ActionPlan{}, nil, err
	}

	for i := range normalized {
		node := &normalized[i]
		node.PlanRevision = plan.Revision
		if node.CreatedAt.IsZero() {
			node.CreatedAt = now
		}
		node.UpdatedAt = now
		acceptanceRaw, marshalErr := encodeActionJSON(node.AcceptanceCriteria)
		if marshalErr != nil {
			return ActionPlan{}, nil, marshalErr
		}
		recommendedRaw, marshalErr := encodeActionJSON(node.RecommendedTargets)
		if marshalErr != nil {
			return ActionPlan{}, nil, marshalErr
		}
		fallbackRaw, marshalErr := encodeActionJSON(node.FallbackTargets)
		if marshalErr != nil {
			return ActionPlan{}, nil, marshalErr
		}
		dependsRaw, marshalErr := encodeActionJSON(node.DependsOn)
		if marshalErr != nil {
			return ActionPlan{}, nil, marshalErr
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO action_plan_nodes (`+actionPlanNodeCols+`)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			node.Owner, node.ProjectID, node.PlanRevision, node.ID, node.Title, node.Objective,
			acceptanceRaw, node.ConcurrencySafe, node.Model, node.Effort, node.Attended,
			actionScopesNodeDBValue(*node), node.TaskKind, node.CodeProjectID,
			node.IndependentReview,
			recommendedRaw, fallbackRaw,
			dependsRaw, node.State, nullableActionString(node.WorkOrderID),
			node.CreatedAt, node.UpdatedAt,
		); err != nil {
			return ActionPlan{}, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ActionPlan{}, nil, err
	}
	return plan, normalized, nil
}

func (r *mysqlActionRuntimeRepo) GetActionPlan(
	ctx context.Context,
	owner, projectID string,
	revision uint64,
) (ActionPlan, []ActionPlanNode, bool, error) {
	if revision == 0 {
		var head sql.NullInt64
		if err := r.pg.db.QueryRowContext(ctx,
			`SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=?`,
			owner, projectID,
		).Scan(&head); err != nil {
			return ActionPlan{}, nil, false, err
		}
		if !head.Valid || head.Int64 <= 0 {
			return ActionPlan{}, nil, false, nil
		}
		revision = uint64(head.Int64)
	}
	plan, err := scanActionPlan(r.pg.db.QueryRowContext(ctx,
		`SELECT `+actionPlanCols+` FROM action_plans WHERE owner=? AND project_id=? AND revision=?`,
		owner, projectID, revision,
	).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ActionPlan{}, nil, false, nil
	}
	if err != nil {
		return ActionPlan{}, nil, false, err
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionPlanNodeCols+` FROM action_plan_nodes
		  WHERE owner=? AND project_id=? AND plan_revision=? ORDER BY node_id`,
		owner, projectID, revision,
	)
	if err != nil {
		return ActionPlan{}, nil, false, err
	}
	defer func() { _ = rows.Close() }()
	nodes := make([]ActionPlanNode, 0, 16)
	for rows.Next() {
		node, scanErr := scanActionPlanNode(rows.Scan)
		if scanErr != nil {
			return ActionPlan{}, nil, false, scanErr
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return ActionPlan{}, nil, false, err
	}
	return plan, nodes, true, nil
}

func (r *mysqlActionRuntimeRepo) ListActionPlanRevisions(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]ActionPlan, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionPlanCols+` FROM action_plans
		  WHERE owner=? AND project_id=? ORDER BY revision DESC LIMIT ?`,
		owner, projectID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]ActionPlan, 0, limit)
	for rows.Next() {
		plan, scanErr := scanActionPlan(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, plan)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) ListActionPlansPresence(
	ctx context.Context,
	owner string,
	projectIDs []string,
) (map[string]bool, error) {
	out := make(map[string]bool, len(projectIDs))
	if len(projectIDs) == 0 {
		// 没有候选就不发这次查询：一次「这几场里哪些有安排」的问题，问的是眼下这两三场，
		// 不该把这个账号历年全部行动的计划都扫一遍。
		return out, nil
	}
	args := make([]any, 0, len(projectIDs)+1)
	args = append(args, owner)
	placeholders := make([]string, 0, len(projectIDs))
	for _, projectID := range projectIDs {
		args = append(args, projectID)
		placeholders = append(placeholders, "?")
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT DISTINCT project_id FROM action_plans
		  WHERE owner=? AND project_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var projectID string
		if scanErr := rows.Scan(&projectID); scanErr != nil {
			return nil, scanErr
		}
		out[projectID] = true
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) UpdateActionPlanNodeState(
	ctx context.Context,
	owner, projectID, nodeID, state, workOrderID string,
	now time.Time,
) (ActionPlanNode, error) {
	if !validActionPlanNodeState(state) {
		return ActionPlanNode{}, errActionPlanInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionPlanNode{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// 执行状态永远只写在**最新修订**那一行上：历史修订是当时的快照，不该被后来的事实改写。
	var head sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=? FOR UPDATE`,
		owner, projectID,
	).Scan(&head); err != nil {
		return ActionPlanNode{}, err
	}
	if !head.Valid || head.Int64 <= 0 {
		return ActionPlanNode{}, errActionRuntimeNotFound
	}
	// 先读它现在的状态，按节点迁移表把关。
	var currentState string
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM action_plan_nodes
		  WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=? FOR UPDATE`,
		owner, projectID, head.Int64, nodeID,
	).Scan(&currentState); errors.Is(err, sql.ErrNoRows) {
		return ActionPlanNode{}, errActionRuntimeNotFound
	} else if err != nil {
		return ActionPlanNode{}, err
	}
	if !actionPlanNodeTransitionAllowed(currentState, state) {
		return ActionPlanNode{}, errActionPlanInvalid
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE action_plan_nodes
		    SET state=?, work_order_id=COALESCE(?, work_order_id), updated_at=?
		  WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=?`,
		state, nullableActionString(workOrderID), now.UTC(),
		owner, projectID, head.Int64, nodeID,
	); err != nil {
		return ActionPlanNode{}, err
	}
	node, err := scanActionPlanNode(tx.QueryRowContext(ctx,
		`SELECT `+actionPlanNodeCols+` FROM action_plan_nodes
		  WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=?`,
		owner, projectID, head.Int64, nodeID,
	).Scan)
	if err != nil {
		return ActionPlanNode{}, err
	}
	return node, tx.Commit()
}

func (r *mysqlActionRuntimeRepo) ResetActionPlanNode(
	ctx context.Context,
	owner, projectID, nodeID string,
	now time.Time,
) (ActionPlanNode, error) {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionPlanNode{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var head sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=? FOR UPDATE`,
		owner, projectID,
	).Scan(&head); err != nil {
		return ActionPlanNode{}, err
	}
	if !head.Valid || head.Int64 <= 0 {
		return ActionPlanNode{}, errActionRuntimeNotFound
	}
	var currentState string
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM action_plan_nodes
		  WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=? FOR UPDATE`,
		owner, projectID, head.Int64, nodeID,
	).Scan(&currentState); errors.Is(err, sql.ErrNoRows) {
		return ActionPlanNode{}, errActionRuntimeNotFound
	} else if err != nil {
		return ActionPlanNode{}, err
	}
	if !actionPlanNodeTransitionAllowed(currentState, ActionPlanNodePending) {
		return ActionPlanNode{}, errActionPlanInvalid
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE action_plan_nodes
		    SET state=?, work_order_id=NULL, updated_at=?
		  WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=?`,
		ActionPlanNodePending, now.UTC(),
		owner, projectID, head.Int64, nodeID,
	); err != nil {
		return ActionPlanNode{}, err
	}
	node, err := scanActionPlanNode(tx.QueryRowContext(ctx,
		`SELECT `+actionPlanNodeCols+` FROM action_plan_nodes
		  WHERE owner=? AND project_id=? AND plan_revision=? AND node_id=?`,
		owner, projectID, head.Int64, nodeID,
	).Scan)
	if err != nil {
		return ActionPlanNode{}, err
	}
	return node, tx.Commit()
}

// bindPlanNodeTx 在建单的同一事务里把节点指向新单并进 dispatching。
//
// 只写最新修订那一行；没有计划节点的工单、节点不在最新修订上的情形都不动（影响行数为 0 不算错）。
func bindPlanNodeTx(ctx context.Context, tx *sql.Tx, order WorkOrder, now time.Time) error {
	if order.PlanNodeID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE action_plan_nodes
		    SET state=?, work_order_id=?, updated_at=?
		  WHERE owner=? AND project_id=? AND node_id=?
		    AND plan_revision=(SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=?)`,
		ActionPlanNodeDispatching, order.ID, now.UTC(),
		order.Owner, order.ProjectID, order.PlanNodeID,
		order.Owner, order.ProjectID,
	)
	return err
}

// syncBoundPlanNodeTx 在改工单状态的同一事务里，按映射表回写**绑定到这张单**的节点。
func syncBoundPlanNodeTx(ctx context.Context, tx *sql.Tx, order WorkOrder, now time.Time) error {
	if order.PlanNodeID == "" {
		return nil
	}
	step, apply := planNodeStateForOrder(order)
	if !apply {
		return nil
	}
	var err error
	if step.unbind {
		_, err = tx.ExecContext(ctx,
			`UPDATE action_plan_nodes
			    SET state=?, work_order_id=NULL, updated_at=?
			  WHERE owner=? AND project_id=? AND node_id=? AND work_order_id=?
			    AND plan_revision=(SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=?)`,
			step.state, now.UTC(),
			order.Owner, order.ProjectID, order.PlanNodeID, order.ID,
			order.Owner, order.ProjectID,
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`UPDATE action_plan_nodes
			    SET state=?, updated_at=?
			  WHERE owner=? AND project_id=? AND node_id=? AND work_order_id=?
			    AND plan_revision=(SELECT MAX(revision) FROM action_plans WHERE owner=? AND project_id=?)`,
			step.state, now.UTC(),
			order.Owner, order.ProjectID, order.PlanNodeID, order.ID,
			order.Owner, order.ProjectID,
		)
	}
	return err
}

func planOpNotesJSON(notes []string) []byte { raw, _ := json.Marshal(notes); return raw }
