package wire

// 「回看」的返回结构：网页接口与 MCP 工具共用同一份，界面与智能体看到的是同一状态。
// 网页按码查文案；这里只放事实与码。
//
// TS 侧镜像见 apps/kite-web/src/wire/events.ts。
type HistoryContinue struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"` // not_main / not_found / machine_offline / checked_by_flag / check_timeout / resuming / no_record / unsupported / workspace_missing / native_missing
}

// 「继续」不可用的原因码（HistoryContinue.Reason）。
const (
	ContinueReasonNotMain          = "not_main"
	ContinueReasonNotFound         = "not_found"
	ContinueReasonMachineOffline   = "machine_offline"
	ContinueReasonCheckedByFlag    = "checked_by_flag"
	ContinueReasonCheckTimeout     = "check_timeout"
	ContinueReasonResuming         = "resuming"
	ContinueReasonSessionActive    = "session_not_ended"
	ContinueReasonNoRecord         = "no_record"
	ContinueReasonUnsupported      = "unsupported"
	ContinueReasonWorkspaceMissing = "workspace_missing"
	ContinueReasonNativeMissing    = "native_missing"
)

// HistorySearchHit 是这一条命中在哪：标题 / 结局 / 对话正文，以及命中处前后各 40 字的片段（已脱敏）。
type HistorySearchHit struct {
	Field   string `json:"field"` // title / outcome / content
	Snippet string `json:"snippet,omitempty"`
}

// HistorySearchItem 是检索结果的一行。旧归档没有会话时 TaskID 为空，网页落到只读记录视图。
type HistorySearchItem struct {
	TaskID    string           `json:"taskId,omitempty"`
	SessionID string           `json:"sessionId,omitempty"`
	ArchiveID string           `json:"archiveId,omitempty"`
	Title     string           `json:"title"`
	Outcome   string           `json:"outcome,omitempty"`
	EndedAt   int64            `json:"endedAt,omitempty"`
	HistoryAt int64            `json:"historyAt,omitempty"`
	Hit       HistorySearchHit `json:"hit"`
}

type HistorySearchPage struct {
	Items []HistorySearchItem `json:"items"`
	Next  string              `json:"next,omitempty"`
}

// HistoryConversation 是历史会话里的一个对话。Record 是这个对话的记录状态：
// ready / pending / failed / none。
type HistoryConversation struct {
	SessionID string `json:"sessionId"`
	Role      string `json:"role,omitempty"` // main / host / member
	MachineID string `json:"machineId,omitempty"`
	Agent     string `json:"agent,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
	EndedAt   int64  `json:"endedAt,omitempty"`
	Record    string `json:"record"`
}

// HistorySessionItem 是历史分组里的一条会话（顺序与左栏一致：history_at 倒序）。
type HistorySessionItem struct {
	ActionID      string                `json:"actionId,omitempty"`
	Title         string                `json:"title"`
	Outcome       string                `json:"outcome,omitempty"`
	EndedAt       int64                 `json:"endedAt,omitempty"`
	HistoryAt     int64                 `json:"historyAt,omitempty"`
	Conversations []HistoryConversation `json:"conversations"`
}

type HistorySessionPage struct {
	Items         []HistorySessionItem  `json:"items"`
	Next          string                `json:"next,omitempty"`
	LegacyRecords *LegacyRecordProgress `json:"legacyRecords,omitempty"`
}

type LegacyRecordProgress struct {
	Remaining int64 `json:"remaining"`
	Failed    int64 `json:"failed"`
}

// ConversationRead 是 read_conversation 的返回：进行中取 daemon 窗口（与网页同一快照），已结束取记录。
type ConversationRead struct {
	SessionID string           `json:"sessionId"`
	Source    string           `json:"source"`            // live / record
	Support   *ConvSupport     `json:"support,omitempty"` // Same state as the Web snapshot, including unavailable native history.
	Record    *ConvRecordMeta  `json:"record,omitempty"`
	Items     []ConvItem       `json:"items"`
	OlderSeq  int64            `json:"olderSeq,omitempty"`
	LastSeq   int64            `json:"lastSeq,omitempty"`
	Continue  *HistoryContinue `json:"continue,omitempty"`
	// FileChecks：读取这一刻，条目里出现的文件路径还在不在（只对 kind=file 的 embeds 与附件）。不进记录。
	FileChecks []ConvFileCheck `json:"fileChecks,omitempty"`
}

// ConversationSubtaskRead 是 read_conversation 带 subtaskId 时的返回：子任务自己的过程，
// items 在子任务自己的 seq 空间里（不是主对话的）。对话不在进行时读不到，回工具错误码。
type ConversationSubtaskRead struct {
	SessionID   string     `json:"sessionId"`
	SubtaskID   string     `json:"subtaskId"`
	Source      string     `json:"source"` // 恒为 live
	Items       []ConvItem `json:"items"`
	OlderSeq    int64      `json:"olderSeq,omitempty"`
	LastSeq     int64      `json:"lastSeq,omitempty"`
	HeadOmitted bool       `json:"headOmitted,omitempty"`
}

// ConvFileCheck 是 read_conversation 读取那一刻一个文件路径的状况。
type ConvFileCheck struct {
	Path     string `json:"path"`
	Presence string `json:"presence"` // ConvFilePresence*
	ReadWith string `json:"readWith,omitempty"`
}

// ConvFileCheck.Presence 的取值。
const (
	ConvFilePresent        = "present"
	ConvFileMissing        = "missing"
	ConvFileOutside        = "outside"
	ConvFileMachineOffline = "machine_offline"
	ConvFileUnknown        = "unknown"
)

// 检索时这一条命中在哪一栏（HistorySearchHit.Field）。
const (
	HistoryHitTitle   = "title"
	HistoryHitOutcome = "outcome"
	HistoryHitContent = "content"
)

// ArchiveLocate 是旧归档链接的落点：有会话的落到会话，没有会话的旧归档落到记录视图。
type ArchiveLocate struct {
	TaskID    string `json:"taskId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	ArchiveID string `json:"archiveId,omitempty"`
	Record    string `json:"record,omitempty"` // ready / pending / failed / none
}

// 「回看」接口的错误码（网页与 MCP 共用，界面按码查文案）。
const (
	HistoryErrNotFound       = "not_found"
	HistoryErrRecordPending  = "record_pending"
	HistoryErrRecordFailed   = "record_failed"
	HistoryErrRecordMissing  = "record_missing"
	HistoryErrMachineOffline = "machine_offline"
	HistoryErrUnsupported    = "conversation_unsupported"
	HistoryErrInvalidQuery   = "invalid_query"
	HistoryErrRateLimited    = "rate_limited"
	HistoryErrUnavailable    = "search_unavailable"
)
