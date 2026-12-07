package relay

import (
	"context"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

// 领队调用记录。
//
// 拍板：领队调用上界**可配、默认不限**，不主动打断。
//
// 🔴 正因为默认不限，**可见性就是唯一的护栏**：行动里要能看到本次编排累计调用了领队几次、
// **每次花在哪个节点上**，而不是只给一个总数。一个只报总数的界面，用户看到「调用了 37 次」
// 除了心慌之外什么也做不了。
//
// 同一批次完成的节点合并成一次调用（不是一个节点一次）——这既是省钱，也是让记录读得懂。

// LeadInvocation 是一次领队调用的记录。
type LeadInvocation = ext.LeadInvocation

const (
	LeadInvocationOutcomeOK           = "ok"
	LeadInvocationOutcomeFailed       = "failed"
	LeadInvocationOutcomePlanConflict = "plan_conflict"
	LeadInvocationOutcomeSkipped      = "skipped"
	LeadInvocationOutcomeRunning      = "running"
	// daemon 单路最终输出本来就封顶 1MB；这里按 rune 给同量级上界，确保完整保留
	// relay 实际收到的正文，同时挡住内部误调用把无界内容灌进调用账。
	maxLeadInvocationRawRunes = 1 << 20
)

// LeadInvocationRepo 是调用记录的持久化边界。
type LeadInvocationRepo interface {
	// AppendLeadInvocation 幂等追加。created=false 表示这一批次已经问过了。
	AppendLeadInvocation(
		ctx context.Context,
		invocation LeadInvocation,
	) (LeadInvocation, bool, error)
	CompleteLeadInvocation(context.Context, LeadInvocation) (LeadInvocation, error)
	ListLeadInvocations(
		ctx context.Context,
		owner, projectID string,
		limit int,
	) ([]LeadInvocation, error)
}

func normalizeLeadInvocation(invocation *LeadInvocation) bool {
	invocation.Owner = strings.TrimSpace(invocation.Owner)
	invocation.ProjectID = strings.TrimSpace(invocation.ProjectID)
	invocation.Purpose = strings.TrimSpace(invocation.Purpose)
	invocation.Outcome = strings.TrimSpace(invocation.Outcome)
	invocation.ReasonCode = strings.TrimSpace(invocation.ReasonCode)
	invocation.Error = strings.TrimSpace(invocation.Error)
	invocation.RawResult = strings.TrimSpace(invocation.RawResult)
	invocation.IdempotencyKey = strings.TrimSpace(invocation.IdempotencyKey)
	if !ids.ValidOpaqueID(invocation.Owner, 191) ||
		!ids.ValidOpaqueID(invocation.ProjectID, 64) ||
		!ids.ValidOpaqueID(invocation.IdempotencyKey, 191) ||
		!validActionText(invocation.Error, 1024, false) ||
		!validActionText(invocation.RawResult, maxLeadInvocationRawRunes, false) {
		return false
	}
	switch invocation.Purpose {
	case HeadlessLeadPurposePlan, HeadlessLeadPurposeEvaluate, HeadlessLeadPurposeRoute,
		HeadlessLeadPurposeCloseout:
	default:
		return false
	}
	switch invocation.Outcome {
	case LeadInvocationOutcomeOK, LeadInvocationOutcomeFailed, LeadInvocationOutcomePlanConflict, LeadInvocationOutcomeSkipped,
		LeadInvocationOutcomeRunning:
	default:
		return false
	}
	if invocation.Attempts < 0 || invocation.Attempts > 16 || invocation.DurationMs < 0 {
		return false
	}
	nodes, ok := normalizeStringSet(invocation.NodeIDs, 256, 64)
	if !ok {
		return false
	}
	invocation.NodeIDs = nodes
	if invocation.Outcome == LeadInvocationOutcomeRunning {
		if invocation.Deadline.IsZero() || !invocation.FinishedAt.IsZero() || invocation.Attempts != 0 {
			return false
		}
	} else if !invocation.Deadline.IsZero() && invocation.FinishedAt.IsZero() {
		return false
	}
	if !invocation.Deadline.IsZero() {
		invocation.Deadline = invocation.Deadline.UTC()
	}
	if !invocation.FinishedAt.IsZero() {
		invocation.FinishedAt = invocation.FinishedAt.UTC()
	}
	return true
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

func (r *memActionRuntimeRepo) AppendLeadInvocation(
	_ context.Context,
	invocation LeadInvocation,
) (LeadInvocation, bool, error) {
	if !normalizeLeadInvocation(&invocation) {
		return LeadInvocation{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	index := actionPlanIndex(invocation.Owner, invocation.ProjectID)
	for _, existing := range r.leadInvocations[index] {
		if existing.IdempotencyKey == invocation.IdempotencyKey {
			return existing, false, nil
		}
	}
	invocation.Seq = uint64(len(r.leadInvocations[index])) + 1
	if invocation.CreatedAt.IsZero() {
		invocation.CreatedAt = time.Now().UTC()
	}
	r.leadInvocations[index] = append(r.leadInvocations[index], invocation)
	return invocation, true, nil
}

func (r *memActionRuntimeRepo) ListLeadInvocations(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]LeadInvocation, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	rows := r.leadInvocations[actionPlanIndex(owner, projectID)]
	// 取**最新**的 limit 条（与持久实现同口径）：取最旧的会让防重问的门
	// 在调用变多之后自己失效——窗口里全是远古记录，当前这一批看上去从没问过。
	out := make([]LeadInvocation, 0, limit)
	for i := len(rows) - 1; i >= 0 && len(out) < limit; i-- {
		if rows[i].Owner != owner {
			continue
		}
		out = append(out, rows[i])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func (r *memActionRuntimeRepo) CompleteLeadInvocation(
	_ context.Context,
	invocation LeadInvocation,
) (LeadInvocation, error) {
	if !normalizeLeadInvocation(&invocation) || invocation.Outcome == LeadInvocationOutcomeRunning {
		return LeadInvocation{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	index := actionPlanIndex(invocation.Owner, invocation.ProjectID)
	for i := range r.leadInvocations[index] {
		current := r.leadInvocations[index][i]
		if current.IdempotencyKey != invocation.IdempotencyKey {
			continue
		}
		if current.Outcome != LeadInvocationOutcomeRunning {
			return current, nil
		}
		invocation.Seq = current.Seq
		invocation.CreatedAt = current.CreatedAt
		if invocation.Deadline.IsZero() {
			invocation.Deadline = current.Deadline
		}
		r.leadInvocations[index][i] = invocation
		return invocation, nil
	}
	return LeadInvocation{}, errActionRuntimeNotFound
}
