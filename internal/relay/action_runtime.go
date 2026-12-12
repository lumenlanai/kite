package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

var (
	errActionRuntimeInvalid  = errors.New("invalid action runtime object")
	errActionRuntimeConflict = errors.New("action runtime revision or identity conflict")
	errActionRuntimeNotFound = errors.New("action runtime object not found")
	errActionRuntimeNoLead   = errors.New(actionMessageNoLeadCode)
)

// Historical action projects keep these mode values for readback.
const (
	DelegateModeDirect       = "direct"
	DelegateModeRoute        = "route"
	DelegateModeManaged      = "managed"
	DelegateModeLegacySingle = "single"
)

const (
	ActionProjectDraft           = "draft"
	ActionProjectRunning         = "running"
	ActionProjectWaitingDecision = "waiting_decision"
	// ActionProjectWaitingResource：停在等执行名额上。
	// 🔴 它此前不存在——拿不到名额时工单静默留在队列里、项目状态一动不动，
	// 界面上仍显示「进行中」：用户以为在跑、实际早停了。
	ActionProjectWaitingResource = "waiting_resource"
	ActionProjectPaused          = "paused"
	ActionProjectCompleted       = "completed"
	ActionProjectFailed          = "failed"
	ActionProjectCancelled       = "cancelled"
)

const (
	WorkOrderQueued      = "queued"
	WorkOrderDispatching = "dispatching"
	WorkOrderRunning     = "running"
	WorkOrderReported    = "reported"

	WorkOrderAccepted         = "accepted"
	WorkOrderChangesRequested = "changes_requested"
	WorkOrderNeedsReview      = "needs_review"
	WorkOrderBlocked          = "blocked"
	WorkOrderFailed           = "failed"
	WorkOrderCancelled        = "cancelled"
)

const (
	ResourceShared    = "shared"
	ResourceExclusive = "exclusive"
)

// ActionContextRef points to immutable context in docs app without copying its body into Kite.
type ActionContextRef = ext.ActionContextRef

// ActionOrchestratorSnapshot fixes the lead identity and methodology for one project. The account
// DispatchPolicy is deliberately absent: new claims must evaluate the latest account policy.
type ActionOrchestratorSnapshot = ext.ActionOrchestratorSnapshot

type ActionProject struct {
	// Set only on the safe read projection; runtime cloning keeps the snapshot.
	withoutLeadSnapshot bool
	ID                  string `json:"id"`
	Owner               string `json:"-"`
	Title               string `json:"title"`
	Objective           string `json:"objective"`
	// Brief 是这场行动「给人读的那一段」。
	//
	// 🔴 此前标题位与正文位之间缺了一档。 给标题位加了 Title（48 字硬上限），
	// 而 Objective 是机读任务书——调用方为了把上下文说全，往里塞整份结构化载荷是**对的**。
	// 缺的是中间那句「这件事要做什么、做完什么样」：人点开一场行动最先想读的那段话，
	// 在此之前只能由渲染层从机读载荷里截前三行凑出来。截得再好也只是凑。
	//
	// 三者各司其职：Title 是标题位（短名）、Brief 是正文位的第一段（人话）、
	// Objective 是机读任务书。不给 Brief 时渲染层沿用收敛兜底，旧调用方一个字不改也不会更差。
	Brief string `json:"brief,omitempty"`
	// CallerSkill 是通用委托调用方声明的私有行为契约。它需要跨重启与 managed 派生持久化，
	// 但不属于行动 UI／普通 API 投影，绝不直接序列化给浏览器或回调。
	CallerSkill           string                     `json:"-"`
	ContextRefs           []ActionContextRef         `json:"contextRefs"`
	ContractRef           ActionContextRef           `json:"contractRef"`
	OrchestratorSnapshot  ActionOrchestratorSnapshot `json:"orchestratorProfileSnapshot"`
	LimitsSnapshot        OrchestratorLimits         `json:"limitsSnapshot"`
	OrchestratorSessionID string                     `json:"orchestratorSessionId,omitempty"`
	State                 string                     `json:"state"`
	Revision              uint64                     `json:"revision"`
	CreatedAt             time.Time                  `json:"createdAt"`
	UpdatedAt             time.Time                  `json:"updatedAt"`

	// 领队账号额度用尽导致的暂停。两个字段一起用，缺一不可：
	//   - QuotaPausedAt 非零 = 这次 paused 是额度导致的，**只有它**允许被额度协调器自动恢复。
	//     领队 PTY 结束等其它原因导致的 paused 保持零值，永远不会被自动拉回 running。
	//   - QuotaResumeAt = 额度窗口报出的恢复时刻，既是自动复查的时间锚，也是给用户看的「预计 HH:MM 恢复」。
	// 恢复后两个字段一并清零——留着会让下一次非额度暂停被误判成可自动恢复。
	QuotaPausedAt time.Time `json:"quotaPausedAt,omitempty"`
	QuotaResumeAt time.Time `json:"quotaResumeAt,omitempty"`

	// 等待名额。
	//
	// 🔴 拿不到名额既不是失败也不该无限重试。此前它两样都不是——工单静默留在队列里，
	// 项目状态一动不动，界面上仍显示「进行中」：用户以为在跑、实际早停了。
	// 这四个字段让「停在等名额上」成为一个能被看见、能被解释、能被问人的显式状态。
	//
	// 三条纪律（拍板事项 4 的配套）：
	//   1. 拿不到名额 → 进入等待，重试带退避且有次数上界，原因如实显示；
	//   2. 等待超过阈值 → 走决策提醒问人，给「继续等 / 提高上限 / 结束」三条出路，不许静默僵着；
	//   3. **绝不因为拿不到资源就唤起领队**——那是调度问题不是计划问题，让模型去评估
	//      既花钱又解决不了。领队只在节点到终态时被唤起。
	ResourceWaitSince    time.Time `json:"resourceWaitSince,omitempty"`
	ResourceWaitReason   string    `json:"resourceWaitReason,omitempty"`
	ResourceWaitDetail   string    `json:"resourceWaitDetail,omitempty"`
	ResourceWaitAttempts uint32    `json:"resourceWaitAttempts,omitempty"`

	// DelegateSource 说明这场行动是谁委托建出来的。
	//
	// 🔴 它是**结构化**的，不是拼进标题字符串的一段文字：拼字符串既没法本地化，
	// 也没法让界面把它渲染成徽标或筛选项。用户自己起的行动这一项为空。
	DelegateSource ActionDelegateSource `json:"delegateSource,omitempty"`
	// DelegateMode 保留通用委托声明的 direct / route / managed 语义。
	// 三种模式均对行动所有者可见；direct / route 的单工单没有领队和计划，
	// 详情按该模式展示执行事实，不推导受管行动的安排进度。
	DelegateMode string `json:"delegateMode,omitempty"`

	// FinalAnswer 是**交给用户的结论**。
	//
	// 🔴 它不是计划摘要（那说的是「这一版改了什么」），也不是某一步的报告。
	// 它是这场行动跑完之后，领队用一段话交出去的东西本身。
	//
	// 2026-08-28 生产实拍（ap_a692d34f）：轻量场跑了 43 分钟、三节点全部验收通过，
	// 而这件事的结论只有一句——「这条缺陷 17 天前已被修掉，所以零改动零 PR」。
	// 界面上没有一处说它：领队此前**没有任何位置**写下这句话（answer 字段的契约写着
	// 「只有 noWorkNeeded=true 时才填」），用户只能读完三份报告自己拼。
	//
	// 空 = 领队没给（老数据、被取消的行动、还没跑完）。界面照旧只显示终局那一行，不编。
	FinalAnswer string `json:"finalAnswer,omitempty"`
	// FieldNotes 是领队自己记下的**现场速记**，跨轮传递。
	//
	// 🔴 领队是一次性调用：每一轮都是全新的进程，上一轮读过什么、确认过什么它一概不知。
	// 2026-08-28 实测：轻量场只有 2 个节点，领队自己却占了整场 27 分钟的 48.3%；
	// 而那些时间的大头是**每轮重新认识一遍现场**——同一份 CLAUDE.md 读三遍、
	// 同一个机群扫三遍，每遍都得出同样的结论。
	//
	// 它是**起点不是结论**：会变的（分支 HEAD、文件内容、谁在忙）仍要现场核实；
	// 不变的（机群有哪几台、仓库在哪、基线 SHA、已读文档 id@version）不必再问一遍。
	// 由领队自己写——哪几条值得带下去，只有它判断得了；relay 替它挑，挑错比不挑更糟。
	FieldNotes string `json:"fieldNotes,omitempty"`
}

// ActionDelegateSource 是行动的委托来源。
//
// 边界：DisplayName 给人看（已按用户语言解析好），AppID 给程序用。
// 界面上不出现 appId、scope、路由等内部标识。
type ActionDelegateSource = ext.ActionDelegateSource

type WorkOrder = ext.WorkOrder

// WorkOrderCallerIntent 是调用方随委托请求交来、云鸢在派发之前就该知道的那几件事
//
// 🔴 里面**一项权限都没有**：CriticalActions 说的是「这一步会做哪几件必须停到人的事」，
// 不是「请放行这几件事」。它翻成动作面之后照旧走 unattendedScopeGate 与
// criticalChangeGateForOrder，一道闸都不少。
type WorkOrderCallerIntent = ext.WorkOrderCallerIntent

// WorkOrderExecutor 是阶段执行档案的三个值。取值是目标 CLI 自己那套写法，relay 不认识也不校验取值，
// 只收形状（见 validWorkOrderExecutor）；那家做不到时调用照常跑完，并如实回报「这一项没生效」。
type WorkOrderExecutor = ext.WorkOrderExecutor

// maxWorkOrderExecutorOptionRunes 是模型 / 思考深度单值的上限。它们要原样进目标机的命令行，
// 各家的写法都远在这之内；更长的只可能是把一句说明塞进了取值位。
const maxWorkOrderExecutorOptionRunes = 128

// validWorkOrderExecutor 收执行档案的形状：智能体是标识符；模型与思考深度是单个取值，
// 不含空白与控制字符——它们会成为命令行里的一个参数，含空白就说明填进来的是一句话。
func validWorkOrderExecutor(executor WorkOrderExecutor) bool {
	if executor.Agent != "" && !ids.ValidOpaqueID(executor.Agent, 64) {
		return false
	}
	for _, value := range []string{executor.Model, executor.Effort} {
		if value == "" {
			continue
		}
		if !validActionText(value, maxWorkOrderExecutorOptionRunes, true) ||
			len(strings.Fields(value)) != 1 || strings.Fields(value)[0] != value {
			return false
		}
	}
	return true
}

// emptyWorkOrderCallerIntent 报告这张工单上没有调用方声明（存量工单与非委托工单）。
func emptyWorkOrderCallerIntent(intent WorkOrderCallerIntent) bool {
	return len(intent.CriticalActions) == 0 && intent.TaskKind == "" && !intent.ReadOnly &&
		intent.GitRef == "" && len(intent.ExclusiveResources) == 0 && intent.Executor == nil
}

// validWorkOrderCallerIntent 收调用方声明的形状。空声明合法（存量与非委托工单）。
func validWorkOrderCallerIntent(intent WorkOrderCallerIntent) bool {
	if emptyWorkOrderCallerIntent(intent) {
		return true
	}
	for _, action := range intent.CriticalActions {
		if !wire.ValidCriticalAction(action) {
			return false
		}
	}
	// 任务类别与 gitRef 与资源计划里那两项同尺；早于本版写下的纯 ASCII 标识仍读得回。
	if intent.TaskKind != "" &&
		!validTaskKind(intent.TaskKind) && !ids.ValidOpaqueID(intent.TaskKind, 64) {
		return false
	}
	if intent.GitRef != "" && !validActionText(intent.GitRef, 255, true) {
		return false
	}
	for _, resource := range intent.ExclusiveResources {
		if !ids.ValidOpaqueID(resource, 128) {
			return false
		}
	}
	if intent.Executor != nil && !validWorkOrderExecutor(*intent.Executor) {
		return false
	}
	return true
}

// WorkOrderResourcePlan is declared once by kite_spawn_worker before claim acquisition.
// CanonicalWorkspace and RepoFingerprint are supplied by the target daemon, never the caller.
type WorkOrderResourcePlan = ext.WorkOrderResourcePlan

type ResourceDemand = ext.ResourceDemand

type ResourceClaim = ext.ResourceClaim

// ActionRuntimeRepo is the single persistence boundary for the project graph and resource
// coordinator. Implementations must preserve owner isolation and acquire all demands atomically.
type ActionRuntimeRepo interface {
	CreateProject(ctx context.Context, project ActionProject) (ActionProject, error)
	GetProject(ctx context.Context, owner, id string) (ActionProject, bool, error)
	FindProjectBySession(ctx context.Context, owner, sessionID string) (ActionProject, bool, error)
	UpdateProject(ctx context.Context, project ActionProject) (ActionProject, error)
	// RetargetProject 改这场行动的执行安排：哪台机器、哪个智能体、哪个工作目录
	// （「换个方式办」）。
	//
	// 🔴 快照在 UpdateProject 里是**不可变**的，那不是疏忽：它是这场行动启动时钉下的授权
	// 前提，随手改会让已经派出去的工单与「它当初凭什么被允许」对不上。所以改判走这个独立
	// 入口——一次只动这三项，其余字段一个字不改，用同一把乐观锁；方法论引用由调用方从
	// 现状带回来（换机器不等于换方法论）。终态行动不接受改判。
	RetargetProject(
		ctx context.Context,
		owner, id string,
		snapshot ActionOrchestratorSnapshot,
		expectedRevision uint64,
	) (ActionProject, error)
	DeleteProject(ctx context.Context, owner, id string, expectedRevision uint64) error
	ListProjects(ctx context.Context, owner string, limit int) ([]ActionProject, error)
	ListProjectPage(ctx context.Context, owner string, query ActionProjectPageQuery) (ActionProjectPage, error)
	ListWorkOrderPage(ctx context.Context, owner string, query ActionWorkOrderPageQuery) (ActionWorkOrderPage, error)
	ListLiveProjects(ctx context.Context, owner string) ([]ActionProject, error)
	ListAuditProjects(context.Context, string, auditReadWindow) ([]ActionProject, error)
	AuditSessionProjects(context.Context, string, []string) (map[string]string, error)
	AuditProjectTasks(context.Context, string, []string) (map[string]string, error)
	LatestWorkReports(ctx context.Context, owner string, orders []WorkOrder) (map[string]WorkReport, error)
	// ListProjectsAwaitingLeadSettlement 跨账号按 id 升序、以 id 为键集游标翻页，返回可能还挂着领队会话、
	// 等待结算的行动（状态 running / waiting_decision / paused，且绑着真领队会话号）。
	// 只做粗筛（不看账号是否有登记机器、也不看 updated_at 新旧）；细判交给 actionProjectAwaitingLeadSettlement。
	// afterID="" 从头开始；返回空切片表示翻完。limit 受 1000 封顶。
	ListProjectsAwaitingLeadSettlement(ctx context.Context, afterID string, limit int) ([]ActionProject, error)

	CreateWorkOrder(ctx context.Context, order WorkOrder) (WorkOrder, bool, error)
	CreatePlannedWorkOrder(
		ctx context.Context,
		order WorkOrder,
		expectedProjectRevision uint64,
	) (WorkOrder, bool, uint64, error)
	GetWorkOrder(ctx context.Context, owner, id string) (WorkOrder, bool, error)
	FindWorkOrderBySession(ctx context.Context, owner, sessionID string) (WorkOrder, bool, error)
	UpdateWorkOrder(ctx context.Context, order WorkOrder) (WorkOrder, error)
	RequeueWorkOrder(
		ctx context.Context,
		owner, id string,
		expectedRevision uint64,
		now time.Time,
	) (WorkOrder, error)
	// RetryWorkOrder 把一张停下来的工单排回队列，让它再跑一次。
	//
	// manual 说明这一次是**人在界面上点的**：那个事实要跟着工单走，
	// 否则派发闸只看得到 attempt，把它当成自动返工的第 N 次一路拒到底。
	RetryWorkOrder(
		ctx context.Context,
		owner, id string,
		expectedRevision uint64,
		now time.Time,
		manual bool,
	) (WorkOrder, error)
	ListWorkOrders(ctx context.Context, owner, projectID string, limit int) ([]WorkOrder, error)
	ListQueuedWorkOrders(ctx context.Context, owner string, limit int) ([]WorkOrder, error)

	SubmitWorkReport(
		ctx context.Context,
		report WorkReport,
		expectedWorkOrderRevision, expectedReportRevision uint64,
	) (WorkReport, DecisionInboxEvent, bool, error)
	GetLatestWorkReport(
		ctx context.Context,
		owner, workOrderID string,
		attempt uint32,
	) (WorkReport, bool, error)
	DecideWorkReport(
		ctx context.Context,
		decision WorkReportDecision,
	) (WorkOrder, DecisionInboxEvent, bool, error)
	RequestDecision(
		ctx context.Context,
		request ActionDecisionRequest,
	) (ActionProject, DecisionInboxEvent, bool, error)
	MarkWorkOrderNeedsReview(
		ctx context.Context,
		mark WorkOrderReviewMark,
	) (WorkOrder, DecisionInboxEvent, bool, error)
	AppendWorkerSignal(
		ctx context.Context,
		signal WorkerSignal,
	) (DecisionInboxEvent, bool, error)
	// AppendUserMessage 记下用户中途说的一句话。
	//
	// 收话与否由**这里**判：只在暂停与还没开工时收下。在跑时拒收的判据必须落在持久层，
	// 否则多开一个标签页就绕过去了——前端把输入框收起来只是同一条规则的表达。
	AppendUserMessage(
		ctx context.Context,
		message ActionUserMessage,
	) (DecisionInboxEvent, bool, error)
	// CountPendingActionDecisions 报出这个账号名下每场行动还有几条提问没答。
	//
	// 🔴 红点的口径从「有几个项目停在等人拍板」改成「有几件事在等你」，而承载不能是
	// 「逐个项目各查一次收件箱」——那在一个账号有上百场行动时会把导航红点变成上百次查询。
	// 一次查询回全部计数，附带项目当前状态，让调用方自己决定哪些状态该计入。
	CountPendingActionDecisions(
		ctx context.Context,
		owner string,
		limit int,
	) ([]PendingActionDecisionCount, error)
	ListDecisionInbox(
		ctx context.Context,
		owner, projectID string,
		afterSeq uint64,
		includeAcked bool,
		limit int,
	) ([]DecisionInboxEvent, error)
	// ListDecisionInboxByType 只取某一类事件。
	//
	// 🔴 不能用「取最旧 N 条再在内存里筛类型」代替它。收件箱里有好几类事件**从来没有人结清**
	// （执行体每一轮的兜底信号、已提交的报告…），它们只增不减；跑久了的行动前 N 条全是它们，
	// 而用户刚说的那句话 seq 最大，落在窗口之外——领队永远读不到，界面却已经回了「已记下」。
	// 类型过滤必须下推到查询里，让窗口只受这一类事件的条数约束。
	ListDecisionInboxByType(
		ctx context.Context,
		owner, projectID, eventType string,
		includeAcked bool,
		limit int,
	) ([]DecisionInboxEvent, error)
	// GetDecisionInboxEvent 按 (owner, projectID, seq) 点查一条收件箱事件。
	//
	// 🔴 撤回与改写要定位的就是**这一条**。此前它们把这场行动的插话拉回一千条再线性找一遍：
	// 一次撤回的代价与这场行动说过多少话成正比，而话说得越多的行动越可能要撤回。更糟的是
	// 那个一千条的窗口本身就是上界——超出去之后，早先那些话再也撤不掉，而界面上它们还列着。
	GetDecisionInboxEvent(
		ctx context.Context,
		owner, projectID string,
		seq uint64,
	) (DecisionInboxEvent, bool, error)
	// LatestDecisionInboxSeq 报出这场行动收件箱里最大的那个序号（一条都没有时给 0）。
	//
	// 它是「这场行动有没有新事实」的水位：对账循环拿它决定要不要真去同步一遍，
	// 而不是每 20 秒把每一场停下来的行动的计划与收件箱整个读一遍。
	LatestDecisionInboxSeq(ctx context.Context, owner, projectID string) (uint64, error)
	// answer 非空时把答复原文一并落进事件载荷：headless 领队没有常驻会话，
	// 答复不"送"给谁，只在下一次唤起时被读到——不落库就等于用户白答了。
	AckDecisionInbox(
		ctx context.Context,
		owner, projectID, sessionID string,
		seqs []uint64,
		answer string,
		now time.Time,
	) (int, error)

	// SupersedeDecisionInbox 把**前提已经不成立**的问一次性作废。
	//
	// 只动这个项目下未 ack、且 questionCode 命中给定集合的那些——**领队与执行体自己写的
	// 问话不在其中**（它们没有 questionCode，问的也不是云鸢自己那点调度状况）。
	// 作废落的仍是 acked_at（待回复计数据此归零），同时在载荷上打 Superseded，
	// 好让界面把「不必再答」与「用户真答了」分开说。
	//
	// 返回作废了几条；一条都没有不是错误——那是常态（多数行动根本没问过）。
	//
	// 返回真正作废了的那几条的事件编号：列出与作废在同一个事务里，
	// 调用方据此收通知，不会漏掉中途新来、也被一并作废的那条。
	SupersedeDecisionInbox(
		ctx context.Context,
		owner, projectID string,
		questionCodes []string,
		now time.Time,
	) ([]string, error)
	// VoidDecisionInboxEvents 按序号作废几条提问：结清者记 action-void，
	// 载荷打 Superseded 并写下 reason（如 worker_gave_up），界面据此说清「为什么不用再答」。
	// 已结清的跳过；一条都没动不是错误。
	VoidDecisionInboxEvents(
		ctx context.Context,
		owner, projectID string,
		seqs []uint64,
		reason string,
		now time.Time,
	) (int, error)
	// FinishDecisionInboxClaim 收尾一次「先占住、再投递」的答复（汇流 DC-1 复审 S1）。
	//
	// 占位就是一次 AckDecisionInbox：结清者记成这次独有的 claim 票（actionDecisionClaimPrefix 开头），
	// 影响行数为 1 才算占到。投递成功后把结清者改成真正的答复者；投递失败时 release=true，
	// 把这条提问放回去（acked_at 置空、答复原文清掉），用户还能再答一次。
	// 只动结清者仍是这张票的那一行；返回是否动到了。
	FinishDecisionInboxClaim(
		ctx context.Context,
		owner, projectID string,
		seq uint64,
		claim, settledBy string,
		release bool,
	) (bool, error)
	// ListDecisionInboxClaims 列出这个行动下结清者仍是占位票的提问（汇流 DC-1 复审 C1/C2）：
	// 占住了、还没确认也没放回的那些。对账循环据此把超时的占位放回去，重算「等人拍板」时
	// 把它们当成仍在等。按序号升序，最多 limit 条。
	ListDecisionInboxClaims(
		ctx context.Context,
		owner, projectID string,
		limit int,
	) ([]DecisionInboxEvent, error)

	// 行动级并发预留：主体是「一场行动要 N 个执行名额」，
	// 与「某工单某次尝试」的认领并列，见 action_slot_reservation.go。
	ActionSlotReservationRepo

	// 计划与计划节点：计划是一等对象、有修订链，
	// 工单降为「计划节点的一次执行实例」，见 action_plan.go。
	ActionPlanRepo

	// 领队调用记录：调用上界默认不限，可见性就是唯一的护栏。
	LeadInvocationRepo
	ActionWorkerTurnRepo
	ActionAttemptReceiptRepo
	// ActionScopeGrantRepo 是关键变更的一次性授权：用户点头这件事本身
	// 成为一个持久事实，窄到「这一场行动的这一步的这一组动作面」，且只能用一次。
	ActionScopeGrantRepo
	// ActionCallTurnRepo 是 headless 调用（领队 + 执行体）的过程留存。
	ActionCallTurnRepo

	TryAcquireClaim(ctx context.Context, claim ResourceClaim, now time.Time) (ResourceClaim, bool, error)
	RenewClaim(
		ctx context.Context,
		owner, claimID string,
		attempt uint32,
		leaseOwner string,
		leaseUntil, now time.Time,
	) (ResourceClaim, bool, error)
	ReleaseClaim(ctx context.Context, owner, claimID string, attempt uint32, leaseOwner string) (bool, error)
	ListActiveClaims(ctx context.Context, owner string, now time.Time) ([]ResourceClaim, error)
	ListClaims(ctx context.Context, owner string, limit int) ([]ResourceClaim, error)
	DeleteAccount(ctx context.Context, owner string) error
}

func normalizeActionContextRef(ref *ActionContextRef) {
	ref.ProjectID = strings.TrimSpace(ref.ProjectID)
	ref.DocumentID = strings.TrimSpace(ref.DocumentID)
}

func validActionContextRef(ref ActionContextRef) bool {
	return ids.ValidOpaqueID(ref.ProjectID, 191) &&
		ids.ValidOpaqueID(ref.DocumentID, 191) &&
		ref.Version > 0
}

func emptyActionContextRef(ref ActionContextRef) bool {
	return ref == (ActionContextRef{})
}

func validActionText(value string, maxRunes int, required bool) bool {
	if required && strings.TrimSpace(value) == "" {
		return false
	}
	return utf8.ValidString(value) &&
		utf8.RuneCountInString(value) <= maxRunes &&
		!strings.ContainsRune(value, '\x00') &&
		!containsControlExceptWhitespace(value)
}

func validActionMethodologyRef(ref OrchestratorMethodologyRef) bool {
	if ref == (OrchestratorMethodologyRef{}) {
		return true
	}
	if !ids.ValidOrchestratorIdentifier(ref.Provider, 64) || !ids.ValidOrchestratorIdentifier(ref.ID, 128) ||
		!ids.ValidOrchestratorIdentifier(ref.Version, 64) || len(ref.SHA256) != 64 {
		return false
	}
	_, err := hex.DecodeString(ref.SHA256)
	return err == nil
}

func normalizeActionProject(project *ActionProject) {
	project.ID = strings.TrimSpace(project.ID)
	project.Owner = strings.TrimSpace(project.Owner)
	project.Title = strings.TrimSpace(project.Title)
	project.Objective = strings.TrimSpace(project.Objective)
	project.CallerSkill = strings.TrimSpace(project.CallerSkill)
	// brief 在这里过同一把尺子：不管它从委托契约、MCP 工具还是网页进来，
	// 落库前都被截到上限、剥掉控制字符。收敛只有一处，别处不必再判一次。
	project.Brief = actionDisplayBrief(project.Brief)
	// 终局结论与计划摘要同一把尺子（maxActionPlanSummaryRunes）：落库上限一处说了算。
	project.FinalAnswer = truncateLeadText(strings.TrimSpace(project.FinalAnswer),
		maxActionPlanSummaryRunes)
	project.State = strings.TrimSpace(project.State)
	project.OrchestratorSessionID = strings.TrimSpace(project.OrchestratorSessionID)
	project.DelegateSource.AppID = strings.TrimSpace(project.DelegateSource.AppID)
	project.DelegateSource.DisplayName = strings.TrimSpace(project.DelegateSource.DisplayName)
	project.DelegateMode = strings.ToLower(strings.TrimSpace(project.DelegateMode))
	for i := range project.ContextRefs {
		normalizeActionContextRef(&project.ContextRefs[i])
	}
	normalizeActionContextRef(&project.ContractRef)
	project.OrchestratorSnapshot.MachineID = strings.TrimSpace(project.OrchestratorSnapshot.MachineID)
	project.OrchestratorSnapshot.Agent = strings.TrimSpace(project.OrchestratorSnapshot.Agent)
	project.OrchestratorSnapshot.Workspace = strings.TrimSpace(project.OrchestratorSnapshot.Workspace)
	project.OrchestratorSnapshot.MethodologyRef.Provider = strings.TrimSpace(project.OrchestratorSnapshot.MethodologyRef.Provider)
	project.OrchestratorSnapshot.MethodologyRef.ID = strings.TrimSpace(project.OrchestratorSnapshot.MethodologyRef.ID)
	project.OrchestratorSnapshot.MethodologyRef.Version = strings.TrimSpace(project.OrchestratorSnapshot.MethodologyRef.Version)
	project.OrchestratorSnapshot.MethodologyRef.SHA256 = strings.ToLower(strings.TrimSpace(project.OrchestratorSnapshot.MethodologyRef.SHA256))
	// 额度暂停标记只在 paused 上有意义：任何离开 paused 的迁移都必须把它清干净，否则残留的
	// QuotaPausedAt 会让下一次「领队 PTY 结束」之类的非额度暂停被协调器误判成可自动恢复。
	if project.State != ActionProjectPaused {
		project.QuotaPausedAt = time.Time{}
		project.QuotaResumeAt = time.Time{}
	} else {
		project.QuotaPausedAt = project.QuotaPausedAt.UTC()
		project.QuotaResumeAt = project.QuotaResumeAt.UTC()
	}
	// 等待名额的痕迹同理只在 waiting_resource 上有意义：离开这个状态就清干净，
	// 否则界面会在一场正常跑着的行动上继续显示「还在等名额」，而退避也会从一个陈旧的起点算。
	if project.State != ActionProjectWaitingResource {
		project.ResourceWaitSince = time.Time{}
		project.ResourceWaitReason = ""
		project.ResourceWaitDetail = ""
		project.ResourceWaitAttempts = 0
	} else {
		project.ResourceWaitSince = project.ResourceWaitSince.UTC()
		project.ResourceWaitReason = strings.TrimSpace(project.ResourceWaitReason)
		project.ResourceWaitDetail = strings.TrimSpace(project.ResourceWaitDetail)
	}
}

func validActionProject(project ActionProject) bool {
	if !ids.ValidOpaqueID(project.ID, 64) ||
		!ids.ValidOpaqueID(project.Owner, 191) ||
		!validActionText(project.Title, 256, true) ||
		!validActionText(project.Objective, 8192, true) ||
		!validActionText(project.CallerSkill, maxDelegateCallerSkillRunes, false) ||
		// brief 已由 normalizeActionProject 截到 maxActionBriefRunes（+1 个省略号），
		// 这里只兜一道防线，不构成「话说多了就判失败」。
		!validActionText(project.Brief, maxActionBriefRunes+1, false) ||
		!validActionText(project.FinalAnswer, maxActionPlanSummaryRunes, false) ||
		len(project.ContextRefs) > 64 ||
		(!emptyActionContextRef(project.ContractRef) && !validActionContextRef(project.ContractRef)) ||
		!ids.ValidOpaqueID(project.OrchestratorSnapshot.MachineID, 256) ||
		!ids.ValidOpaqueID(project.OrchestratorSnapshot.Agent, 128) ||
		!validActionText(project.OrchestratorSnapshot.Workspace, 4096, true) ||
		!validActionMethodologyRef(project.OrchestratorSnapshot.MethodologyRef) ||
		(project.OrchestratorSessionID != "" && !ids.ValidOpaqueID(project.OrchestratorSessionID, 64)) ||
		project.LimitsSnapshot.MaxParallelWorkers < 1 ||
		project.LimitsSnapshot.MaxParallelWorkers > systemOrchestratorMaxParallelWorkers ||
		project.LimitsSnapshot.MaxAttemptsPerWorkOrder < 1 ||
		project.LimitsSnapshot.MaxAttemptsPerWorkOrder > systemOrchestratorMaxAttemptsPerWorkOrder ||
		project.LimitsSnapshot.MaxDelegationDepth < 1 ||
		project.LimitsSnapshot.MaxDelegationDepth > systemOrchestratorMaxDelegationDepth ||
		(project.DelegateMode != "" && !validActionDelegateMode(project.DelegateMode)) ||
		(project.DelegateSource.AppID == "" && project.DelegateMode != "") {
		return false
	}
	for _, ref := range project.ContextRefs {
		if !validActionContextRef(ref) {
			return false
		}
	}
	switch project.State {
	case ActionProjectDraft, ActionProjectRunning, ActionProjectWaitingDecision,
		ActionProjectWaitingResource, ActionProjectPaused,
		ActionProjectCompleted, ActionProjectFailed, ActionProjectCancelled:
		return true
	default:
		return false
	}
}

func actionProjectStateTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case ActionProjectDraft:
		return to == ActionProjectRunning || to == ActionProjectCancelled
	case ActionProjectRunning:
		return to == ActionProjectWaitingDecision || to == ActionProjectWaitingResource ||
			to == ActionProjectPaused ||
			to == ActionProjectCompleted || to == ActionProjectFailed || to == ActionProjectCancelled
	case ActionProjectWaitingDecision:
		return to == ActionProjectRunning || to == ActionProjectWaitingResource ||
			to == ActionProjectPaused ||
			to == ActionProjectCompleted || to == ActionProjectFailed || to == ActionProjectCancelled
	// 等名额等到了就回 running；等不到也能被用户暂停或结束，或在等待中需要人拍板。
	case ActionProjectWaitingResource:
		return to == ActionProjectRunning || to == ActionProjectWaitingDecision ||
			to == ActionProjectPaused ||
			to == ActionProjectCompleted || to == ActionProjectFailed || to == ActionProjectCancelled
	case ActionProjectPaused:
		return to == ActionProjectRunning || to == ActionProjectWaitingResource ||
			to == ActionProjectCompleted ||
			to == ActionProjectFailed || to == ActionProjectCancelled
	default:
		return false
	}
}

func actionProjectDelegateModeTransitionAllowed(from, to string) bool {
	return from == to || (from == DelegateModeLegacySingle && validDelegateMode(to)) ||
		(from == DelegateModeRoute && to == DelegateModeManaged)
}

// actionProjectDispatchable 报告这个状态下还能不能认领资源、派出执行智能体。
//
// 🔴 「等待名额」是**活跃**状态，不是暂停：它的意思正是「还想派、只是暂时没名额」。
// 认领事务此前只认 running，于是项目一旦被记成等待名额就再也认领不了——那会把一个
// 本该自愈的等待变成永久停摆。
func actionProjectDispatchable(state string) bool {
	return state == ActionProjectRunning || state == ActionProjectWaitingResource
}

// actionWorkOrderTerminal 回答「这张工单已经落定了吗」。
//
// 落定 = 不会再有人动它：验收通过、被作废、彻底失败。其余状态（排队、派发中、在跑、
// 交了报告等裁决、被打回、等人看）都还在这条链上——结束整场行动时，它们才是被收掉的那些。
func actionWorkOrderTerminal(state string) bool {
	switch state {
	case WorkOrderAccepted, WorkOrderCancelled, WorkOrderFailed:
		return true
	default:
		return false
	}
}

func actionProjectTerminal(state string) bool {
	switch state {
	case ActionProjectCompleted, ActionProjectFailed, ActionProjectCancelled:
		return true
	default:
		return false
	}
}

func normalizeStringSet(values []string, maxItems, maxRunes int) ([]string, bool) {
	if len(values) > maxItems {
		return nil, false
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if !validActionText(value, maxRunes, true) {
			return nil, false
		}
		if _, exists := seen[value]; exists {
			return nil, false
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out, true
}

func normalizeWorkOrder(order *WorkOrder) bool {
	order.ID = strings.TrimSpace(order.ID)
	order.Owner = strings.TrimSpace(order.Owner)
	order.ProjectID = strings.TrimSpace(order.ProjectID)
	order.PlanNodeID = strings.TrimSpace(order.PlanNodeID)
	order.ParentID = strings.TrimSpace(order.ParentID)
	order.DelegatedTaskID = strings.TrimSpace(order.DelegatedTaskID)
	order.Objective = strings.TrimSpace(order.Objective)
	order.CallerSkill = strings.TrimSpace(order.CallerSkill)
	order.TargetMachine = strings.TrimSpace(order.TargetMachine)
	order.TargetAgent = strings.TrimSpace(order.TargetAgent)
	order.Workspace = strings.TrimSpace(order.Workspace)
	order.WorkspaceSource = strings.TrimSpace(order.WorkspaceSource)
	if order.WorkspaceSource == "" {
		// 空 = 调用方给的路径，归一成 caller。
		//
		// 不归一的话读写两头对不上：写进去是空串、从 MySQL 读回来是 caller（存量行也读成
		// caller），于是**幂等重放的意图比对必然不等**——同一条请求重发一次会被判成冲突。
		// 内存实现看不到这一层（存什么读什么），只有真库门照得出来。
		order.WorkspaceSource = WorkspaceSourceCaller
	}
	order.ResourcePlan.TaskKind = strings.TrimSpace(order.ResourcePlan.TaskKind)
	order.ResourcePlan.RequestedGitRef = strings.TrimSpace(order.ResourcePlan.RequestedGitRef)
	order.ResourcePlan.GitRef = strings.TrimSpace(order.ResourcePlan.GitRef)
	order.ResourcePlan.CanonicalWorkspace = strings.TrimSpace(order.ResourcePlan.CanonicalWorkspace)
	order.ResourcePlan.RepoFingerprint = strings.ToLower(strings.TrimSpace(order.ResourcePlan.RepoFingerprint))
	order.ResourcePlan.DispatchIdempotencyKey = strings.TrimSpace(order.ResourcePlan.DispatchIdempotencyKey)
	order.ResourcePlan.DispatchIntentSHA256 = strings.ToLower(strings.TrimSpace(order.ResourcePlan.DispatchIntentSHA256))
	order.CallerIntent.TaskKind = strings.TrimSpace(order.CallerIntent.TaskKind)
	order.CallerIntent.GitRef = strings.TrimSpace(order.CallerIntent.GitRef)
	order.Mode = strings.TrimSpace(order.Mode)
	order.SessionID = strings.TrimSpace(order.SessionID)
	order.State = strings.TrimSpace(order.State)
	order.CancelReason = strings.TrimSpace(order.CancelReason)
	order.ResultSchema = strings.TrimSpace(order.ResultSchema)
	order.ResultContract = strings.TrimSpace(order.ResultContract)
	order.ResultDeclared = order.ResultDeclared || order.ResultContract != "" || order.ResultRequired
	order.IdempotencyKey = strings.TrimSpace(order.IdempotencyKey)

	var ok bool
	order.DependencyIDs, ok = normalizeStringSet(order.DependencyIDs, 64, 64)
	if !ok {
		return false
	}
	order.Scope, ok = normalizeStringSet(order.Scope, 64, 4096)
	if !ok {
		return false
	}
	// 动作面只留词表里认得出的。不认识的丢掉而不是让整件活失败：
	// 词表会长，旧 relay 收到新词时该忽略它。丢掉的不会因此被当作已授权——校验看剩下的，
	// 而真正要紧的关键变更都在词表里。
	order.ActionScopes = wire.NormalizeActionScopes(order.ActionScopes)
	order.AcceptanceCriteria, ok = normalizeStringSet(order.AcceptanceCriteria, 64, 2048)
	if !ok {
		return false
	}
	if len(order.ResourcePlan.ExclusiveResources) > 0 {
		order.ResourcePlan.ExclusiveResources, ok = normalizeStringSet(
			order.ResourcePlan.ExclusiveResources, 16, 128,
		)
	} else {
		order.ResourcePlan.ExclusiveResources = nil
		ok = true
	}
	if !ok {
		return false
	}
	// 调用方的关键动作声明**不认识就拒**，不像动作面那样丢掉了事。
	//
	// 两者的方向不同：动作面是云鸢自己产生自己消费的，宽进有意义；关键动作是调用方
	// 声明的，而它声明的每一项都必须真的停到人。悄悄丢掉一个认不出的取值，等于把
	// 「这一步要动生产」读成「这一步没什么要紧的」。
	//
	// 约束挂在仓储入口而不是某个调用方身上（的教训）：换一条承载写进来的
	// 声明，走的也是这一条。
	order.CallerIntent.CriticalActions, ok = wire.NormalizeCriticalActions(
		order.CallerIntent.CriticalActions,
	)
	if !ok {
		return false
	}
	// 执行档案同样在仓储入口归一：三项都空当作没给，形状不对就拒。
	if order.CallerIntent.Executor != nil {
		order.CallerIntent.Executor, ok = normalizeDelegateTaskExecutor(order.CallerIntent.Executor)
		if !ok {
			return false
		}
	}
	if len(order.CallerIntent.ExclusiveResources) > 0 {
		order.CallerIntent.ExclusiveResources, ok = normalizeStringSet(
			order.CallerIntent.ExclusiveResources, 16, 128,
		)
	} else {
		order.CallerIntent.ExclusiveResources = nil
	}
	return ok
}

func validWorkOrderResourcePlan(plan WorkOrderResourcePlan) bool {
	if emptyWorkOrderResourcePlan(plan) {
		return true
	}
	// 任务类别按派发侧那把尺收；早于本轮写下的纯 ASCII 标识（可能带逗号）仍读得回、改得动，
	// 不因规则口径变化把既有工单变成死数据。
	if (!validTaskKind(plan.TaskKind) && !ids.ValidOpaqueID(plan.TaskKind, 64)) ||
		!validActionText(plan.CanonicalWorkspace, 4096, true) ||
		(plan.RequestedGitRef != "" && !validActionText(plan.RequestedGitRef, 255, true)) ||
		(plan.GitRef != "" && !validActionText(plan.GitRef, 255, true)) ||
		(plan.RepoFingerprint != "" && len(plan.RepoFingerprint) != 64) ||
		((plan.DispatchIdempotencyKey == "") != (plan.DispatchIntentSHA256 == "")) {
		return false
	}
	if plan.GitRef != "" && plan.RepoFingerprint == "" {
		return false
	}
	if plan.RepoFingerprint != "" {
		if raw, err := hex.DecodeString(plan.RepoFingerprint); err != nil || len(raw) != sha256.Size {
			return false
		}
	}
	if plan.DispatchIdempotencyKey != "" {
		if !ids.ValidOpaqueID(plan.DispatchIdempotencyKey, 191) {
			return false
		}
		if raw, err := hex.DecodeString(plan.DispatchIntentSHA256); err != nil || len(raw) != sha256.Size {
			return false
		}
	}
	for _, key := range plan.ExclusiveResources {
		if !ids.ValidOpaqueID(key, 128) {
			return false
		}
	}
	return true
}

func workOrderResourcePlanTransitionAllowed(current, next WorkOrderResourcePlan) bool {
	if emptyWorkOrderResourcePlan(current) {
		return validWorkOrderResourcePlan(next)
	}
	// Resource plans written before did not carry a replay key. Permit exactly
	// one additive upgrade while queued; all pre-existing scheduling fields must remain
	// byte-for-byte equal and the resulting plan is immutable as before.
	if current.DispatchIdempotencyKey == "" && current.DispatchIntentSHA256 == "" &&
		next.DispatchIdempotencyKey != "" && next.DispatchIntentSHA256 != "" {
		upgraded := next
		upgraded.RequestedGitRef = ""
		upgraded.DispatchIdempotencyKey = ""
		upgraded.DispatchIntentSHA256 = ""
		return reflect.DeepEqual(current, upgraded) && validWorkOrderResourcePlan(next)
	}
	return reflect.DeepEqual(current, next)
}

func emptyWorkOrderResourcePlan(plan WorkOrderResourcePlan) bool {
	return plan.TaskKind == "" && !plan.ReadOnly && plan.RequestedGitRef == "" && plan.GitRef == "" &&
		len(plan.ExclusiveResources) == 0 && plan.CanonicalWorkspace == "" &&
		plan.RepoFingerprint == "" && plan.DispatchIdempotencyKey == "" &&
		plan.DispatchIntentSHA256 == ""
}

func validWorkOrder(order WorkOrder) bool {
	if !ids.ValidOpaqueID(order.ID, 64) ||
		!ids.ValidOpaqueID(order.Owner, 191) ||
		!ids.ValidOpaqueID(order.ProjectID, 64) ||
		(order.PlanNodeID != "" && !ids.ValidOpaqueID(order.PlanNodeID, 64)) ||
		(order.ParentID != "" && !ids.ValidOpaqueID(order.ParentID, 64)) ||
		(order.DelegatedTaskID != "" && !ids.ValidOpaqueID(order.DelegatedTaskID, 64)) ||
		!validActionText(order.Objective, 8192, true) ||
		!validActionText(order.CallerSkill, maxDelegateCallerSkillRunes, false) ||
		len(order.Scope) == 0 ||
		len(order.AcceptanceCriteria) == 0 ||
		!ids.ValidOpaqueID(order.TargetMachine, 256) ||
		!ids.ValidOpaqueID(order.TargetAgent, 128) ||
		!validActionText(order.Workspace, 4096, true) ||
		!validWorkspaceSource(order.WorkspaceSource) ||
		!validWorkOrderResourcePlan(order.ResourcePlan) ||
		!validWorkOrderCallerIntent(order.CallerIntent) ||
		!ids.ValidOpaqueID(order.ResultSchema, 128) ||
		(order.ResultRequired && !order.ResultDeclared) ||
		(order.ResultContract != "" && !validActionText(order.ResultContract, 16384, true)) ||
		!ids.ValidOpaqueID(order.IdempotencyKey, 191) ||
		(order.SessionID != "" && !ids.ValidOpaqueID(order.SessionID, 64)) ||
		(order.CancelReason != "" &&
			(order.State != WorkOrderCancelled || !validWorkOrderCancelReason(order.CancelReason))) ||
		(order.Mode != DelegationModeQuick && order.Mode != DelegationModeAttended) {
		return false
	}
	for _, dependencyID := range order.DependencyIDs {
		if !ids.ValidOpaqueID(dependencyID, 64) || dependencyID == order.ID {
			return false
		}
	}
	if order.ParentID == order.ID {
		return false
	}
	switch order.State {
	case WorkOrderQueued, WorkOrderDispatching, WorkOrderRunning, WorkOrderReported,
		WorkOrderAccepted, WorkOrderChangesRequested, WorkOrderNeedsReview, WorkOrderBlocked,
		WorkOrderFailed, WorkOrderCancelled:
		return true
	default:
		return false
	}
}

func workOrderStateTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	// 取消是**外部终止信号**：任何还没落终态的工单都该收得掉。
	//
	// 这条写在 switch 之外、之前——不是风格，是它必须对每一个 from 都成立。
	// 排进 switch 里就成了「再加一个中间状态时又漏一个」，而那正是这一条要根治的病
	//（那次的教训：判据排在会提前 return 的分支后面就永不执行）。
	//
	// 2026-09-04 生产查库实证：一张停在 reported 的工单从 08-26 挂到今天，它所属的行动
	// 早就被取消了。此前 reported 的出口只有 accepted / changes_requested / needs_review
	// ——**没有 cancelled**。也就是说「到此为止」按下去，这张单在状态机这一层
	// 就被拒了；上层收口枚举漏没漏它，其实都收不掉。
	//
	// 终态不在此列（actionWorkOrderTerminal）：accepted / failed / cancelled 是发生过的事实，
	// 取消一次已经结束的事只会把事实改写掉。
	if to == WorkOrderCancelled && !actionWorkOrderTerminal(from) {
		return true
	}
	switch from {
	case WorkOrderQueued:
		// queued → dispatching is reserved for TryAcquireClaim so the state/attempt change and
		// every resource demand commit atomically. A plain CAS update cannot bypass arbitration.
		return to == WorkOrderCancelled
	case WorkOrderDispatching:
		return to == WorkOrderRunning || to == WorkOrderFailed || to == WorkOrderCancelled
	case WorkOrderRunning:
		return to == WorkOrderReported || to == WorkOrderNeedsReview || to == WorkOrderBlocked ||
			to == WorkOrderFailed || to == WorkOrderCancelled
	case WorkOrderReported:
		return to == WorkOrderAccepted || to == WorkOrderChangesRequested ||
			to == WorkOrderNeedsReview
	case WorkOrderChangesRequested:
		return to == WorkOrderReported || to == WorkOrderQueued ||
			to == WorkOrderNeedsReview || to == WorkOrderCancelled
	case WorkOrderNeedsReview:
		return to == WorkOrderAccepted || to == WorkOrderChangesRequested ||
			to == WorkOrderFailed || to == WorkOrderCancelled
	case WorkOrderBlocked:
		return to == WorkOrderQueued || to == WorkOrderFailed || to == WorkOrderCancelled
	default:
		return false
	}
}

func validWorkOrderAttemptTransition(current, next WorkOrder) bool {
	return next.Attempt == current.Attempt
}

// validWorkOrderTargetTransition 管「这张工单派给谁」能不能改。
//
// 🔴 **派出去之后绝不可改**：那会让一次执行的归属在事后被改写，日志、名额、报告全对不上。
// 这条不变量没动。
//
// 但**派出去之前**是另一回事：route 模式的委托任务先建单、再起一次领队做意图识别选目标，
// 选完要把结果落到这张还没动过的单子上。不允许的话，领队选的目标会被静默丢掉——
// 活仍然落在默认目标上，而进度事件里已经告诉调用方「派给了 X」。那是在对调用方说假话。
//
// 「派出去之前」的判据是三个都成立：还在排队、一次都没试过、没有绑过会话。
func validWorkOrderTargetTransition(current, next WorkOrder) bool {
	if current.TargetMachine == next.TargetMachine &&
		current.TargetAgent == next.TargetAgent &&
		current.Workspace == next.Workspace {
		return true
	}
	return current.State == WorkOrderQueued &&
		current.Attempt == 0 &&
		current.SessionID == ""
}

func validWorkOrderSessionTransition(current, next WorkOrder) bool {
	if current.SessionID != "" {
		return next.SessionID == current.SessionID
	}
	if next.SessionID == "" {
		return true
	}
	return current.State == WorkOrderDispatching &&
		(next.State == WorkOrderDispatching || next.State == WorkOrderRunning)
}

func workOrderImmutableEqual(a, b WorkOrder) bool {
	return a.ID == b.ID &&
		a.Owner == b.Owner &&
		a.ProjectID == b.ProjectID &&
		// 计划节点归属随目标一起钉死：改派的语义是「为同一节点新建一张工单」，
		// 不是把这一张改指到别处。
		a.PlanNodeID == b.PlanNodeID &&
		a.ParentID == b.ParentID &&
		reflect.DeepEqual(a.DependencyIDs, b.DependencyIDs) &&
		a.DelegatedTaskID == b.DelegatedTaskID &&
		a.Objective == b.Objective &&
		a.CallerSkill == b.CallerSkill &&
		reflect.DeepEqual(a.Scope, b.Scope) &&
		reflect.DeepEqual(a.AcceptanceCriteria, b.AcceptanceCriteria) &&
		// 目标不在这里比：它有自己的迁移规则（见 validWorkOrderTargetTransition）——
		// 派出去之后绝不可改，派出去之前允许补齐。
		//
		// 工作区此前留在这里，于是「换机器」与「换目录」是两条规矩：
		// 目标可以在派发前补齐，目录却一个字都改不了。route 换到机器 B 之后，工单上带的
		// 仍是机器 A 的绝对路径——路径不存在是干净失败，**路径恰好存在就是静默用了另一个
		// 工作树**。工作区从此与机器、Agent 同属「目标」，由同一条迁移规则管：
		// 派出去之前允许重解析，派出去之后一样绝不可改。

		// Model / Effort / Attended / UnappliedOptions 不在这里比：
		// 前三个随目标一起在派发前补齐，最后一个要等目标机跑完才知道。
		//
		// 调用方声明在这里比：它是**受理那一刻**定下的事实，此后一个字都不能改。
		// 能改就意味着一张已经问过人的工单可以在批准之后被换成另一组关键动作——
		// 用户点头的是「合并」，做的却成了「生产投放」。这一条与 Objective 同级，不是可选的谨慎。
		reflect.DeepEqual(a.CallerIntent, b.CallerIntent) &&
		a.Mode == b.Mode &&
		a.ResultSchema == b.ResultSchema &&
		a.ResultDeclared == b.ResultDeclared &&
		a.ResultContract == b.ResultContract &&
		a.ResultRequired == b.ResultRequired &&
		a.IdempotencyKey == b.IdempotencyKey &&
		a.CreatedAt.Equal(b.CreatedAt)
}

func workOrderIdempotentIntentEqual(a, b WorkOrder) bool {
	a.ID, b.ID = "", ""
	a.Revision, b.Revision = 0, 0
	a.CreatedAt, b.CreatedAt = time.Time{}, time.Time{}
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}

func normalizeResourceClaim(claim *ResourceClaim) bool {
	claim.ID = strings.TrimSpace(claim.ID)
	claim.Owner = strings.TrimSpace(claim.Owner)
	claim.ProjectID = strings.TrimSpace(claim.ProjectID)
	claim.WorkOrderID = strings.TrimSpace(claim.WorkOrderID)
	claim.DelegatedTaskID = strings.TrimSpace(claim.DelegatedTaskID)
	claim.LeaseOwner = strings.TrimSpace(claim.LeaseOwner)
	seen := make(map[string]struct{}, len(claim.Demands))
	for i := range claim.Demands {
		demand := &claim.Demands[i]
		demand.Key = strings.TrimSpace(demand.Key)
		if _, exists := seen[demand.Key]; exists {
			return false
		}
		seen[demand.Key] = struct{}{}
	}
	sort.Slice(claim.Demands, func(i, j int) bool { return claim.Demands[i].Key < claim.Demands[j].Key })
	return true
}

func validResourceClaim(claim ResourceClaim, now time.Time) bool {
	if !ids.ValidOpaqueID(claim.ID, 64) ||
		!ids.ValidOpaqueID(claim.Owner, 191) ||
		!ids.ValidOpaqueID(claim.LeaseOwner, 191) ||
		claim.Attempt == 0 ||
		len(claim.Demands) == 0 ||
		len(claim.Demands) > 32 ||
		!claim.LeaseUntil.After(now) {
		return false
	}
	actionSubject := claim.ProjectID != "" || claim.WorkOrderID != ""
	directSubject := claim.DelegatedTaskID != ""
	if actionSubject == directSubject {
		return false
	}
	if actionSubject && (!ids.ValidOpaqueID(claim.ProjectID, 64) ||
		!ids.ValidOpaqueID(claim.WorkOrderID, 64)) {
		return false
	}
	if directSubject && (!ids.ValidOpaqueID(claim.DelegatedTaskID, 64) ||
		claim.ProjectID != "" || claim.WorkOrderID != "" || claim.Attempt != 1) {
		return false
	}
	for _, demand := range claim.Demands {
		if !validActionText(demand.Key, 512, true) ||
			demand.Units < 1 ||
			demand.Capacity < 1 ||
			demand.CooldownSeconds < 0 ||
			demand.CooldownSeconds > 86400 ||
			demand.Units > demand.Capacity {
			return false
		}
		switch demand.Mode {
		case ResourceExclusive:
			if demand.Units != 1 || demand.Capacity != 1 {
				return false
			}
		case ResourceShared:
		default:
			return false
		}
	}
	return true
}

func cloneJSON[T any](value T) T {
	raw, err := json.Marshal(value)
	if err != nil {
		var zero T
		return zero
	}
	var clone T
	if err := json.Unmarshal(raw, &clone); err != nil {
		var zero T
		return zero
	}
	// Owner is intentionally excluded from public JSON but remains part of the repository's
	// authority binding. Restore it explicitly when JSON is used as a convenient deep clone.
	switch dst := any(&clone).(type) {
	case *ActionProject:
		dst.Owner = any(value).(ActionProject).Owner
	case *WorkOrder:
		dst.Owner = any(value).(WorkOrder).Owner
	case *WorkReport:
		dst.Owner = any(value).(WorkReport).Owner
	case *DecisionInboxEvent:
		dst.Owner = any(value).(DecisionInboxEvent).Owner
	case *ResourceClaim:
		dst.Owner = any(value).(ResourceClaim).Owner
	case *LifecycleAction:
		dst.Owner = any(value).(LifecycleAction).Owner
	case *ArtifactRef:
		dst.Owner = any(value).(ArtifactRef).Owner
	case *writebackObligation:
		dst.Owner = any(value).(writebackObligation).Owner
	}
	return clone
}

// CallerSkill intentionally has json:"-" so it can never leak through ordinary API projections.
// The in-memory repository otherwise clones through JSON, so these two typed helpers restore the
// private field after cloning the public shape.
func cloneActionProject(project ActionProject) ActionProject {
	cloned := cloneJSON(project)
	cloned.CallerSkill = project.CallerSkill
	return cloned
}

func cloneWorkOrder(order WorkOrder) WorkOrder {
	cloned := cloneJSON(order)
	cloned.CallerSkill = order.CallerSkill
	return cloned
}

type memActionRuntimeRepo struct {
	mu                   sync.RWMutex
	terminalHook         atomic.Pointer[func(owner, projectID string)]
	delegations          delegatedTaskStore
	projects             map[string]ActionProject
	workOrders           map[string]WorkOrder
	workOrderIdempotency map[string]string
	delegatedLinks       map[string]string
	workReports          map[string][]WorkReport
	reportIdempotency    map[string]WorkReport
	inboxEvents          map[uint64]DecisionInboxEvent
	inboxIdempotency     map[string]uint64
	nextInboxSeq         uint64
	claims               map[string]ResourceClaim
	reservations         map[string]ActionSlotReservation
	plans                map[string]ActionPlan
	planNodes            map[string][]ActionPlanNode
	planHeads            map[string]uint64
	leadInvocations      map[string][]LeadInvocation
	workerTurns          map[string][]ActionWorkerTurn
	attemptReceipts      map[string]ActionAttemptReceipt
	// scopeGrants 是关键变更的一次性授权，键 owner\x00project\x00node\x00scopesKey。
	scopeGrants map[string]ActionScopeGrant
	// callTurns 是 headless 调用的过程留存，键 owner\x00reqId。
	// 领队与执行体共用它——在这条链上它们是同一种东西：一次一次性调用。
	callTurns      map[string][]ActionCallTurn
	lastDispatched map[string]time.Time
	lastAcquired   map[string]time.Time
}

func newMemActionRuntimeRepo(delegations delegatedTaskStore) *memActionRuntimeRepo {
	return &memActionRuntimeRepo{
		delegations:          delegations,
		projects:             make(map[string]ActionProject),
		workOrders:           make(map[string]WorkOrder),
		workOrderIdempotency: make(map[string]string),
		delegatedLinks:       make(map[string]string),
		workReports:          make(map[string][]WorkReport),
		reportIdempotency:    make(map[string]WorkReport),
		inboxEvents:          make(map[uint64]DecisionInboxEvent),
		inboxIdempotency:     make(map[string]uint64),
		claims:               make(map[string]ResourceClaim),
		reservations:         make(map[string]ActionSlotReservation),
		plans:                make(map[string]ActionPlan),
		planNodes:            make(map[string][]ActionPlanNode),
		planHeads:            make(map[string]uint64),
		leadInvocations:      make(map[string][]LeadInvocation),
		workerTurns:          make(map[string][]ActionWorkerTurn),
		attemptReceipts:      make(map[string]ActionAttemptReceipt),
		scopeGrants:          make(map[string]ActionScopeGrant),
		callTurns:            make(map[string][]ActionCallTurn),
		lastDispatched:       make(map[string]time.Time),
		lastAcquired:         make(map[string]time.Time),
	}
}

var _ ActionRuntimeRepo = (*memActionRuntimeRepo)(nil)

func (r *memActionRuntimeRepo) CreateProject(_ context.Context, project ActionProject) (ActionProject, error) {
	normalizeActionProject(&project)
	if project.Revision != 0 || !validActionProject(project) {
		return ActionProject{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.projects[project.ID]; exists {
		return ActionProject{}, errActionRuntimeConflict
	}
	now := time.Now().UTC()
	if project.CreatedAt.IsZero() {
		project.CreatedAt = now
	}
	project.UpdatedAt = project.CreatedAt
	project.Revision = 1
	r.projects[project.ID] = cloneActionProject(project)
	return cloneActionProject(project), nil
}

func (r *memActionRuntimeRepo) GetProject(_ context.Context, owner, id string) (ActionProject, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	project, found := r.projects[id]
	if !found || project.Owner != owner {
		return ActionProject{}, false, nil
	}
	return cloneActionProject(project), true, nil
}

func (r *memActionRuntimeRepo) FindProjectBySession(
	_ context.Context,
	owner, sessionID string,
) (ActionProject, bool, error) {
	if owner == "" || sessionID == "" {
		return ActionProject{}, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var found ActionProject
	for _, project := range r.projects {
		if project.Owner != owner || project.OrchestratorSessionID != sessionID {
			continue
		}
		if found.ID != "" {
			return ActionProject{}, false, errActionRuntimeConflict
		}
		found = project
	}
	if found.ID == "" {
		return ActionProject{}, false, nil
	}
	return cloneActionProject(found), true, nil
}

func (r *memActionRuntimeRepo) UpdateProject(_ context.Context, project ActionProject) (ActionProject, error) {
	normalizeActionProject(&project)
	if !validActionProject(project) || project.Revision == 0 {
		return ActionProject{}, errActionRuntimeInvalid
	}
	updated, entered, err := r.updateProjectLocked(project)
	if err != nil {
		return ActionProject{}, err
	}
	// 锁放开之后再叫醒终态钩子：它要回读收件箱、作废提问。
	if entered {
		fireActionProjectTerminalHook(&r.terminalHook, updated.Owner, updated.ID)
	}
	return updated, nil
}

func (r *memActionRuntimeRepo) updateProjectLocked(project ActionProject) (ActionProject, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, found := r.projects[project.ID]
	if !found || current.Owner != project.Owner {
		return ActionProject{}, false, errActionRuntimeNotFound
	}
	if project.Revision != current.Revision {
		return ActionProject{}, false, errActionRuntimeConflict
	}
	if !current.CreatedAt.Equal(project.CreatedAt) ||
		!reflect.DeepEqual(current.OrchestratorSnapshot, project.OrchestratorSnapshot) ||
		current.LimitsSnapshot != project.LimitsSnapshot ||
		current.CallerSkill != project.CallerSkill ||
		!actionProjectDelegateModeTransitionAllowed(current.DelegateMode, project.DelegateMode) ||
		(current.OrchestratorSessionID != "" &&
			current.OrchestratorSessionID != project.OrchestratorSessionID) ||
		!actionProjectStateTransitionAllowed(current.State, project.State) {
		return ActionProject{}, false, errActionRuntimeInvalid
	}
	project.Revision++
	project.UpdatedAt = time.Now().UTC()
	r.projects[project.ID] = cloneActionProject(project)
	entered := !actionProjectTerminal(current.State) && actionProjectTerminal(project.State)
	return cloneActionProject(project), entered, nil
}

func (r *memActionRuntimeRepo) setProjectTerminalHook(fn func(owner, projectID string)) {
	r.terminalHook.Store(&fn)
}

// actionProjectTerminalHookSetter：行动转入终态时要叫醒的那一处（汇流 DC-1 复审 S2）。
//
// 🔴 行动进终态的路径很多（结束、取消、委托收尾、直连失败、领队起不来……），逐处补「作废还开着的提问 +
// 收通知」迟早会漏。所有终态都只经 UpdateProject 落库，所以钩子挂在两版仓储的 UpdateProject 上：
// 状态从非终态变成终态、写入成功之后调用，锁已经放开。以后新加的终态路径只要落库就一定经过这里。
type actionProjectTerminalHookSetter interface {
	setProjectTerminalHook(fn func(owner, projectID string))
}

func fireActionProjectTerminalHook(hook *atomic.Pointer[func(owner, projectID string)], owner, projectID string) {
	if fn := hook.Load(); fn != nil && *fn != nil {
		(*fn)(owner, projectID)
	}
}

func (r *memActionRuntimeRepo) RetargetProject(
	_ context.Context,
	owner, id string,
	snapshot ActionOrchestratorSnapshot,
	expectedRevision uint64,
) (ActionProject, error) {
	if expectedRevision == 0 {
		return ActionProject{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, found := r.projects[strings.TrimSpace(id)]
	if !found || current.Owner != strings.TrimSpace(owner) {
		return ActionProject{}, errActionRuntimeNotFound
	}
	if current.Revision != expectedRevision {
		return ActionProject{}, errActionRuntimeConflict
	}
	next, err := retargetedActionProject(current, snapshot)
	if err != nil {
		return ActionProject{}, err
	}
	next.Revision++
	next.UpdatedAt = time.Now().UTC()
	r.projects[next.ID] = cloneActionProject(next)
	return cloneActionProject(next), nil
}

// retargetedActionProject 把新的执行安排套进一份现状，并守住改判的边界。
//
// 🔴 终态行动不接受改判：那是对已经结束的事重新安排，只会让记录与事实分叉。
// 方法论引用不由这里改——换一台机器不等于换一套方法论。
func retargetedActionProject(
	current ActionProject,
	snapshot ActionOrchestratorSnapshot,
) (ActionProject, error) {
	if actionProjectTerminal(current.State) {
		return ActionProject{}, errActionRuntimeInvalid
	}
	next := cloneActionProject(current)
	next.OrchestratorSnapshot = ActionOrchestratorSnapshot{
		MachineID: strings.TrimSpace(snapshot.MachineID),
		Agent:     strings.TrimSpace(snapshot.Agent),
		Workspace: strings.TrimSpace(snapshot.Workspace),
		// 「换个方式办」换的是机器 / 智能体 / 目录，不动模型与思考深度与方法论——
		// 那三样是这场行动开始时钉住的，换个地方做不等于换个脑子做。
		Model:          current.OrchestratorSnapshot.Model,
		Effort:         current.OrchestratorSnapshot.Effort,
		MethodologyRef: current.OrchestratorSnapshot.MethodologyRef,
	}
	normalizeActionProject(&next)
	if !validActionProject(next) {
		return ActionProject{}, errActionRuntimeInvalid
	}
	return next, nil
}

func (r *memActionRuntimeRepo) DeleteProject(
	_ context.Context,
	owner, id string,
	expectedRevision uint64,
) error {
	owner = strings.TrimSpace(owner)
	id = strings.TrimSpace(id)
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(id, 64) || expectedRevision == 0 {
		return errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	project, found := r.projects[id]
	if !found || project.Owner != owner {
		return errActionRuntimeNotFound
	}
	if project.Revision != expectedRevision {
		return errActionRuntimeConflict
	}
	if !actionProjectTerminal(project.State) {
		return errActionRuntimeInvalid
	}
	for claimID, claim := range r.claims {
		if claim.Owner == owner && claim.ProjectID == id {
			delete(r.claims, claimID)
		}
	}
	// 计划、节点与并发预留随行动一起清干净——留下孤儿会让下一次列表读到一份没有主人的计划。
	r.deleteActionPlansLocked(owner, id)
	delete(r.leadInvocations, actionPlanIndex(owner, id))
	delete(r.reservations, actionReservationIndex(owner, id))
	for orderID, order := range r.workOrders {
		if order.Owner != owner || order.ProjectID != id {
			continue
		}
		delete(r.workOrders, orderID)
		delete(r.workOrderIdempotency, actionWorkOrderIdempotencyIndex(
			order.Owner, order.ProjectID, order.IdempotencyKey,
		))
		if order.DelegatedTaskID != "" {
			delete(r.delegatedLinks, order.DelegatedTaskID)
		}
	}
	for index, reports := range r.workReports {
		if len(reports) == 0 || reports[0].Owner != owner || reports[0].ProjectID != id {
			continue
		}
		delete(r.workReports, index)
	}
	for index, report := range r.reportIdempotency {
		if report.Owner == owner && report.ProjectID == id {
			delete(r.reportIdempotency, index)
		}
	}
	for seq, event := range r.inboxEvents {
		if event.Owner != owner || event.ProjectID != id {
			continue
		}
		delete(r.inboxEvents, seq)
		delete(r.inboxIdempotency, actionInboxIdempotencyIndex(
			event.Owner, event.ProjectID, event.IdempotencyKey,
		))
	}
	delete(r.projects, id)
	delete(r.lastDispatched, id)
	return nil
}

func (r *memActionRuntimeRepo) ListProjects(ctx context.Context, owner string, limit int) ([]ActionProject, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	page, err := r.ListProjectPage(ctx, owner, ActionProjectPageQuery{Limit: limit})
	return page.Projects, err
}

func (r *memActionRuntimeRepo) ListProjectsAwaitingLeadSettlement(
	_ context.Context, afterID string, limit int,
) ([]ActionProject, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ActionProject, 0)
	for _, project := range r.projects {
		if project.ID <= afterID || !actionProjectLeadSettlementCandidate(project) {
			continue
		}
		out = append(out, cloneActionProject(project))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// actionProjectLeadSettlementCandidate 是粗筛：状态可能依赖领队，且绑的是真领队会话（不是委托决策路由号）。
func actionProjectLeadSettlementCandidate(project ActionProject) bool {
	switch project.State {
	case ActionProjectRunning, ActionProjectWaitingDecision, ActionProjectPaused:
		return actionRunsOnLegacyLeadSession(project)
	}
	return false
}

func actionWorkOrderIdempotencyIndex(owner, projectID, key string) string {
	return owner + "\x00" + projectID + "\x00" + key
}

func (r *memActionRuntimeRepo) validateWorkOrderReferencesLocked(order WorkOrder) error {
	project, found := r.projects[order.ProjectID]
	if !found || project.Owner != order.Owner {
		return errActionRuntimeInvalid
	}
	if order.ParentID != "" {
		parent, found := r.workOrders[order.ParentID]
		if !found || parent.Owner != order.Owner || parent.ProjectID != order.ProjectID {
			return errActionRuntimeInvalid
		}
	}
	for _, dependencyID := range order.DependencyIDs {
		dependency, found := r.workOrders[dependencyID]
		if !found || dependency.Owner != order.Owner || dependency.ProjectID != order.ProjectID {
			return errActionRuntimeInvalid
		}
	}
	return nil
}

func (r *memActionRuntimeRepo) validateDelegatedTask(order WorkOrder) error {
	if order.DelegatedTaskID == "" {
		return nil
	}
	if r.delegations == nil {
		return errActionRuntimeInvalid
	}
	_, found, err := r.delegations.Get(order.Owner, order.DelegatedTaskID)
	if err != nil {
		return err
	}
	if !found {
		return errActionRuntimeInvalid
	}
	return nil
}

func (r *memActionRuntimeRepo) CreateWorkOrder(_ context.Context, order WorkOrder) (WorkOrder, bool, error) {
	if !normalizeWorkOrder(&order) ||
		order.Revision != 0 ||
		order.Attempt != 0 ||
		order.State != WorkOrderQueued ||
		order.SessionID != "" ||
		!validWorkOrder(order) {
		return WorkOrder{}, false, errActionRuntimeInvalid
	}
	if err := r.validateDelegatedTask(order); err != nil {
		return WorkOrder{}, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idemIndex := actionWorkOrderIdempotencyIndex(order.Owner, order.ProjectID, order.IdempotencyKey)
	if existingID := r.workOrderIdempotency[idemIndex]; existingID != "" {
		existing := r.workOrders[existingID]
		if !workOrderIdempotentIntentEqual(existing, order) {
			return WorkOrder{}, false, errActionRuntimeConflict
		}
		return cloneWorkOrder(existing), false, nil
	}
	if _, exists := r.workOrders[order.ID]; exists {
		return WorkOrder{}, false, errActionRuntimeConflict
	}
	if err := r.validateWorkOrderReferencesLocked(order); err != nil {
		return WorkOrder{}, false, err
	}
	if order.DelegatedTaskID != "" {
		if r.delegatedLinks[order.DelegatedTaskID] != "" {
			return WorkOrder{}, false, errActionRuntimeConflict
		}
	}
	now := time.Now().UTC()
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	}
	order.UpdatedAt = order.CreatedAt
	order.Revision = 1
	r.workOrders[order.ID] = cloneWorkOrder(order)
	r.workOrderIdempotency[idemIndex] = order.ID
	if order.DelegatedTaskID != "" {
		r.delegatedLinks[order.DelegatedTaskID] = order.ID
	}
	r.bindPlanNodeLocked(order, order.CreatedAt)
	return cloneWorkOrder(order), true, nil
}

func (r *memActionRuntimeRepo) CreatePlannedWorkOrder(
	_ context.Context,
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
	if err := r.validateDelegatedTask(order); err != nil {
		return WorkOrder{}, false, 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idemIndex := actionWorkOrderIdempotencyIndex(order.Owner, order.ProjectID, order.IdempotencyKey)
	if existingID := r.workOrderIdempotency[idemIndex]; existingID != "" {
		existing := r.workOrders[existingID]
		if !workOrderIdempotentIntentEqual(existing, order) {
			return WorkOrder{}, false, 0, errActionRuntimeConflict
		}
		project := r.projects[order.ProjectID]
		return cloneWorkOrder(existing), false, project.Revision, nil
	}
	project, found := r.projects[order.ProjectID]
	if !found || project.Owner != order.Owner ||
		project.State != ActionProjectRunning ||
		project.Revision != expectedProjectRevision {
		return WorkOrder{}, false, 0, errActionRuntimeConflict
	}
	if _, exists := r.workOrders[order.ID]; exists {
		return WorkOrder{}, false, 0, errActionRuntimeConflict
	}
	if err := r.validateWorkOrderReferencesLocked(order); err != nil {
		return WorkOrder{}, false, 0, err
	}
	if order.DelegatedTaskID != "" && r.delegatedLinks[order.DelegatedTaskID] != "" {
		return WorkOrder{}, false, 0, errActionRuntimeConflict
	}
	now := time.Now().UTC()
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	}
	order.UpdatedAt = order.CreatedAt
	order.Revision = 1
	r.workOrders[order.ID] = cloneWorkOrder(order)
	r.workOrderIdempotency[idemIndex] = order.ID
	if order.DelegatedTaskID != "" {
		r.delegatedLinks[order.DelegatedTaskID] = order.ID
	}
	r.bindPlanNodeLocked(order, order.CreatedAt)
	project.Revision++
	project.UpdatedAt = now
	r.projects[project.ID] = cloneActionProject(project)
	return cloneWorkOrder(order), true, project.Revision, nil
}

func (r *memActionRuntimeRepo) GetWorkOrder(_ context.Context, owner, id string) (WorkOrder, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	order, found := r.workOrders[id]
	if !found || order.Owner != owner {
		return WorkOrder{}, false, nil
	}
	return cloneWorkOrder(order), true, nil
}

func (r *memActionRuntimeRepo) FindWorkOrderBySession(
	_ context.Context,
	owner, sessionID string,
) (WorkOrder, bool, error) {
	if owner == "" || sessionID == "" {
		return WorkOrder{}, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var found WorkOrder
	for _, order := range r.workOrders {
		if order.Owner != owner || order.SessionID != sessionID {
			continue
		}
		if found.ID != "" {
			return WorkOrder{}, false, errActionRuntimeConflict
		}
		found = order
	}
	if found.ID == "" {
		return WorkOrder{}, false, nil
	}
	return cloneWorkOrder(found), true, nil
}

func (r *memActionRuntimeRepo) UpdateWorkOrder(_ context.Context, order WorkOrder) (WorkOrder, error) {
	if !normalizeWorkOrder(&order) || !validWorkOrder(order) || order.Revision == 0 {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, found := r.workOrders[order.ID]
	if !found || current.Owner != order.Owner {
		return WorkOrder{}, errActionRuntimeNotFound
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
	r.workOrders[order.ID] = cloneWorkOrder(order)
	r.syncBoundPlanNodeLocked(order, order.UpdatedAt)
	return cloneWorkOrder(order), nil
}

func (r *memActionRuntimeRepo) RequeueWorkOrder(
	_ context.Context,
	owner, id string,
	expectedRevision uint64,
	now time.Time,
) (WorkOrder, error) {
	if owner == "" || id == "" || expectedRevision == 0 || now.IsZero() {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	order, found := r.workOrders[id]
	if !found || order.Owner != owner {
		return WorkOrder{}, errActionRuntimeNotFound
	}
	if order.Revision != expectedRevision {
		return WorkOrder{}, errActionRuntimeConflict
	}
	if order.State != WorkOrderDispatching {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	for claimID, claim := range r.claims {
		if claim.Owner != owner || claim.WorkOrderID != id || claim.Attempt != order.Attempt {
			continue
		}
		if claim.LeaseUntil.After(now) {
			return WorkOrder{}, errActionRuntimeConflict
		}
		delete(r.claims, claimID)
	}
	order.State = WorkOrderQueued
	order.SessionID = ""
	order.Revision++
	order.UpdatedAt = now.UTC()
	r.workOrders[id] = cloneWorkOrder(order)
	r.syncBoundPlanNodeLocked(order, order.UpdatedAt)
	return cloneWorkOrder(order), nil
}

func (r *memActionRuntimeRepo) RetryWorkOrder(
	_ context.Context,
	owner, id string,
	expectedRevision uint64,
	now time.Time,
	manual bool,
) (WorkOrder, error) {
	if owner == "" || id == "" || expectedRevision == 0 || now.IsZero() {
		return WorkOrder{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	order, found := r.workOrders[id]
	if !found || order.Owner != owner {
		return WorkOrder{}, errActionRuntimeNotFound
	}
	if order.Revision != expectedRevision {
		return WorkOrder{}, errActionRuntimeConflict
	}
	switch order.State {
	case WorkOrderChangesRequested, WorkOrderNeedsReview, WorkOrderBlocked, WorkOrderFailed:
	default:
		return WorkOrder{}, errActionRuntimeInvalid
	}
	for _, claim := range r.claims {
		if claim.Owner == owner &&
			claim.WorkOrderID == id &&
			claim.Attempt == order.Attempt &&
			claim.LeaseUntil.After(now) {
			return WorkOrder{}, errActionRuntimeConflict
		}
	}
	for claimID, claim := range r.claims {
		if claim.Owner == owner &&
			claim.WorkOrderID == id &&
			claim.Attempt == order.Attempt {
			delete(r.claims, claimID)
		}
	}
	order.State = WorkOrderQueued
	order.SessionID = ""
	if manual {
		order.ManualRetries++
	}
	order.Revision++
	order.UpdatedAt = now.UTC()
	r.workOrders[id] = cloneWorkOrder(order)
	r.syncBoundPlanNodeLocked(order, order.UpdatedAt)
	return cloneWorkOrder(order), nil
}

func (r *memActionRuntimeRepo) ListWorkOrders(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]WorkOrder, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]WorkOrder, 0)
	for _, order := range r.workOrders {
		if order.Owner == owner && order.ProjectID == projectID {
			out = append(out, cloneWorkOrder(order))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type projectQueue struct {
	projectID      string
	lastDispatched time.Time
	orders         []WorkOrder
}

func fairQueuedWorkOrders(
	orders []WorkOrder,
	lastDispatched map[string]time.Time,
	limit int,
) []WorkOrder {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	byProject := make(map[string][]WorkOrder)
	for _, order := range orders {
		if order.State == WorkOrderQueued {
			byProject[order.ProjectID] = append(byProject[order.ProjectID], order)
		}
	}
	projects := make([]projectQueue, 0, len(byProject))
	for projectID, projectOrders := range byProject {
		sort.Slice(projectOrders, func(i, j int) bool {
			if projectOrders[i].CreatedAt.Equal(projectOrders[j].CreatedAt) {
				return projectOrders[i].ID < projectOrders[j].ID
			}
			return projectOrders[i].CreatedAt.Before(projectOrders[j].CreatedAt)
		})
		projects = append(projects, projectQueue{
			projectID:      projectID,
			lastDispatched: lastDispatched[projectID],
			orders:         projectOrders,
		})
	}
	sort.Slice(projects, func(i, j int) bool {
		left, right := projects[i], projects[j]
		if left.lastDispatched.Equal(right.lastDispatched) {
			if left.orders[0].CreatedAt.Equal(right.orders[0].CreatedAt) {
				return left.projectID < right.projectID
			}
			return left.orders[0].CreatedAt.Before(right.orders[0].CreatedAt)
		}
		if left.lastDispatched.IsZero() {
			return true
		}
		if right.lastDispatched.IsZero() {
			return false
		}
		return left.lastDispatched.Before(right.lastDispatched)
	})
	out := make([]WorkOrder, 0, min(limit, len(orders)))
	for round := 0; len(out) < limit; round++ {
		added := false
		for _, project := range projects {
			if round < len(project.orders) {
				out = append(out, cloneWorkOrder(project.orders[round]))
				added = true
				if len(out) == limit {
					break
				}
			}
		}
		if !added {
			break
		}
	}
	return out
}

func (r *memActionRuntimeRepo) ListQueuedWorkOrders(_ context.Context, owner string, limit int) ([]WorkOrder, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	orders := make([]WorkOrder, 0)
	lastDispatched := make(map[string]time.Time)
	for _, order := range r.workOrders {
		if order.Owner == owner && order.State == WorkOrderQueued {
			orders = append(orders, order)
			lastDispatched[order.ProjectID] = r.lastDispatched[order.ProjectID]
		}
	}
	return fairQueuedWorkOrders(orders, lastDispatched, limit), nil
}

func resourceClaimIdentityEqual(a, b ResourceClaim) bool {
	return a.ID == b.ID &&
		a.Owner == b.Owner &&
		a.ProjectID == b.ProjectID &&
		a.WorkOrderID == b.WorkOrderID &&
		a.DelegatedTaskID == b.DelegatedTaskID &&
		a.Attempt == b.Attempt &&
		a.LeaseOwner == b.LeaseOwner &&
		reflect.DeepEqual(a.Demands, b.Demands)
}

func actionResourceLockIndex(owner, key string) string {
	return owner + "\x00" + key
}

func activeResourceClaims(claims map[string]ResourceClaim, now time.Time) []ResourceClaim {
	out := make([]ResourceClaim, 0, len(claims))
	for _, claim := range claims {
		if claim.LeaseUntil.After(now) {
			out = append(out, claim)
		}
	}
	return out
}

func resourceDemandsConflict(candidate ResourceClaim, active []ResourceClaim) bool {
	type usage struct {
		exclusive bool
		units     int
		capacity  int
	}
	used := make(map[string]usage)
	for _, claim := range active {
		for _, demand := range claim.Demands {
			current := used[demand.Key]
			current.exclusive = current.exclusive || demand.Mode == ResourceExclusive
			current.units += demand.Units
			if current.capacity == 0 || demand.Capacity < current.capacity {
				current.capacity = demand.Capacity
			}
			used[demand.Key] = current
		}
	}
	for _, demand := range candidate.Demands {
		current := used[demand.Key]
		if current.exclusive || demand.Mode == ResourceExclusive {
			if current.units > 0 {
				return true
			}
			continue
		}
		capacity := demand.Capacity
		if current.capacity > 0 && current.capacity < capacity {
			capacity = current.capacity
		}
		if current.units+demand.Units > capacity {
			return true
		}
	}
	return false
}

func (r *memActionRuntimeRepo) TryAcquireClaim(
	_ context.Context,
	claim ResourceClaim,
	now time.Time,
) (ResourceClaim, bool, error) {
	if !normalizeResourceClaim(&claim) || !validResourceClaim(claim, now) || claim.DelegatedTaskID != "" {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	order, found := r.workOrders[claim.WorkOrderID]
	project := r.projects[claim.ProjectID]
	if !found || order.Owner != claim.Owner || order.ProjectID != claim.ProjectID ||
		project.Owner != claim.Owner || !actionProjectDispatchable(project.State) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	if existing, exists := r.claims[claim.ID]; exists {
		if existing.LeaseUntil.After(now) {
			if resourceClaimIdentityEqual(existing, claim) &&
				order.Attempt == claim.Attempt &&
				(order.State == WorkOrderDispatching || order.State == WorkOrderRunning) {
				return cloneJSON(existing), true, nil
			}
			return ResourceClaim{}, false, errActionRuntimeConflict
		}
		delete(r.claims, claim.ID)
	}
	if order.State != WorkOrderQueued || claim.Attempt != order.Attempt+1 {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	for id, existing := range r.claims {
		if existing.Owner == claim.Owner &&
			existing.WorkOrderID == claim.WorkOrderID &&
			existing.Attempt == claim.Attempt &&
			!existing.LeaseUntil.After(now) {
			delete(r.claims, id)
		}
	}
	active := activeResourceClaims(r.claims, now)
	for _, existing := range active {
		if existing.Owner == claim.Owner &&
			existing.WorkOrderID == claim.WorkOrderID &&
			existing.Attempt == claim.Attempt {
			return ResourceClaim{}, false, nil
		}
	}
	ownerActive := make([]ResourceClaim, 0, len(active))
	for _, existing := range active {
		if existing.Owner == claim.Owner {
			ownerActive = append(ownerActive, existing)
		}
	}
	for _, demand := range claim.Demands {
		if demand.CooldownSeconds <= 0 {
			continue
		}
		last := r.lastAcquired[actionResourceLockIndex(claim.Owner, demand.Key)]
		if !last.IsZero() &&
			now.Before(last.Add(time.Duration(demand.CooldownSeconds)*time.Second)) {
			return ResourceClaim{}, false, nil
		}
	}
	if resourceDemandsConflict(claim, ownerActive) {
		return ResourceClaim{}, false, nil
	}
	claim.CreatedAt = now.UTC()
	claim.UpdatedAt = claim.CreatedAt
	r.claims[claim.ID] = cloneJSON(claim)
	order.State = WorkOrderDispatching
	order.Attempt = claim.Attempt
	order.Revision++
	order.UpdatedAt = now.UTC()
	r.workOrders[order.ID] = cloneWorkOrder(order)
	r.syncBoundPlanNodeLocked(order, order.UpdatedAt)
	r.lastDispatched[claim.ProjectID] = now.UTC()
	for _, demand := range claim.Demands {
		r.lastAcquired[actionResourceLockIndex(claim.Owner, demand.Key)] = now.UTC()
	}
	return cloneJSON(claim), true, nil
}

func (r *memActionRuntimeRepo) TryAcquireSubjectClaim(_ context.Context, claim ResourceClaim, now time.Time) (bool, error) {
	claim = cloneJSON(claim)
	if !normalizeResourceClaim(&claim) || !validResourceClaim(claim, now) || claim.DelegatedTaskID == "" {
		return false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var active []ResourceClaim
	for id, existing := range r.claims {
		if existing.Owner != claim.Owner {
			continue
		}
		if !existing.LeaseUntil.After(now) {
			if existing.DelegatedTaskID == claim.DelegatedTaskID {
				delete(r.claims, id)
			}
			continue
		}
		if id == claim.ID || existing.DelegatedTaskID == claim.DelegatedTaskID {
			return false, nil
		}
		active = append(active, existing)
	}
	for _, demand := range claim.Demands {
		last := r.lastAcquired[actionResourceLockIndex(claim.Owner, demand.Key)]
		if demand.CooldownSeconds > 0 && !last.IsZero() && now.Before(last.Add(time.Duration(demand.CooldownSeconds)*time.Second)) {
			return false, nil
		}
	}
	if resourceDemandsConflict(claim, active) {
		return false, nil
	}
	claim.CreatedAt, claim.UpdatedAt = now, now
	r.claims[claim.ID] = claim
	for _, demand := range claim.Demands {
		r.lastAcquired[actionResourceLockIndex(claim.Owner, demand.Key)] = now
	}
	return true, nil
}

func (r *memActionRuntimeRepo) ReleaseSubjectClaim(_ context.Context, owner, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if claim := r.claims[id]; claim.Owner == owner && claim.DelegatedTaskID != "" {
		delete(r.claims, id)
	}
	return nil
}

func (r *memActionRuntimeRepo) RenewClaim(
	_ context.Context,
	owner, claimID string,
	attempt uint32,
	leaseOwner string,
	leaseUntil, now time.Time,
) (ResourceClaim, bool, error) {
	if owner == "" || claimID == "" || attempt == 0 || leaseOwner == "" ||
		!leaseUntil.After(now) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	claim, found := r.claims[claimID]
	if !found || claim.Owner != owner || claim.Attempt != attempt ||
		claim.LeaseOwner != leaseOwner {
		return ResourceClaim{}, false, nil
	}
	if !leaseUntil.After(claim.LeaseUntil) {
		return ResourceClaim{}, false, errActionRuntimeInvalid
	}
	active := make([]ResourceClaim, 0, len(r.claims))
	for id, candidate := range r.claims {
		if id != claim.ID &&
			candidate.Owner == claim.Owner &&
			candidate.LeaseUntil.After(now) {
			active = append(active, candidate)
		}
	}
	if resourceDemandsConflict(claim, active) {
		return ResourceClaim{}, false, nil
	}
	claim.LeaseUntil = leaseUntil.UTC()
	claim.UpdatedAt = now.UTC()
	r.claims[claimID] = cloneJSON(claim)
	return cloneJSON(claim), true, nil
}

func (r *memActionRuntimeRepo) ReleaseClaim(
	_ context.Context,
	owner, claimID string,
	attempt uint32,
	leaseOwner string,
) (bool, error) {
	if owner == "" || claimID == "" || attempt == 0 || leaseOwner == "" {
		return false, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	claim, found := r.claims[claimID]
	if !found || claim.Owner != owner || claim.Attempt != attempt || claim.LeaseOwner != leaseOwner {
		return false, nil
	}
	delete(r.claims, claimID)
	return true, nil
}

func (r *memActionRuntimeRepo) ListActiveClaims(
	_ context.Context,
	owner string,
	now time.Time,
) ([]ResourceClaim, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ResourceClaim, 0)
	for _, claim := range r.claims {
		if claim.Owner == owner && claim.LeaseUntil.After(now) {
			out = append(out, cloneJSON(claim))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (r *memActionRuntimeRepo) ListClaims(
	_ context.Context,
	owner string,
	limit int,
) ([]ResourceClaim, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ResourceClaim, 0)
	for _, claim := range r.claims {
		if claim.Owner == owner {
			out = append(out, cloneJSON(claim))
		}
	}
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

func (r *memActionRuntimeRepo) DeleteAccount(_ context.Context, owner string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, claim := range r.claims {
		if claim.Owner == owner {
			delete(r.claims, id)
		}
	}
	r.deleteAccountActionPlansLocked(owner)
	for index, rows := range r.workerTurns {
		if len(rows) > 0 && rows[0].Owner == owner {
			delete(r.workerTurns, index)
		}
	}
	for index, rows := range r.leadInvocations {
		if len(rows) > 0 && rows[0].Owner == owner {
			delete(r.leadInvocations, index)
		}
	}
	for index, reservation := range r.reservations {
		if reservation.Owner == owner {
			delete(r.reservations, index)
		}
	}
	for id, order := range r.workOrders {
		if order.Owner == owner {
			delete(r.workOrders, id)
			delete(r.workOrderIdempotency, actionWorkOrderIdempotencyIndex(order.Owner, order.ProjectID, order.IdempotencyKey))
			if order.DelegatedTaskID != "" {
				delete(r.delegatedLinks, order.DelegatedTaskID)
			}
		}
	}
	for index, reports := range r.workReports {
		if len(reports) == 0 || reports[0].Owner != owner {
			continue
		}
		for _, report := range reports {
			delete(r.reportIdempotency, actionReportIdempotencyIndex(
				report.Owner, report.WorkOrderID, report.Attempt, report.IdempotencyKey,
			))
		}
		delete(r.workReports, index)
	}
	for seq, event := range r.inboxEvents {
		if event.Owner == owner {
			delete(r.inboxEvents, seq)
			delete(r.inboxIdempotency, actionInboxIdempotencyIndex(
				event.Owner, event.ProjectID, event.IdempotencyKey,
			))
		}
	}
	for id, project := range r.projects {
		if project.Owner == owner {
			delete(r.projects, id)
			delete(r.lastDispatched, id)
		}
	}
	return nil
}

func normalizeDelegateTaskExecutor(executor *WorkOrderExecutor) (*WorkOrderExecutor, bool) {
	if executor == nil {
		return nil, true
	}
	out := WorkOrderExecutor{
		Agent:  strings.TrimSpace(executor.Agent),
		Model:  strings.TrimSpace(executor.Model),
		Effort: strings.TrimSpace(executor.Effort),
	}
	if out == (WorkOrderExecutor{}) {
		return nil, true
	}
	if !validWorkOrderExecutor(out) {
		return nil, false
	}
	return &out, true
}

func validDelegateMode(mode string) bool {
	switch mode {
	case DelegateModeDirect, DelegateModeRoute, DelegateModeManaged:
		return true
	default:
		return false
	}
}

func validActionDelegateMode(mode string) bool {
	return validDelegateMode(mode) || mode == DelegateModeLegacySingle
}
