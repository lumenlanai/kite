package wire

import "time"

const (
	CapBotsV1   = "bots.v1"    // relay → web / daemon 的 ack：本 relay 有自动化
	CapBotRunV1 = "bot.run.v1" // daemon → relay 的 hello：认得 ToolProfile=bot、PermissionMode=automation、Purpose=automation 的代答、回报 CostUSD 与 AgentCaps.Automation
)

// 本机权限档（BotView.Files / BotRunView.Files / AgentAutomationCap.Files）。空 = 只看不改。
const (
	BotFilesReadOnly = "readOnly"
	BotFilesWrite    = "write" // 能改文件、运行命令，过程中不再询问
)

// 通知三档（BotDelivery.NotifyWhen）。空 = 旧任务，按 Notify 的原有行为。
const (
	BotNotifyAlways = "always"
	BotNotifyIssues = "issues" // 智能体末行写 ALL_OK 表示一切正常，不发通知
	BotNotifyNever  = "never"  // 只不通知结果；没跑成、错过、暂停总是通知
)

// PermissionModeAutomationWrite 是「能改文件、运行命令」的自动化下发给电脑的权限档；旧电脑端会拒绝。
const PermissionModeAutomationWrite PermissionMode = "automationWrite"

// 某家智能体不能选某一档的原因（AgentAutomationWriteCap），文案由界面按码查。
const (
	BotAgentNoReadOnly        = "no_read_only"        // 没有可靠的只看方式
	BotAgentNoUnattendedWrite = "no_unattended_write" // 没有核实过的一次性放行方式
)

type BotTrigger struct {
	Kind         string `json:"kind"`                   // daily | weekly | interval | once | event
	Time         string `json:"time,omitempty"`         // "08:30"，账号时区；daily / weekly
	Weekdays     []int  `json:"weekdays,omitempty"`     // 1..7 = 周一..周日；weekly
	EveryMinutes int    `json:"everyMinutes,omitempty"` // interval：60..1440，按整点对齐
	At           string `json:"at,omitempty"`           // once："2026-12-20T09:00"，账号时区
	Event        string `json:"event,omitempty"`        // group_mention / session_waiting / session_ended / review_requested / ci_failed / session_stalled
	GroupID      string `json:"groupId,omitempty"`      // event=group_mention 必填
	TaskID       string `json:"taskId,omitempty"`       // 其余事件可选：只看这一场会话；空 = 任一
}

type BotDelivery struct {
	GroupID string `json:"groupId,omitempty"` // 交到群聊；自动化须是该群成员（建 / 改时自动加入）
	Decide  bool   `json:"decide"`            // 交到「等你决定」（结果卡，只有「知道了」一个选项）
	Notify  bool   `json:"notify"`            // 发一条通知
	// NotifyWhen：always | issues | never。给了它时服务端按它决定 Notify；更新时缺省即保留。
	NotifyWhen string `json:"notifyWhen,omitempty"`
}

type BotLimits struct {
	RunUSDMicros   int64 `json:"runUsdMicros"`   // 每次花费上限；只对报花费的智能体有效；0 = 不限
	MonthUSDMicros int64 `json:"monthUsdMicros"` // 每月花费上限；0 = 不限
	RunMinutes     int   `json:"runMinutes"`     // 每次最长；5..60，默认 30；所有智能体都生效
	MonthRuns      int   `json:"monthRuns"`      // 每月最多次数；0 = 不限；不报花费的智能体必填（默认 60）
}

type BotView struct {
	BotID           string              `json:"botId"`
	Name            string              `json:"name"`
	Brief           string              `json:"brief"`
	Triggers        []BotTrigger        `json:"triggers"` // 1..4 条
	MachineID       string              `json:"machineId"`
	Agent           string              `json:"agent"` // 那台电脑上报、带 Automation 能力的家
	Model           string              `json:"model,omitempty"`
	Effort          string              `json:"effort,omitempty"` // 只对 Automation.Effort=true 的家生效，否则记 unapplied
	Workdir         string              `json:"workdir"`
	Offline         string              `json:"offline"`         // skip | catch_up
	Files           string              `json:"files,omitempty"` // readOnly | write；更新时缺省即保留
	Services        []string            `json:"services"`        // 允许用的 MCP 服务 ID；云鸢自身恒可用、不列
	Deliver         BotDelivery         `json:"deliver"`
	Limits          BotLimits           `json:"limits"`
	State           string              `json:"state"`               // enabled | paused | paused_limit
	PauseKind       string              `json:"pauseKind,omitempty"` // month | run（state=paused_limit 时）
	ResumeAt        *time.Time          `json:"resumeAt,omitempty"`
	NextAt          *time.Time          `json:"nextAt,omitempty"` // 只算定时；纯事件自动化为空
	Running         bool                `json:"running"`
	LastRun         *BotRunBrief        `json:"lastRun,omitempty"`
	MonthUSDMicros  int64               `json:"monthUsdMicros"`
	MonthRuns       int                 `json:"monthRuns"`
	CostReported    bool                `json:"costReported"`       // = 那台电脑上报的 Automation.Cost（只 claude-code 为 true）
	AgentCap        *AgentAutomationCap `json:"agentCap,omitempty"` // 转述那台电脑上报的能力，界面能力行据它写；电脑不在线时用最后一次上报
	WaitingConfirms int                 `json:"waitingConfirms"`
	MachineOnline   bool                `json:"machineOnline"`
	Rev             uint64              `json:"rev"`
	CreatedAt       time.Time           `json:"createdAt"`
	UpdatedAt       time.Time           `json:"updatedAt"`
}

type BotRunBrief struct {
	RunID string    `json:"runId"`
	State string    `json:"state"`
	At    time.Time `json:"at"`
}

type BotRunView struct {
	RunID             string               `json:"runId"`
	BotID             string               `json:"botId"`
	Source            string               `json:"source"`              // schedule | event | try | catch_up
	Event             string               `json:"event,omitempty"`     // source=event 时的事件名
	SourceRef         string               `json:"sourceRef,omitempty"` // 群 ID:序号 / 会话 ID / 被补的那次 runId
	SlotAt            *time.Time           `json:"slotAt,omitempty"`    // 计划时刻（定时 / 补跑）
	State             string               `json:"state"`               // queued | running | delivering | done | failed | retrying | missed | skipped
	Reason            string               `json:"reason,omitempty"`    // 稳定码；文案前端查表
	Attempt           int                  `json:"attempt"`
	MaxAttempts       int                  `json:"maxAttempts"`
	RetryAt           *time.Time           `json:"retryAt,omitempty"`
	LateMs            int64                `json:"lateMs,omitempty"`
	MissedCount       int                  `json:"missedCount,omitempty"`
	CreatedAt         time.Time            `json:"createdAt"`
	StartedAt         *time.Time           `json:"startedAt,omitempty"`
	FinishedAt        *time.Time           `json:"finishedAt,omitempty"`
	DurationMs        int64                `json:"durationMs,omitempty"`
	CostUSDMicros     *int64               `json:"costUsdMicros,omitempty"` // nil = 这家不报花费
	Summary           string               `json:"summary,omitempty"`       // ≤ 600 字
	SummaryText       string               `json:"summaryText,omitempty"`   // Summary 去掉 Markdown 标记后的纯文字，读取时现算、不存库
	ResultRef         string               `json:"resultRef,omitempty"`     // 长结果文件：群文件路径或 /v1/bots/:id/runs/:rid/result
	Delivered         []BotDeliveryReceipt `json:"delivered,omitempty"`
	Unapplied         []string             `json:"unapplied,omitempty"`         // 稳定码：model | effort | services（maxBudget 只记不显示：花费上限一律在运行结束后核对）
	Files             string               `json:"files,omitempty"`             // 这一次用的权限档：readOnly | write；空 = 没记
	Carrier           string               `json:"carrier"`                     // oneshot | acp
	SessionID         string               `json:"sessionId,omitempty"`         // carrier=acp：这次运行的会话（只读打开）
	Blocked           []string             `json:"blocked,omitempty"`           // 被当场拦下的事：ACP 代答拒掉的、写类撞上 ops_pending_limit / mcp_attended_required 的；每行 ≤ 120 字，最多 20 行
	MergedCount       int                  `json:"mergedCount,omitempty"`       // 窗口去重 / 连续跳过合进这一行的次数
	Quiet             bool                 `json:"quiet,omitempty"`             // 回复 NO_REPLY：没有要报告的，没投递
	FollowUpSessionID string               `json:"followUpSessionId,omitempty"` // 接着问开出的普通会话
	Confirms          []BotConfirmBrief    `json:"confirms,omitempty"`          // 现查运维调用：session_id = 'bot:'+runId
}

type BotDeliveryReceipt struct {
	Target string `json:"target"`          // group | decide | notify
	Ref    string `json:"ref,omitempty"`   // 群消息序号 / 卡 ID / 通知 ID
	Error  string `json:"error,omitempty"` // 稳定码；空 = 已送达
}

type BotConfirmBrief struct {
	ConfirmID string `json:"confirmId"` // 运维确认卡号 mx_…
	Risk      string `json:"risk"`      // write | cost | delete
	Summary   string `json:"summary"`
	State     string `json:"state"` // pending | done | failed | rejected | expired（由运维调用状态映射）
}

// daemon 上报：AgentCaps.Automation（wire/events.go:507 AgentCaps 新字段），由 daemon automationCapsFor 算出，relay / 网页只转述
type AgentAutomationCap struct {
	Carrier string `json:"carrier"` // oneshot | acp
	Files   string `json:"files"`   // readOnly（AgentCaps.Automation）| write（AgentAutomationWriteCap.Cap）
	Tools   bool   `json:"tools"`   // 挂得上云鸢 MCP 与勾选的服务
	Cost    bool   `json:"cost"`    // 报花费
	Model   bool   `json:"model"`
	Effort  bool   `json:"effort"`
	Resume  bool   `json:"resume"` // 接着问能接回这次的会话（carrier=acp 且 acpProfile.resume≠0）
}

// AgentAutomationWriteCap 与 AgentCaps.Automation 并列：这家能不能当「能改文件」的自动化用。
// 旧电脑端整项不报，界面据此提示先更新。
type AgentAutomationWriteCap struct {
	Cap            *AgentAutomationCap `json:"cap,omitempty"`            // 能选时给出，Files=write
	Reason         string              `json:"reason,omitempty"`         // Cap 为空时：不能选「可以改」的原因码
	ReadOnlyReason string              `json:"readOnlyReason,omitempty"` // Automation 为空时：不能选「只看不改」的原因码
}

// relay → web 推送：沿用 group.event 的做法，一个帧类型
const TypeBotEvent = "bot.event"

type BotEvent struct {
	Kind  string      `json:"kind"` // bot.changed | run.changed | bot.deleted
	BotID string      `json:"botId"`
	Bot   *BotView    `json:"bot,omitempty"`
	Run   *BotRunView `json:"run,omitempty"`
}
