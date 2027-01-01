package wire

import "encoding/json"

// 对话帧是智能体自己的原生记录（Claude Code transcript / Codex rollout）的只读投影。
// 回答等待中的问题仍走 TermMenuSelect；这些帧不授权任何终端写入。
//
// 帧格式以 apps/kite-web/src/wire/events.ts 为对照逐字段对齐；改一处要改两处。
const (
	TypeConvEvent           Type = "conv.event"
	TypeConvSnapshot        Type = "conv.snapshot"
	TypeConvSnapshotRequest Type = "conv.snapshot.request"
	TypeConvSnapshotDenied  Type = "conv.snapshot.denied"
	TypeConvWatch           Type = "conv.watch"
	// conv.turn 只在 daemon → relay 一路走，不转发给网页；不论有没有观看者都上报（暂存队列靠它出队）。
	TypeConvTurn     Type = "conv.turn"
	TypeConvSubtasks Type = "conv.subtasks"
	// conv.shape 只在 daemon → relay 一路走，进审计；按 vendor+version 去重。
	TypeConvShape Type = "conv.shape"
	// 「这一次编辑」的差异原文按动作编号单独取，不随条目下发。
	TypeConvEditRequest Type = "conv.edit.request"
	TypeConvEdit        Type = "conv.edit"
	// 子任务自己的完整过程按需读：web / MCP → relay → daemon 一问一答，只读、无副作用。
	TypeConvSubtaskRequest Type = "conv.subtask.request"
	TypeConvSubtaskProcess Type = "conv.subtask.process"
	// 提问卡的作答：web / MCP → relay → daemon 一条，daemon 按卡上的题面驱动那家 CLI 的原生面板，
	// 结局经 conv.answer.result 回给发起方（只对声明了 CapConvAnswerV1 的 daemon 发）。
	TypeConvAnswer       Type = "conv.answer"
	TypeConvAnswerResult Type = "conv.answer.result"
)

// CapConvAnswerV1：daemon 认 conv.answer，并对每一条都回 conv.answer.result。旧 daemon 不声明，relay 不往它发。
const CapConvAnswerV1 = "conv.answer.v1"

// CapConvAnswerForwardV1：daemon 作答时能区分「原生提问已经不在了」（native_gone）与「面板上换成了另一题」
// （native_changed）。旧 daemon 只会回 menu_changed，relay 对它走规避分支（见 question_forward.go）。
const CapConvAnswerForwardV1 = "conv.answer.forward.v1"

// CapConvDeltaV1：daemon 认按版本取增量（ConvSnapshotRequest.SinceRev + Epoch）。旧 daemon 只会回整窗。
const CapConvDeltaV1 = "conv.delta.v1"

const CapConvStoreV1 = "conv.store.v1"

// ConvFeaturePageV1 表示已核实完整的对话页能力。
const ConvFeaturePageV1 = "conv.page.v1"

const ConvFeatureNavV1 = "conv.nav.v1"

// ConvFeatureShellV1：这个对话能在对话模式里直接运行命令（终端里的 `!`）；网页据此决定要不要给命令模式。
const ConvFeatureShellV1 = "conv.shell.v1"

// ConvFeatureSlashV1：这个对话声明已核实的斜杠命令。
const ConvFeatureSlashV1 = "conv.slash.v1"

// ConvFeatureCommandV1 表示对话支持独立于消息送达的对话命令。
const ConvFeatureCommandV1 = "conv.command.v1"

const ConvFeatureStoredV1 = "conv.stored.v1"

// ConvRecordArrivalWindowMillis 与网页 CONV_RECORD_ARRIVAL_WINDOW_MS 同源，改一处改两处；网页最后一次重读必须晚于此窗口。
const ConvRecordArrivalWindowMillis = 60000

// CapConvRecordV1：daemon 在对话结束时交一份结构化记录（POST /v1/sessions/record）。旧 daemon 由 relay 补算。
const CapConvRecordV1 = "conv.record.v1"

const CapConvSubtaskV1 = "conv.subtask.v1"

// CapSessionResumeCheckV1：daemon 能现查「这段对话现在还能不能接上」（session.resume.check）。
const CapSessionResumeCheckV1 = "session.resume.check.v1"

type ConvWatch struct {
	SessionIDs []string `json:"sessionIds"`
}

// ConvSnapshotRequest 取一段条目：
//   - 都不填：最新一窗（Limit 缺省取服务端上限）；
//   - AfterSeq：seq 之后的条目（断线重连）；
//   - BeforeSeq：seq 之前最新的 Limit 条（往上翻历史）；
//   - SinceRev + Epoch：自某个版本以来变过的条目（增量；纪元不符或超预算时回整窗，见 Delta）。
//
// AroundSeq 与 AfterSeq、BeforeSeq、SinceRev 互斥；IndexOnly 与 TurnOnly 互斥。
// AfterSeq 与 BeforeSeq 不同时出现；SinceRev 与它们互斥。
type ConvSnapshotRequest struct {
	SessionID     string `json:"sessionId"`
	RequestID     string `json:"requestId,omitempty"`
	AfterSeq      int64  `json:"afterSeq,omitempty"`
	BeforeSeq     int64  `json:"beforeSeq,omitempty"`
	AroundSeq     int64  `json:"aroundSeq,omitempty"`
	Index         bool   `json:"index,omitempty"`
	IndexOnly     bool   `json:"indexOnly,omitempty"`
	IndexSinceSeq int64  `json:"indexSinceSeq,omitempty"`
	Limit         int    `json:"limit,omitempty"`
	// Epoch + SinceRev：增量请求。Epoch 是客户端手里那份快照的纪元；对不上就回整窗（Delta=false）。
	// SinceRev=0 且纪元相同表示「我什么都没有、但这个纪元是好的」，daemon 回空增量。
	Epoch    string `json:"epoch,omitempty"`
	SinceRev int64  `json:"sinceRev,omitempty"`
	// Record 只读已结束对话的结构化记录（不转发给 daemon，由 relay 的 serveRecordSnapshot 应答）。
	Record bool `json:"record,omitempty"`
	// TurnOnly 只要当前轮与进行中层（Turn + Live），不要条目窗口。读会话的 MCP 工具用它，
	// 不与网页要条目窗口的请求合并。
	TurnOnly      bool       `json:"turnOnly,omitempty"`
	Tail          bool       `json:"tail,omitempty"`
	RestoredWaits []ConvItem `json:"restoredWaits,omitempty"`
	RestoreID     string     `json:"restoreId,omitempty"`
	RestorePart   int        `json:"restorePart,omitempty"`
	RestoreParts  int        `json:"restoreParts,omitempty"`
	// AfterSeqSet 记下请求里是否写了 afterSeq：afterSeq=0 是「从头往后取」，与不带游标（取最新一页）不同。
	// afterSeq 带 omitempty，0 上不了线，所以这个标记随请求一起转给 daemon；不认识它的旧 daemon 忽略，
	// 退回取最新一页。解码时请求里写了 afterSeq 也算。
	AfterSeqSet bool `json:"afterSeqSet,omitempty"`
}

// UnmarshalJSON 在常规解码之外记下 afterSeq 是否出现，好把 afterSeq=0 与没有游标分开。
func (r *ConvSnapshotRequest) UnmarshalJSON(data []byte) error {
	type plain ConvSnapshotRequest
	var cursor struct {
		AfterSeq *int64 `json:"afterSeq"`
	}
	if err := json.Unmarshal(data, (*plain)(r)); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &cursor); err != nil {
		return err
	}
	r.AfterSeqSet = r.AfterSeqSet || cursor.AfterSeq != nil
	return nil
}

// 公开的拒绝词表与网页共用。reason 保持字符串，旧客户端按未知码兜底。
const (
	ConvSnapshotDeniedConnectionRateLimit  = "connection_rate_limit"
	ConvSnapshotDeniedAccountRateLimit     = "account_rate_limit"
	ConvSnapshotDeniedAccountInflightLimit = "account_inflight_limit"
	ConvSnapshotDeniedSessionWaiterLimit   = "session_waiter_limit"
	ConvSnapshotDeniedBusy                 = "snapshot_busy"
	// Negative answers: the request cannot be answered no matter how often it is
	// retried. Clients show the matching state at once instead of retrying.
	ConvSnapshotDeniedMachineOffline  = "machine_offline"
	ConvSnapshotDeniedSessionStarting = "session_starting"
	ConvSnapshotDeniedSessionGone     = "session_gone"
	ConvSnapshotDeniedUnsupported     = "conversation_unsupported"
	// 只对记录视图（Record=true）出现：记录还在整理 / 整理失败 / 从没有（或已删）。
	ConvSnapshotDeniedRecordPending = "record_pending"
	ConvSnapshotDeniedRecordFailed  = "record_failed"
	ConvSnapshotDeniedRecordMissing = "record_missing"
)

var ConvSnapshotDeniedReasons = []string{
	ConvSnapshotDeniedConnectionRateLimit,
	ConvSnapshotDeniedAccountRateLimit,
	ConvSnapshotDeniedAccountInflightLimit,
	ConvSnapshotDeniedSessionWaiterLimit,
	ConvSnapshotDeniedBusy,
	ConvSnapshotDeniedMachineOffline,
	ConvSnapshotDeniedSessionGone,
	ConvSnapshotDeniedUnsupported,
	ConvSnapshotDeniedRecordPending,
	ConvSnapshotDeniedRecordFailed,
	ConvSnapshotDeniedRecordMissing,
	ConvSnapshotDeniedSessionStarting,
}

// ConvSnapshotDenied 只告诉发起请求的那条连接：请求没有被转发。Reason 是码不是文案。
type ConvSnapshotDenied struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	Reason    string `json:"reason"`
}

// 条目种类（ConvItem.Kind）。
const (
	ConvKindTurn     = "turn"
	ConvKindUser     = "user"
	ConvKindText     = "text"
	ConvKindThinking = "thinking"
	ConvKindAction   = "action"
	ConvKindWaiting  = "waiting"
	ConvKindNote     = "note"
)

// 一轮的状态（kind=turn 的 State）。
const (
	ConvTurnRunning     = "running"
	ConvTurnDone        = "done"
	ConvTurnInterrupted = "interrupted"
	ConvTurnEnded       = "ended" // 进程没了，这一轮没有收尾
)

// 动作的种类与状态（kind=action）。
const (
	ConvActionCommand = "command"
	ConvActionRead    = "read"
	ConvActionEdit    = "edit"
	ConvActionWrite   = "write"
	ConvActionSearch  = "search"
	ConvActionImage   = "image"
	ConvActionWeb     = "web"
	ConvActionMCP     = "mcp"
	ConvActionAgent   = "agent"
	ConvActionTodo    = "todo"
	ConvActionOther   = "other"

	ConvActionRunning     = "running"
	ConvActionDone        = "done"
	ConvActionFailed      = "failed"
	ConvActionRejected    = "rejected"
	ConvActionInterrupted = "interrupted"
	ConvActionUnknown     = "unknown"
)

// 改动的方式（ConvChange.Op）。
const (
	ConvChangeCreate = "create"
	ConvChangeModify = "modify"
	ConvChangeDelete = "delete"
)

// 等待用户（kind=waiting）。
const (
	// ConvPermissionMenuPrefix 开头的确认卡由授权钩子作答，后面是每次等待新生成的随机串。
	ConvPermissionMenuPrefix = "conv:hook:"

	ConvWaitApproval = "approval"
	ConvWaitChoice   = "choice"
	ConvWaitQuestion = "question"

	ConvAnswerDenied     = "denied"      // 被拒绝（用户在终端或网页上选了「否」）
	ConvAnswerAutoDenied = "auto_denied" // 倒计时到点，智能体自己拒绝了

	ConvWaitOpen      = "open"
	ConvWaitAnswered  = "answered"
	ConvWaitWithdrawn = "withdrawn"
	// ConvWaitEnded 给提问卡、审批卡：这一轮或会话结束时记录里还没有结果。它不等于取消。
	// 提问卡之后出现原生结果可以改判一次；审批卡落 ended 后不再改判。
	ConvWaitEnded = "ended"

	// 提问卡收起时 Answer 写的码：用户放弃了这一组问题并改成对话（clarify），或直接取消（cancelled）。
	ConvAnswerDeclined  = "declined" // native record explicitly says user declined the questions
	ConvAnswerClarify   = "clarify"
	ConvAnswerCancelled = "cancelled"

	// 提问卡还开着时处在哪一步（ConvItem.Phase）。
	ConvPhaseLoading = "loading" // 钩子证明在等人，题面还没拿到
	ConvPhaseDriving = "driving" // 一份答案已被受理，daemon 正在替用户填
	ConvPhaseStopped = "stopped" // 填到一半发现画面不符，停手，请用户到极客模式里接着答
	ConvPhaseLeft    = "left"    // 面板从屏幕上消失，等记录给结果

	// 提问卡是谁答的（ConvItem.AnsweredVia）。
	ConvViaCard     = "card"     // 网页卡上答的
	ConvViaAgent    = "agent"    // 智能体经工具答的
	ConvViaTerminal = "terminal" // 在极客模式里答的
	ConvViaMessage  = "message"  // 原生面板已不在，答复作为一条消息发给它
)

// 一行灰字（kind=note）。
const (
	ConvNoteCompacted    = "compacted"
	ConvNoteModelChanged = "model_changed"
	ConvNoteResumed      = "resumed"
)

// 用户消息的来源与发送者。
const (
	ConvSourceKite     = "kite"     // 云鸢送出的（配上了送达记录）
	ConvSourceTerminal = "terminal" // 终端里直接敲的
	ConvSenderUser     = "user"
	ConvSenderSession  = "session"
	ConvSenderSystem   = "system" // 云鸢自己送进来的话（成员动静摘要、行动续接、分路开工等），不是任何人写的话
)

// 云鸢送入的话的类别（ConvSender.Class，只对 system 有意义）。类别在送入的那一刻由服务端给出，
// 经配对账本落盘；网页按类别写标签，不看正文开头。
const (
	ConvClassNotice   = "notice"   // 云鸢提醒（成员动静摘要等）
	ConvClassResume   = "resume"   // 行动续接：行动主对话启动 / 换主持时送入的说明
	ConvClassDispatch = "dispatch" // 分路开工：派分路时送给成员的开工提示
	ConvClassHandoff  = "handoff"  // 任务交接：换一个会话接着做时送入的交接说明
)

// 事件操作：条目按 id 合并、按 seq 排；网页收到 retract 就把那条删掉。
const (
	ConvOpUpsert  = "upsert"
	ConvOpRetract = "retract"
	// ConvOpLive 只换进行中层、不带条目；占一个 Rev。
	ConvOpLive = "live"
	// ConvOpCompacting 更新对话级压缩状态；不带 compacting 表示撤除。
	ConvOpCompacting = "compacting"
	ConvOpHide       = "hide"
	ConvOpStored     = "stored"
)

// 提问卡现在还能不能走原生作答（ConvItem.AnswerBy）。
const (
	ConvAnswerByNative  = "native"  // 原生面板还在，作答交给那家 CLI 自己填
	ConvAnswerByMessage = "message" // 原生面板已不在，作答会作为一条普通消息发给它
)

// 提问卡被收起的原因（ConvItem.CloseReason）。
const ConvCloseUserMovedOn = "user_moved_on" // 你之后自己发了别的消息，旧卡收起

// 条目里的附件（用户气泡）。DeliveredAs 为 as_file 说明图片交不成图片、降成了路径行。
type ConvAttachment struct {
	Kind        string `json:"kind"` // image / file
	UploadID    string `json:"uploadId,omitempty"`
	Path        string `json:"path"`
	Name        string `json:"name,omitempty"`
	Mime        string `json:"mime,omitempty"`
	Size        int64  `json:"size,omitempty"`
	DeliveredAs string `json:"deliveredAs,omitempty"` // image / as_file
	Format      string `json:"format,omitempty"`      // 文件格式（FileFormatOf，与网页 fileFormat.ts 同一张表）
}

// ConvEmbed 是智能体正文里一处被识别出来的指令（目前只有 Codex）。正文在原位置留占位 \uE200N\uE201，
// N 是它在同一条目 Embeds 里的下标。
type ConvEmbed struct {
	Kind      string            `json:"kind"`              // ConvEmbedKind*
	Layout    string            `json:"layout"`            // ConvEmbedLayout*
	Path      string            `json:"path,omitempty"`    // file：绝对路径（相对路径已按会话 cwd 补全）；link：网址
	Name      string            `json:"name,omitempty"`    // 显示名
	Format    string            `json:"format,omitempty"`  // FileFormatOf 的格式；live 由 artifact_kind 推
	Purpose   string            `json:"purpose,omitempty"` // ConvEmbedPurpose* 或空
	Locator   *ConvEmbedLocator `json:"locator,omitempty"` // 只有 source 引用可能带
	Label     string            `json:"label,omitempty"`   // [label] 的文字；followup 的签面
	Prompt    string            `json:"prompt,omitempty"`  // followup：点了填进输入框的话
	Values    []string          `json:"values,omitempty"`  // other：属性值（按出现顺序，不带属性名）
	Directive string            `json:"directive"`         // 原指令名，如 codex-file-citation（排查与 MCP 用，网页不显示）
}

// ConvEmbedLocator 是引用里的定位（表格的工作表与区域、文档的页码）。
type ConvEmbedLocator struct {
	Sheet string `json:"sheet,omitempty"`
	Range string `json:"range,omitempty"`
	Page  int    `json:"page,omitempty"`
}

// ConvEmbed 的取值。
const (
	ConvEmbedKindFile     = "file"
	ConvEmbedKindLink     = "link"
	ConvEmbedKindLive     = "live"
	ConvEmbedKindFollowup = "followup"
	ConvEmbedKindOther    = "other"

	ConvEmbedLayoutBlock  = "block"
	ConvEmbedLayoutInline = "inline"

	ConvEmbedPurposeOutput        = "output"
	ConvEmbedPurposeSource        = "source"
	ConvEmbedPurposeVisualization = "visualization"
)

// 正文占位的首尾字符（私用区，用户与智能体都打不出来）。
const (
	ConvEmbedOpen  = '\uE200'
	ConvEmbedClose = '\uE201'
)

type ConvSender struct {
	Kind string `json:"kind"` // user / session / system
	Name string `json:"name,omitempty"`
	Role string `json:"role,omitempty"` // session 发来的：host / member / session（relay 在转给网页时补）
	// Class 是 system 发来的话的类别（notice / resume / dispatch / handoff）；缺省按 notice 看。
	Class string `json:"class,omitempty"`
}

// 动作的摘要：只放该种类用得到的那几项，其余缺省。
type ConvActionSummary struct {
	Command string `json:"command,omitempty"`
	Desc    string `json:"desc,omitempty"`
	Path    string `json:"path,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	URL     string `json:"url,omitempty"`
	Server  string `json:"server,omitempty"`
	Tool    string `json:"tool,omitempty"`
}

// 动作的结果：Preview 是截断后的输出，Bytes 是原始字节数。
type ConvActionResult struct {
	ExitCode *int         `json:"exitCode,omitempty"`
	Preview  string       `json:"preview,omitempty"`
	Bytes    int64        `json:"bytes,omitempty"`
	IsError  bool         `json:"isError,omitempty"`
	Ref      *ConvBodyRef `json:"ref,omitempty"`
}

// ConvBodyRef identifies the redacted full text stored separately from its preview.
type ConvBodyRef struct {
	ID    string `json:"id"`
	Bytes int64  `json:"bytes"`
}

// ConvChange 是这一处改动自己的「+a −r」（动作里第 i 处，对应 conv.edit.request 的 Index）。Diffable 为真才能取到「这一次编辑」的差异原文
// （conv.edit.request）；记录里没有内容时为 false，不估算、不拼凑。
type ConvChange struct {
	Path     string       `json:"path"`
	Op       string       `json:"op"`
	Added    *int         `json:"added,omitempty"`   // nil means the native source supplied no count.
	Removed  *int         `json:"removed,omitempty"` // A known zero is serialized as 0.
	Diffable bool         `json:"diffable"`
	Ref      *ConvBodyRef `json:"ref,omitempty"`
}

type ConvImage struct {
	Path string `json:"path"`
}

// ConvQuestionOption 是提问卡上一道题的一个选项。Index 从 0 起，与 ConvQuestion.Options 的位置一致。
type ConvQuestionOption struct {
	Index int    `json:"index"`
	Label string `json:"label"`
	Hint  string `json:"hint,omitempty"`
	// Preview 是单选项的等宽预览原文，daemon 截到最多 40 行和 4096 字节，截断以「…」收尾。
	Preview string `json:"preview,omitempty"`
}

// ConvQuestionAnswer 是收卡后从记录反解出来的答案。Picks 是选中的选项编号，Text 是自己填写的内容；
// 反解不了（题干重复、选项名带逗号等歧义）只给 Raw 原文，不猜。
type ConvQuestionAnswer struct {
	Picks []int  `json:"picks,omitempty"`
	Text  string `json:"text,omitempty"`
	Raw   string `json:"raw,omitempty"`
}

// ConvQuestion 是一张提问卡里的一道题，题面取自智能体自己的结构化数据（钩子负载或会话记录），不从屏幕抄字。
type ConvQuestion struct {
	Header  string               `json:"header"`
	Text    string               `json:"text"`
	Multi   bool                 `json:"multi,omitempty"`
	Free    bool                 `json:"free,omitempty"` // 这道题允许自己填写
	Options []ConvQuestionOption `json:"options"`
	Answer  *ConvQuestionAnswer  `json:"answer,omitempty"`
}

// ConvDrive 是 daemon 正在（或刚刚）替用户填的这一次：phase=driving / stopped 时带。
type ConvDrive struct {
	RequestID string `json:"requestId"`
	Step      int    `json:"step,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type ConvOption struct {
	Index    int      `json:"index"`
	Label    string   `json:"label"`
	Decision Decision `json:"decision,omitempty"`
	Hint     string   `json:"hint,omitempty"`
	Hotkey   string   `json:"hotkey,omitempty"`
	Current  bool     `json:"current,omitempty"`
}

// 读屏通道（term.menu / term.questions）上选项的种类：自由输入行、「聊聊这个问题」行、多选的提交行。
// 对话卡上的选项不带种类——提问由 questions[] 表达，审批与普通选项都是普通项。
const (
	ConvOptionFreeText = "free_text"
	ConvOptionChat     = "chat"
	ConvOptionSubmit   = "submit"
)

// ConvItem 是统一的对话条目。编号 ID 取智能体原生 id（Claude：记录 uuid[#块序号] / tool_use id；
// Codex：item id / call_id）；Seq 是 daemon 读到时分配的单调序号，撤回的条目 seq 不再复用。
// 时间一律是毫秒。字段按 Kind 取用，其余缺省。
type ConvItem struct {
	ID   string `json:"id"`
	Seq  int64  `json:"seq"`
	Ver  int64  `json:"ver,omitempty"`
	Kind string `json:"kind"`
	Turn string `json:"turn,omitempty"` // 所属那一轮（kind=turn 条目的 id）；turn 自己不带
	At   int64  `json:"at,omitempty"`

	// turn / action / waiting 共用：turn = running|done|interrupted|ended；
	// action = running|done|failed|rejected|interrupted|unknown；waiting = open|answered|withdrawn|ended。
	State      string          `json:"state,omitempty"`
	StartedAt  int64           `json:"startedAt,omitempty"`
	EndedAt    int64           `json:"endedAt,omitempty"`
	DurationMs int64           `json:"durationMs,omitempty"`
	Model      string          `json:"model,omitempty"`  // turn：本轮模型（智能体记录里自报的原名）
	Effort     string          `json:"effort,omitempty"` // turn：本轮思考深度（记录里有才有）
	Compacting *ConvCompacting `json:"compacting,omitempty"`
	// EndReason：turn 的结束原因（max_tokens / max_turn_requests / refusal / cancelled / unknown），只在非正常收尾时有。
	EndReason string `json:"endReason,omitempty"`

	// user / text / thinking
	Text       string      `json:"text,omitempty"`
	Hidden     bool        `json:"hidden,omitempty"` // thinking：只剩签名，没有文本
	Source     string      `json:"source,omitempty"` // user：kite / terminal
	DeliveryID string      `json:"deliveryId,omitempty"`
	Sender     *ConvSender `json:"sender,omitempty"`
	// Refs：这条云鸢提醒背后的编号（对话、会话、待决项…）。relay 转给网页时按送达编号查表补上；
	// 通知正文里不再写编号，网页在条目下画可点的小标签。daemon 方向的帧不带它。
	Refs        []NoticeRef      `json:"refs,omitempty"`
	Attachments []ConvAttachment `json:"attachments,omitempty"`
	Queued      bool             `json:"queued,omitempty"` // user：忙时排队、被智能体吸收进来的
	// Shell：user 条目是用户自己运行的一条命令（终端里的 `!`）；Text 同时是 `! 命令`，旧读法看到的也是人话。
	Shell *ConvShell `json:"shell,omitempty"`
	// MentionText：user 条目里用户输入的原文，含 {{kite:machine:编号|名字}} 占位；relay 配上送达记录时附上（Text 是智能体收到的、
	// 不带 @ 的形态）。没有它就是没提到电脑，或配不上对——网页照 Text 显示，不在正文里按名字回找。
	MentionText string `json:"mentionText,omitempty"`
	// Embeds：text 条目里被识别出来的指令（Codex 的文件引用等），正文里对应位置是 \uE200N\uE201 占位。
	Embeds []ConvEmbed `json:"embeds,omitempty"`

	// Provisional：进行中层里的动作（记录里还没有这一条）；没有 Result。只出现在 ConvLive.Actions 里。
	Provisional bool `json:"provisional,omitempty"`
	// AwaitingApproval：这条正式的在跑动作正等你批准，卡就是它此刻的样子，网页不把它放进在跑行。
	AwaitingApproval bool `json:"awaitingApproval,omitempty"`

	// action
	ActionKind string             `json:"actionKind,omitempty"`
	Subtask    *ConvSubtask       `json:"subtask,omitempty"`
	Tool       string             `json:"tool,omitempty"`
	Summary    *ConvActionSummary `json:"summary,omitempty"`
	Result     *ConvActionResult  `json:"result,omitempty"`  // action result; legacy text may carry an unassociated result.
	Changes    []ConvChange       `json:"changes,omitempty"` // 编辑 / 新建 / 命令：这一条动作在工具记录中载明的各处文件改动
	Image      *ConvImage         `json:"image,omitempty"`

	// waiting
	WaitKind           string             `json:"waitKind,omitempty"`
	Permission         *PermissionRequest `json:"permission,omitempty"`
	PermissionDecision Decision           `json:"permissionDecision,omitempty"`
	ActionID           string             `json:"actionId,omitempty"`
	Prompt             string             `json:"prompt,omitempty"`
	Detail             string             `json:"detail,omitempty"` // 命令原文等，单独一块等宽代码显示
	// 审批卡：风险（ApprovalRisk*）、终端里那段警示原文（引用显示，≤300 字）、终端倒计时到点自动拒绝的时刻。
	Risk       string       `json:"risk,omitempty"`
	RiskNote   string       `json:"riskNote,omitempty"`
	AutoDenyAt int64        `json:"autoDenyAt,omitempty"`
	Options    []ConvOption `json:"options,omitempty"`
	MenuID     string       `json:"menuId,omitempty"`
	Multi      bool         `json:"multi,omitempty"` // waiting：可多选，提交时带 picks（要勾上的选项编号）
	// WaitQueued：waiting 的非阻塞提问卡。不占输入框，不让会话进入「等你」状态，跨轮保留。
	// 与 Queued（user 消息忙时排队）无关，不复用。
	WaitQueued bool   `json:"waitQueued,omitempty"`
	Answer     string `json:"answer,omitempty"` // waiting：收卡的结果代码（ConvAnswer*）；批准与其它情形不写

	// Reply：waiting 的提问卡（DSH 的 ask-<toolCallId>）上用户那次答复现在到哪一步了。由 relay 按 reply:<waitId>:<n> 那一行送达记录
	// 推出（daemon 不写），网页与 MCP 读同一份。没有答复时为空。
	Reply *ConvReply `json:"reply,omitempty"`

	// waiting（waitKind=question）：提问卡。MenuID 就是卡的编号 q:<tool_use_id>。
	Questions    []ConvQuestion `json:"questions,omitempty"`
	TerminalOnly bool           `json:"terminalOnly,omitempty"` // 题面过大时只能在终端作答
	Dismissible  bool           `json:"dismissible,omitempty"`
	Phase        string         `json:"phase,omitempty"` // 卡还开着时处在哪一步（ConvPhase*）
	Drive        *ConvDrive     `json:"drive,omitempty"`
	AnsweredVia  string         `json:"answeredVia,omitempty"` // 收卡时写（ConvVia*）
	// AnswerBy：这张卡现在还能走原生作答（native），还是原生面板已经不在了、作答会作为一条消息发给它
	// （message）。daemon 投影按「回合结束仍未答」置 message；DSH 的卡天生是 message。缺省按 native 看。
	AnswerBy string `json:"answerBy,omitempty"`
	// CloseReason：卡被收起的原因（只放码）。user_moved_on = 你之后自己发了别的消息。
	// 网页 startReceipt / 提问卡读这个字段；名字以网页 wire/view.ts、events.ts 为准。
	CloseReason string `json:"closeReason,omitempty"`

	// note
	NoteKind string `json:"noteKind,omitempty"`
}

// ConvMaxItemText is the maximum text size of an ingested conversation item in bytes.
const ConvMaxItemText = 512 << 10

// ConvItemTextBytes counts the text bytes checked against ConvMaxItemText.
func ConvItemTextBytes(it ConvItem) int {
	n := len(it.Text) + len(it.Prompt) + len(it.Detail) + len(it.Answer) + len(it.MentionText)
	if it.Shell != nil {
		n += len(it.Shell.Command) + len(it.Shell.Stdout) + len(it.Shell.Stderr)
	}
	if it.Result != nil {
		n += len(it.Result.Preview)
	}
	if it.Summary != nil {
		n += len(it.Summary.Command) + len(it.Summary.Desc) + len(it.Summary.Path) + len(it.Summary.Pattern) + len(it.Summary.URL)
	}
	if child := it.Subtask; child != nil {
		n += len(child.Title) + len(child.Role) + len(child.Result) + len(child.Failure)
		for _, step := range child.Recent {
			n += len(step.Label)
		}
	}
	for _, question := range it.Questions {
		n += len(question.Text) + len(question.Header)
		if question.Answer != nil {
			n += len(question.Answer.Text) + len(question.Answer.Raw)
		}
		for _, option := range question.Options {
			n += len(option.Label) + len(option.Hint) + len(option.Preview)
		}
	}
	for _, option := range it.Options {
		n += len(option.Label) + len(option.Hint) + len(option.Hotkey)
	}
	return n
}

// ConvCompacting describes context compaction while a turn is open.
type ConvCompacting struct {
	Since  string `json:"since"`
	Source string `json:"source"` // hook / record / screen。Codex 的 record 来自原生 contextCompaction 协议通知。
}

// ConvReply 表示提问卡最近一次答复的状态。
type ConvReply struct {
	// DeliveryID 是送达编号 reply:<waitId>:<n>；撤回就对它发撤回。
	DeliveryID string `json:"deliveryId"`
	// Attempt 是第几次尝试（n，从 1 起）。
	Attempt int `json:"attempt"`
	// State 取 ConvReplyState*。
	State string `json:"state"`
	// Reason 在 failed / not_confirmed 时是原因码（rejected / timeout / not_sent / invalid / uncertain …）；其余为空。
	Reason string `json:"reason,omitempty"`
	// Cancellable 只在 queued 时为真：还没写进智能体，撤回得掉。
	Cancellable bool `json:"cancellable"`
	// Answer 是交给智能体的答复正文，含题面；其语义保持不变。
	Answer string `json:"answer,omitempty"`
	// AnswerShown 只含所选项（按选项顺序）与填写原文，不含题面；多题以空行分隔。
	AnswerShown string `json:"answerShown,omitempty"`
}

// ConvReply.State 的取值。
const (
	ConvReplyQueued       = "queued"        // 已受理，等这一轮结束后发送（可撤回）
	ConvReplyWritten      = "written"       // 已发给智能体，等它回应（不可撤回）
	ConvReplyFailed       = "failed"        // 没送到
	ConvReplyNotConfirmed = "not_confirmed" // 可能已发出，没能确认
	ConvReplyDelivered    = "delivered"     // 智能体已收下；卡随之收成「已回答」
)

// ConvDelta 是 conv.event 的载荷：一次变化。Rev 是本会话本次投影内的单调版本号，
// 每次 upsert / retract 加一；网页应用快照后只收 Rev 比快照大的变化。
// Epoch 在投影整体重建（daemon 重启、Codex 回滚换文件、形态不符降级）时换新，
// 网页见到不认识的 Epoch 就丢掉旧状态、重取快照。
//
// Live 非空表示「这一帧之后进行中层就是这份」，与 Item 同一帧、同一个 Rev；为空表示进行中层没变。
type ConvDelta struct {
	SessionID  string          `json:"sessionId"`
	Epoch      string          `json:"epoch"`
	Rev        int64           `json:"rev"`
	Op         string          `json:"op"`
	Item       *ConvItem       `json:"item,omitempty"` // upsert
	ID         string          `json:"id,omitempty"`   // retract
	Live       *ConvLive       `json:"live,omitempty"`
	Compacting *ConvCompacting `json:"compacting,omitempty"` // Op=compacting: absent means cleared.
	Hides      []ConvSeqRange  `json:"hides,omitempty"`
}

// MarshalJSON leaves store broadcasts outside the projection's epoch and revision sequence.
func (d ConvDelta) MarshalJSON() ([]byte, error) {
	if d.Op == ConvOpHide || d.Op == ConvOpStored {
		return json.Marshal(struct {
			SessionID string         `json:"sessionId"`
			Op        string         `json:"op"`
			Hides     []ConvSeqRange `json:"hides,omitempty"`
		}{d.SessionID, d.Op, d.Hides})
	}
	type delta ConvDelta
	return json.Marshal(delta(d))
}

// ConvLive：记录还没落盘的进行中工具。只描述开着的这一轮里「已经开始、记录里还没有」的工具，
// 不含正文、不含结果。
type ConvLive struct {
	TurnID  string     `json:"turnId"`
	Actions []ConvItem `json:"actions"` // Kind=action, Provisional=true, Turn=TurnID, 无 Result
	Queue   *ConvQueue `json:"queue,omitempty"`
	// OutputSince 只供读会话的 MCP 工具用，网页不显示（毫秒）。
	OutputSince  int64  `json:"outputSince,omitempty"`
	OutputSource string `json:"outputSource,omitempty"` // request / tool_end / turn_start / last_record
}

type ConvQueue struct {
	Count int `json:"count"`
}

// OutputSource 的取值。
const (
	ConvOutputRequest    = "request"
	ConvOutputToolEnd    = "tool_end"
	ConvOutputTurnStart  = "turn_start"
	ConvOutputLastRecord = "last_record"
)

// ConvReasonNativeHistoryUnavailable leaves conversation support enabled: the
// exact native history has not been bound/read yet. Readers may offer the
// terminal while waiting; they must not infer an empty conversation from it.
const ConvReasonNativeHistoryUnavailable = "native_history_unavailable"

// ConvShell 是用户自己在对话里运行的一条命令（终端里的 `!`）。
type ConvShell struct {
	Command    string       `json:"command"`              // 命令原文，不含开头的 !
	State      string       `json:"state"`                // running | done | failed | interrupted | unknown（ConvAction* 同值）
	Stdout     string       `json:"stdout,omitempty"`     // 截断后的标准输出（Claude 的无输出占位记为空）
	Stderr     string       `json:"stderr,omitempty"`     // 截断后的错误输出
	Bytes      int64        `json:"bytes,omitempty"`      // 输出原始字节数
	Truncated  bool         `json:"truncated,omitempty"`  // 任一段被截断
	ExitCode   *int         `json:"exitCode,omitempty"`   // 记录里有才有（Codex 有，Claude 没有）
	DurationMs int64        `json:"durationMs,omitempty"` // 记录里有才有
	Ref        *ConvBodyRef `json:"ref,omitempty"`
}

type ConvCommand struct {
	Name     string `json:"name"`
	ArgsHint string `json:"argsHint,omitempty"`
}

type ConvSupport struct {
	Commands      []ConvCommand `json:"commands,omitempty"`
	Vendor        string        `json:"vendor"`
	Version       string        `json:"version"`
	Supported     bool          `json:"supported"`
	Reason        string        `json:"reason,omitempty"`
	Features      []string      `json:"features,omitempty"`
	SlashCommands []string      `json:"slashCommands,omitempty"`
}

type ConvIndex struct {
	Entries []ConvIndexEntry `json:"entries"`
	Total   int64            `json:"total"`
	Since   int64            `json:"since,omitempty"`
	More    bool             `json:"more,omitempty"`
}

type ConvIndexEntry struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	At   int64  `json:"at,omitempty"`
	Off  int64  `json:"off"`
	Head string `json:"head"`
	Cut  bool   `json:"cut,omitempty"`
	Att  string `json:"att,omitempty"`
	Atts int    `json:"atts,omitempty"`
}

// ConvSnapshot 是物化后的当前对话，不是无界的事件日志。
//   - Rev / Epoch 是快照所处的版本，之后的变化帧以此为界；
//   - Items 按 seq 升序，只含当前链上的条目；
//   - OlderSeq > 0 表示 Items 之前还有更早的条目（往上翻时 BeforeSeq 用它）；
//   - More 表示 AfterSeq 请求没取完（还有更新的条目，再请求一次）；
//   - Turn 是最近一轮的条目（往上翻历史的请求不带）。一轮可以很长（Codex 把忙时送入的话并进同一轮），
//     窗口里往往取不到这一轮的开头；「现在是不是在工作」只看这一轮，所以窗口之外也要带上。
type ConvSnapshot struct {
	Index      *ConvIndex      `json:"index,omitempty"`
	SessionID  string          `json:"sessionId"`
	RequestID  string          `json:"requestId,omitempty"`
	Epoch      string          `json:"epoch"`
	Rev        int64           `json:"rev"`
	LastSeq    int64           `json:"lastSeq"`
	Support    ConvSupport     `json:"support"`
	Items      []ConvItem      `json:"items"`
	OlderSeq   int64           `json:"olderSeq,omitempty"`
	More       bool            `json:"more,omitempty"`
	Turn       *ConvItem       `json:"turn,omitempty"`
	Compacting *ConvCompacting `json:"compacting"`
	// Live 与 Rev 取自同一时刻。
	Live *ConvLive `json:"live,omitempty"`
	// Delta 为真表示这是一次增量应答：Items 只含 SinceRev 之后变过的条目，Retracted 是这期间撤回的编号；
	// 为假表示这是整窗，客户端整份替换。纪元对不上、墓碑下限之下、超预算时一律回整窗。
	Delta bool `json:"delta,omitempty"`
	// Retracted 只在 Delta 时有意义。
	Retracted []string `json:"retracted,omitempty"`
	// Record 只在记录视图（ConvSnapshotRequest.Record）时有值：这段记录的元信息。直播快照不带。
	Record        *ConvRecordMeta `json:"record,omitempty"`
	Stored        bool            `json:"stored,omitempty"`
	StoredThrough int64           `json:"storedThrough,omitempty"`
	Tail          bool            `json:"tail,omitempty"`
	Through       int64           `json:"through,omitempty"`
}

// CapConvTurnReplayV1：daemon 每次连上 relay 都会把每个对话最近一次的一轮边界（conv.turn）与提问卡此刻的状态
// （含「已收起」）重报一遍。声明了它的机器，relay 重连时不再把「这一轮在跑」一律判作丢失，而以重报为准。
const CapConvTurnReplayV1 = "conv.turn.replay.v1"

// ConvTurn 是一轮的边界上报（daemon → relay）。TurnKey 取智能体原生编号：Claude 是
// turn_duration 记录的 uuid、被中断时是那条中断记录的 uuid；Codex 是 task_complete /
// turn_aborted 的 turn_id；开始上报（running）用该轮第一条记录的原生编号。relay 按 TurnKey 去重。
type ConvTurn struct {
	SessionID string `json:"sessionId"`
	TurnKey   string `json:"turnKey"`
	TurnID    string `json:"turnId"`
	State     string `json:"state"` // running / done / interrupted / ended
	At        int64  `json:"at,omitempty"`
}

// ConvShape 报告记录形态与形态表不符（审计线索，按 vendor+version+recordType+field 去重）。
// Fatal 为真表示这一个会话已降级成只能看终端；为假表示「忽略了未知类型」。
// ACP 的 RecordType 是诊断键（update: / content: / tool_item: / tool_block: / method: / request: / malformed / other），
// Count 是累计次数；标准承载的未知类型每轮收束时上报有变化的累计次数。
type ConvShape struct {
	SessionID  string `json:"sessionId"`
	Vendor     string `json:"vendor"`
	Version    string `json:"version"`
	RecordType string `json:"recordType"`
	Field      string `json:"field,omitempty"`
	Fatal      bool   `json:"fatal,omitempty"`
	Count      int    `json:"count,omitempty"`
}

// ConvEditRequest 按动作编号取「这一次编辑」的差异；Index 是该动作里第几处编辑（从 0 起，
// 一条动作改了几个文件时逐个取）。
type ConvEditRequest struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	ActionID  string `json:"actionId"`
	Index     int    `json:"index,omitempty"`
}

// 差异取不到的原因码（ConvEdit.Reason）。
const (
	ConvEditNotFound    = "not_found"    // 动作不在（已被撤回或编号不对）
	ConvEditNotDiffable = "not_diffable" // 记录里没有内容
	ConvEditUnavailable = "unavailable"  // 这个会话现在读不了记录
)

type ConvEdit struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	ActionID  string `json:"actionId"`
	Index     int    `json:"index,omitempty"`
	OK        bool   `json:"ok"`
	Reason    string `json:"reason,omitempty"`
	Path      string `json:"path,omitempty"`
	Patch     string `json:"patch,omitempty"` // 统一差异格式，文件头写原路径
}

// ConvAnswerPick 是一道题的作答：选了哪些选项（编号），以及自己填写的内容。
type ConvAnswerPick struct {
	Picks []int  `json:"picks,omitempty"`
	Text  string `json:"text,omitempty"`
}

// ConvAnswer 是对一张提问卡的作答（web / MCP → relay → daemon），有三种形态：
// Answers 与卡上的 Questions 按位对应（可带 Replaces 重答）；Discuss 放弃原生提问组、回到输入框；
// DSH 还允许只带 Replaces，沿用本人上次未送达且未撤回的原答复。
// Via 由 relay 按调用方填（网页帧 card，MCP 工具 agent），不信网页自报。
type ConvAnswer struct {
	SessionID string           `json:"sessionId"`
	WaitID    string           `json:"waitId"`
	RequestID string           `json:"requestId"`
	Answers   []ConvAnswerPick `json:"answers,omitempty"`
	Discuss   bool             `json:"discuss,omitempty"`
	Via       string           `json:"via,omitempty"`
	// Replaces：再发一次时，上一次答复的送达编号（只对 DSH 的 ask- 提问卡有意义）。
	Replaces string `json:"replaces,omitempty"`
}

// conv.answer.result 的结局。
const (
	ConvAnswerApplied = "applied" // 已交给那台电脑去填；结果以对话记录为准
	ConvAnswerStopped = "stopped" // 填到一半发现画面不符，停手；已填的部分留在终端里
	ConvAnswerFailed  = "failed"
	// ConvAnswerForwarded：原生面板已经不在了，答复已作为一条普通消息进入该对话的送达队列（DeliveryID 是那一行的编号）。
	ConvAnswerForwarded = "forwarded"
)

// 作答失败的原因码（网页按码查文案，认不出的码走兜底）。沿用 term.menu 那批码，新增的在这里。
const (
	ConvReasonAnswerTaken    = "answer_taken"     // 这张卡已经有人答了或正在填
	ConvReasonSessionEnded   = "session_ended"    // 这个对话已经结束了
	ConvReasonAnswersInvalid = "answers_mismatch" // 题数或每题的选项编号对不上
	ConvReasonStopped        = "stopped"          // 填到一半停手
	ConvReasonUnsupported    = "unsupported"      // 这张卡这里答不了（兜底卡、正在读取、已离开）
	ConvReasonNotFound       = "not_found"        // 没有这张卡
	ConvReasonInputDraft     = "input_draft"      // 终端输入框里有没发出的字，作答消息不替用户顶掉
	// 原生提问已经不在（回合结束、面板关了），或面板上变成了另一题。daemon 据实上报，relay 据此转消息。
	ConvReasonNativeGone    = "native_gone"
	ConvReasonNativeChanged = "native_changed"
)

type ConvAnswerResult struct {
	SessionID string `json:"sessionId"`
	WaitID    string `json:"waitId"`
	RequestID string `json:"requestId"`
	Result    string `json:"result"` // ConvAnswerApplied / Stopped / Failed / Forwarded
	// DeliveryID 只在 Forwarded 时给：答复作为消息的那一行送达编号（reply:<waitId>:<n>）。
	DeliveryID string `json:"deliveryId,omitempty"`
	Step       int    `json:"step,omitempty"`
	Reason     string `json:"reason,omitempty"`
}
