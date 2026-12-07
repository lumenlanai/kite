package relay

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/ids"
)

// ActionListProjection 与 ActionDetailProjection 是 Web / MCP 共用的 owner-scoped 安全读模型。
// 持久对象里用于恢复、去重、路由和复盘的字段不会因为“恰好有 json tag”就自动跨出这条边界。
type ActionListProjection struct {
	Projects   []ActionProject `json:"projects"`
	Total      int             `json:"total"`
	NextCursor string          `json:"nextCursor,omitempty"`
	Arranging  []string        `json:"arranging"`
	// Companions 是陪同行动（主对话 + 任务对话）：紧凑一行一条，读完整记录用 get_action(tk_…)。
	// 含对话已全部被移除的那些——行动记录不随会话一起消失。
	Companions          []taskListItem `json:"companions"`
	CompanionsTruncated bool           `json:"companionsTruncated"`
	// CompanionsUnavailable：这一次陪同行动没读出来（companions 为空不代表没有）。托管行动照常返回——
	// 陪同那一段读不出来不该把整页拖成失败。
	CompanionsUnavailable bool `json:"companionsUnavailable,omitempty"`
}

type ActionDetailProjection struct {
	Project         ActionProject                 `json:"project"`
	WorkOrderTotal  int                           `json:"workOrderTotal"`
	WorkOrders      []SafeWorkOrder               `json:"workOrders"`
	WorkReports     []SafeWorkReport              `json:"workReports"`
	AttemptReceipts []ActionAttemptReceipt        `json:"attemptReceipts"`
	QueuePositions  map[string]int                `json:"queuePositions"`
	LastTurnAt      map[string]string             `json:"lastTurnAt"`
	Plan            *ActionPlan                   `json:"plan,omitempty"`
	PlanNodes       []ActionPlanNode              `json:"planNodes,omitempty"`
	PlanProgress    *ActionPlanProgressProjection `json:"planProgress,omitempty"`
	LeadInvocations []LeadInvocation              `json:"leadInvocations,omitempty"`
	Events          []SafeDecisionInboxEvent      `json:"events"`
	NextSeq         uint64                        `json:"nextSeq"`
	Images          []ActionImage                 `json:"images,omitempty"`
}

type ActionPlanProgressProjection struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

type SafeWorkOrder WorkOrder
type SafeWorkReport WorkReport
type SafeDecisionInboxEvent DecisionInboxEvent

func marshalProjectionWithout(value any, forbidden ...string) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	for _, key := range forbidden {
		delete(object, key)
	}
	return json.Marshal(object)
}

func (order SafeWorkOrder) MarshalJSON() ([]byte, error) {
	type plain SafeWorkOrder
	return marshalProjectionWithout(plain(order),
		"sessionId", "idempotencyKey", "delegatedTaskId", "resultContract")
}

func (report SafeWorkReport) MarshalJSON() ([]byte, error) {
	type plain SafeWorkReport
	return marshalProjectionWithout(plain(report), "sessionId", "idempotencyKey")
}

func (event SafeDecisionInboxEvent) MarshalJSON() ([]byte, error) {
	type plain SafeDecisionInboxEvent
	raw, err := marshalProjectionWithout(plain(event), "idempotencyKey", "ackedBySessionId")
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	if payload, ok := object["payload"].(map[string]any); ok {
		delete(payload, "reviewReqId")
	}
	return json.Marshal(object)
}

// MarshalJSON 让 ActionProject 那三个**可空**时间字段的 omitempty 真正生效。
//
// 🔴 Go 的 `json:",omitempty"` 对 time.Time 这类非空 struct 永远不判空：零值
// `0001-01-01T00:00:00Z` 照样下发。那个串非空、可解析、差值是个合法的巨大数字——
// 前端常见的三条空值防御一条都拦不住，于是它会一路走到「739860 天前」
// （2026-09-02 用户在记忆页实拍到的正是这一幕）。
//
// 跨端约定 说的「服务端不下发零值」，
// 这里是它的**下一个消费方**：行动投影同时喂 Web 与 MCP，quotaPausedAt / quotaResumeAt /
// resourceWaitSince 三个字段在没有值时一直在下发零值串。加字段时问一句「除了我正在改的
// 这个页面还有谁读」，答案就是这里。
//
// createdAt / updatedAt 不在其中：它们永远存在，没有「没有这个时间」的状态。
func (project ActionProject) MarshalJSON() ([]byte, error) {
	type alias ActionProject // 借别名避免 MarshalJSON 递归
	out := struct {
		alias
		QuotaPausedAt               *time.Time                  `json:"quotaPausedAt,omitempty"`
		QuotaResumeAt               *time.Time                  `json:"quotaResumeAt,omitempty"`
		ResourceWaitSince           *time.Time                  `json:"resourceWaitSince,omitempty"`
		OrchestratorProfileSnapshot *ActionOrchestratorSnapshot `json:"orchestratorProfileSnapshot,omitempty"`
	}{alias: alias(project)}
	if !project.withoutLeadSnapshot {
		out.OrchestratorProfileSnapshot = &project.OrchestratorSnapshot
	}
	if !project.QuotaPausedAt.IsZero() {
		out.QuotaPausedAt = &project.QuotaPausedAt
	}
	if !project.QuotaResumeAt.IsZero() {
		out.QuotaResumeAt = &project.QuotaResumeAt
	}
	if !project.ResourceWaitSince.IsZero() {
		out.ResourceWaitSince = &project.ResourceWaitSince
	}
	return json.Marshal(out)
}

func safeActionProject(project ActionProject) ActionProject {
	project.withoutLeadSnapshot = project.DelegateMode == DelegateModeDirect || project.DelegateMode == DelegateModeRoute || project.DelegateMode == DelegateModeLegacySingle
	project.OrchestratorSessionID = ""
	project.CallerSkill = ""
	project.FieldNotes = ""
	return project
}

func safeActionWorkOrder(order WorkOrder) SafeWorkOrder {
	order.CallerSkill = ""
	order.SessionID = ""
	order.IdempotencyKey = ""
	order.DelegatedTaskID = ""
	order.ResultContract = ""
	order.ResourcePlan.RepoFingerprint = ""
	order.ResourcePlan.DispatchIdempotencyKey = ""
	order.ResourcePlan.DispatchIntentSHA256 = ""
	return SafeWorkOrder(order)
}

type safeStructuredResultRef struct {
	Schema    string `json:"schema"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"sizeBytes"`
}

func safeActionWorkReport(report WorkReport) SafeWorkReport {
	report.SessionID = ""
	report.IdempotencyKey = ""
	// 大结果在对象存储里时只回校验信息，不回内部 storageRef；普通内联业务结果原样保留。
	if ref, ok := decodeStructuredResultRef(report.Result); ok {
		report.Result, _ = json.Marshal(safeStructuredResultRef{
			Schema: ref.Schema, SHA256: ref.SHA256, SizeBytes: ref.SizeBytes,
		})
	}
	return SafeWorkReport(report)
}

func safeLeadInvocation(invocation LeadInvocation) LeadInvocation {
	invocation.Error = ""
	invocation.RawResult = ""
	invocation.IdempotencyKey = ""
	return invocation
}

func safeActionEvent(event DecisionInboxEvent) SafeDecisionInboxEvent {
	// 投递中的答复占位还没有结论：照「仍在等」给出去（汇流 DC-1 复审 C2）。
	event = actionDecisionEventAsSeen(event)
	event.IdempotencyKey = ""
	event.AckedBySessionID = ""
	event.Payload.ReviewReqID = ""
	return SafeDecisionInboxEvent(event)
}

// buildActionListPageProjection / buildActionDetailProjection 是**纯投影**：只读，不写任何行动状态、
// 修订号、事件或委托同步。list_actions / get_action 对外声明只读，委托只读票也能调用，
// 终态修复因此不能挂在这里——它只属于领队会话结束的生命周期与后台维护扫描
// （reconcileActionLeadSettlements）。
func (a *App) buildActionListPageProjection(ctx context.Context, owner string, query ActionProjectPageQuery) (ActionListProjection, error) {
	return a.buildActionListPageWithKind(ctx, owner, query, "")
}
func (a *App) buildActionListPageWithKind(ctx context.Context, owner string, query ActionProjectPageQuery, include string) (ActionListProjection, error) {
	page, err := a.actionRuntime.ListProjectPage(ctx, owner, query)
	projects := page.Projects
	if err != nil {
		return ActionListProjection{}, err
	}
	visible := projects
	arranging := a.arrangingActionProjects(ctx, owner, visible)
	for i := range visible {
		visible[i] = listSafeActionProject(visible[i])
	}
	companions, err := a.listTaskItems(ctx, owner, include, taskListCompanionsMax+1)
	if err != nil {
		// 🔴 托管行动已经读到了：陪同那一段失败只把那一段标成没读到，不把整页变成 503。
		if a.log != nil {
			a.log.Warn("relay: 行动列表的陪同行动没读出来，只返回托管行动",
				zap.String("cause", actionRuntimeErrorCause(err)), zap.Error(err))
		}
		return ActionListProjection{
			Projects: visible, Total: page.Total, NextCursor: page.NextCursor, Arranging: arranging, Companions: []taskListItem{}, CompanionsUnavailable: true,
		}, nil
	}
	truncated := len(companions) > taskListCompanionsMax
	if truncated {
		companions = companions[:taskListCompanionsMax]
	}
	return ActionListProjection{Projects: visible, Total: page.Total, NextCursor: page.NextCursor, Arranging: arranging, Companions: companions, CompanionsTruncated: truncated}, nil
}

func (a *App) buildActionDetailProjection(
	ctx context.Context,
	owner, projectID string,
	afterSeq uint64,
) (ActionDetailProjection, bool, error) {
	project, found, err := a.actionRuntime.GetProject(ctx, owner, strings.TrimSpace(projectID))
	if err != nil || !found || !actionProjectVisibleInCenter(project) {
		return ActionDetailProjection{}, false, err
	}
	orderPage, err := a.actionRuntime.ListWorkOrderPage(ctx, owner, ActionWorkOrderPageQuery{ProjectID: project.ID, Limit: 1000, HideNeverDispatched: true})
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	orders := orderPage.Orders
	safeOrders := make([]SafeWorkOrder, len(orders))
	reports := make([]SafeWorkReport, 0, len(orders))
	lastTurnAt := make(map[string]string)
	latest, err := a.actionRuntime.LatestWorkReports(ctx, owner, orders)
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	for i, order := range orders {
		if report, found := latest[order.ID]; found {
			reports = append(reports, safeActionWorkReport(report))
		}
		if order.State == WorkOrderRunning || order.State == WorkOrderChangesRequested {
			turns, turnErr := a.actionRuntime.ListActionWorkerTurns(
				ctx, owner, order.ID, order.Attempt, 0,
			)
			if turnErr == nil && len(turns) > 0 {
				lastTurnAt[order.ID] = turns[len(turns)-1].CreatedAt.UTC().Format(time.RFC3339Nano)
			}
		}
		safeOrders[i] = safeActionWorkOrder(order)
	}

	queued, err := a.actionRuntime.ListQueuedWorkOrders(ctx, owner, 5000)
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	queuePositions := make(map[string]int)
	for index, order := range queued {
		queuePositions[order.ID] = index + 1
	}
	receipts, err := a.actionRuntime.ListActionAttemptReceipts(ctx, owner, project.ID, 5000)
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	events, err := a.actionRuntime.ListDecisionInbox(ctx, owner, project.ID, afterSeq, true, 1000)
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	nextSeq := afterSeq
	safeEvents := make([]SafeDecisionInboxEvent, len(events))
	for i := range events {
		safeEvents[i] = safeActionEvent(events[i])
		if events[i].Seq > nextSeq {
			nextSeq = events[i].Seq
		}
	}

	projection := ActionDetailProjection{
		Project: safeActionProject(project), WorkOrders: safeOrders, WorkOrderTotal: orderPage.Total, WorkReports: reports,
		AttemptReceipts: receipts, QueuePositions: queuePositions, LastTurnAt: lastTurnAt,
		Events: safeEvents, NextSeq: nextSeq,
	}
	plan, nodes, planFound, err := a.actionRuntime.GetActionPlan(ctx, owner, project.ID, 0)
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	if planFound {
		done, total := actionPlanProgress(nodes)
		projection.Plan = &plan
		projection.PlanNodes = nodes
		projection.PlanProgress = &ActionPlanProgressProjection{Done: done, Total: total}
	}
	invocations, err := a.actionRuntime.ListLeadInvocations(ctx, owner, project.ID, 500)
	if err != nil {
		return ActionDetailProjection{}, false, err
	}
	for i := range invocations {
		invocations[i] = safeLeadInvocation(invocations[i])
	}
	projection.LeadInvocations = invocations
	if a.actionImages != nil {
		images, imageErr := a.actionImages.ListActionImages(ctx, owner, project.ID)
		if imageErr == nil {
			projection.Images = images
		}
	}
	return projection, true, nil
}

func (a *App) actionTrackingOwnerFor(originMachine, sessionID string) (string, error) {
	owner, owned, err := lookupMachineOwner(a.authn, originMachine)
	if err != nil || !owned || strings.TrimSpace(owner) == "" {
		return "", errActionSessionIdentity
	}
	session, found := a.sessions.Get(sessionID)
	if !found || !session.Running || session.MachineID != originMachine || session.ActionRole != "" ||
		strings.TrimSpace(session.StartedBy) != strings.TrimSpace(owner) {
		return "", errActionSessionIdentity
	}
	return strings.TrimSpace(owner), nil
}

func (a *App) handleActionTrackingTool(
	ctx context.Context,
	owner, method string,
	raw json.RawMessage,
) (any, error) {
	switch method {
	case actionMethodListActions:
		var args ActionProjectPageQuery
		if decodeActionArguments(raw, &args) != nil {
			return nil, actionError("invalid_arguments", "list_actions 参数无效")
		}
		kind, err := actionKindArgument(raw, args.Kind, "")
		if err != nil {
			return nil, actionError("invalid_arguments", "list_actions 参数无效")
		}
		args.Kind = kind
		if _, _, err := args.decode(); err != nil {
			return nil, actionError("invalid_arguments", "list_actions 参数无效")
		}
		return a.buildActionListPageWithKind(ctx, owner, args, args.Kind)
	case actionMethodGetAction:
		var args struct {
			ActionID string `json:"actionId"`
			AfterSeq uint64 `json:"after_seq"`
		}
		if decodeActionArguments(raw, &args) != nil || !ids.ValidOpaqueID(args.ActionID, 64) {
			return nil, actionError("invalid_arguments", "get_action 参数无效")
		}
		// 陪同行动（tk_…）：返回完整行动记录——成员对话（含已被移除的）、各自最后结论、
		// 会话归档、交接、结束原因与收尾记录。
		if strings.HasPrefix(args.ActionID, "tk_") {
			rec, found, err := a.buildTaskRecord(ctx, owner, args.ActionID)
			if err != nil {
				return nil, actionError("action_runtime_unavailable", "会话记录暂时读不到")
			}
			if !found {
				return nil, actionError("not_found", "会话不存在")
			}
			return rec, nil
		}
		projection, found, err := a.buildActionDetailProjection(ctx, owner, args.ActionID, args.AfterSeq)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, actionError("not_found", "会话不存在")
		}
		return projection, nil
	default:
		return nil, actionError("invalid_arguments", "未知会话追踪方法")
	}
}

// listSafeActionProject 是列表用的投影：在安全投影之上，把**任务书原文**裁短。
//
// 列表和详情不该给同样多的东西。
//
// 2026-09-02 在一个真实账号上调 list_actions：返回 912 行 / 52,453 字符，
// 超过 MCP 客户端单次结果上限被直接拒收，调用方什么都拿不到。原因是每一条都带**完整
// objective 原文**——一场行动的任务书动辄三五千字，十几场就把上限撑爆。
// Web 与 MCP 复用同一份投影，浏览器接得住、MCP 客户端接不住； C5「MCP 与 Web 同源」
// 是按字段一致去验的，没有人验体积。行动越攒越多，这条路必然失效。
//
// 裁的是列表这一份：要认出「这是哪一件事」有 title 和 brief 就够了，
// 真要读全文点进去（get_action / 详情页）照旧给完整的。
func listSafeActionProject(project ActionProject) ActionProject {
	safe := safeActionProject(project)
	safe.Objective = truncateRunes(strings.TrimSpace(safe.Objective), listObjectiveRunes)
	return safe
}

// listObjectiveRunes 是列表里每条任务书的取用上限：够看出这是哪件事，不够读全文。
const listObjectiveRunes = 300
