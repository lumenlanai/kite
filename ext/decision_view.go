package ext

import (
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type DecisionViewPage struct {
	Review       *DecisionViewReview `json:"review,omitempty"`
	Availability string              `json:"availability,omitempty"`
	Port         int                 `json:"port"`
	Path         string              `json:"path,omitempty"`
	Title        string              `json:"title,omitempty"`
	Note         string              `json:"note,omitempty"`
	// ReviewFocus 是结构化评审重点；没有就不带，网页不画空段。
	ReviewFocus  *wire.ReviewFocus `json:"reviewFocus,omitempty"`
	MachineID    string            `json:"machineId"`
	MachineLabel string            `json:"machineLabel,omitempty"`
	Agent        string            `json:"agent,omitempty"`
	// Revision 是内容版本（每合并一次 +1；展示回执不动它）。
	Revision uint32 `json:"revision"`
}

type DecisionView struct {
	AcceptancePlan *AcceptancePlanConfirmation `json:"acceptancePlan,omitempty"`
	CreateConfirm  *CreationConfirmation       `json:"createConfirm,omitempty"`
	MediaQuote     any                         `json:"mediaQuote,omitempty"`
	MachineRemoval json.RawMessage             `json:"machineRemoval,omitempty"`
	MachineMerge   json.RawMessage             `json:"machineMerge,omitempty"`
	ExtraField     string                      `json:"-"`
	ExtraContext   json.RawMessage             `json:"-"`
	ProjectionJSON json.RawMessage             `json:"-"`
	OpsSwitch      json.RawMessage             `json:"opsSwitch,omitempty"`
	CustomAgent    json.RawMessage             `json:"customAgent,omitempty"`
	ServerAccess   json.RawMessage             `json:"serverAccess,omitempty"`
	AgentKey       any                         `json:"agentKey,omitempty"`
	Storage        *StorageCleanup             `json:"storageCleanup,omitempty"`
	DossierExpand  *DossierExpandAsk           `json:"dossierExpand,omitempty"`
	ID             string                      `json:"id"`
	// Kind 区分待决项，例如 ask（缺省）、view、criteria_change 与 dossier_expand。
	Kind string `json:"kind,omitempty"`
	// View 只在 kind=view 时有。
	View *DecisionViewPage `json:"view,omitempty"`
	// Criteria 只在 kind=criteria_change 时有：主持申请修改达成条件的改动清单（action_criteria_proposal_service.go）。
	Criteria *DecisionCriteriaChange `json:"criteria,omitempty"`
	// Release 只在 kind=release 时有：智能体请你确认的是哪次发布、确认发布还是退回（release_decisions.go）。
	Release any `json:"release,omitempty"`
	// Secret 只在 kind=secret 时有：智能体请你粘贴一个密钥（卡号即密钥请求号 sr_…；只有元数据，见 secret_decision.go）。
	Secret any `json:"secret,omitempty"`
	// SurfacedAt 只在 kind=view 时有：提醒首次真正出现在用户屏幕上的时刻（展示遥测，不是看过的证据）。
	SurfacedAt *time.Time `json:"surfacedAt,omitempty"`
	// ResolvedAt 只在 kind=view 且已撤回 / 已过期时有：这条请求不再等用户的时刻（「调试」页已结束一组显示处理时间用）。
	// 已打开的看 answeredAt；旧行没有记下撤回时间时不带，网页就不显示时间，而不是拿别的时间顶替。
	ResolvedAt   *time.Time     `json:"resolvedAt,omitempty"`
	Status       string         `json:"status"`
	Question     string         `json:"question"`
	Options      []string       `json:"options,omitempty"`
	Context      string         `json:"context,omitempty"`
	Brief        *DecisionBrief `json:"brief,omitempty"`
	SessionID    string         `json:"sessionId,omitempty"`
	TaskID       string         `json:"taskId,omitempty"` // 属于哪条行动（目前只有行动主持发问时记下），网页只数某条行动的「等你决定」
	MachineID    string         `json:"machineId,omitempty"`
	SessionTitle string         `json:"sessionTitle,omitempty"`
	Asker        DecisionAsker  `json:"asker"`
	Goal         string         `json:"goal,omitempty"`
	CreatedAt    time.Time      `json:"createdAt"`
	ExpiresAt    *time.Time     `json:"expiresAt,omitempty"`
	Answer       string         `json:"answer,omitempty"`
	// OptionCodes / AnswerCode 是 relay 自拟五类卡的选项码：网页按码出话、点选回码。
	// 只有这几类卡带，且与 Options 同长同序；不是这几类卡就不带，网页照原文显示。
	OptionCodes []string   `json:"optionCodes,omitempty"`
	AnswerCode  string     `json:"answerCode,omitempty"`
	AnsweredAt  *time.Time `json:"answeredAt,omitempty"`
	// AnsweredBy=user 表示是用户本人在云鸢里答的（智能体不能替用户答复，见 resolveSessionReview）。
	AnsweredBy string `json:"answeredBy,omitempty"`
	// DeliveryAttempts / Undeliverable：答复送回发问会话的账。Undeliverable=update_required 是对方电脑需更新（更新后自动补送）、
	// gave_up 是多次没送到已停止重试；网页与智能体按码说明，答复本身已经记下，随时可查。
	DeliveryAttempts int    `json:"deliveryAttempts,omitempty"`
	Undeliverable    string `json:"undeliverable,omitempty"`
	// WithdrawnBy 只在 withdrawn 时有：asker（发问方撤回）/ user（用户本人撤下）。
	WithdrawnBy string `json:"withdrawnBy,omitempty"`
	// Approval 只在这是一条「同意才执行」的决定时有（开成员 / 调高同时路数）：网页据此按语言出话，不靠服务端文案。
	Approval *DecisionApprovalView `json:"approval,omitempty"`
	// ActionAsk 只在 kind=action_ask 时有：老行动里在等你答复的提问（action_ask_decisions.go）。
	ActionAsk *DecisionActionAsk `json:"actionAsk,omitempty"`
	// Workflow 只在 kind=workflow 时有：受控工作流行动停下来等你的那一步（workflow_decisions.go）。
	Workflow *DecisionWorkflow `json:"workflow,omitempty"`
	// Access 只在 kind=access 时有：接入请求 / 跨机单条待授权（access_decision.go，只给本人网页）。
	Access       *DecisionAccess   `json:"access,omitempty"`
	MCPChange    json.RawMessage   `json:"mcpChange,omitempty"`
	OpsCall      *wire.OpsCallView `json:"opsCall,omitempty"`
	SkillChange  json.RawMessage   `json:"skillChange,omitempty"`
	MachineQuota json.RawMessage   `json:"machineQuota,omitempty"`
	// WebEntry=false：这张卡在「打开即已登录」的网页里办不了，要走普通登录页。能办的不带这个字段。
	WebEntry *bool `json:"webEntry,omitempty"`
	// AppAnswer 只给应用里的账号本人：有它表示这张卡能直接办，同意时带上其中的摘要。
	AppAnswer *DecisionAppAnswer `json:"appAnswer,omitempty"`
}

// DecisionAppAnswer 是卡上那份内容的摘要。
type DecisionAppAnswer struct {
	PreviewHash string `json:"previewHash"`
}

type DecisionBrief struct {
	Points []wire.ReviewPoint `json:"points"`
	Note   string             `json:"note,omitempty"`
}

type DecisionCriteriaText struct {
	Title     string `json:"title"`
	Detail    string `json:"detail,omitempty"`
	SortOrder *int   `json:"sortOrder,omitempty"`
}

type DecisionCriteriaItem struct {
	Op   string                `json:"op"`
	ID   string                `json:"id,omitempty"`
	From *DecisionCriteriaText `json:"from,omitempty"`
	To   *DecisionCriteriaText `json:"to,omitempty"`
}

type DecisionCriteriaChange struct {
	ActionID    string                 `json:"actionId"`
	Codename    string                 `json:"codename,omitempty"`
	CriteriaRev int64                  `json:"criteriaRev"`
	Reason      string                 `json:"reason"`
	Changes     []DecisionCriteriaItem `json:"changes"`
	// Outcome 只在 answered 时有：applied 已全部生效 / rejected 没同意 / stale 条件已被改过、没应用。
	Outcome string `json:"outcome,omitempty"`
}

type DecisionAccess struct {
	Sub string `json:"sub"`
	// SourceID 是原端点认的编号（接入请求号 / 待授权号）：卡上按钮据它调原端点。
	SourceID   string      `json:"sourceId"`
	CardStatus string      `json:"cardStatus"`
	Scope      string      `json:"scope,omitempty"`
	Origin     AccessParty `json:"origin"`
	Target     AccessParty `json:"target"`
	// Action 只在 sub=command 时有：exec / agent / file_put / file_read。
	Action string `json:"action,omitempty"`
	// Source 只在仍在等的 sub=command 卡上有：daemon / mcp。
	Source string `json:"source,omitempty"`
	// Text 是参与匹配的那段原文（不 trim、不截断、不清洗；展示层自己做可逆转义）。只在仍在等的卡上有。
	Text            *string      `json:"text,omitempty"`
	Asker           *AccessAsker `json:"asker,omitempty"`
	Agent           *AccessField `json:"agent,omitempty"`
	Workdir         *AccessField `json:"workdir,omitempty"`
	ResolvedWorkdir *AccessField `json:"resolvedWorkdir,omitempty"`
	Path            *AccessField `json:"path,omitempty"`
	// DefaultAgent 只在「智能体动作、这次请求没有指定智能体、仍在等」时有：目标电脑此刻的默认智能体，仅供参考
	// （value 为空 = 目标电脑目前没有设默认智能体，或读不到）。默认智能体改了会重推（refreshAccessDecisionsForMachine）。
	DefaultAgent *AccessDefaultAgent `json:"defaultAgent,omitempty"`
	// OnceSeconds：sub=command 是「允许一次」的一次性放行有效期；sub=attach 是临时授权的最长时长。
	OnceSeconds int `json:"onceSeconds,omitempty"`
	// Mode / Kind / Reason 只在 sub=attach 时有（Reason 是智能体自己写的理由，只在仍在等的卡上有）。
	Mode   string  `json:"mode,omitempty"`
	Kind   string  `json:"kind,omitempty"`
	Reason *string `json:"reason,omitempty"`
	// Enroll 只在 sub=enroll 时有：要接入的电脑、到期时刻与失败码。
	Enroll *AccessEnroll `json:"enroll,omitempty"`
	// Admin 只在 sub=admin 时有：机主确认并查看管理员操作。
	Admin *AccessAdmin `json:"admin,omitempty"`
}

type AccessAdmin struct {
	RunID          string                 `json:"runId"`
	State          wire.AdminRunStateName `json:"state"`
	Kind           string                 `json:"kind"`
	Template       string                 `json:"template,omitempty"`
	Summary        map[string]string      `json:"summary"`
	Command        string                 `json:"command"`
	Full           string                 `json:"full"`
	Lines          []string               `json:"lines,omitempty"`
	Purpose        *string                `json:"purpose,omitempty"`
	Initiator      AccessAsker            `json:"initiator"`
	InitiatorKind  string                 `json:"initiatorKind"`
	TimeoutSeconds int                    `json:"timeoutSeconds"`
	ExitCode       *int                   `json:"exitCode,omitempty"`
	Phase          string                 `json:"phase,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
	ExitConfirmed  *bool                  `json:"exitConfirmed,omitempty"`
	CancelledBy    string                 `json:"cancelledBy,omitempty"`
	OutcomeKnown   *bool                  `json:"outcomeKnown,omitempty"`
	Unreachable    bool                   `json:"unreachable,omitempty"`
	Opens          int                    `json:"opens"`
	Viewing        bool                   `json:"viewing,omitempty"`
}

type AccessEnroll struct {
	Hostname    string     `json:"hostname,omitempty"`
	OS          string     `json:"os,omitempty"`
	Platform    string     `json:"platform,omitempty"`
	NetworkAddr string     `json:"networkAddr,omitempty"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	Code        string     `json:"code,omitempty"`
}

type AccessParty struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type AccessField struct {
	Value    string `json:"value"`
	Recorded bool   `json:"recorded"`
}

type AccessAsker struct {
	Name        string `json:"name"`
	SelfClaimed bool   `json:"selfClaimed,omitempty"`
}

type AccessDefaultAgent struct {
	Value string `json:"value"`
}

type DecisionApprovalView struct {
	Kind          string                 `json:"kind"`
	Subject       string                 `json:"subject,omitempty"`
	Variant       string                 `json:"variant,omitempty"`
	Facts         []DecisionApprovalFact `json:"facts,omitempty"`
	ActionID      string                 `json:"actionId"`
	ActionTitle   string                 `json:"actionTitle,omitempty"`
	Machine       string                 `json:"machine,omitempty"`
	ContainerName string                 `json:"containerName,omitempty"`
	Agent         string                 `json:"agent,omitempty"`
	Goal          string                 `json:"goal,omitempty"`
	// Brief / Triggers 只有 bot_write 带：任务全文（保留换行）与什么时候跑。
	Brief    string                 `json:"brief,omitempty"`
	Triggers []wire.BotTrigger      `json:"triggers,omitempty"`
	Running  int                    `json:"running"`
	Max      int                    `json:"max"`
	To       int                    `json:"to,omitempty"`
	Mode     string                 `json:"mode,omitempty"`
	Outcome  *ActionApprovalOutcome `json:"outcome,omitempty"`
	// App names the installed application behind an app_action card.
	App          *DecisionApprovalApp `json:"app,omitempty"`
	Irreversible bool                 `json:"irreversible,omitempty"`
}

// DecisionApprovalApp says which application an app_action card came from.
type DecisionApprovalApp struct {
	Title      string `json:"title"`
	ThirdParty bool   `json:"thirdParty"`
}

type DecisionApprovalFact struct {
	Code   string            `json:"code"`
	Params map[string]string `json:"params,omitempty"`
	Tone   string            `json:"tone,omitempty"` // warn or empty
}

type DecisionActionAsk struct {
	ProjectID      string            `json:"projectId"`
	ProjectTitle   string            `json:"projectTitle,omitempty"`
	Seq            uint64            `json:"seq"`
	QuestionCode   string            `json:"questionCode,omitempty"`
	QuestionParams map[string]string `json:"questionParams,omitempty"`
	OptionCodes    []string          `json:"optionCodes,omitempty"`
	// AnswerKind=workspace：这一问要选一个目录来答，网页给目录选择器，不让人手填路径。
	AnswerKind string `json:"answerKind,omitempty"`
	// FromWorker：问的是执行这一步的智能体，不是领队。
	FromWorker bool `json:"fromWorker,omitempty"`
	// Superseded / Reason 只在已作废时有：网页据此说清「为什么不用再答了」。
	Superseded bool   `json:"superseded,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type DecisionWorkflow struct {
	RunID    string `json:"runId"`
	RunTitle string `json:"runTitle,omitempty"`
	// PendingKind / PendingCode：在等什么（approve_plan、ask_user、call_failed…）与更细的原因。
	PendingKind string `json:"pendingKind"`
	PendingCode string `json:"pendingCode,omitempty"`
	TaskSeq     int    `json:"taskSeq,omitempty"`
	TaskTitle   string `json:"taskTitle,omitempty"`
	// Actions 是这一次能给的回应，与 applyReply 的合法组合一一对应；NoteRequired 是其中必须带一句说明的。
	Actions      []string `json:"actions"`
	NoteRequired []string `json:"noteRequired,omitempty"`
	// PlanTitle / PlanSteps 只在批计划时有：卡上列出各步标题（只读），完整计划仍在行动页上看。
	PlanTitle string   `json:"planTitle,omitempty"`
	PlanSteps []string `json:"planSteps,omitempty"`
}

type ReviewAttempt struct {
	Round     int       `json:"round"`
	State     string    `json:"state"`
	Code      string    `json:"code,omitempty"`
	Planned   int       `json:"planned"`
	Done      int       `json:"done"`
	StartedAt time.Time `json:"startedAt"`
}

type DecisionViewReview struct {
	ImagesPurged  bool           `json:"imagesPurged,omitempty"`
	State         string         `json:"state"`
	Round         int            `json:"round"`
	ItemCount     int            `json:"itemCount"`
	Planned       int            `json:"planned"`
	Attempt       *ReviewAttempt `json:"attempt,omitempty"`
	ShotCount     int            `json:"shotCount"`
	ThumbIDs      []string       `json:"thumbIds,omitempty"`
	Stale         string         `json:"stale,omitempty"`
	Reviewing     bool           `json:"reviewing,omitempty"`
	UpdateOffered bool           `json:"updateOffered,omitempty"`
	CapturedAt    *time.Time     `json:"capturedAt,omitempty"`
	SubmittedAt   *time.Time     `json:"submittedAt,omitempty"`
	Verdict       string         `json:"verdict,omitempty"`
}

// A provider's context occupies the first field of its decision variant. The
// built-in variant fields preceding it are mutually exclusive and omitted.
func (v DecisionView) MarshalJSON() ([]byte, error) {
	if v.ProjectionJSON != nil {
		return v.ProjectionJSON, nil
	}
	type fields DecisionView
	base, err := json.Marshal(fields(v))
	if err != nil || v.ExtraField == "" {
		return base, err
	}
	context, err := json.Marshal(map[string]json.RawMessage{v.ExtraField: v.ExtraContext})
	if err != nil {
		return nil, err
	}
	context[len(context)-1] = ','
	return append(context, base[1:]...), nil
}
