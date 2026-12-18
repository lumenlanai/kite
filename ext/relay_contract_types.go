package ext

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type ActionApprovalOutcome struct {
	Status  string `json:"status"` // applying / started / applied / unknown / failed / declined / expired / withdrawn
	Code    string `json:"code,omitempty"`
	Cause   string `json:"cause,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	// Retryable 只对 failed 有意义：daemon 离线、暂时性存储错误为真；权限 / 校验类为假。
	Retryable bool              `json:"retryable,omitempty"`
	SessionID string            `json:"sessionId,omitempty"`
	Running   int               `json:"running,omitempty"`
	Max       int               `json:"max,omitempty"`
	At        time.Time         `json:"at"`
	Receipt   map[string]string `json:"receipt,omitempty"`
}

type ActionAttemptReceipt struct {
	Owner         string `json:"-"`
	ProjectID     string `json:"projectId"`
	WorkOrderID   string `json:"workOrderId"`
	Attempt       uint32 `json:"attempt"`
	Kind          string `json:"kind"`
	ActualMachine string `json:"actualMachine"`
	ActualAgent   string `json:"actualAgent"`
	// PlanRevision / PlannedMachine / PlannedAgent 记录派发依据及计划目标。
	// 通过它们能对比实际执行者与原计划的执行者，
	// 不一致时一眼看得见，不必去翻早已被改版覆盖的历史计划。
	PlanRevision   uint64    `json:"planRevision,omitempty"`
	PlannedMachine string    `json:"plannedMachine,omitempty"`
	PlannedAgent   string    `json:"plannedAgent,omitempty"`
	ExecutionID    string    `json:"-"`
	StartedAt      time.Time `json:"startedAt"`
	Deadline       time.Time `json:"deadline"`
	FinishedAt     time.Time `json:"finishedAt,omitempty"`
	Result         string    `json:"result"`
	FailureCode    string    `json:"failureCode,omitempty"`
	BodyReceived   bool      `json:"bodyReceived"`
	ReportReceived bool      `json:"reportReceived"`
	// SalvagedOutput / FailureDetail 是「没按格式交回，但它已经说出口的话」。
	//
	// 🔴 一次执行是真金白银，失败**不等于**什么都没做：stdout 可能是完整内容只是没套上信封，
	// stderr 里往往写着为什么，工作区里甚至已经有了提交。此前这些一律丢弃——工单 failed、
	// 零报告、Raw 一个字不存、失败原因只进 daemon 日志——于是领队只能按「这一步失败了」
	// 重派，且无法判断上一次执行的结果。
	// 到底发生了什么）。
	//
	// 留着它们是为了交给**能用它的人**：下一轮领队评估与收口都会读到，由它自己判断
	// 这一步实际做成了什么。不进对外投影的原始错误面，走与 summary 同一条脱敏路径。
	SalvagedOutput string    `json:"salvagedOutput,omitempty"`
	FailureDetail  string    `json:"failureDetail,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type ActionCallTurn struct {
	Owner     string `json:"-"`
	ProjectID string `json:"projectId"`
	// ReqID 是这次调用的标识（relay 铸）。它回答「哪一次调用」——
	// 领队的一轮、执行体的一次执行，各自一个。
	ReqID string `json:"reqId"`
	// Seq 在同一次调用内单调递增，就是「第几步」。
	Seq  uint64 `json:"seq"`
	Kind string `json:"kind,omitempty"`
	// Purpose 是领队这一轮在干什么（plan / evaluate）；执行体为空。
	Purpose string `json:"purpose,omitempty"`
	// WorkOrderID / Attempt 只有执行体有：这一步是哪张工单的第几次执行。
	WorkOrderID string `json:"workOrderId,omitempty"`
	Attempt     uint32 `json:"attempt,omitempty"`
	MachineID   string `json:"machineId,omitempty"`
	Agent       string `json:"agent,omitempty"`
	// Code 是阶段码，界面按码查话；Action / Text 是内容，不经文案表。
	Code      string    `json:"code,omitempty"`
	Action    string    `json:"action,omitempty"`
	Text      string    `json:"text,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type ActionCallTurnHead struct {
	ReqID       string    `json:"reqId"`
	Kind        string    `json:"kind,omitempty"`
	Purpose     string    `json:"purpose,omitempty"`
	WorkOrderID string    `json:"workOrderId,omitempty"`
	Attempt     uint32    `json:"attempt,omitempty"`
	MachineID   string    `json:"machineId,omitempty"`
	Agent       string    `json:"agent,omitempty"`
	Steps       int       `json:"steps"`
	StartedAt   time.Time `json:"startedAt"`
	EndedAt     time.Time `json:"endedAt"`
}

type ActionContextRef struct {
	ProjectID  string `json:"projectId"`
	DocumentID string `json:"documentId"`
	Version    uint64 `json:"version"`
}

type ActionDecisionRequest struct {
	Owner       string
	ProjectID   string
	WorkOrderID string
	Attempt     uint32
	SessionID   string
	Question    string
	Options     []string
	// 云鸢自己发问时填这三个，见 DecisionInboxPayload 上的说明。
	QuestionCode   string
	QuestionParams map[string]string
	OptionCodes    []string
	AnswerKind     string
	// ReviewReqID 见 DecisionInboxPayload.ReviewReqID：
	// 无人值守执行体那次 request_review 的请求号，答复靠它找回程。
	ReviewReqID    string
	ExpiresAt      *time.Time
	IdempotencyKey string
	Now            time.Time
}

type ActionDelegateSource struct {
	AppID       string `json:"appId,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
}

type ActionDocPut struct {
	Owner, TaskID, Path, Kind string
	Content                   []byte
	WriterKind, WriterID      string
	AllowFinalized            bool
	KeepFinalized             bool
	Now                       time.Time
}

type ActionDossierPreview struct {
	TaskID   string `json:"taskId"`
	Codename string `json:"codename,omitempty"`
	// Args 是预览那次调用的原始参数（已通过校验）；确认时按同一份重放。
	Args json.RawMessage `json:"args,omitempty"`
	// Start 是 launch_action / resume_action 预览时解析完的启动参数（含 ExpectedMode / ExpectedMain）。
	Start       *ActionStartParams `json:"start,omitempty"`
	AskPrevious bool               `json:"askPrevious,omitempty"`
	// AdoptSnapshot 是收编预览当时算出的影响（逐个会话：来自哪条行动、会不会因此结束、放出哪些成员）；确认时重算比对。
	AdoptSnapshot string `json:"adoptSnapshot,omitempty"`
}

type ActionFlickerLink struct {
	MilestoneID        string    `json:"milestoneId"`
	Version            string    `json:"version,omitempty"`
	FlickerProject     string    `json:"flickerProject,omitempty"`
	FlickerMilestoneID string    `json:"flickerMilestoneId,omitempty"`
	State              string    `json:"state"`
	CheckedAt          time.Time `json:"checkedAt"`
}

type ActionImage struct {
	ID        string    `json:"id"`
	Owner     string    `json:"-"`
	ProjectID string    `json:"projectId,omitempty"`
	Name      string    `json:"name,omitempty"`
	Mime      string    `json:"mime"`
	Size      int       `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
	Bytes     []byte    `json:"-"`
}

type ActionOrchestratorSnapshot struct {
	MachineID string `json:"machineId"`
	Agent     string `json:"agent"`
	// Model / Effort 是领队这一次要用的模型与思考深度（都可空 = 没要求）。
	//
	// 与快照里的其它字段同理：**在行动开始那一刻钉住**。之后用户改了默认领队配置，
	// 正在跑的这一场仍按开始时那一份走——否则一场行动中途换模型，前后两版计划
	// 出自不同的脑子，而没有任何一处说得清是什么时候换的。
	Model          string                     `json:"model,omitempty"`
	Effort         string                     `json:"effort,omitempty"`
	Workspace      string                     `json:"workspace"`
	MethodologyRef OrchestratorMethodologyRef `json:"methodologyRef"`
}

type ActionPlan struct {
	OpNotes   []string `json:"opNotes,omitempty"`
	Owner     string   `json:"-"`
	ProjectID string   `json:"projectId"`
	// Revision 从 1 起单调递增。它就是修订链：读最新用 0，读历史给具体号。
	Revision  uint64 `json:"revision"`
	Objective string `json:"objective"`
	// Origin / OriginDetail 说明这一版是怎么来的。没有它，用户看到计划变了却不知道为什么。
	Origin       string `json:"origin"`
	OriginDetail string `json:"originDetail,omitempty"`
	// NoWorkReason 说明**零节点的来由**。有节点时永远是空串。
	//
	// 🔴 它必须是落库的事实，不能从摘要的语气里读出来。2026-09-02 生产实况
	// （ap_46b75047）：领队规划完就收场，0 节点、0 工单、0 次执行调用，而行动落
	// completed——用户在列表里看到「已完成」。领队自己写得很清楚「本轮没有合法的
	// recommendedTargets，不能生成会在派发前通过校验的节点」，也就是**派不出去**，
	// 不是**不用派活**。两者此前走同一条结算路。
	//
	// 那次没有酿成误导，是因为结论那段话诚实。但状态本身在说谎：一件事都没做，
	// 显示「已完成」。终态是用户扫列表时唯一会看的东西。
	NoWorkReason string    `json:"noWorkReason,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

type ActionPlanNode struct {
	Owner        string `json:"-"`
	ProjectID    string `json:"projectId"`
	PlanRevision uint64 `json:"planRevision"`
	// ID 跨修订稳定：同一个节点在多次修订里是同一个 ID，状态因此能一路继承下来。
	ID string `json:"id"`
	// Title 是这一步在界面上的名字：一句能一眼认出这件事的短话。
	//
	// Objective 的开头可能全是多个步骤共用的限定语。
	// 例如，多个步骤都从读取文档应用里的行动原文开始，
	// 列表里一行放得下的那几十个字全是限定语，八步看下来分不出哪步是哪步。名字要单独让领队起。
	// 领队没起名时才退回截断（见 actionPlanNodeFallbackTitle）：短一点的半句话，好过一整段。
	Title              string   `json:"title"`
	Objective          string   `json:"objective"`
	AcceptanceCriteria []string `json:"acceptanceCriteria"`
	ConcurrencySafe    bool     `json:"concurrencySafe"`
	// Model / Effort 是这一步要用的模型与思考深度（都可空 = 没要求）。
	//
	// 值是**目标 CLI 自己那套**：claude 收别名或全名（`opus` / `claude-fable-5`），
	// codebuddy 收它的白名单模型 ID（`glm-5.3` …）——两者毫无交集，所以 relay 一侧不认识、
	// 也不校验它们，只原样传到目标机。翻成 argv 是 daemon 那张按家分派表的事；那家没有已核实的
	// 写法时，调用照常跑并如实回报「这一项没生效」。
	//
	// 领队从哪知道该填什么：机器的束策略里用**自然语言**写着（「单次计费，适合完整的任务实现，
	// 要求调用模型：opus」），那句话会原样出现在给领队的目标清单里。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Attended 说明这一步**需要人在旁边看着**（默认 false）。
	//
	// 默认 false 是承载选择，不是省事：行动派出去的活没有人会回答审批，交互档配无人值守
	// 必然卡死。只有领队明确判断这一步要人接管时才起 PTY 会话。
	Attended bool `json:"attended,omitempty"`
	// ActionScopes 声明这一步**会动到什么**（词表见 wire.ActionScope*）。
	//
	// 🔴 它不是权限申请，是**事实声明**：派发前据它判「这件活要的动作面，这个执行单元拿不到」，
	// 不匹配就在派发前失败并说清缺哪一项——而不是派出去、跑完一小时、交回一份「未完成」。
	//
	// 空 = 未声明，按既有行为处理（只读的活按 readOnly，要写的按 workspaceWrite）。
	// 声明了 release / production / credentials / destructive 的一律停到人，任何档位都跳不过。
	ActionScopes []string `json:"actionScopes,omitempty"`
	// TaskKind 是这一步属于哪一类活（可空 = 领队说不上来）。
	//
	// 🔴 它必须是**用户自己写过的词**。用户在束策略里写的是「长周期完整规划」「高频短小任务」
	// 这样的话，而云鸢此前派发时统一按写死的 "code" 报——两边永远对不上，用户配了却不生效，
	// 比没有这个配置更糟（界面看起来像是生效着）。所以给领队的目标清单里会附上一份**去重词表**，
	// 并要求它只从那些词里选；它自己编一个「规划类」出来同样对不上，等于没标。
	//
	// 空是允许的，且不是错误：留空 = 不参与「擅长 / 避免」匹配，按原有优先级派。
	// 标了一个词表里没有的词也不判死——照常派，只是匹配不上。
	TaskKind string `json:"taskKind,omitempty"`
	// CodeProjectID 是这一步动哪个**代码项目**（可空 = 用行动默认的那个）。
	//
	// 🔴 不是 ProjectID——那个是这场行动自己的 id。生态联调一次动两三个仓，
	// 一次行动跨多个项目时，
	// 每一步需要映射到自己要修改的项目，而不是共享一个固定目录。
	//
	// 派发时：节点的项目 → 查它在目标机上有哪条路径 → 那就是这一步的工作区。
	// 没有该项目工作区映射的机器不参与派发。
	CodeProjectID string `json:"codeProjectId,omitempty"`
	// IndependentReview 表示由另一执行体独立审查前序工作。
	// 该字段持久化，确保收报告时能核对节点类型。
	//
	// 🔴 不落库的后果是收报告那一层分不出「这份 review_decision 是审查节点给的结论」
	// 还是「一个普通执行体顺手填的」——2026-09-03 生产实撞：一个非审查节点在尾块里填了
	// review_decision=changes，relay 原样收下，领队据此把别的步骤判成「被评审判不合格」。
	IndependentReview  bool               `json:"independentReview,omitempty"`
	RecommendedTargets []ActionPlanTarget `json:"recommendedTargets"`
	FallbackTargets    []ActionPlanTarget `json:"fallbackTargets"`
	DependsOn          []string           `json:"dependsOn"`
	State              string             `json:"state"`
	// WorkOrderID 是这个节点当前的执行实例。重试或换降级目标会指向一张新工单。
	WorkOrderID string    `json:"workOrderId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type ActionPlanTarget struct {
	MachineID string `json:"machineId"`
	Agent     string `json:"agent"`
}

type ActionProjectBasis struct {
	Kind string `json:"kind"`
	// LaneKey：自动关联是哪一路触发的（milestone / workspace）。
	LaneKey string `json:"laneKey,omitempty"`
	// MilestoneID / Codes：milestone 依据——这一路覆盖的是哪个里程碑，其中引用了哪些判据（只覆盖计划条目时为空）。
	MilestoneID string   `json:"milestoneId,omitempty"`
	Codes       []string `json:"codes,omitempty"`
	// MachineID / Path / Repo：workspace 依据——哪台电脑的哪个目录，对上了哪个仓库（owner/name）。
	MachineID string `json:"machineId,omitempty"`
	Path      string `json:"path,omitempty"`
	Repo      string `json:"repo,omitempty"`
}

type ActionProjectBinding struct {
	RobinProjectID     string              `json:"robinProjectId"`
	MilestoneIDs       []string            `json:"milestoneIds"`
	FlickerProject     string              `json:"flickerProject,omitempty"`
	DeerlightProjectID string              `json:"deerlightProjectId,omitempty"`
	FlickerLinks       []ActionFlickerLink `json:"flickerLinks,omitempty"`
	// Basis 记这个项目为什么关联到行动上（action_project_link.go）。由 relay 在写入时定，
	// 调用方带来的值一律不认；没有（旧数据）按手动关联。
	Basis *ActionProjectBasis `json:"basis,omitempty"`
}

type ActionRepoCandidate struct {
	RobinProjectID string `json:"robinProjectId"`
	Name           string `json:"name"`
}

type ActionRepoLinkHint struct {
	LaneKey    string                `json:"laneKey"`
	Repo       string                `json:"repo"`
	Candidates []ActionRepoCandidate `json:"candidates"`
	At         time.Time             `json:"at"`
}

type ActionReviewPolicy struct {
	ReviewMode string `json:"reviewMode"`
}

type ActionScopeGrant struct {
	Owner     string `json:"-"`
	ProjectID string `json:"projectId"`
	NodeID    string `json:"nodeId"`
	// ScopesKey 是这组动作面的规范化指纹（排序去重后以逗号连接）。
	// 授权按它匹配：动作面变大 → 指纹不同 → 查不到授权 → 重新问。
	ScopesKey string   `json:"-"`
	Scopes    []string `json:"scopes"`
	Decision  string   `json:"decision"`
	// DecidedBy 是拍板的账号。审计要答得出「谁批的」。
	DecidedBy string    `json:"-"`
	DecidedAt time.Time `json:"decidedAt"`
	// ConsumedAt 是这把授权**被真正用掉**的时刻。
	//
	// 🔴 用掉就作废，不留长期口子：同一步再来一次（重试、返工）要重新问。
	// 一把能反复使用的授权与「永久开口子」只差一次重试。
	ConsumedAt time.Time `json:"consumedAt,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

type ActionSlotReservation struct {
	Owner     string `json:"-"`
	ProjectID string `json:"projectId"`
	// Slots 是这场行动想占住的执行名额数。它取自计划的并发上限与各层硬上限的较小者。
	Slots int `json:"slots"`
	// Demands 与派发时用的资源键同口径。启动时还不知道节点会落到哪台机器（计划由领队产出），
	// 所以预留只在**账号级**成立——那也正是要和其它行动、其它委托任务竞争的那一层。
	Demands []ResourceDemand `json:"demands"`
	// LeaseOwner / LeaseUntil 复用与资源认领同一套租约语义：没有续租者的预留会自然过期，
	// 不存在无限期占位。
	LeaseOwner string    `json:"leaseOwner"`
	LeaseUntil time.Time `json:"leaseUntil"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type ActionStartParams struct {
	TierFallback *wire.TierFallback `json:"tierFallback,omitempty"`
	Tier         string             `json:"tier,omitempty"`
	// TierResolved 仅由服务端设置并存入确认/交接请求，保证空模型/深度也是冻结值。
	// 网页 startRequest 与 MCP startActionArgs 都不接受这个字段。
	TierResolved bool   `json:"tierResolved,omitempty"`
	TaskID       string `json:"taskId"`
	MachineID    string `json:"machineId"`
	Workspace    string `json:"workspace"`
	Agent        string `json:"agent"`
	Model        string `json:"model,omitempty"`
	Effort       string `json:"effort,omitempty"`
	// KeepPrevious：换主持时保留原来的主对话（默认接手后关闭它）。
	KeepPrevious bool `json:"keepPrevious,omitempty"`
	// Summary：前任写的交接说明（可空；空则只用续接包）。
	Summary string `json:"summary,omitempty"`
	Key     string `json:"key,omitempty"`
	// ExpectedMain：换主持时发起方看到的当前主对话；别处先换过了就回 handoff_conflict（两边同时点只成功一个）。
	ExpectedMain string `json:"expectedMain,omitempty"`
	By           string `json:"by,omitempty"` // user / agent
	// ExpectedMode：发起方看到的情形（预览里的 mode）；此刻已经不是就回 handoff_conflict。
	ExpectedMode string `json:"expectedMode,omitempty"`
	// NoReopen：行动已结束就拒绝，不顺手把它重新打开。前任交接说明那条路（交接请求可能在行动结束前发出、结束后才回来）用它。
	NoReopen bool `json:"noReopen,omitempty"`
	// ApprovalChosen：发起方已经显式选过审批方式（网页新建行动弹框里的勾选），第一次启动时不按账号默认签「不逐个问」。
	// 只由服务端设置，不进任何请求体。
	ApprovalChosen bool `json:"-"`
}

type ActionUsageSettlementUS struct {
	Tokens       wire.UsageTokens `json:"tokens"`
	Messages     int64            `json:"messages"`
	EstimatedUSD *float64         `json:"estimatedUsd,omitempty"`
}

type ActionUserMessage struct {
	Owner     string
	ProjectID string
	Text      string
	Now       time.Time
}

type ActionWorkOrderPage struct {
	Orders []WorkOrder
	Total  int
	NextID string
}

type ActionWorkRecord struct {
	Owner     string          `json:"-"`
	TaskID    string          `json:"-"`
	Kind      string          `json:"kind"`
	ID        string          `json:"id"`
	Version   int             `json:"version"`
	Data      json.RawMessage `json:"data"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

type ActionWorkerTurn struct {
	Owner       string `json:"-"`
	ProjectID   string `json:"projectId"`
	WorkOrderID string `json:"workOrderId"`
	Attempt     uint32 `json:"attempt"`
	// Seq 在同一次执行内单调递增，就是「第几轮」。
	Seq       uint64 `json:"seq"`
	SessionID string `json:"sessionId,omitempty"`
	MachineID string `json:"machineId,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
	// Overflow 标记「后面还有内容，没有留存」。这一行不带正文。
	Overflow       bool      `json:"overflow,omitempty"`
	Code           string    `json:"code,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	IdempotencyKey string    `json:"-"`
}

type AgentDevice struct {
	Hash              string    `json:"hash"`
	UserHash          string    `json:"userHash"`
	Owner             string    `json:"owner"`
	Name              string    `json:"name"`
	Scopes            []string  `json:"scopes"`
	Machines          []string  `json:"machines"`
	CreatedAt         time.Time `json:"createdAt"`
	ExpiresAt         time.Time `json:"expiresAt"`
	CredentialExpires time.Time `json:"credentialExpires"`
	Status            string    `json:"status"`
	Interval          int       `json:"interval"`
	NextPoll          time.Time `json:"nextPoll"`
}

type AgentEvent struct {
	Cursor               uint64 `json:"cursor,string"`
	Owner                string `json:"-"`
	Kind                 string `json:"kind"`
	SessionID            string `json:"sessionId,omitempty"`
	DecisionID           string `json:"decisionId,omitempty"`
	DispatcherSession    string `json:"-"`
	DispatcherCredential string `json:"-"`
	// AskerCredential —— 待决项事件里发问的远程智能体凭据（会话内智能体发问时为空，用 SessionID 认人）。
	AskerCredential string          `json:"-"`
	Payload         json.RawMessage `json:"detail,omitempty"`
	CreatedAt       time.Time       `json:"at"`
}

type AgentEventQuery struct {
	Owner      string
	SessionIDs []string // 必填；为空直接返回空
	Kinds      []string // 为空 = 不限种类
	// TaskID 非空时，只要落库那一刻记在事件里的 taskId 等于它的事件（没有 taskId 键的老事件不排除）：
	// 会话后来被保留、移走、派进别的行动，不改变这条事件当时属于哪条行动。
	TaskID string
	// LegacySince / LegacyUntil：没有 taskId 键的老事件无从按行动号判断，只在这个时间窗内才算（零值 = 不限）。
	// 窗口取行动的起止，避免与别的行动共用的会话把老事件串进来，也不会被固化永久留下。
	LegacySince, LegacyUntil time.Time
	After                    uint64 // 只要 cursor > After
	Before                   uint64 // 非 0 时只要 cursor < Before
	Newest                   bool   // true 时最新的在前，否则游标升序
	Limit                    int
}

type AgentEventWindowCursor struct {
	At     time.Time
	Owner  string
	Cursor uint64
}

type AgentEventWindowQuery struct {
	Kinds    []string
	From, To time.Time
	After    AgentEventWindowCursor
	Limit    int
}

type AgentGrant struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Scopes   []string `json:"scopes"`
	Machines []string `json:"machines"`
	Days     int      `json:"days"`
	Decision string   `json:"decision"`
}

type AgentInstallResult struct {
	Status string // 上面的码；成功类（requested / already_*）Err 为空
	HTTP   int    // 失败类才有
	Err    string // 失败类的内部错误码（智能体工具用）
}

type AgentInstallTarget struct {
	Version            string `json:"version"`
	DownloadBytes      int64  `json:"downloadBytes,omitempty"`
	DownloadBytesKnown bool   `json:"downloadBytesKnown"`
	DiskBytes          int64  `json:"diskBytes,omitempty"`
	DiskBytesKnown     bool   `json:"diskBytesKnown"`
}

type AgentSayHiConfig struct {
	AccountID string             `json:"-"`
	Schedule  AgentSayHiSchedule `json:"schedule"`
	Policies  []AgentSayHiPolicy `json:"policies"`
	Windows   []AgentSayHiWindow `json:"windows,omitempty"`
}

type AgentSayHiPolicy struct {
	MachineID string `json:"machineId"`
	Agent     string `json:"agent"`
	Enabled   bool   `json:"enabled"`
}

type AgentSayHiRun struct {
	AccountID       string
	Vendor          string
	SubscriptionKey string
	ScheduleDate    string
	ScheduledAt     time.Time
	RequestID       string
	MachineID       string
	Agent           string
	Status          string
	LeaseUntil      time.Time
	AcceptedAt      time.Time
	CompletedAt     time.Time
	ErrorCode       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type AgentSayHiSchedule struct {
	Time     string `json:"time"`
	Timezone string `json:"timezone"`
}

type AgentSayHiWindow struct {
	Vendor        string    `json:"vendor"`
	ResetAt       time.Time `json:"resetAt"`
	WindowMinutes int64     `json:"windowMinutes"`
	ObservedAt    time.Time `json:"observedAt"`
}

type AgentTaskPageQuery struct {
	Kind  string // empty/all for internal callers; HTTP explicitly defaults to codename.
	Ended bool
	After *CursorPos // Key = 结束时间的 unix 微秒（库里的精度）
	Limit int
}

type AppLaunchReplay struct {
	RequestHash string          `json:"requestHash"`
	Token       []byte          `json:"token"`
	Encrypted   bool            `json:"encrypted"`
	Quote       json.RawMessage `json:"quote"`
	Expires     time.Time       `json:"expires"`
}

type AppRunKey struct {
	Owner string
	ID    string
}

type ArchiveGroupCount struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
	N     int    `json:"n"`
}

type ArchiveGroups struct {
	Time     []int               `json:"time"`
	Vendors  []ArchiveGroupCount `json:"vendors"`
	Machines []ArchiveGroupCount `json:"machines"`
}

type ArchiveMeta struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title,omitempty"` // 从 jsonl ai-title / last-prompt 派生
	Messages  int    `json:"messages"`        // user+assistant 消息条数
	ToolCalls int    `json:"toolCalls"`       // tool_use 次数
	Lines     int    `json:"lines"`           // jsonl 总行数
	Redacted  bool   `json:"redacted"`
	RawBytes  int    `json:"rawBytes"`
}

type ArchiveRescrubReport struct {
	DryRun bool `json:"dryRun"`
	// Scanned 扫过多少条；Changed 有多少条真的有噪音；Written 真正写回去了多少条。
	// dry-run 时 Written 恒为 0，而 Changed 照实算——那正是这次要预览的东西。
	Scanned      int      `json:"scanned"`
	Changed      int      `json:"changed"`
	Written      int      `json:"written"`
	LinesRemoved int      `json:"linesRemoved"`
	TitlesFixed  int      `json:"titlesFixed"`
	Failed       int      `json:"failed"`
	Errors       []string `json:"errors,omitempty"`
	// NextCursor / Done 是分批的游标。
	//
	// 🔴 一次跑完是不可行的：每条归档要 4 次对象存储往返，几百条就可能跑过网关的
	// 读超时（nginx 默认 60 秒），那个 curl 会被当场切断——而 relay 那边还在写。
	// 所以改成一次一批、回一个游标，由调用方循环推进：单次请求几十秒内结束，
	// 中途停下也不丢进度（游标就是断点）。
	NextCursor string `json:"nextCursor,omitempty"`
	Done       bool   `json:"done"`
	// Samples 给几条改了标题的样例，供人眼确认「洗掉的确实是噪音」。
	Samples []ArchiveRescrubSample `json:"samples,omitempty"`
}

type ArchiveRescrubSample struct {
	ID       string `json:"id"`
	OldTitle string `json:"oldTitle"`
	NewTitle string `json:"newTitle"`
	Removed  int    `json:"removed"`
}

type ArchivedSessionInfo struct {
	Title       string
	Vendor      string
	MachineName string
}

type Ca1CredentialKey struct {
	ID, Owner string
	Hash      bool
}

type Ca1OwnerID struct{ Owner, ID string }

type Ca1Presence struct {
	At     time.Time
	Online bool
}

type Ca2PurposeKey struct {
	Owner      string
	Generation uint64
}

type Ca2PurposeTxKey struct {
	Tx         *sql.Tx
	Owner, ID  string
	ExistsOnly bool
}

type Ca2PurposeTxValue struct {
	Row MachinePurpose
	One int
}

type Ca2TaskQuery struct {
	SQL      string
	Args     []any
	Owner    string
	Tx       *sql.Tx
	Launches bool
}

type CommandRule struct {
	Owner         string
	OriginMachine string
	TargetMachine string
	Action        string
	Command       string    // 原文精确匹配（不通配，安全优先，见 design 待定项定稿）
	CreatedAt     time.Time // 供展示和审计使用的规则设置时刻
}

type ContainerSnapshot struct {
	Seq, Bytes, AtMS int64
	SHA256           string
}

// CursorPage is a page of results. An empty Next means there are no more rows.
type CursorPage[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"next,omitempty"`
}

type CursorPos struct {
	Key int64
	ID  string
}

type DecisionAsker struct {
	Kind string `json:"kind"` // session | agent
	Name string `json:"name"`
}

type DecisionInboxEvent struct {
	Seq              uint64               `json:"seq"`
	ID               string               `json:"id"`
	Owner            string               `json:"-"`
	ProjectID        string               `json:"projectId"`
	WorkOrderID      string               `json:"workOrderId,omitempty"`
	Attempt          uint32               `json:"attempt,omitempty"`
	Type             string               `json:"type"`
	Payload          DecisionInboxPayload `json:"payload"`
	IdempotencyKey   string               `json:"idempotencyKey"`
	AckedAt          *time.Time           `json:"ackedAt,omitempty"`
	AckedBySessionID string               `json:"ackedBySessionId,omitempty"`
	CreatedAt        time.Time            `json:"createdAt"`
}

type DecisionInboxPayload struct {
	ReportRevision   uint64   `json:"reportRevision,omitempty"`
	CompletionState  string   `json:"completionState,omitempty"`
	Summary          string   `json:"summary,omitempty"`
	DecisionRequests []string `json:"decisionRequests,omitempty"`
	Question         string   `json:"question,omitempty"`
	Options          []string `json:"options,omitempty"`
	// 🔴 QuestionCode / QuestionParams / OptionCodes 是**云鸢自己发问**时该走的路。
	//
	// 红线：「relay 只回码不回文案（服务端没有账号语言这个概念），前端按码查文案且必须有兜底」。
	// 上面那个 Question 字段此前被 relay 用来拼中文句子直接发给用户——英文界面的人会收到中文，
	// 而且拼出来的东西自己也不对（2026-08-27 实拍：「当前占用：…暂不可用。。你想怎么办？」，
	// 双句号，且「当前占用」后面接的根本不是占用者）。
	//
	// 区分很重要：**领队或执行体自己写的问话**仍然走 Question 原文——那是 agent 说的话，
	// 不是云鸢的文案，翻译它反而是篡改。只有云鸢自己发的问必须给码。
	QuestionCode   string            `json:"questionCode,omitempty"`
	QuestionParams map[string]string `json:"questionParams,omitempty"`
	OptionCodes    []string          `json:"optionCodes,omitempty"`
	// 🔴 Superseded：这个问的**前提已经不成立了**，不必再回答。
	//
	// 额度重探成功后，派发可以继续。如果问题仍未确认，界面会继续提示用户回答。
	//
	// 三个选项（继续等 / 我调整过了再试一次 / 结束这个行动）此刻回答哪一个都没有意义——
	// 它问的那件事已经不存在了。前提消失时由服务端作废掉它，比让用户去回答一个
	// 已经不存在的问题诚实得多。
	//
	// 作废走的仍是 ack（acked_at 落下去，待回复计数自然归零），但要与「用户真答了」
	// 分得开：界面据这个字段说「这个问题已经不用回答了」，而不是显示成一次回复。
	Superseded bool   `json:"superseded,omitempty"`
	Reason     string `json:"reason,omitempty"`
	// Text 是用户中途说的那句话原文（只对 InboxUserMessage 有意义）。
	Text string `json:"text,omitempty"`
	// AnswerKind 说明「这个问题该用什么控件来答」（可空 = 就用上面那几个选项）。
	//
	// 目前只有一种：`workspace`——领队定不了这一步在哪儿做，问用户。界面据此弹目录选择器
	// （先机器后仓库，**不许手填**），而不是让人把路径敲进聊天框。
	// 🔴 云鸢不替领队做流程，但**这个问题长什么样**是界面的事：一个要选路径的问题，
	// 给三个字符串按钮是答不上来的。
	AnswerKind string `json:"answerKind,omitempty"`
	// ReviewReqID 是这条提问背后那次 `request_review` 的请求号。
	//
	// 🔴 无人值守执行体调 request_review 时**没有会话**——它是一次性调用，
	// MCP 桥在 sessionId 字段里填的是 `hl_…` reqId（见 mcp_stdio.go 的 writeMCPHello）。
	// relay 此前拿它去 sessions.Get() 必然落空，于是问题被推到一个不存在的会话流上，
	// 通知那一支又被 `if sessionOK` 挡掉：**问了，但那一问到不了任何人眼前**。
	//
	//
	//
	// 现在这类提问落进行动的收件箱（有通知、看得见、答得了），
	// 而这个字段是回程的路：用户答完要把答案顺着 review.response 送回那次阻塞的 MCP 调用，
	// 否则执行体照样在等——那就是「给了选项却不兑现」。
	ReviewReqID string `json:"reviewReqId,omitempty"`
	// ExpiresAt 是执行体自己声明的等待截止时刻：过了它，另一端已经没人在等。
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// Answer 是用户对这条决策的答复原文。
	//
	// 🔴 领队改成按需一次性调用之后，答复不会"送"到它手上——它只会在下一次被唤起时读到。
	// 此前答复只被用来往领队 PTY 里注入一句话、**从未落库**，headless 之后那等于用户白答了。
	Answer string `json:"answer,omitempty"`
}

type Delegation struct {
	Owner             string
	ControllerMachine string
	TargetMachine     string
	Expiry            time.Time
	CreatedAt         time.Time
	// Provenance —— 来源/生命周期形态（委派与会话解耦）。空 = 缺省按 authz-center（持久）对待。
	//   DelegationAuthzCenter：用户显式设立 / 审批「始终允许」→ 持久，仅显式撤销或 Expiry 到期失效，**绝不随会话/接入终结联动删除**。
	//   DelegationAttachLinked：接管联动 / 审批「允许一次」→ 随本 attach/会话终结 reclaim 收回。
	Provenance string
}

type DelegationQuery struct {
	Text   string // 关键字：summary / result / 目标机 / agent 子串（大小写不敏感）；空=不筛
	Status string // 状态精确筛（running/done/failed/…）；空=不限
	Limit  int    // 页大小（调用方钳上限）
	Offset int    // 偏移（页 × 页大小）
}

type DispatchPolicyRecord struct {
	Revision  uint64         `json:"revision"`
	Policy    DispatchPolicy `json:"policy"`
	UpdatedAt time.Time      `json:"updatedAt"`
	UpdatedBy string         `json:"updatedBy,omitempty"`
}

type FleetUnlock struct {
	Owner     string
	Expiry    time.Time
	CreatedAt time.Time
}

type GithubCheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued | in_progress | completed
	Conclusion string `json:"conclusion"` // success | failure | neutral | cancelled | skipped | timed_out | action_required | stale
	HTMLURL    string `json:"html_url"`
}

type InstallParams struct {
	Environment       map[string]string
	EnrollCode        string
	Unattended        bool
	RelayWS           string // wss://<host>/v1/daemon/connect（由 InstallBaseURL 推导）
	DaemonReleaseBase string // daemon 二进制 GitHub Release 基址
	DaemonVersion     string // 版本 pin（空=latest）
	WindowsInstallURL string // <base>/install.ps1（install.ps1 自提权时重新拉起自身用）
}

type JourneyQuery struct {
	From, To  time.Time
	UserID    string
	AfterTime time.Time
	AfterID   string
	Limit     int
}

type LeadInvocation struct {
	Owner     string `json:"-"`
	ProjectID string `json:"projectId"`
	// Seq 在一场行动内单调递增，就是「第几次调用」。
	Seq     uint64 `json:"seq"`
	Purpose string `json:"purpose"`
	// NodeIDs 说明这一次花在哪些节点上。产出首版计划时为空（那时还没有节点）。
	NodeIDs      []string `json:"nodeIds,omitempty"`
	PlanRevision uint64   `json:"planRevision,omitempty"`
	// Attempts 是这一次调用里实际起了几趟进程：形状不对会重试，用户有权看到这笔成本。
	Attempts   int    `json:"attempts"`
	DurationMs int64  `json:"durationMs"`
	Outcome    string `json:"outcome"`
	// ReasonCode 是失败的**稳定原因码**（timeout / target_unavailable / …）。
	//
	// 🔴 outcome 只回答「成没成」，界面还要回答「为什么」——而 Error 是给运维看的原文，
	// 里面有路径、退出码与 CLI 自己的话，绝不能上界面。码在控制台那侧查文案，
	// 认不出的码走兜底。成功与被打断时为空。
	ReasonCode string    `json:"reasonCode,omitempty"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	Deadline   time.Time `json:"deadline,omitempty"`
	FinishedAt time.Time `json:"finishedAt,omitempty"`
	// BodyReceived 是安全的布尔事实；RawResult 仅供内部复盘精确输入/输出时序，绝不序列化。
	BodyReceived bool   `json:"bodyReceived"`
	RawResult    string `json:"-"`
	// IdempotencyKey 保证「同一批次只问一次」：重放、崩溃恢复都不会变成第二次调用。
	IdempotencyKey string `json:"-"`
}

type MachinePurpose struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Preset     string `json:"preset"`
	NoDispatch bool   `json:"noDispatch"`
}

type MachineRemovalOutcome struct {
	Removed  bool `json:"removed"`
	Sessions int  `json:"sessions"`
}

type MemoryDirectory struct {
	Folder    string    `json:"folder"`
	Name      string    `json:"name"`
	Purpose   string    `json:"purpose,omitempty"`
	Scenes    []string  `json:"scenes"`
	Keywords  []string  `json:"keywords"`
	Revision  uint64    `json:"revision"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type MemoryQueryOptions struct {
	Layers        []MemoryLayer
	RepoAssetID   string
	FilterRepo    bool
	IDs           []string
	Folder        string
	Scene         string
	Kind          string
	IncludeGlobal bool
	Category      MemoryCategory
	ProjectID     string
	Query         string
	// Sort: relevance（默认）/ recent（最近改过的）/ frequent（最常被读到的）/ created（最近记下的）。
	Sort            string
	IncludeDisabled bool
	Limit           int
}

type NotificationStreamEvent struct {
	Cursor    uint64
	Owner     string
	Type      string
	Payload   json.RawMessage
	CreatedAt time.Time
}

type NotifyActionRequest struct {
	Action string `json:"action"`
}

type OrchestratorLimits struct {
	MaxParallelWorkers      int `json:"maxParallelWorkers"`
	MaxAttemptsPerWorkOrder int `json:"maxAttemptsPerWorkOrder"`
	MaxDelegationDepth      int `json:"maxDelegationDepth"`
}

type OrchestratorMethodologyRef struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Version  string `json:"version"`
	SHA256   string `json:"sha256"`
}

type PendingActionDecisionCount struct {
	ProjectID string
	State     string
	Pending   int
}

type PendingApproval struct {
	Req       wire.PermissionRequest `json:"req"`
	MachineID string                 `json:"machineId"`
	Agent     string                 `json:"agent"`
	At        time.Time              `json:"at"`
}

type PendingReview struct {
	Req       wire.ReviewRequest `json:"req"`
	MachineID string             `json:"machineId"`
	Agent     string             `json:"agent"` // 发起会话的 agent 名（点亮该 agent 的等待灯）
	At        time.Time          `json:"at"`
	ExpiresAt time.Time          `json:"expiresAt"`
}

type PendingSnapshot struct {
	Source string // pendingSourceDaemon / pendingSourceMCP
	// Asker 是发起方的显示名：MCP 来源是凭据名（relay 核实过的）；daemon 来源是它自报的主体，AskerSelfClaimed=true。
	Asker            string
	AskerSelfClaimed bool
	Agent            *SnapValue // 原始请求里的智能体（空值原样记空）
	Workdir          *SnapValue // 原始请求里的目录（空值原样记空）
	ResolvedWorkdir  *SnapValue // 创建时已经解析出的目录；Recorded=false 表示这条路径在创建时没有解析
	Path             *SnapValue // 文件动作的路径
}

type PlatformModelFiling struct {
	Model    string `json:"model"`
	FilingNo string `json:"filingNo"`
}

type ResourceClaim struct {
	ID              string           `json:"id"`
	Owner           string           `json:"-"`
	ProjectID       string           `json:"projectId,omitempty"`
	WorkOrderID     string           `json:"workOrderId,omitempty"`
	DelegatedTaskID string           `json:"delegatedTaskId,omitempty"`
	Attempt         uint32           `json:"attempt"`
	Demands         []ResourceDemand `json:"demands"`
	LeaseOwner      string           `json:"leaseOwner"`
	LeaseUntil      time.Time        `json:"leaseUntil"`
	CreatedAt       time.Time        `json:"createdAt"`
	UpdatedAt       time.Time        `json:"updatedAt"`
}

type ResourceDemand struct {
	Key             string `json:"key"`
	Mode            string `json:"mode"`
	Units           int    `json:"units"`
	Capacity        int    `json:"capacity"`
	CooldownSeconds int    `json:"cooldownSeconds,omitempty"`
}

type RuleAck struct {
	Other    string `json:"other"`
	SigSelf  string `json:"sigSelf"`
	SigOther string `json:"sigOther"`
	Reason   string `json:"reason"`
}

type RuleEvent struct {
	RuleID      string          `json:"ruleId"`
	RuleVersion uint64          `json:"ruleVersion"`
	Kind        string          `json:"kind"`
	ActionID    string          `json:"actionId,omitempty"`
	LaneKey     string          `json:"laneKey,omitempty"`
	SessionID   string          `json:"sessionId,omitempty"`
	BriefPath   string          `json:"briefPath,omitempty"`
	BriefVer    int             `json:"briefVersion,omitempty"`
	Detail      json.RawMessage `json:"detail,omitempty"`
	Dedupe      string          `json:"-"`
	At          time.Time       `json:"at"`
}

type RuleGate struct {
	Repo          string     `json:"repo"`
	Path          string     `json:"path"`
	Check         string     `json:"check,omitempty"`
	Status        string     `json:"status"` // ok / lapsed
	VerifiedAt    time.Time  `json:"verifiedAt,omitzero"`
	VerifiedSHA   string     `json:"verifiedSha,omitempty"`
	LastCheckedAt time.Time  `json:"lastCheckedAt,omitzero"`
	LastError     string     `json:"lastError,omitempty"`
	LapsedAt      *time.Time `json:"lapsedAt,omitempty"`
}

type RuleIdem struct {
	Key     string
	Op      string
	ArgsSHA string
	// At 是这条记录的时刻；零值取仓储自己的当前时间。只给测试用来造一条「过期的」记录。
	At time.Time
}

type RuleSource struct {
	Kind  string    `json:"kind"` // action / session
	ID    string    `json:"id"`
	Label string    `json:"label"`
	At    time.Time `json:"at"`
}

type RuleWriter struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type RuntimeConfirmed struct {
	Status        string `json:"status"`
	DeliveredAt   int64  `json:"deliveredAt"`
	HardExpiresAt int64  `json:"hardExpiresAt"`
}

type RuntimeReleased struct {
	Sealed         *wire.AgentKeySealed `json:"-"`
	ReleaseID      string               `json:"releaseId"`
	AuthSeq        uint64               `json:"authSeq"`
	ItemGeneration uint64               `json:"itemGeneration"`
	ExpiresAt      int64                `json:"expiresAt"`
}

type RuntimeRetired struct {
	Status  string `json:"status"`
	AuthSeq uint64 `json:"authSeq"`
}

type SealedEventQuery struct {
	Owner, TaskID string
	After, Before uint64
	Newest        bool
	Limit         int
}

type SessionRun struct {
	RunID       string     `json:"runId"`
	AccountID   string     `json:"accountId"`
	MachineID   string     `json:"machineId"`
	SessionID   string     `json:"sessionId"`
	Agent       string     `json:"agent"`
	Vendor      string     `json:"vendor"`
	SessionType string     `json:"sessionType"`
	StartReason string     `json:"startReason"`
	State       string     `json:"state"`
	StartedAt   time.Time  `json:"startedAt"`
	EndedAt     *time.Time `json:"endedAt,omitempty"`
	EndReason   string     `json:"endReason,omitempty"`
}

type SessionRunQuery struct {
	From        time.Time
	To          time.Time
	AccountID   string
	MachineID   string
	SessionID   string
	ActiveOnly  bool
	CurrentOnly bool
	Limit       int
	CursorAt    time.Time
	CursorID    string
}

type ShareInvite struct {
	TokenHash     string     `json:"-"` // sha256(明文 token)，明文绝不落库 / 不回 JSON
	ShareID       string     `json:"shareId"`
	SharerAccount string     `json:"sharerAccount"`
	GranteePhone  string     `json:"granteePhone"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	MaxUses       int        `json:"maxUses"`
	UsedCount     int        `json:"usedCount"`
	ClaimedBy     string     `json:"claimedBy"`
	ClaimedAt     *time.Time `json:"claimedAt,omitempty"`
	Revoked       bool       `json:"revoked"`
	CreatedAt     time.Time  `json:"createdAt"`
}

type ShareInviteLinkResp struct {
	ShareID     string `json:"shareId"`
	InviteURL   string `json:"inviteUrl"`   // 仅在创建 / 重发时返回明文链接（DB 只存 hash，事后取不回）
	PhoneMasked string `json:"phoneMasked"` // 脱敏目标号
	ExpiresAt   string `json:"expiresAt"`
}

type SnapValue struct {
	Value    string
	Recorded bool
}

type StorageArgs struct {
	Sort            string             `json:"sort,omitempty"`
	Group           string             `json:"group"`
	Dir             string             `json:"dir"`
	ActionID        string             `json:"actionId"`
	ProjectID       string             `json:"projectId"`
	Query           string             `json:"query"`
	After           string             `json:"after"`
	Limit           int                `json:"limit"`
	ParentID        string             `json:"parentId"`
	Name            string             `json:"name"`
	Bytes           int64              `json:"bytes"`
	SHA256          string             `json:"sha256"`
	MIME            string             `json:"mime"`
	IdempotencyKey  string             `json:"idempotencyKey"`
	ID              string             `json:"id"`
	Path            string             `json:"path"`
	Version         int                `json:"version"`
	Offset          int                `json:"offset"`
	ExpectedVersion int                `json:"expectedVersion"`
	Items           []StorageSelection `json:"items"`
	Mode            string             `json:"mode"`
	SuggestionID    string             `json:"suggestionId"`
}

type StorageCleanupJob struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	FreedBytes int64  `json:"freedBytes"`
	Count      int    `json:"count"`
	Failed     int    `json:"failed"`
}

type StorageFileItem struct {
	RunStartedAt int64                  `json:"runStartedAt,omitempty"`
	NodeKind     string                 `json:"nodeKind,omitempty"`
	Objects      []StorageObjectPreview `json:"objects,omitempty"`
	Kind         string                 `json:"kind"`
	ID           string                 `json:"id"`
	ActionID     string                 `json:"actionId,omitempty"`
	Path         string                 `json:"path"`
	Version      int                    `json:"version"`
	Bytes        int64                  `json:"bytes"`
	SHA256       string                 `json:"sha256,omitempty"`
	State        string                 `json:"state"`
	Keys         []string               `json:"keys,omitempty"`
	Refs         []StorageFileRef       `json:"refs"`
	PurgeAfter   *time.Time             `json:"purgeAfter,omitempty"`
}

type StorageFileRef struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Version int    `json:"version"`
	Path    string `json:"path,omitempty"`
}

type StorageFolder struct {
	DossierState   string `json:"dossierState,omitempty"`
	Kind           string `json:"kind,omitempty"`
	RunStartedAt   int64  `json:"runStartedAt,omitempty"`
	DisplayName    string `json:"displayName"`
	TotalsComplete *bool  `json:"totalsComplete,omitempty"`
	Version        int    `json:"version,omitempty"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	ID             string `json:"id,omitempty"`
	Count          int    `json:"count"`
	Bytes          int64  `json:"bytes"`
}

type StorageListRequest struct {
	Sort     string   `json:"sort,omitempty"`
	Group    string   `json:"group"`
	Dir      string   `json:"dir"`
	ActionID string   `json:"actionId"`
	Query    string   `json:"query"`
	After    string   `json:"after"`
	Limit    int      `json:"limit"`
	Kinds    []string `json:"-"`
}

type StorageObjectPreview struct {
	ID    string `json:"id"`
	Bytes int64  `json:"bytes"`
	ETag  string `json:"etag"`
}

type StorageSelection struct {
	Kind     string `json:"kind"`
	ID       string `json:"id,omitempty"`
	ActionID string `json:"actionId,omitempty"`
	Path     string `json:"path,omitempty"`
	Versions []int  `json:"versions,omitempty"`
}

type StorageTaskVersionCA2 struct {
	TaskID, Path string
	Version      int
	Size         int64
}

type TaskEventSeal struct {
	Owner     string
	TaskID    string
	SealedAt  time.Time
	Final     bool // 结束已满稳定窗口之后固化的：不会再有迟到的事件
	Total     int  // 固化下来的条数
	Truncated int  // 超过上限被丢掉的更早的条数
	Lost      bool // 第一次固化时行动开始得早于事件留存期：更早的动态「可能」已被裁掉（不是确定丢了）
	Cap       int  // 写入时用：固化条数上限
	CheckTask bool // 写入时用：事务内核对行动仍存在并加共享锁（线上为真；存储契约测试不带行动表时为假）
}

type TaskTransition struct {
	From         []string // 允许的当前状态；迁移前不在其中则 changed=false
	To           string
	ExpectedMain *string // 非 nil：当前主对话必须等于它
	NextMain     *string // 非 nil：同时把主对话改成它
	// Reopen：同时清掉结束信息（已结束的代号行动重新打开）。
	Reopen bool
	At     time.Time
}

type TrafficRow struct {
	SessionID string
	MachineID string
	Down      int64
	Up        int64
}

type WorkOrder struct {
	ID        string `json:"id"`
	Owner     string `json:"-"`
	ProjectID string `json:"projectId"`
	// PlanNodeID 把工单挂回它所属的计划节点。一个节点可以有多张工单
	// （重试、换降级目标各一张）；工单本身仍不可改派，改派的语义是「为同一节点新建一张」。
	// 空 = 不属于任何计划（委托任务与历史数据）。
	PlanNodeID      string   `json:"planNodeId,omitempty"`
	ParentID        string   `json:"parentId,omitempty"`
	DependencyIDs   []string `json:"dependencyIds"`
	DelegatedTaskID string   `json:"delegatedTaskId,omitempty"`
	Objective       string   `json:"objective"`
	// CallerSkill 与项目上的同名字段一起钉住这一张工单的调用方行为契约；私有，不回显。
	CallerSkill        string   `json:"-"`
	Scope              []string `json:"scope"`
	AcceptanceCriteria []string `json:"acceptanceCriteria"`
	TargetMachine      string   `json:"targetMachine"`
	TargetAgent        string   `json:"targetAgent"`
	// Model / Effort / Attended 从计划节点带下来：重试与「等到名额后补派」
	// 都从工单重建派发，留一份在这里就不必回头再查一次计划节点。语义与 ActionPlanNode 上的同名字段一致。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Attended 是**计划节点**上那个已经撤下的字段的落点（恒为 false）。
	//
	// Mode 与 Attended 表达不同的执行约束：
	// Mode 是**委托契约**的承载模式（attended / quick / managed），说的是「这条委托怎么送达」；
	// 行动派出去的活一律用 `attended` 那一档的送达形态，而它们**全都是无人值守执行**——
	// 所以生产库里 `mode='attended'` 与 `attended=0` 同时出现是**对的**，不是数据打架。
	// 改 Mode 的取值要动跨产品的委托契约，收益不抵风险；这里把语义写在明处。
	Attended bool `json:"attended,omitempty"`
	// ActionScopes 声明这一步**会动到什么**（词表见 wire.ActionScope*）。
	//
	// 🔴 它不是权限申请，是**事实声明**：派发前据它判「这件活要的动作面，这个执行单元拿不到」，
	// 不匹配就在派发前失败并说清缺哪一项——而不是派出去、跑完一小时、交回一份「未完成」。
	//
	// 空 = 未声明，按既有行为处理（只读的活按 readOnly，要写的按 workspaceWrite）。
	// 声明了 release / production / credentials / destructive 的一律停到人，任何档位都跳不过。
	ActionScopes []string `json:"actionScopes,omitempty"`
	// PlanRevision / PlannedMachine / PlannedAgent 是**这次派发依据了什么**。
	//
	// 🔴 计划会改版，而工单只有一份。2026-09-02 那场行动的同一个节点，第 1 版计划推荐 claude、
	// 第 2 版被领队自己改成 opencode——事后只看得到「实际跑的是 opencode」，看不到派发那一刻
	// 计划声明的是谁，于是「照计划派的」与「静默换路由」这两种情形从证据上根本分不开
	// （这次排查里就先误判成了后者，靠翻库里的历史计划版本才纠正过来）。
	//
	// 记下来的是**派发那一刻**的事实：依据的计划修订号，以及那一版里排第一的推荐目标。
	// 计划没写目标（由云鸢在派发时补齐）时留空——那本身就是一条要能读出来的事实。
	PlanRevision   uint64 `json:"planRevision,omitempty"`
	PlannedMachine string `json:"plannedMachine,omitempty"`
	PlannedAgent   string `json:"plannedAgent,omitempty"`
	// UnappliedOptions 是这次执行里**要求了但没生效**的可选项（如 "model" / "effort"）。
	//
	// 目标机回报它：那一家没有已核实的写法时，调用照常跑完，但这一项确实没生效。它必须能被
	// 界面读到——静默丢是这条链上最坏的结果：用户在机器上写了「要求调用模型 X」，界面一切正常，
	// 实际上从来没按他要的跑过。
	//
	// 它**不在**资源计划里：那份计划一旦写下就逐字节不可变（workOrderResourcePlanTransitionAllowed），
	// 而这一项要等目标机跑完才知道。
	UnappliedOptions []string               `json:"unappliedOptions,omitempty"`
	UnappliedDetails []wire.UnappliedDetail `json:"unappliedDetails,omitempty"`
	Workspace        string                 `json:"workspace"`
	// WorkspaceSource 是**这个目录怎么来的**（取值见 workspace_resolution.go）。
	//
	// 🔴 「调用方给死的」和「云鸢在目标机上解析出来的」后果完全不同：前者错了是调用方给错了，
	// 后者错了是云鸢挑错了工作树。此前工单上只有结果没有来历，两种情形在库里长得一模一样，
	// 事后无从分辨。空 = 历史工单（本版之前建的），照旧当调用方给的处理。
	//
	// `pending` 是唯一一个会挡住派发的取值：它表示「调用方只说了哪个仓，目录还没解析出来」。
	WorkspaceSource string                `json:"workspaceSource,omitempty"`
	ResourcePlan    WorkOrderResourcePlan `json:"resourcePlan,omitempty"`
	// CallerIntent 是调用方在**派出去之前**就说清的那部分意图。
	//
	// 🔴 它与 ResourcePlan 的分界是「谁说的、什么时候说的」：资源计划在**第一次派发时**
	// 才写下（其中一半是目标机给的规范化路径与指纹），而这一份在**受理那一刻**就有了。
	//
	// 为什么必须持久化：声明了关键动作的活会停在「等人拍板」上，那一段时间里 relay 可能
	// 重启、也可能过好几个小时。批准之后要重建那一次派发，而 gitRef 与独占资源只在调用方
	// 那份请求里——不落库就只能拿默认值凑，那是**静默丢**，正是本仓红线所禁的失败形态。
	//
	// 空 = 存量工单或非委托工单，行为与本版之前一字不差。
	CallerIntent WorkOrderCallerIntent `json:"callerIntent,omitempty"`
	Mode         string                `json:"mode"`
	SessionID    string                `json:"sessionId,omitempty"`
	Attempt      uint32                `json:"attempt"`
	// ManualRetries 是**人在界面上点「重试」**的次数。
	//
	// 🔴 它把「谁要求再跑一次」这个事实带到派发闸那一层。自动返工的上限
	// （MaxAttemptsPerWorkOrder）存在的理由是「无人值守时别一直烧订阅」，
	// 而人点下那个按钮时人就在屏幕前——钱是他的、判断也是他的。
	//
	// 人工重试必须记录在工单上，派发闸才能区分
	// 人工重试和自动重试的额度。
	//
	ManualRetries uint32 `json:"manualRetries,omitempty"`
	State         string `json:"state"`
	// CancelReason 说明这张单**为什么**被取消（词表见 action_plan_lockstep.go）。
	//
	// 🔴 它决定绑定节点的去向：「这一步不做了」与「这张单没派出去、要重来」此前在库里长得一模一样，
	// 于是对账只能拒绝推断，两条路各自去写节点——写漏一处就是一个僵尸节点。只在取消那一刻写下，之后不改。
	CancelReason   string    `json:"cancelReason,omitempty"`
	ResultSchema   string    `json:"resultSchema"`
	ResultDeclared bool      `json:"resultDeclared,omitempty"`
	ResultContract string    `json:"resultContract,omitempty"`
	ResultRequired bool      `json:"resultRequired,omitempty"`
	IdempotencyKey string    `json:"idempotencyKey"`
	Revision       uint64    `json:"revision"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type WorkOrderCallerIntent struct {
	// CriticalActions 是调用方声明的关键动作，闭词表见 wire.CriticalAction*。
	// 原样保留调用方给的顺序与用词——授权卡说的就是这几项，不能被翻译成别的说法。
	CriticalActions []string `json:"criticalActions,omitempty"`
	// 下面四项是**重建一次派发**所需的最小集合，与 dispatchDelegateTask 交给
	// kite_spawn_worker 的载荷一一对应。少任何一项，批准之后那次派发就会悄悄换一份意图。
	TaskKind           string   `json:"taskKind,omitempty"`
	ReadOnly           bool     `json:"readOnly,omitempty"`
	GitRef             string   `json:"gitRef,omitempty"`
	ExclusiveResources []string `json:"exclusiveResources,omitempty"`
	// Executor 是调用方为这件活声明的执行档案：谁来干、用什么模型、想多深。
	//
	// 🔴 它挂在这一列而不是另起三列：它同样是「调用方在派发之前说清的事」，同样要跨一次 relay
	// 重启活下来——公平队列稍后重建派发、managed 的每个节点派发时，都要从这里读回它。
	Executor *WorkOrderExecutor `json:"executor,omitempty"`
}

type WorkOrderExecutor struct {
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type WorkOrderResourcePlan struct {
	PreloadTools       []string `json:"preloadTools,omitempty"`
	TaskKind           string   `json:"taskKind,omitempty"`
	ReadOnly           bool     `json:"readOnly,omitempty"`
	RequestedGitRef    string   `json:"requestedGitRef,omitempty"`
	GitRef             string   `json:"gitRef,omitempty"`
	ExclusiveResources []string `json:"exclusiveResources,omitempty"`
	CanonicalWorkspace string   `json:"canonicalWorkspace,omitempty"`
	RepoFingerprint    string   `json:"repoFingerprint,omitempty"`
	// DispatchIdempotencyKey and DispatchIntentSHA256 make the acknowledgement of a
	// successful spawn replayable. They are written before claim acquisition and then
	// become immutable with the rest of the resource plan. A caller that loses the tool
	// response can retry the same intent and recover the original session instead of
	// creating a replacement or receiving a misleading "not queued" failure.
	DispatchIdempotencyKey string `json:"dispatchIdempotencyKey,omitempty"`
	DispatchIntentSHA256   string `json:"dispatchIntentSha256,omitempty"`
}

type WorkOrderReviewMark struct {
	Owner          string
	ProjectID      string
	WorkOrderID    string
	Attempt        uint32
	SessionID      string
	Reason         string
	IdempotencyKey string
	Now            time.Time
}

type WorkReport struct {
	Owner           string `json:"-"`
	ProjectID       string `json:"projectId"`
	WorkOrderID     string `json:"workOrderId"`
	Attempt         uint32 `json:"attempt"`
	SessionID       string `json:"sessionId"`
	Schema          string `json:"schema"`
	CompletionState string `json:"completionState"`
	// ReviewDecision 是这一步作为**评审者**给出的结论：accept / changes。
	// 不是评审节点就留空——空值不参与任何判定。
	ReviewDecision   string             `json:"reviewDecision,omitempty"`
	Summary          string             `json:"summary"`
	Result           json.RawMessage    `json:"result,omitempty"`
	Changes          []WorkReportChange `json:"changes"`
	EvidenceRefs     []string           `json:"evidenceRefs"`
	DecisionRequests []string           `json:"decisionRequests"`
	FollowUps        []string           `json:"followUps"`
	IdempotencyKey   string             `json:"idempotencyKey"`
	Revision         uint64             `json:"revision"`
	CreatedAt        time.Time          `json:"createdAt"`
	UpdatedAt        time.Time          `json:"updatedAt"`
	// SummaryFull 是**截断前的全文**，只在真的截过时非空。
	//
	// 界面与领队上下文照旧只放 Summary 那 8000 字；要全文的走 get_work_report
	//（领队与执行体都能调）、上游产出节的整份带入，或界面上的「展开全文」。
	// 2026-09-05 之前，切掉的那部分不落任何地方——独立复核据此把一次全对的清理判成 FAIL。
	SummaryFull string `json:"summaryFull,omitempty"`
	// SummaryTotalRunes 是**截断前**正文的字数；0 = 没截断。
	//
	// 🔴 「报告被截了」是一个事实，不是一段可以塞进正文的话。
	//
	// 上一版把它写成一句中文追加在 Summary 末尾——那句话是**写给领队**的
	//（让它知道自己读的不是全部），却原样出现在用户的时间线里，而且只有中文：
	// 英文界面的人看到的是一段看不懂的字（2026-08-28 生产实拍）。
	//
	// 分开之后：正文就是正文；领队那份说明由提示词在渲染时按这个数拼
	//（见 renderTruncatedReportNotice），界面按这个数用当前语言自己组一句话。
	SummaryTotalRunes uint32 `json:"summaryTotalRunes,omitempty"`
}

type WorkReportChange struct {
	Repo    string `json:"repo"`
	Ref     string `json:"ref"`
	Summary string `json:"summary"`
}

type WorkReportDecision struct {
	Owner                     string
	ProjectID                 string
	WorkOrderID               string
	OrchestratorSessionID     string
	Decision                  string
	Reason                    string
	IdempotencyKey            string
	ReportRevision            uint64
	ExpectedWorkOrderRevision uint64
	Now                       time.Time
}

type WorkbenchArgs struct {
	PageID            string `json:"pageId,omitempty"`
	Kind              string `json:"kind,omitempty"`
	OriginMachine     string `json:"originMachine,omitempty"`
	TargetMachine     string `json:"targetMachine,omitempty"`
	ControllerMachine string `json:"controllerMachine,omitempty"`
	Action            string `json:"action,omitempty"`
	Command           string `json:"command,omitempty"`
	Category          string `json:"category,omitempty"`
	Result            string `json:"result,omitempty"`
	Query             string `json:"query,omitempty"`
	Since             string `json:"since,omitempty"`
	Limit             int    `json:"limit,omitempty"`
	Offset            int    `json:"offset,omitempty"`
	Confirm           string `json:"confirmationToken,omitempty"`
}

type WorkerSignal struct {
	Owner          string
	ProjectID      string
	WorkOrderID    string
	Attempt        uint32
	SessionID      string
	Type           string
	Reason         string
	IdempotencyKey string
	Now            time.Time
}

type WritebackFact struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type WritebackObligation struct {
	Seq         uint64 `json:"seq"`
	ID          string `json:"id"`
	Owner       string `json:"-"`
	ProjectID   string `json:"projectId,omitempty"`
	WorkOrderID string `json:"workOrderId,omitempty"`

	EventID   string `json:"eventId"`
	EventType string `json:"eventType"`

	DocumentID string `json:"documentId"`

	ExpectedVersion uint64 `json:"expectedVersion"`

	Payload WritebackPayload `json:"payload"`

	State       string    `json:"state"`
	Attempt     uint32    `json:"attempt"`
	AvailableAt time.Time `json:"availableAt"`

	ReceiptVersion uint64 `json:"receiptVersion,omitempty"`
	LastError      string `json:"lastError,omitempty"`

	Revision  uint64    `json:"revision"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type WritebackPayload struct {
	Summary string               `json:"summary,omitempty"`
	Facts   []WritebackFact      `json:"facts"`
	Refs    []LifecycleActionRef `json:"refs"`
}
