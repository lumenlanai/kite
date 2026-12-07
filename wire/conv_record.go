package wire

// 会话记录是对话结束时定格下来的一份结构化记录：消息、工具动作、提问与回答、结局、
// 起止时间、设备与智能体。它只读、按版本号演进，历史视图与 read_conversation 都读这一份。
//
// 版本规则：加字段不升 Version（读方忽略不认识的字段）；改语义或删字段才升 Version，读方按版本分派，
// 旧版本永久可读。
//
// TS 侧镜像见 apps/kite-web/src/wire/events.ts（同源，改一处改两处，G-Q4 对账）。
const (
	ConvRecordSchema  = "kite.conv-record"
	ConvRecordVersion = 1

	// 记录来源：native = daemon 用投影定格；legacy = relay 从旧归档（Claude 原生 jsonl / Codex 归一稿）补算；
	// legacy_text = 只有终端明文。
	ConvRecordSourceNative     = "native"
	ConvRecordSourceLegacy     = "legacy"
	ConvRecordSourceLegacyText = "legacy_text"
)

// ConvRecord 是一份完整的会话记录。Items 按 seq 升序，不含 provisional 条目。
type ConvRecord struct {
	Schema       string            `json:"schema"` // 恒为 ConvRecordSchema
	Version      int               `json:"version"`
	SessionID    string            `json:"sessionId"`
	TaskID       string            `json:"taskId,omitempty"`
	MachineID    string            `json:"machineId"`
	MachineName  string            `json:"machineName,omitempty"`
	Vendor       string            `json:"vendor"` // claude-code / codex / opencode / deepseek-harness / …
	AgentVersion string            `json:"agentVersion,omitempty"`
	Workspace    string            `json:"workspace,omitempty"`
	StartedAt    int64             `json:"startedAt"` // 毫秒
	EndedAt      int64             `json:"endedAt"`
	Outcome      ConvRecordOutcome `json:"outcome"`
	Source       string            `json:"source"` // ConvRecordSource*
	// Complete 为假表示更早的内容没进投影（daemon 只读了末尾 32 MiB / 重启后只续读）。
	Complete bool             `json:"complete"`
	Items    []ConvItem       `json:"items"`
	LastSeq  int64            `json:"lastSeq"`
	Counts   ConvRecordCounts `json:"counts"`
}

// ConvRecordOutcome 是会话结局。Code 是 session.done 的结束码（网页按码查文案），Note 是会话结局原文，
// 只在会话主对话上填。
type ConvRecordOutcome struct {
	Code string `json:"code,omitempty"`
	Note string `json:"note,omitempty"`
}

// ConvRecordCounts 是记录里的条目计数（按种类），TextBytes 是文本字段的字节数。
type ConvRecordCounts struct {
	Messages  int `json:"messages"` // user + text
	Actions   int `json:"actions"`
	Questions int `json:"questions"`
	TextBytes int `json:"textBytes"`
}

// ConvRecordMeta 是记录视图的元信息（ConvSnapshot.Record）。没有正文，前端据此画记录栏与三种提示。
type ConvRecordMeta struct {
	Version   int               `json:"version"`
	Source    string            `json:"source"` // ConvRecordSource*
	Complete  bool              `json:"complete"`
	StartedAt int64             `json:"startedAt"`
	EndedAt   int64             `json:"endedAt"`
	Outcome   ConvRecordOutcome `json:"outcome"`
	Counts    ConvRecordCounts  `json:"counts"`
}

// 归档行的记录状态（session_archives.record_state，只在 relay 落库，不下发网页）。
const (
	ConvRecordStateReady      = "ready"
	ConvRecordStatePending    = "pending"
	ConvRecordStateFailed     = "failed"
	ConvRecordStateSuperseded = "superseded"
	ConvRecordStateNone       = "none"
)

// 记录补算失败的原因码（record_failure）。历史视图只按「读不出来」展示，不区分细码。
const (
	ConvRecordFailureObjectMissing = "object_missing"
	ConvRecordFailureDecodeFailed  = "decode_failed"
	ConvRecordFailureSchemaInvalid = "schema_invalid"
	ConvRecordFailureMessageLoss   = "message_loss"
)

// 记录上传接口（POST /v1/sessions/record）的错误码。
const (
	ConvRecordErrArchiveNotFound = "archive_not_found" // 编号不属于这台机器这次对话
	ConvRecordErrExists          = "record_exists"     // 该归档行已有 native 记录（幂等成功也回这个码并带 state=ready）
	ConvRecordErrInvalid         = "record_invalid"    // schema / 版本 / sessionId 不符
	ConvRecordErrTooLarge        = "record_too_large"
)
