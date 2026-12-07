package relay

import (
	"context"
	"sort"
	"strings"
	"time"
)

// 计划与节点的内存实现。MySQL 实现见 action_plan_mysql.go，
// 两者必须给出同一套语义——测试对两边跑同一组断言。

func actionPlanIndex(owner, projectID string) string {
	return owner + "\x00" + projectID
}

func actionPlanRevisionIndex(owner, projectID string, revision uint64) string {
	return owner + "\x00" + projectID + "\x00" + uint64String(revision)
}

func (r *memActionRuntimeRepo) SaveActionPlanRevision(
	_ context.Context,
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
	r.mu.Lock()
	defer r.mu.Unlock()
	project, found := r.projects[plan.ProjectID]
	if !found || project.Owner != plan.Owner {
		return ActionPlan{}, nil, errActionRuntimeNotFound
	}
	current := r.planHeads[actionPlanIndex(plan.Owner, plan.ProjectID)]
	if current != expectedRevision {
		return ActionPlan{}, nil, errActionRuntimeConflict
	}
	now := time.Now().UTC()
	plan.Revision = current + 1
	plan.CreatedAt = now
	for i := range normalized {
		normalized[i].PlanRevision = plan.Revision
		if normalized[i].CreatedAt.IsZero() {
			normalized[i].CreatedAt = now
		}
		normalized[i].UpdatedAt = now
	}
	index := actionPlanRevisionIndex(plan.Owner, plan.ProjectID, plan.Revision)
	plan.OpNotes = append([]string(nil), plan.OpNotes...)
	r.plans[index] = plan
	r.planNodes[index] = append([]ActionPlanNode(nil), normalized...)
	r.planHeads[actionPlanIndex(plan.Owner, plan.ProjectID)] = plan.Revision
	plan.OpNotes = append([]string(nil), plan.OpNotes...)
	return plan, append([]ActionPlanNode(nil), normalized...), nil
}

func (r *memActionRuntimeRepo) GetActionPlan(
	_ context.Context,
	owner, projectID string,
	revision uint64,
) (ActionPlan, []ActionPlanNode, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if revision == 0 {
		revision = r.planHeads[actionPlanIndex(owner, projectID)]
	}
	if revision == 0 {
		return ActionPlan{}, nil, false, nil
	}
	index := actionPlanRevisionIndex(owner, projectID, revision)
	plan, found := r.plans[index]
	if !found || plan.Owner != owner {
		return ActionPlan{}, nil, false, nil
	}
	plan.OpNotes = append([]string(nil), plan.OpNotes...)
	return plan, append([]ActionPlanNode(nil), r.planNodes[index]...), true, nil
}

func (r *memActionRuntimeRepo) ListActionPlanRevisions(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]ActionPlan, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	head := r.planHeads[actionPlanIndex(owner, projectID)]
	out := make([]ActionPlan, 0, limit)
	for revision := head; revision >= 1 && len(out) < limit; revision-- {
		plan, found := r.plans[actionPlanRevisionIndex(owner, projectID, revision)]
		if !found || plan.Owner != owner {
			continue
		}
		plan.OpNotes = append([]string(nil), plan.OpNotes...)
		out = append(out, plan)
	}
	return out, nil
}

func (r *memActionRuntimeRepo) ListActionPlansPresence(
	_ context.Context,
	owner string,
	projectIDs []string,
) (map[string]bool, error) {
	out := make(map[string]bool, len(projectIDs))
	if len(projectIDs) == 0 {
		return out, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, projectID := range projectIDs {
		if r.planHeads[actionPlanIndex(owner, projectID)] > 0 {
			out[projectID] = true
		}
	}
	return out, nil
}

func (r *memActionRuntimeRepo) UpdateActionPlanNodeState(
	_ context.Context,
	owner, projectID, nodeID, state, workOrderID string,
	now time.Time,
) (ActionPlanNode, error) {
	if !validActionPlanNodeState(state) {
		return ActionPlanNode{}, errActionPlanInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	head := r.planHeads[actionPlanIndex(owner, projectID)]
	if head == 0 {
		return ActionPlanNode{}, errActionRuntimeNotFound
	}
	index := actionPlanRevisionIndex(owner, projectID, head)
	nodes := r.planNodes[index]
	for i := range nodes {
		if nodes[i].ID != nodeID || nodes[i].Owner != owner {
			continue
		}
		if !actionPlanNodeTransitionAllowed(nodes[i].State, state) {
			return ActionPlanNode{}, errActionPlanInvalid
		}
		nodes[i].State = state
		if workOrderID != "" {
			nodes[i].WorkOrderID = workOrderID
		}
		nodes[i].UpdatedAt = now.UTC()
		r.planNodes[index] = nodes
		return nodes[i], nil
	}
	return ActionPlanNode{}, errActionRuntimeNotFound
}

func (r *memActionRuntimeRepo) ResetActionPlanNode(
	_ context.Context,
	owner, projectID, nodeID string,
	now time.Time,
) (ActionPlanNode, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	head := r.planHeads[actionPlanIndex(owner, projectID)]
	if head == 0 {
		return ActionPlanNode{}, errActionRuntimeNotFound
	}
	index := actionPlanRevisionIndex(owner, projectID, head)
	nodes := r.planNodes[index]
	for i := range nodes {
		if nodes[i].ID != nodeID || nodes[i].Owner != owner {
			continue
		}
		if !actionPlanNodeTransitionAllowed(nodes[i].State, ActionPlanNodePending) {
			return ActionPlanNode{}, errActionPlanInvalid
		}
		nodes[i].State = ActionPlanNodePending
		nodes[i].WorkOrderID = ""
		nodes[i].UpdatedAt = now.UTC()
		r.planNodes[index] = nodes
		return nodes[i], nil
	}
	return ActionPlanNode{}, errActionRuntimeNotFound
}

// bindPlanNodeLocked 在建单那一刻把节点指向新单并进 dispatching。调用方必须已持锁。
//
// 没有计划节点的工单（委托任务、历史数据）什么都不做；节点不在最新修订上同样不做——
// 那是一张指向不存在节点的单，交给校验去说。
func (r *memActionRuntimeRepo) bindPlanNodeLocked(order WorkOrder, now time.Time) {
	if order.PlanNodeID == "" {
		return
	}
	head := r.planHeads[actionPlanIndex(order.Owner, order.ProjectID)]
	if head == 0 {
		return
	}
	index := actionPlanRevisionIndex(order.Owner, order.ProjectID, head)
	nodes := r.planNodes[index]
	for i := range nodes {
		if nodes[i].ID != order.PlanNodeID {
			continue
		}
		nodes[i].WorkOrderID = order.ID
		nodes[i].State = ActionPlanNodeDispatching
		nodes[i].UpdatedAt = now.UTC()
		r.planNodes[index] = nodes
		return
	}
}

// syncBoundPlanNodeLocked 按映射表把工单的新状态回写到**绑定到它**的节点上。
// 调用方必须已持锁。节点没指着这张单（已解绑、已指向新单）就什么都不动。
func (r *memActionRuntimeRepo) syncBoundPlanNodeLocked(order WorkOrder, now time.Time) {
	if order.PlanNodeID == "" {
		return
	}
	step, apply := planNodeStateForOrder(order)
	if !apply {
		return
	}
	head := r.planHeads[actionPlanIndex(order.Owner, order.ProjectID)]
	if head == 0 {
		return
	}
	index := actionPlanRevisionIndex(order.Owner, order.ProjectID, head)
	nodes := r.planNodes[index]
	for i := range nodes {
		if nodes[i].ID != order.PlanNodeID || nodes[i].WorkOrderID != order.ID {
			continue
		}
		nodes[i].State = step.state
		if step.unbind {
			nodes[i].WorkOrderID = ""
		}
		nodes[i].UpdatedAt = now.UTC()
		r.planNodes[index] = nodes
		return
	}
}

// deleteActionPlansLocked 清掉某个项目的全部计划与节点。调用方必须已持锁。
func (r *memActionRuntimeRepo) deleteActionPlansLocked(owner, projectID string) {
	head := r.planHeads[actionPlanIndex(owner, projectID)]
	for revision := uint64(1); revision <= head; revision++ {
		index := actionPlanRevisionIndex(owner, projectID, revision)
		delete(r.plans, index)
		delete(r.planNodes, index)
	}
	delete(r.planHeads, actionPlanIndex(owner, projectID))
}

// deleteAccountActionPlansLocked 清掉一个账号名下的全部计划。调用方必须已持锁。
func (r *memActionRuntimeRepo) deleteAccountActionPlansLocked(owner string) {
	projects := make([]string, 0, 8)
	prefix := owner + "\x00"
	for index := range r.planHeads {
		if !strings.HasPrefix(index, prefix) {
			continue
		}
		projects = append(projects, strings.TrimPrefix(index, prefix))
	}
	sort.Strings(projects)
	for _, projectID := range projects {
		r.deleteActionPlansLocked(owner, projectID)
	}
}
