package relay

import (
	"errors"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 受控工作流行动（设计 D1–D11）。
//
// 🔴 与旧行动（ActionProject + harness）是两套东西：旧的是「领队在循环里临场决策」，
// 这里是「控制流写死在 relay、模型只在固定位置交产物」。两者不共享表、不共享状态机，
// 旧的只服务存量行动与项目管理应用 managed 委托（D1）。

var (
	errWorkflowNotFound = errors.New("workflow not found")
	errWorkflowConflict = errors.New("workflow revision conflict")
)

// ── 行动模板 ─────────────────────────────────────────────────────────────

// PR 方式。
const (
	WorkflowPRPerTask = "per_task"
	WorkflowPRSingle  = "single"
	WorkflowPRNone    = "none"
)

// WorkflowRole 是模板里的一个角色：哪家智能体、什么模型、什么思考强度。不绑机器（D2）。
type WorkflowRole struct {
	Tier   string `json:"tier,omitempty"`
	Agent  string `json:"agent"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type WorkflowRoles struct {
	// Lead 出计划、做检查点裁决；QAByLead 时兼终检。
	Lead WorkflowRole `json:"lead"`
	// Implementer 执行代码类任务。
	Implementer WorkflowRole `json:"implementer"`
	// UI 执行界面交互类任务；智能体为空 = 与 Implementer 相同。
	UI WorkflowRole `json:"ui"`
	// QA 做终检；QAByLead 为真时忽略它。
	QA       WorkflowRole `json:"qa"`
	QAByLead bool         `json:"qaByLead"`
}

// WorkflowRoleEfforts 是起行动时对各角色思考深度的单次调整。
// 字段缺省 = 沿用模板；给了空串 = 本次用智能体默认；非空 = 本次用这一档（须在该角色智能体自报的清单里）。
type WorkflowRoleEfforts struct {
	Lead        *string `json:"lead,omitempty"`
	Implementer *string `json:"implementer,omitempty"`
	UI          *string `json:"ui,omitempty"`
	QA          *string `json:"qa,omitempty"`
}

// WorkflowRoleTiers 是本次启动对各角色的档位选择（key 或名称）；不改模板。
type WorkflowRoleTiers struct {
	Lead        *string `json:"lead,omitempty"`
	Implementer *string `json:"implementer,omitempty"`
	UI          *string `json:"ui,omitempty"`
	QA          *string `json:"qa,omitempty"`
}

// WorkflowEffectiveRole 是一个角色的生效配置。SameAs 非空表示这个角色没有单独配置、实际由谁兼任（ui→implementer，qa→lead）。
type WorkflowEffectiveRole struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
	SameAs string `json:"sameAs,omitempty"`
}

type WorkflowEffectiveRoles struct {
	Lead        WorkflowEffectiveRole `json:"lead"`
	Implementer WorkflowEffectiveRole `json:"implementer"`
	UI          WorkflowEffectiveRole `json:"ui"`
	QA          WorkflowEffectiveRole `json:"qa"`
}

// effectiveRoles 回显这场行动快照里每个角色实际用的智能体、模型与深度（与引擎取角色的规则同一份）。
func (r WorkflowRoles) effectiveRoles() WorkflowEffectiveRoles {
	view := func(role WorkflowRole, sameAs string) WorkflowEffectiveRole {
		return WorkflowEffectiveRole{Agent: role.Agent, Model: role.Model, Effort: role.Effort, SameAs: sameAs}
	}
	out := WorkflowEffectiveRoles{Lead: view(r.Lead, ""), Implementer: view(r.Implementer, "")}
	if r.UI.Agent != "" {
		out.UI = view(r.UI, "")
	} else {
		out.UI = view(r.Implementer, "implementer")
	}
	if r.QAByLead || r.QA.Agent == "" {
		out.QA = view(r.Lead, "lead")
	} else {
		out.QA = view(r.QA, "")
	}
	return out
}

type WorkflowPolicy struct {
	// PlanApproval：计划出来后先给人过目，批准了才开始执行。
	PlanApproval bool `json:"planApproval"`
	// MaxTaskAttempts：单个任务最多尝试几次（含第一次）。用尽进强制检查点（D7）。
	MaxTaskAttempts int `json:"maxTaskAttempts"`
	// PRMode：per_task / single / none（D8）。
	PRMode string `json:"prMode"`
	// TaskTimeoutMinutes：执行体跑一个任务的时限。
	TaskTimeoutMinutes int `json:"taskTimeoutMinutes"`
	// VerifyCommandMinutes：单条验收命令的时限。
	VerifyCommandMinutes int `json:"verifyCommandMinutes"`
	// CheckpointEvery：每做完几个任务强制一次检查点；0 = 只按计划里标的与两处强制点（D6）。
	CheckpointEvery int `json:"checkpointEvery"`
}

// WorkflowGuides 是模板的方法论：四段提示词，分别给四个时刻。
type WorkflowGuides struct {
	Planning     string `json:"planning"`
	Implementing string `json:"implementing"`
	Checkpoint   string `json:"checkpoint"`
	QA           string `json:"qa"`
}

type ActionTemplate struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Builtin：内置模板。它的 Guides 只读（取产品自带的那一份），Roles / Policy 按账号可改。
	Builtin   bool           `json:"builtin"`
	BasedOn   string         `json:"basedOn,omitempty"`
	Roles     WorkflowRoles  `json:"roles"`
	Policy    WorkflowPolicy `json:"policy"`
	Guides    WorkflowGuides `json:"guides"`
	Revision  uint64         `json:"revision"`
	UpdatedAt time.Time      `json:"updatedAt,omitempty"`
}

// ── 行动 ─────────────────────────────────────────────────────────────────

// 行动状态（D 状态机）。
const (
	WorkflowStatusPreparing        = "preparing"
	WorkflowStatusPlanning         = "planning"
	WorkflowStatusAwaitingApproval = "awaiting_approval"
	WorkflowStatusExecuting        = "executing"
	WorkflowStatusCheckpoint       = "checkpoint"
	WorkflowStatusQA               = "qa"
	WorkflowStatusFinalizing       = "finalizing"
	WorkflowStatusWaitingUser      = "waiting_user"
	WorkflowStatusCompleted        = "completed"
	WorkflowStatusFailed           = "failed"
	WorkflowStatusCancelled        = "cancelled"
)

func workflowStatusTerminal(status string) bool {
	return status == WorkflowStatusCompleted || status == WorkflowStatusFailed || status == WorkflowStatusCancelled
}

// workflowStatusWaiting：停在这里等人，引擎不推进。
func workflowStatusWaiting(status string) bool {
	return status == WorkflowStatusAwaitingApproval || status == WorkflowStatusWaitingUser
}

// 任务类型与状态。
const (
	WorkflowTaskKindCode = "code"
	WorkflowTaskKindUI   = "ui"

	WorkflowTaskPending    = "pending"
	WorkflowTaskRunning    = "running"
	WorkflowTaskVerifying  = "verifying"
	WorkflowTaskCommitting = "committing"
	WorkflowTaskPublishing = "publishing"
	WorkflowTaskDone       = "done"
	WorkflowTaskFailed     = "failed"
	WorkflowTaskSuperseded = "superseded"
)

// 执行体自报的完成状态（superpowers subagent-driven-development 的四态）。
const (
	WorkflowReportDone             = "DONE"
	WorkflowReportDoneWithConcerns = "DONE_WITH_CONCERNS"
	WorkflowReportBlocked          = "BLOCKED"
	WorkflowReportNeedsContext     = "NEEDS_CONTEXT"
)

// 检查点裁决（D6）。
const (
	WorkflowDecisionContinue = "continue"
	WorkflowDecisionRevise   = "revise"
	WorkflowDecisionRedo     = "redo"
	WorkflowDecisionAskUser  = "ask_user"
	WorkflowDecisionAbort    = "abort"
)

// 等人的原因码（界面按码说人话）。
const (
	WorkflowWaitApprovePlan        = "approve_plan"
	WorkflowWaitAskUser            = "ask_user"
	WorkflowWaitAttemptsExhausted  = "attempts_exhausted"
	WorkflowWaitPlanInvalid        = "plan_invalid"
	WorkflowWaitQAExhausted        = "qa_exhausted"
	WorkflowWaitCallFailed         = "call_failed"
	WorkflowWaitMachineUnavailable = "machine_unavailable"
	WorkflowWaitWorkdirFailed      = "workdir_failed"
	WorkflowWaitResumeExhausted    = "resume_exhausted"
	// WorkflowWaitPlanBlocked：领队调研后判定按目标做不下去（前提不成立），交回的是一个问题而不是任务。
	WorkflowWaitPlanBlocked = "plan_blocked"
	// WorkflowWaitStalled：推进时撞上了没预料到的错误。停下来让人看见、点继续重试，
	// 而不是记一行日志就退出、把行动留在「执行中」没人知道。
	WorkflowWaitStalled = "stalled"

	// WorkflowCheckpointVerifyUnrunnable：验收命令本身跑不起来（126/127），直接交领队重写任务。
	WorkflowCheckpointVerifyUnrunnable = "verify_unrunnable"
	// WorkflowCheckpointExecutorBlocked：执行者交回 BLOCKED / NEEDS_CONTEXT，说明它缺什么。
	// 原样重试没有任何新信息，交领队补上下文。
	WorkflowCheckpointExecutorBlocked = "executor_blocked"
)

// 失败 / 取消的原因码。
const (
	WorkflowFailAbortedByLead = "aborted_by_lead"
	WorkflowFailAbortedByUser = "aborted_by_user"
	WorkflowFailPrepare       = "prepare_failed"
)

// 上界（D7 / D10）。

// WorkflowTaskReport 是执行体交回的结构化报告。
type WorkflowTaskReport struct {
	Status   string `json:"status"`
	Summary  string `json:"summary"`
	Concerns string `json:"concerns,omitempty"`
	Body     string `json:"body,omitempty"`
}

// WorkflowVerify 是 daemon 跑验收命令的结果（D5：以它为准）。
type WorkflowVerify struct {
	Passed  bool                      `json:"passed"`
	Results []wire.ActionVerifyResult `json:"results,omitempty"`
	At      time.Time                 `json:"at"`
}

type WorkflowTask struct {
	Seq             int      `json:"seq"`
	Title           string   `json:"title"`
	Kind            string   `json:"kind"`
	Files           []string `json:"files,omitempty"`
	Body            string   `json:"body"`
	Verify          []string `json:"verify"`
	CheckpointAfter bool     `json:"checkpointAfter,omitempty"`
	// PlanRevision：这个任务来自哪一版计划。修订只替换未开始的任务（D6）。
	PlanRevision int    `json:"planRevision"`
	Status       string `json:"status"`
	// Attempts：真正算数的尝试次数。被 relay 重启打断的那次不算（D10）。
	Attempts int `json:"attempts"`
	// Redone：领队已经对它用过一次 redo（每任务至多一次）。
	Redone bool `json:"redone,omitempty"`
	// Feedback 是下一次尝试要带上的话：上一次验收哪里没过、领队的批注。
	Feedback   string              `json:"feedback,omitempty"`
	Report     *WorkflowTaskReport `json:"report,omitempty"`
	LastVerify *WorkflowVerify     `json:"lastVerify,omitempty"`
	Agent      string              `json:"agent,omitempty"`
	Model      string              `json:"model,omitempty"`
	Commit     string              `json:"commit,omitempty"`
	NoChanges  bool                `json:"noChanges,omitempty"`
	PRURL      string              `json:"prUrl,omitempty"`
	PRNote     string              `json:"prNote,omitempty"`
	StartedAt  *time.Time          `json:"startedAt,omitempty"`
	FinishedAt *time.Time          `json:"finishedAt,omitempty"`
}

// WorkflowPlan 是领队交回、relay 校验过的一版计划（D4）。
type WorkflowPlan struct {
	Revision          int            `json:"revision"`
	Origin            string         `json:"origin"` // initial / checkpoint / qa / user
	Title             string         `json:"title"`
	Goal              string         `json:"goal"`
	Architecture      string         `json:"architecture"`
	GlobalConstraints []string       `json:"globalConstraints"`
	ReviewFocus       []string       `json:"reviewFocus"`
	Tasks             []WorkflowTask `json:"tasks"`
	Notes             string         `json:"notes,omitempty"`
	CreatedAt         time.Time      `json:"createdAt"`
}

// WorkflowPending 是「现在在等人做什么」。
type WorkflowPending struct {
	// ID 是这一次等待的不透明标识：答复原样带回 pendingId，对不上就是过期的答复，不执行。
	ID   string `json:"id,omitempty"`
	Kind string `json:"kind"`
	// Code 是更细的原因码（比如调用失败的具体原因）。
	Code string `json:"code,omitempty"`
	// Question 是领队问用户的那句话（ask_user）。它来自模型，界面原样展示、标明来源。
	Question string    `json:"question,omitempty"`
	TaskSeq  int       `json:"taskSeq,omitempty"`
	Since    time.Time `json:"since"`
}

// WorkflowCheckpointDue 是「下一步要先过一次检查点」。落库，续跑时照做。
type WorkflowCheckpointDue struct {
	AfterTask int    `json:"afterTask"`
	Reason    string `json:"reason"` // planned / first_task / attempts_exhausted / interval / user_reply
	// UserNote 是用户回应「等人」时给的话，带进这一轮检查点。
	UserNote string `json:"userNote,omitempty"`
}

type WorkflowQA struct {
	Verdict  string    `json:"verdict"` // pass / fail
	Summary  string    `json:"summary"`
	Findings []string  `json:"findings,omitempty"`
	At       time.Time `json:"at"`
}

type WorkflowRun struct {
	ID       string         `json:"id"`
	Owner    string         `json:"-"`
	Title    string         `json:"title"`
	Goal     string         `json:"goal"`
	Status   string         `json:"status"`
	Template ActionTemplate `json:"template"`

	MachineID string `json:"machineId"`
	Repo      string `json:"repo"`

	Worktree          string `json:"worktree,omitempty"`
	ActionDir         string `json:"actionDir,omitempty"`
	BaseBranch        string `json:"baseBranch,omitempty"`
	BaseCommit        string `json:"baseCommit,omitempty"`
	IntegrationBranch string `json:"integrationBranch,omitempty"`
	HasOrigin         bool   `json:"hasOrigin,omitempty"`

	PlanRevision int            `json:"planRevision"`
	Plan         *WorkflowPlan  `json:"plan,omitempty"`
	Tasks        []WorkflowTask `json:"tasks"`

	CheckpointDue *WorkflowCheckpointDue `json:"checkpointDue,omitempty"`
	Pending       *WorkflowPending       `json:"pending,omitempty"`
	// ResumeStatus 是进入 waiting_user 之前的状态：用户说「继续」时回到它。
	ResumeStatus string      `json:"resumeStatus,omitempty"`
	QA           *WorkflowQA `json:"qa,omitempty"`
	QAFixRounds  int         `json:"qaFixRounds,omitempty"`
	// UserNote 是用户在批计划 / 回应时留下的话，下一次领队调用会带上它。
	UserNote string `json:"userNote,omitempty"`
	// RoleEfforts 是起这场行动时给的单次思考深度调整。只进本次 Template 快照，
	// 绝不写回共享模板；这里留一份原样请求，便于回看「哪几个角色是这次单独调过的」。
	RoleEfforts *WorkflowRoleEfforts `json:"roleEfforts,omitempty"`

	FinalPRURL string `json:"finalPrUrl,omitempty"`
	FinalNote  string `json:"finalNote,omitempty"`
	ErrorCode  string `json:"errorCode,omitempty"`
	// Resumes：被 relay 重启打断后续跑的次数（D10 独立上界）。
	Resumes int `json:"resumes,omitempty"`

	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	// Version 是 CAS 版本：每次写入 +1，写入时必须带上读到的那个。
	Version uint64 `json:"version"`
}

// taskIndex 返回序号为 seq 的任务下标；没有返回 -1。
func (r *WorkflowRun) taskIndex(seq int) int {
	for i := range r.Tasks {
		if r.Tasks[i].Seq == seq {
			return i
		}
	}
	return -1
}

func (r *WorkflowRun) doneTasks() int {
	n := 0
	for _, task := range r.Tasks {
		if task.Status == WorkflowTaskDone {
			n++
		}
	}
	return n
}

// WorkflowRunSummary 是列表里的一行。
type WorkflowRunSummary struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Status       string     `json:"status"`
	MachineID    string     `json:"machineId"`
	TemplateName string     `json:"templateName"`
	TasksDone    int        `json:"tasksDone"`
	TasksTotal   int        `json:"tasksTotal"`
	PendingKind  string     `json:"pendingKind,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
}

func (r WorkflowRun) summary() WorkflowRunSummary {
	total := 0
	for _, task := range r.Tasks {
		if task.Status != WorkflowTaskSuperseded {
			total++
		}
	}
	out := WorkflowRunSummary{
		ID: r.ID, Title: r.Title, Status: r.Status, MachineID: r.MachineID,
		TemplateName: r.Template.Name, TasksDone: r.doneTasks(), TasksTotal: total,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, FinishedAt: r.FinishedAt,
	}
	if r.Pending != nil {
		out.PendingKind = r.Pending.Kind
	}
	return out
}

// WorkflowEvent 是时间线上的一条。Data 只放码与标识，不放文案（relay 只回码）。
type WorkflowEvent struct {
	Seq  int64             `json:"seq"`
	At   time.Time         `json:"at"`
	Kind string            `json:"kind"`
	Data map[string]string `json:"data,omitempty"`
}

// 时间线事件种类。
const (
	WorkflowEventCreated         = "created"
	WorkflowEventPrepared        = "prepared"
	WorkflowEventPlanReady       = "plan_ready"
	WorkflowEventPlanRejected    = "plan_shape_rejected"
	WorkflowEventPlanBlocked     = "plan_blocked"
	WorkflowEventStalled         = "stalled"
	WorkflowEventPlanApproved    = "plan_approved"
	WorkflowEventPlanRevised     = "plan_revised"
	WorkflowEventTaskStarted     = "task_started"
	WorkflowEventTaskReported    = "task_reported"
	WorkflowEventTaskVerified    = "task_verified"
	WorkflowEventTaskDone        = "task_done"
	WorkflowEventTaskRetry       = "task_retry"
	WorkflowEventCheckpoint      = "checkpoint"
	WorkflowEventQA              = "qa"
	WorkflowEventFinalized       = "finalized"
	WorkflowEventWaiting         = "waiting"
	WorkflowEventUserReplied     = "user_replied"
	WorkflowEventResumed         = "resumed"
	WorkflowEventCompleted       = "completed"
	WorkflowEventFailed          = "failed"
	WorkflowEventCancelled       = "cancelled"
	WorkflowEventCleanupFailed   = "cleanup_failed"
	WorkflowEventUnappliedOption = "unapplied_option"
)
