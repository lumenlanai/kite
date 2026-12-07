package relay

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

// 持久生命周期动作。
//
// 在此之前，跨产品动作靠「Agent 记得在会话里调一次 MCP 工具」推进：Agent 忘了调、PTY 被强退、
// relay 或 daemon 重启、目标产品暂时不可用，动作就静默消失，没有任何一处能说出「这件事停在哪」。
// LifecycleAction 把每一次跨产品动作变成一条**落库的、可租约、可重试、可取消、可对账**的记录：
// 谁发起、受什么授权、依赖什么、投递给哪个 App 的哪个工具、输入输出引用是什么、现在停在哪一步。
//
// 三条不可妥协的边界：
//   - **不存正文**。输入输出一律是带摘要的引用（见 LifecycleActionRef），大文件、prompt、终端字节
//     和文档应用文档正文都不进这张表。
//   - **授权不随队列过夜**。动作可以在队列里躺很久，但它携带的授权有自己的期限；领取时先验期限，
//     过期一律转 expired 且不执行（关闭判据 8：队列里的历史动作不能触发 merge/release/生产）。
//   - **至少一次投递 + 接收方幂等**。投递可能重复，所以每条动作都带幂等键，重复投递由接收方按键去重。

var (
	errLifecycleInvalid  = errors.New("invalid lifecycle action")
	errLifecycleConflict = errors.New("lifecycle action revision or identity conflict")
	errLifecycleNotFound = errors.New("lifecycle action not found")
)

const (
	// LifecycleActionPending 等待领取。available_at 到点且依赖满足才会被 worker 看见。
	LifecycleActionPending = ext.LifecycleActionPending
	// LifecycleActionLeased 已被某个 worker 租下，租约到期未续则回到 pending 并计一次尝试。
	LifecycleActionLeased = "leased"
	// LifecycleActionRunning 已真的开始对外投递。与 leased 分开是为了让「租到了但还没发出去」
	// 和「已经发出去、结果未知」在恢复时能被区别对待。
	LifecycleActionRunning = "running"

	// 终态。
	LifecycleActionSucceeded = "succeeded"
	LifecycleActionCanceled  = ext.LifecycleActionCanceled
	// LifecycleActionExpired 授权在动作执行前就过期了。**不可重试**：重试意味着用一份已经失效的
	// 授权去动生产，那正是这条状态存在的理由。
	LifecycleActionExpired = ext.LifecycleActionExpired
	// LifecycleActionDead 连续失败到上限。进死信后不再被 worker 领取，改由人处理。
	LifecycleActionDead = ext.LifecycleActionDead

	// LifecycleActionFailed 单次尝试失败的中间态；由 worker 决定退避重试还是进死信。
	LifecycleActionFailed = "failed"
)

const (
	lifecycleMaxDependencies   = 32
	lifecycleMaxRefs           = 64
	lifecycleMaxScopes         = 32
	lifecycleMaxErrorRunes     = 512
	lifecycleMaxDetailRunes    = 2048
	lifecycleDefaultMaxAttempt = 8
	lifecycleMaxAttemptCeiling = ext.LifecycleMaxAttemptCeiling
	lifecycleMaxBackoffSeconds = 3600
)

// LifecycleActionRef 是动作的输入或输出：**只带引用与摘要，不带正文**。
// 大文件走对象存储、文档应用文档留在文档应用、WorkOrder 留在自己的表里，这里保存的是「去哪儿取、取到的
// 东西该是什么摘要」，于是同一条动作重放时能校验拿到的还是同一份东西。
type LifecycleActionRef = ext.LifecycleActionRef

// LifecycleActionParam 是一条动作参数。键是稳定标识，值是有界文本。
type LifecycleActionParam = ext.LifecycleActionParam

const (
	maxLifecycleParams     = 16
	maxLifecycleParamKey   = 64
	maxLifecycleParamValue = 8192
)

// LifecycleActionAuthorization 是这条动作**执行时**要出示的授权，随动作一起落库。
// 它不是"发起时用户有权限"的记录，而是"到了执行那一刻还必须成立"的条件。
type LifecycleActionAuthorization = ext.LifecycleActionAuthorization

// LifecycleActionCondition 是依赖之外的额外前置。依赖（DependsOn）表达「那几条动作先成功」，
// 条件表达「世界得是什么样」——比如 WorkOrder 必须还停在某个状态，或者不能早于某个时刻。
type LifecycleActionCondition = ext.LifecycleActionCondition

// LifecycleActionReceipt 是动作的最终回执。它要能独立回答「这件事到底做成没有、凭什么这么说」，
// 所以除了结果码还带产出引用；detail 有界，且不允许塞进整段日志或模型输出。
type LifecycleActionReceipt = ext.LifecycleActionReceipt

type LifecycleAction = ext.LifecycleAction

// 动作类型。每一种都对应一条「Agent 可能忘记做、但系统必须保证做完」的事。
const (
	LifecycleKindDeerlightSync  = "deerlight.sync"  // 把正式事实写回文档应用
	LifecycleKindGateNotify     = "gate.notify"     // 把结果交回 project tracker 的阶段/Gate
	LifecycleKindReworkDispatch = "rework.dispatch" // Gate 判否后派返工
	LifecycleKindAppToolCall    = "app.tool_call"   // 通用：调某个已连接 App 的类型化工具
)

func lifecycleTerminalState(state string) bool {
	switch state {
	case LifecycleActionSucceeded, LifecycleActionCanceled,
		LifecycleActionExpired, LifecycleActionDead:
		return true
	default:
		return false
	}
}

func validLifecycleState(state string) bool {
	switch state {
	case LifecycleActionPending, LifecycleActionLeased, LifecycleActionRunning,
		LifecycleActionFailed, LifecycleActionSucceeded, LifecycleActionCanceled,
		LifecycleActionExpired, LifecycleActionDead:
		return true
	default:
		return false
	}
}

// lifecycleStateTransitionAllowed 是这张表唯一的状态机。写在一处，是为了让「哪些迁移不存在」
// 同样可被测试钉住——终态一律不允许再迁出，包括不允许"复活"一条已经取消的动作。
func lifecycleStateTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	if lifecycleTerminalState(from) {
		return false
	}
	switch from {
	case LifecycleActionPending:
		// pending → leased 只能由 TryLease 完成：租约、attempt 与状态必须在同一次原子写里定下来，
		// 普通 CAS 更新不能绕过仲裁（与 WorkOrder queued → dispatching 同一条纪律）。
		return to == LifecycleActionCanceled || to == LifecycleActionExpired
	case LifecycleActionLeased:
		return to == LifecycleActionRunning || to == LifecycleActionSucceeded ||
			to == LifecycleActionFailed || to == LifecycleActionCanceled ||
			to == LifecycleActionExpired || to == LifecycleActionPending
	case LifecycleActionRunning:
		return to == LifecycleActionSucceeded || to == LifecycleActionFailed ||
			to == LifecycleActionCanceled || to == LifecycleActionExpired ||
			to == LifecycleActionPending
	case LifecycleActionFailed:
		return to == LifecycleActionPending || to == LifecycleActionDead ||
			to == LifecycleActionCanceled
	default:
		return false
	}
}

func normalizeLifecycleRef(ref *LifecycleActionRef) {
	ref.Kind = strings.TrimSpace(ref.Kind)
	ref.ID = strings.TrimSpace(ref.ID)
	ref.SHA256 = strings.ToLower(strings.TrimSpace(ref.SHA256))
}

func validLifecycleRef(ref LifecycleActionRef) bool {
	if !ids.ValidOpaqueID(ref.Kind, 64) || !ids.ValidOpaqueID(ref.ID, 191) {
		return false
	}
	if ref.SHA256 != "" && !ids.ValidSHA256Hex(ref.SHA256) {
		return false
	}
	// artifact 是唯一必须自带摘要的引用类型：没有摘要就没法证明重放时取到的还是同一份东西。
	if ref.Kind == LifecycleRefKindArtifact && ref.SHA256 == "" {
		return false
	}
	return true
}

// 引用类型。
const (
	LifecycleRefKindArtifact  = "artifact"
	LifecycleRefKindDocument  = "document"
	LifecycleRefKindWorkOrder = "work_order"
	LifecycleRefKindReport    = "report"
)

func normalizeLifecycleAction(action *LifecycleAction) {
	action.ID = strings.TrimSpace(action.ID)
	action.Owner = strings.TrimSpace(action.Owner)
	action.ProjectID = strings.TrimSpace(action.ProjectID)
	action.WorkOrderID = strings.TrimSpace(action.WorkOrderID)
	action.RunID = strings.TrimSpace(action.RunID)
	action.StageID = strings.TrimSpace(action.StageID)
	action.Kind = strings.TrimSpace(action.Kind)
	action.TargetApp = strings.TrimSpace(action.TargetApp)
	action.TargetTool = strings.TrimSpace(action.TargetTool)
	action.IdempotencyKey = strings.TrimSpace(action.IdempotencyKey)
	action.State = strings.TrimSpace(action.State)
	action.LeaseOwner = strings.TrimSpace(action.LeaseOwner)
	action.LastError = strings.TrimSpace(action.LastError)
	action.Authorization.Subject = strings.TrimSpace(action.Authorization.Subject)
	action.Authorization.AppID = strings.TrimSpace(action.Authorization.AppID)
	action.Authorization.GrantID = strings.TrimSpace(action.Authorization.GrantID)
	action.Condition.RequireWorkOrderState = strings.TrimSpace(action.Condition.RequireWorkOrderState)
	action.Receipt.Code = strings.TrimSpace(action.Receipt.Code)
	action.Receipt.Detail = strings.TrimSpace(action.Receipt.Detail)

	for i := range action.Params {
		action.Params[i].Key = strings.TrimSpace(action.Params[i].Key)
		action.Params[i].Value = strings.TrimSpace(action.Params[i].Value)
	}
	sort.SliceStable(action.Params, func(a, b int) bool {
		return action.Params[a].Key < action.Params[b].Key
	})
	if action.Params == nil {
		action.Params = []LifecycleActionParam{}
	}
	action.DependsOn = normalizeLifecycleIDList(action.DependsOn)
	action.Authorization.Scopes = normalizeLifecycleIDList(action.Authorization.Scopes)
	for i := range action.Input {
		normalizeLifecycleRef(&action.Input[i])
	}
	for i := range action.Output {
		normalizeLifecycleRef(&action.Output[i])
	}
	for i := range action.Receipt.Refs {
		normalizeLifecycleRef(&action.Receipt.Refs[i])
	}
	if action.Input == nil {
		action.Input = []LifecycleActionRef{}
	}
	if action.Output == nil {
		action.Output = []LifecycleActionRef{}
	}
	if action.MaxAttempts == 0 {
		action.MaxAttempts = lifecycleDefaultMaxAttempt
	}
	// 租约主人与终态两两互斥：终态上留着租约主人，重启恢复时会把一条已经结束的动作当成"有人正在做"。
	if lifecycleTerminalState(action.State) {
		action.LeaseOwner = ""
		action.LeaseUntil = time.Time{}
	}
}

func normalizeLifecycleIDList(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

func validLifecycleAction(action LifecycleAction) bool {
	if !ids.ValidOpaqueID(action.ID, 64) ||
		!ids.ValidOpaqueID(action.Owner, 191) ||
		!ids.ValidOpaqueID(action.Kind, 64) ||
		!ids.ValidOpaqueID(action.IdempotencyKey, 191) {
		return false
	}
	if action.ProjectID != "" && !ids.ValidOpaqueID(action.ProjectID, 64) {
		return false
	}
	if action.WorkOrderID != "" && !ids.ValidOpaqueID(action.WorkOrderID, 64) {
		return false
	}
	if action.RunID != "" && !ids.ValidOpaqueID(action.RunID, 191) {
		return false
	}
	if action.StageID != "" && !ids.ValidOpaqueID(action.StageID, 191) {
		return false
	}
	if action.TargetApp != "" && !ids.ValidOpaqueID(action.TargetApp, 64) {
		return false
	}
	if action.TargetTool != "" && !ids.ValidOpaqueID(action.TargetTool, 128) {
		return false
	}
	if !validLifecycleState(action.State) {
		return false
	}
	if len(action.Params) > maxLifecycleParams {
		return false
	}
	seenParams := make(map[string]struct{}, len(action.Params))
	for _, param := range action.Params {
		if !ids.ValidOpaqueID(param.Key, maxLifecycleParamKey) ||
			!validActionText(param.Value, maxLifecycleParamValue, true) {
			return false
		}
		if _, dup := seenParams[param.Key]; dup {
			return false
		}
		seenParams[param.Key] = struct{}{}
	}
	if len(action.DependsOn) > lifecycleMaxDependencies ||
		len(action.Input) > lifecycleMaxRefs ||
		len(action.Output) > lifecycleMaxRefs ||
		len(action.Receipt.Refs) > lifecycleMaxRefs ||
		len(action.Authorization.Scopes) > lifecycleMaxScopes {
		return false
	}
	for _, dep := range action.DependsOn {
		if !ids.ValidOpaqueID(dep, 64) || dep == action.ID {
			return false
		}
	}
	for _, scope := range action.Authorization.Scopes {
		if !ids.ValidOpaqueID(scope, 128) {
			return false
		}
	}
	for _, ref := range action.Input {
		if !validLifecycleRef(ref) {
			return false
		}
	}
	for _, ref := range action.Output {
		if !validLifecycleRef(ref) {
			return false
		}
	}
	for _, ref := range action.Receipt.Refs {
		if !validLifecycleRef(ref) {
			return false
		}
	}
	if action.Authorization.Subject != "" && !ids.ValidOpaqueID(action.Authorization.Subject, 191) {
		return false
	}
	if action.Authorization.GrantID != "" && !ids.ValidOpaqueID(action.Authorization.GrantID, 191) {
		return false
	}
	if action.Condition.RequireWorkOrderState != "" &&
		!validWorkOrderStateName(action.Condition.RequireWorkOrderState) {
		return false
	}
	if action.MaxAttempts == 0 || action.MaxAttempts > lifecycleMaxAttemptCeiling {
		return false
	}
	if action.Attempt > action.MaxAttempts {
		return false
	}
	if action.BackoffSeconds > lifecycleMaxBackoffSeconds {
		return false
	}
	if !validActionText(action.LastError, lifecycleMaxErrorRunes, false) ||
		!validActionText(action.Receipt.Detail, lifecycleMaxDetailRunes, false) {
		return false
	}
	if action.Receipt.Code != "" && !ids.ValidOpaqueID(action.Receipt.Code, 64) {
		return false
	}
	if action.LeaseOwner != "" && !ids.ValidOpaqueID(action.LeaseOwner, 191) {
		return false
	}
	// 租约主人与租约期限成对出现：只有其一说明写入方少写了一半，恢复逻辑无从判断。
	if (action.LeaseOwner == "") != action.LeaseUntil.IsZero() {
		return false
	}
	if action.CreatedAt.IsZero() || action.UpdatedAt.IsZero() || action.AvailableAt.IsZero() {
		return false
	}
	return true
}

// lifecycleAuthorizationValidAt 是执行前的最后一道门：授权带期限就必须在此刻仍然有效。
// 「队列里躺了很久的动作」与「刚创建的动作」在这里没有区别待遇——这正是关闭判据 8 的落点。
func lifecycleAuthorizationValidAt(auth LifecycleActionAuthorization, now time.Time) bool {
	if auth.ExpiresAt.IsZero() {
		return true
	}
	return now.Before(auth.ExpiresAt)
}

// lifecycleBackoffFor 计算第 attempt 次失败后的退避秒数：base 指数增长并封顶。
// 封顶不是性能考虑——没有上限时一条卡住的动作会把自己推到几天后，等于静默消失。
func lifecycleBackoffFor(base uint32, attempt uint32) time.Duration {
	if base == 0 {
		base = 5
	}
	seconds := uint64(base)
	for i := uint32(1); i < attempt && seconds < lifecycleMaxBackoffSeconds; i++ {
		seconds *= 2
	}
	if seconds > lifecycleMaxBackoffSeconds {
		seconds = lifecycleMaxBackoffSeconds
	}
	return time.Duration(seconds) * time.Second
}

// LifecycleLease 是一次领取的凭据。worker 必须原样带回 LeaseOwner 才能提交结果——
// 否则一个租约过期后被别人接手的动作，会被前一个 worker 的迟到回执覆盖。
type LifecycleLease struct {
	Action     LifecycleAction
	LeaseOwner string
	LeaseUntil time.Time
}

// LifecycleActionRepo 是持久生命周期队列的唯一持久化边界。
// 实现必须保证 owner 隔离、租约原子性，以及「同一 owner + idempotencyKey 只存在一条动作」。
type LifecycleActionRepo interface {
	// EnqueueLifecycleAction 落一条待执行动作。已存在同一幂等键时返回既有动作与 false，
	// 不产生第二条——这是「至少一次投递」在发起侧的对应保证。
	EnqueueLifecycleAction(ctx context.Context, action LifecycleAction) (LifecycleAction, bool, error)
	GetLifecycleAction(ctx context.Context, owner, id string) (LifecycleAction, bool, error)
	ListLifecycleActions(
		ctx context.Context,
		owner, projectID string,
		states []string,
		limit int,
	) ([]LifecycleAction, error)

	// ListOwnersWithPendingActions 给后台 worker 用：现在有哪些 owner 的队列里还有事要做。
	// 队列按 owner 隔离，worker 需要知道该向谁要活；不提供"跨 owner 一把领"的入口，
	// 是为了让隔离在持久层这一侧就成立，而不是靠调用方自觉。
	ListOwnersWithPendingActions(ctx context.Context, now time.Time, limit int) ([]string, error)

	// LeaseLifecycleActions 原子领取一批可执行动作：available_at 到点、依赖全部 succeeded、
	// 条件满足、授权未过期。授权已过期的动作在此直接转 expired，不会被领出来。
	LeaseLifecycleActions(
		ctx context.Context,
		owner string,
		leaseOwner string,
		leaseFor time.Duration,
		limit int,
		now time.Time,
	) ([]LifecycleLease, error)
	RenewLifecycleLease(
		ctx context.Context,
		owner, id, leaseOwner string,
		leaseUntil, now time.Time,
	) (LifecycleAction, bool, error)
	// MarkLifecycleRunning 把「租到了」推进为「已经发出去」。恢复时这两者要区别对待：
	// leased 可以直接重发，running 必须先按幂等键对账，避免重复副作用。
	MarkLifecycleRunning(ctx context.Context, owner, id, leaseOwner string, now time.Time) (LifecycleAction, error)
	CompleteLifecycleAction(
		ctx context.Context,
		owner, id, leaseOwner string,
		receipt LifecycleActionReceipt,
		output []LifecycleActionRef,
		now time.Time,
	) (LifecycleAction, error)
	// FailLifecycleAction 记一次失败并决定去向：未到上限则退避后回 pending，到上限进 dead。
	FailLifecycleAction(
		ctx context.Context,
		owner, id, leaseOwner string,
		reason string,
		now time.Time,
	) (LifecycleAction, error)
	CancelLifecycleAction(ctx context.Context, owner, id, reason string, now time.Time) (LifecycleAction, error)
	// ReconcileLifecycleLeases 回收过期租约，是重启恢复的入口：把没人再管的 leased/running
	// 放回队列（计一次尝试），把授权已过期的转 expired。返回受影响条数。
	ReconcileLifecycleLeases(ctx context.Context, now time.Time, limit int) (int, error)
	// PruneSucceededLifecycleActions removes expired successful receipts in bounded batches.
	// Referenced actions and all non-success states remain available for investigation.
	PruneSucceededLifecycleActions(ctx context.Context, before time.Time, limit int) (int, error)
	DeleteAccountLifecycleActions(ctx context.Context, owner string) error
}

func validWorkOrderStateName(state string) bool {
	switch state {
	case WorkOrderQueued, WorkOrderDispatching, WorkOrderRunning, WorkOrderReported,
		WorkOrderAccepted, WorkOrderChangesRequested, WorkOrderNeedsReview, WorkOrderBlocked,
		WorkOrderFailed, WorkOrderCancelled:
		return true
	default:
		return false
	}
}
