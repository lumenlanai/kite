package relay

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// 持久生命周期、证据与文档应用 outbox 的内存实现。
//
// 它不是"测试替身"：relay 在未配置 MySQL 时用的就是这一套，语义必须与 MySQL 实现逐条一致——
// 尤其是租约原子性、幂等去重与状态机，否则单测绿而生产红。

// workOrderStateLookup 让队列在发放租约时能判定「条件里要求的 WorkOrder 状态是否成立」。
// 注入而非直接依赖 ActionRuntimeRepo，是为了避免两个持久层互相引用；MySQL 实现里同一判定
// 在一个事务内完成。
type workOrderStateLookup func(ctx context.Context, owner, workOrderID string) (string, bool, error)

type memLifecycleRepo struct {
	mu sync.RWMutex

	lookupWorkOrderState workOrderStateLookup

	actions           map[string]LifecycleAction
	actionIdempotency map[string]string

	artifacts     map[string]ArtifactRef
	artifactDedup map[string]string

	ssot        map[string]writebackObligation
	ssotByEvent map[string]string
	nextSSOTSeq uint64
}

var (
	_ LifecycleActionRepo = (*memLifecycleRepo)(nil)
	_ ArtifactRepo        = (*memLifecycleRepo)(nil)
	_ writebackRepository = (*memLifecycleRepo)(nil)
)

func newMemLifecycleRepo(lookup workOrderStateLookup) *memLifecycleRepo {
	return &memLifecycleRepo{
		lookupWorkOrderState: lookup,
		actions:              make(map[string]LifecycleAction),
		actionIdempotency:    make(map[string]string),
		artifacts:            make(map[string]ArtifactRef),
		artifactDedup:        make(map[string]string),
		ssot:                 make(map[string]writebackObligation),
		ssotByEvent:          make(map[string]string),
	}
}

func lifecycleOwnerKey(owner, value string) string {
	return owner + "\x00" + value
}

func artifactDedupKey(owner, workOrderID string, attempt uint32, sha string) string {
	return owner + "\x00" + workOrderID + "\x00" + uint32String(attempt) + "\x00" + sha
}

// ---------------------------------------------------------------------------
// LifecycleActionRepo
// ---------------------------------------------------------------------------

func (r *memLifecycleRepo) EnqueueLifecycleAction(
	_ context.Context,
	action LifecycleAction,
) (LifecycleAction, bool, error) {
	normalizeLifecycleAction(&action)
	if action.State == "" {
		action.State = LifecycleActionPending
	}
	if action.CreatedAt.IsZero() {
		action.CreatedAt = time.Now().UTC()
	}
	if action.UpdatedAt.IsZero() {
		action.UpdatedAt = action.CreatedAt
	}
	if action.AvailableAt.IsZero() {
		action.AvailableAt = action.CreatedAt
	}
	action.Revision = 1
	// 新入队的动作一律从 pending 起步：允许调用方直接塞一个 running 进来，等于绕开租约。
	if action.State != LifecycleActionPending {
		return LifecycleAction{}, false, errLifecycleInvalid
	}
	if !validLifecycleAction(action) {
		return LifecycleAction{}, false, errLifecycleInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := lifecycleOwnerKey(action.Owner, action.IdempotencyKey)
	if existingID, ok := r.actionIdempotency[key]; ok {
		return cloneJSON(r.actions[existingID]), false, nil
	}
	if _, exists := r.actions[action.ID]; exists {
		return LifecycleAction{}, false, errLifecycleConflict
	}
	r.actions[action.ID] = action
	r.actionIdempotency[key] = action.ID
	return cloneJSON(action), true, nil
}

func (r *memLifecycleRepo) GetLifecycleAction(
	_ context.Context,
	owner, id string,
) (LifecycleAction, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	action, ok := r.actions[strings.TrimSpace(id)]
	if !ok || action.Owner != strings.TrimSpace(owner) {
		return LifecycleAction{}, false, nil
	}
	return cloneJSON(action), true, nil
}

func (r *memLifecycleRepo) ListLifecycleActions(
	_ context.Context,
	owner, projectID string,
	states []string,
	limit int,
) ([]LifecycleAction, error) {
	owner = strings.TrimSpace(owner)
	projectID = strings.TrimSpace(projectID)
	filter := make(map[string]struct{}, len(states))
	for _, state := range states {
		filter[strings.TrimSpace(state)] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]LifecycleAction, 0, len(r.actions))
	for _, action := range r.actions {
		if action.Owner != owner {
			continue
		}
		if projectID != "" && action.ProjectID != projectID {
			continue
		}
		if len(filter) > 0 {
			if _, ok := filter[action.State]; !ok {
				continue
			}
		}
		out = append(out, cloneJSON(action))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// dependenciesSatisfiedLocked：依赖必须**全部 succeeded**。依赖进了死信或被取消时，
// 本动作不该继续等下去，但也绝不能当成"满足"——它会被 reconcile 单独处理为不可达。
func (r *memLifecycleRepo) dependenciesSatisfiedLocked(action LifecycleAction) bool {
	for _, dep := range action.DependsOn {
		depAction, ok := r.actions[dep]
		if !ok || depAction.Owner != action.Owner {
			return false
		}
		if depAction.State != LifecycleActionSucceeded {
			return false
		}
	}
	return true
}

func (r *memLifecycleRepo) conditionSatisfied(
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
	// 条件要求某个 WorkOrder 状态，但没有能力查它——fail closed。
	// 放行等于把条件当装饰，那正是这条动作要防的事。
	if r.lookupWorkOrderState == nil || action.WorkOrderID == "" {
		return false, nil
	}
	state, found, err := r.lookupWorkOrderState(ctx, action.Owner, action.WorkOrderID)
	if err != nil {
		return false, err
	}
	return found && state == action.Condition.RequireWorkOrderState, nil
}

func (r *memLifecycleRepo) ListOwnersWithPendingActions(
	_ context.Context,
	now time.Time,
	limit int,
) ([]string, error) {
	now = now.UTC()
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := make(map[string]struct{})
	owners := make([]string, 0, 8)
	for _, action := range r.actions {
		if action.State != LifecycleActionPending || action.AvailableAt.After(now) {
			continue
		}
		if _, dup := seen[action.Owner]; dup {
			continue
		}
		seen[action.Owner] = struct{}{}
		owners = append(owners, action.Owner)
	}
	sort.Strings(owners)
	if limit > 0 && len(owners) > limit {
		owners = owners[:limit]
	}
	return owners, nil
}

func (r *memLifecycleRepo) LeaseLifecycleActions(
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
	now = now.UTC()

	r.mu.Lock()
	candidates := make([]LifecycleAction, 0, len(r.actions))
	for _, action := range r.actions {
		if action.Owner != owner || action.State != LifecycleActionPending {
			continue
		}
		if action.AvailableAt.After(now) {
			continue
		}
		if !r.dependenciesSatisfiedLocked(action) {
			continue
		}
		candidates = append(candidates, action)
	}
	r.mu.Unlock()

	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].AvailableAt.Equal(candidates[j].AvailableAt) {
			return candidates[i].AvailableAt.Before(candidates[j].AvailableAt)
		}
		return candidates[i].ID < candidates[j].ID
	})

	leases := make([]LifecycleLease, 0, limit)
	for _, candidate := range candidates {
		if len(leases) >= limit {
			break
		}
		ok, err := r.conditionSatisfied(ctx, candidate, now)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		r.mu.Lock()
		current, exists := r.actions[candidate.ID]
		if !exists || current.State != LifecycleActionPending || current.Revision != candidate.Revision {
			r.mu.Unlock()
			continue
		}
		// 授权过期在这里终结，而不是发到 worker 再判：只要它被领出去，就有被执行的可能。
		if !lifecycleAuthorizationValidAt(current.Authorization, now) {
			current.State = LifecycleActionExpired
			current.LeaseOwner = ""
			current.LeaseUntil = time.Time{}
			current.LastError = "authorization_expired"
			current.Revision++
			current.UpdatedAt = now
			r.actions[current.ID] = current
			r.mu.Unlock()
			continue
		}
		current.State = LifecycleActionLeased
		current.LeaseOwner = leaseOwner
		current.LeaseUntil = now.Add(leaseFor)
		current.Attempt++
		current.Revision++
		current.UpdatedAt = now
		r.actions[current.ID] = current
		r.mu.Unlock()
		leases = append(leases, LifecycleLease{
			Action:     cloneJSON(current),
			LeaseOwner: leaseOwner,
			LeaseUntil: current.LeaseUntil,
		})
	}
	return leases, nil
}

func (r *memLifecycleRepo) RenewLifecycleLease(
	_ context.Context,
	owner, id, leaseOwner string,
	leaseUntil, now time.Time,
) (LifecycleAction, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	action, ok := r.actions[strings.TrimSpace(id)]
	if !ok || action.Owner != strings.TrimSpace(owner) {
		return LifecycleAction{}, false, errLifecycleNotFound
	}
	if action.LeaseOwner != strings.TrimSpace(leaseOwner) {
		return LifecycleAction{}, false, nil
	}
	if action.State != LifecycleActionLeased && action.State != LifecycleActionRunning {
		return LifecycleAction{}, false, nil
	}
	// 租约已过期就不再续：这一刻它可能已经被 reconcile 放回队列、被别人接手，
	// 续上等于两个 worker 同时认为自己拥有它。
	if !action.LeaseUntil.After(now.UTC()) {
		return LifecycleAction{}, false, nil
	}
	action.LeaseUntil = leaseUntil.UTC()
	action.Revision++
	action.UpdatedAt = now.UTC()
	r.actions[action.ID] = action
	return cloneJSON(action), true, nil
}

func (r *memLifecycleRepo) MarkLifecycleRunning(
	_ context.Context,
	owner, id, leaseOwner string,
	now time.Time,
) (LifecycleAction, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	action, err := r.heldActionLocked(owner, id, leaseOwner, now)
	if err != nil {
		return LifecycleAction{}, err
	}
	if !lifecycleStateTransitionAllowed(action.State, LifecycleActionRunning) {
		return LifecycleAction{}, errLifecycleConflict
	}
	action.State = LifecycleActionRunning
	action.Revision++
	action.UpdatedAt = now.UTC()
	r.actions[action.ID] = action
	return cloneJSON(action), nil
}

// heldActionLocked 校验「这条动作此刻确实由该 leaseOwner 持有且租约未过期」。
// 迟到的回执必须在这里被挡住：租约过期后动作可能已经被别人重做，覆盖会丢掉后者的结果。
func (r *memLifecycleRepo) heldActionLocked(
	owner, id, leaseOwner string,
	now time.Time,
) (LifecycleAction, error) {
	action, ok := r.actions[strings.TrimSpace(id)]
	if !ok || action.Owner != strings.TrimSpace(owner) {
		return LifecycleAction{}, errLifecycleNotFound
	}
	if action.LeaseOwner == "" || action.LeaseOwner != strings.TrimSpace(leaseOwner) {
		return LifecycleAction{}, errLifecycleConflict
	}
	if action.State != LifecycleActionLeased && action.State != LifecycleActionRunning {
		return LifecycleAction{}, errLifecycleConflict
	}
	if !action.LeaseUntil.After(now.UTC()) {
		return LifecycleAction{}, errLifecycleConflict
	}
	return action, nil
}

func (r *memLifecycleRepo) CompleteLifecycleAction(
	_ context.Context,
	owner, id, leaseOwner string,
	receipt LifecycleActionReceipt,
	output []LifecycleActionRef,
	now time.Time,
) (LifecycleAction, error) {
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	action, err := r.heldActionLocked(owner, id, leaseOwner, now)
	if err != nil {
		return LifecycleAction{}, err
	}
	action.State = LifecycleActionSucceeded
	action.LeaseOwner = ""
	action.LeaseUntil = time.Time{}
	action.LastError = ""
	if receipt.CompletedAt.IsZero() {
		receipt.CompletedAt = now
	}
	action.Receipt = receipt
	if output != nil {
		action.Output = output
	}
	action.Revision++
	action.UpdatedAt = now
	normalizeLifecycleAction(&action)
	if !validLifecycleAction(action) {
		return LifecycleAction{}, errLifecycleInvalid
	}
	r.actions[action.ID] = action
	return cloneJSON(action), nil
}

func (r *memLifecycleRepo) FailLifecycleAction(
	_ context.Context,
	owner, id, leaseOwner string,
	reason string,
	now time.Time,
) (LifecycleAction, error) {
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	action, err := r.heldActionLocked(owner, id, leaseOwner, now)
	if err != nil {
		return LifecycleAction{}, err
	}
	action.LeaseOwner = ""
	action.LeaseUntil = time.Time{}
	action.LastError = truncateLifecycleReason(reason)
	if action.Attempt >= action.MaxAttempts {
		action.State = LifecycleActionDead
	} else {
		action.State = LifecycleActionPending
		action.AvailableAt = now.Add(lifecycleBackoffFor(action.BackoffSeconds, action.Attempt))
	}
	action.Revision++
	action.UpdatedAt = now
	r.actions[action.ID] = action
	return cloneJSON(action), nil
}

func (r *memLifecycleRepo) CancelLifecycleAction(
	_ context.Context,
	owner, id, reason string,
	now time.Time,
) (LifecycleAction, error) {
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	action, ok := r.actions[strings.TrimSpace(id)]
	if !ok || action.Owner != strings.TrimSpace(owner) {
		return LifecycleAction{}, errLifecycleNotFound
	}
	if lifecycleTerminalState(action.State) {
		// 已经结束的动作不能被"取消"改写。这不是宽容问题：把 succeeded 改成 canceled
		// 会让已经发生的副作用在账上消失。
		return LifecycleAction{}, errLifecycleConflict
	}
	action.State = LifecycleActionCanceled
	action.LeaseOwner = ""
	action.LeaseUntil = time.Time{}
	action.LastError = truncateLifecycleReason(reason)
	action.Revision++
	action.UpdatedAt = now
	r.actions[action.ID] = action
	return cloneJSON(action), nil
}

func (r *memLifecycleRepo) ReconcileLifecycleLeases(
	_ context.Context,
	now time.Time,
	limit int,
) (int, error) {
	now = now.UTC()
	if limit <= 0 {
		limit = 256
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.actions))
	for id := range r.actions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	affected := 0
	for _, id := range ids {
		if affected >= limit {
			break
		}
		action := r.actions[id]
		switch action.State {
		case LifecycleActionPending:
			// 躺在队列里的动作也要过授权期限：它可能等了很久，等到授权失效。
			if !lifecycleAuthorizationValidAt(action.Authorization, now) {
				action.State = LifecycleActionExpired
				action.LastError = "authorization_expired"
				action.Revision++
				action.UpdatedAt = now
				r.actions[id] = action
				affected++
			}
			continue
		case LifecycleActionLeased, LifecycleActionRunning:
			if action.LeaseUntil.After(now) {
				continue
			}
		default:
			continue
		}
		action.LeaseOwner = ""
		action.LeaseUntil = time.Time{}
		switch {
		case !lifecycleAuthorizationValidAt(action.Authorization, now):
			action.State = LifecycleActionExpired
			action.LastError = "authorization_expired"
		case action.Attempt >= action.MaxAttempts:
			action.State = LifecycleActionDead
			action.LastError = "lease_expired_max_attempts"
		default:
			action.State = LifecycleActionPending
			action.LastError = "lease_expired"
			action.AvailableAt = now.Add(lifecycleBackoffFor(action.BackoffSeconds, action.Attempt))
		}
		action.Revision++
		action.UpdatedAt = now
		r.actions[id] = action
		affected++
	}
	return affected, nil
}

func (r *memLifecycleRepo) DeleteAccountLifecycleActions(_ context.Context, owner string) error {
	owner = strings.TrimSpace(owner)
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, action := range r.actions {
		if action.Owner != owner {
			continue
		}
		delete(r.actions, id)
		delete(r.actionIdempotency, lifecycleOwnerKey(owner, action.IdempotencyKey))
	}
	return nil
}

func truncateLifecycleReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	runes := []rune(reason)
	if len(runes) > lifecycleMaxErrorRunes {
		runes = runes[:lifecycleMaxErrorRunes]
	}
	// 控制字符会污染日志与界面；错误原因是要给人看的，先把它变干净再存。
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, string(runes))
}

func (r *memLifecycleRepo) PruneSucceededLifecycleActions(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	if limit > lifecyclePruneBatch {
		limit = lifecyclePruneBatch
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	referenced := make(map[string]bool)
	for _, a := range r.actions {
		for _, dep := range a.DependsOn {
			referenced[lifecycleOwnerKey(a.Owner, dep)] = true
		}
	}
	candidates := make([]LifecycleAction, 0)
	for _, a := range r.actions {
		if a.State == LifecycleActionSucceeded && a.UpdatedAt.Before(before) && !referenced[lifecycleOwnerKey(a.Owner, a.ID)] {
			candidates = append(candidates, a)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].UpdatedAt.Equal(candidates[j].UpdatedAt) {
			return candidates[i].ID < candidates[j].ID
		}
		return candidates[i].UpdatedAt.Before(candidates[j].UpdatedAt)
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	for _, a := range candidates {
		delete(r.actions, a.ID)
		delete(r.actionIdempotency, lifecycleOwnerKey(a.Owner, a.IdempotencyKey))
	}
	return len(candidates), nil
}
