package wire

import "time"

const (
	DeliverViaPTYTurnEnd      = "pty_turn_end"
	DeliverViaACPJoinRejected = "acp_join_rejected"
	CapInitialDelivery        = "term.deliver.initial.v1"
	CapTermDeliverV2          = "term.deliver.v2" // v2：输入锁事务、附件、waiting/written 结果；v1 的 daemon 不再接发送
	// CapTermDeliverGuardV1 —— daemon 认得 TermDeliver.Guard。没声明这一项的 daemon，relay 一律不自动续接。
	CapTermDeliverGuardV1 = "term.deliver.guard.v1"
	// CapTermDeliverJoinV1 —— daemon 认得 TermDeliver.Join：忙时把消息并入当前轮
	// （不开新一轮、不等空闲）。没声明的 daemon 只能排在本轮后，relay 按不支持处理。
	CapTermDeliverJoinV1        = "term.deliver.join.v1"
	CapTermDeliverNativeQueueV1 = "term.deliver.native_queue.v1"
	// CapClaudeForceEscV1 —— daemon 认得 Claude 对话的强制送达标记（intent=force_queued，data=ESC，带 requestId）：
	// 先把钩子待取的消息放进 Claude 的排队，再按一次立即发送键（Ctrl+X Ctrl+S），并回 term.input.result。
	// 没声明的 daemon，relay 照旧发 Ctrl+X Ctrl+S（兼容一版）。
	CapClaudeForceEscV1 = "term.force.claude-esc.v1"
	// CapDeliverWaitToolV1 —— relay 认得 waiting_tool，且按「钩子待取」处理这一类行。
	// hello.ack 带它时 daemon 才把钩子待取的原因报成 waiting_tool，否则照旧留空。
	CapDeliverWaitToolV1 = "term.deliver.waiting-tool.v1"
	// CapTermQueueWithdrawV1 —— daemon 认得 term.queue.withdraw：把 Claude 自己排队里的话整体撤回（按 ↑ 弹回输入框、清空），
	// 回报撤下来的各句，由 relay 放回待发送。没声明的 daemon，排队里的话在网页上撤不回。
	CapTermQueueWithdrawV1 = "term.queue.withdraw.v1"
	// CapTermDeliverCommandV1 —— daemon 认得 TermDeliver.Kind=command：斜杠命令不开轮、
	// 不签发轮次标记，写入后以输入框清空且回显匹配即判 delivered。没声明的 daemon 按普通消息走。
	CapTermDeliverCommandV1 = "term.deliver.command.v1"
	// CapTermDeliverShellV1 —— daemon 认得 TermDeliver.Kind=shell：用户在对话里运行的命令（`!命令`），
	// 照常开轮，写进终端的方式按家分派。没声明的 daemon 按普通消息走。
	CapTermDeliverShellV1            = "term.deliver.shell.v1"
	TypeTermDeliver             Type = "term.deliver"
	TypeTermDelivered           Type = "term.delivered"
	TypeTermDeliveryCancel      Type = "term.deliver.cancel"
	TypeTermQueueWithdraw       Type = "term.queue.withdraw"
	TypeTermQueueWithdrawResult Type = "term.queue.withdraw.result"
)

// TermQueueWithdraw 请 daemon 把智能体自己排队里的话全部撤下来（对话级，不是某一条：Claude 只能整体弹回）。
type TermQueueWithdraw struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
}

// TermQueueWithdrawResult：Outcome 是 withdrawn 或 unavailable（Reason 见 QueueWithdraw*）。
// Items 按原来排队的先后；DeliveryID 是认出来的云鸢送达（daemon 侧编号），认不出的（终端里敲的）只有正文。
// Withdrawn 是这次结案为「已撤回」的全部云鸢送达（含正文没认出来的那几条），relay 据此收尾记录。
// InputCleared 为假：弹回输入框的文字没能删净，留在终端输入框里。
type TermQueueWithdrawResult struct {
	SessionID    string                  `json:"sessionId"`
	RequestID    string                  `json:"requestId"`
	Outcome      string                  `json:"outcome"`
	Reason       string                  `json:"reason,omitempty"`
	Items        []TermQueueWithdrawItem `json:"items,omitempty"`
	Withdrawn    []string                `json:"withdrawn,omitempty"`
	InputCleared bool                    `json:"inputCleared,omitempty"`
}

type TermQueueWithdrawItem struct {
	DeliveryID string `json:"deliveryId,omitempty"`
	Text       string `json:"text"`
}

const (
	QueueWithdrawn            = "withdrawn"
	QueueWithdrawUnavailable  = "unavailable"
	QueueWithdrawNothing      = "nothing_queued"       // 排队已经空了（多半刚被智能体收走）
	QueueWithdrawInputBusy    = "input_busy"           // 终端输入框里有没发出的文字，按 ↑ 会动到它
	QueueWithdrawAsking       = "asking"               // 停在提问 / 审批上
	QueueWithdrawUnsupported  = "withdraw_unsupported" // 不是 Claude，或这台电脑的云鸢还没更新
	QueueWithdrawUnconfirmed  = "withdraw_unconfirmed" // 按了 ↑，记录里没看到撤回
	QueueWithdrawSessionEnded = "session_ended"
)

// 送达结果（TermDelivered.Outcome）。daemon 的事务做完只认屏幕上的「已提交」，记录配对在解锁后异步完成。
const (
	DeliverWaiting      = "waiting"       // 还没写：停在面板上 / 输入框一时认不出 / 终端里有没发出的文字，Reason 是下面三个等待码之一
	DeliverReady        = "ready"         // 内部握手：输入框可写，relay 先落下本次的轮次标记再重发（不写任何字节、不对外成功）
	DeliverWritten      = "written"       // 已提交到输入框，正在等原生记录里出现这一条
	DeliverDelivered    = "delivered"     // 记录里出现了这一条；Reason=queued 表示智能体忙，进了它自己的排队
	DeliverNotConfirmed = "not_confirmed" // 写过但没确认；已从画面确认命令开始运行时不出现。迟到的配对仍会补成 delivered
	DeliverFailed       = "failed"
)

const DeliverReasonInterjectUnsupported = "interject_unsupported" // 已排队的附注，不是失败

// DeliverReasonShellRunning：终端画面已确认命令开始运行（Outcome=delivered）。
const DeliverReasonShellRunning = "shell_running"

// 守卫拒写的原因（Outcome=failed）。带 Guard.NoWait 时，原本会进入等待的情形直接以原等待码（WaitDraft 等）作 Reason 回终态。
const DeliverReasonGuardInput = "guard_input" // Guard.NoInputAfter 之后这个会话有过输入

// 等待码（Reason）。都不是失败：画面一变（或会话起好）就重判，原因如实显示在那条消息上。
const (
	WaitPrevious = "waiting_previous" // 前一条尚未确认
	WaitStart    = "waiting_start"    // 智能体还在启动（daemon 已在起这个会话、尚未登记，或 TUI 自己还在「启动中」），起好就送
	WaitAnswer   = "waiting_answer"   // 停在审批 / 选项 / 斜杠菜单上，等用户先回答
	WaitTerminal = "waiting_terminal" // 输入框一时认不出（启动中、被遮挡、重绘中）
	WaitDraft    = "waiting_draft"    // 输入框里有用户没发出的文字，而此刻不能先把它收起来（Claude 暂存槽已被占着，或这一家没有核实过的暂存键）
	WaitBusy     = "waiting_busy"     // 回显对不上，daemon 已把我们贴进去的那段删净，稍后重来（次数用完才回终态失败）；网页只说「正在送达」
	// WaitTool：已交给智能体，在下一次工具调用结束或这一轮结束时读到；可撤回、可强制送达。
	WaitTool = "waiting_tool"
	// WaitTurn 见 dsh_contract.go（waiting_turn 是同一码，跨承载共用，只在那一处定义）。
	// WaitTurnNoInterject：用户点了「立即发送」，但这个承载不能中途插话，只能排在本轮之后。
	WaitTurnNoInterject = "waiting_turn_no_interject"
)

// 送达终态的失败原因（Outcome=failed）。每一个都是原因码，网页按码查文案且有兜底。
const (
	// DeliverReasonSubmitNotTaken：回车按满次数仍没被收下，daemon 擦除本条、还原用户草稿。
	DeliverReasonSubmitNotTaken = "submit_not_taken"
	// DeliverReasonStartUnconfirmed 挂在 not_confirmed 上：对话刚启动，贴进去的字几次都没见到、也没按过回车。
	// 字可能稍后才出现在输入框里，请用户先看终端，不直接重发。
	DeliverReasonStartUnconfirmed = "start_unconfirmed"
	// DeliverReasonTurnMarkUnavailable：relay 有界重试后仍落不下轮次标记。
	DeliverReasonTurnMarkUnavailable = "turn_mark_unavailable"
	// DeliverReasonSessionInterrupted：这一轮被停下了，在途的并入项没送到（可以重发）。
	DeliverReasonSessionInterrupted = "session_interrupted"
	// DeliverReasonMachineOffline：电脑不在线（可以重发）。
	DeliverReasonMachineOffline = "machine_offline"
	// DeliverReasonSessionEnded：会话已经结束或不在跑（可以重发，但要先让对话回到进行中）。
	DeliverReasonSessionEnded = "session_ended"
	DeliverReasonTimeout      = "timeout"
	// The prompt was held locally and must be put back at the front of staging.
	DeliverReasonReturnedToStaged = "returned_to_staged"
	DeliverReasonNativeQueued     = "native_queued"
)

// 强制送达之后的结局（只有 Codex）：
const (
	// DeliverReasonForceNotStopped：时限内 Codex 没停下，这条仍在它自己的排队里（Outcome=written）。
	DeliverReasonForceNotStopped = "force_not_stopped"
)

// 送达的类别（TermDeliver.Kind）。
const (
	DeliverKindMessage = ""        // 普通消息（缺省）
	DeliverKindCommand = "command" // 斜杠命令：不开轮、不签发轮次标记，写进去即算送到
	DeliverKindShell   = "shell"   // 用户命令：照常开轮；Text 是 "!命令"，daemon 按家写入
)

// DeliverAttachment 是随消息一起送的附件：Path 是它在智能体所在机器上的绝对路径（上传链路落盘后的结果）。
type DeliverAttachment struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// DeliveryOrigin 说明是谁发起了这次送达：提示只给发起它的那个页面，智能体和系统发起的结果不弹给用户。
type DeliveryOrigin struct {
	Kind      string `json:"kind"` // page | session | system
	PageID    string `json:"pageId,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

const (
	OriginPage    = "page"
	OriginSession = "session"
	OriginSystem  = "system"
)

type TermDeliver struct {
	SessionID   string              `json:"sessionId"`
	DeliveryID  string              `json:"deliveryId"`
	Text        string              `json:"text"`
	Source      string              `json:"source"`
	QueuePolicy string              `json:"queuePolicy,omitempty"`
	Generation  string              `json:"generation,omitempty"`
	Attachments []DeliverAttachment `json:"attachments,omitempty"`
	WhenBusy    string              `json:"whenBusy,omitempty"`
	OnQuestion  string              `json:"onQuestion,omitempty"`
	Initial     bool                `json:"initial,omitempty"`
	// Join —— 忙时「立即发送」：把这段写进当前这一轮，不开新一轮、不等空闲。
	// 只有 relay 确认 daemon 声明了 CapTermDeliverJoinV1 且承载支持并入时才下发；老 daemon 看到它会忽略
	// （结构体多一个未知字段），照旧排在本轮后。
	Join bool `json:"join,omitempty"`
	// NativeQueue is relay-authorized internal communication or explicit immediate input. Busy Codex
	// uses Tab to queue, rather than Enter to steer the current turn.
	NativeQueue bool `json:"nativeQueue,omitempty"`
	// Kind 是这次送达的类别：缺省（空）= 普通消息；command = 斜杠命令（不签发轮次标记、不开轮，
	// 写入后以输入框清空且回显匹配即判 delivered）。
	Kind string `json:"kind,omitempty"`
	// DeadlineInMs 是 relay 发帧那一刻离截止还剩多少毫秒（所有会话均填）。
	// nil：旧 relay，无截止；≤ 0：已到期；> 0：剩余毫秒数。换算用 DeadlineFrom，不减容差。
	DeadlineInMs *int64 `json:"deadlineInMs,omitempty"`
	// Guard —— 无人值守自动续接用。nil = 照旧（等待、暂存草稿、重试）。
	Guard *DeliverGuard `json:"guard,omitempty"`
}

// DeliverGuard 让 daemon 在输入锁内原子核对，条件不满足就直接回 Outcome=failed（终态，不排队重试）。
// 写入之前就能判定的情形一个字节都不写；回显对不上是贴入之后才知道的，此时删掉贴入的那段、不提交，Erased 如实填。
type DeliverGuard struct {
	// NoWait：任何会进入等待的情形（输入框有字、停在菜单上、输入框认不出、前一条未确认、回显对不上）都不等、
	// 不暂存草稿、不提交，Reason 填原等待码。
	NoWait bool `json:"noWait,omitempty"`
	// NoInputAfter：RFC3339Nano。这个时刻之后本会话有过任何输入（键盘、粘贴、其它送达）就拒，Reason=guard_input。
	NoInputAfter string `json:"noInputAfter,omitempty"`
}

type TermDelivered struct {
	Sender            string              `json:"sender,omitempty"`
	SessionID         string              `json:"sessionId"`
	DeliveryID        string              `json:"deliveryId"`
	Outcome           string              `json:"outcome"`
	Reason            string              `json:"reason,omitempty"`
	FailedAttachments []AttachmentFailure `json:"failedAttachments,omitempty"`
	NotSubmitted      bool                `json:"notSubmitted,omitempty"` // 本次事务没写过提交键（Enter / Tab）。
	Erased            bool                `json:"erased,omitempty"`
	// TurnDoneFollows 表示这一轮为什么失败另由 turn.done 带码上报，relay 不按送达原因结束这一轮。
	TurnDoneFollows bool `json:"turnDoneFollows,omitempty"`
	// ReturnedToStaged tells the page the original is already back in staging.
	ReturnedToStaged bool            `json:"returnedToStaged,omitempty"`
	Attempt          int             `json:"attempt,omitempty"`
	Via              string          `json:"via,omitempty"`
	Generation       string          `json:"generation,omitempty"`
	AsFile           []string        `json:"asFile,omitempty"` // 想按图片交付、实际降为文件路径行的附件路径
	Origin           *DeliveryOrigin `json:"origin,omitempty"`
	// FromName / FromRole：来源会话的标题与角色（host / member / session），relay 补；页面据此说「谁发来的」。
	FromName string `json:"fromName,omitempty"`
	FromRole string `json:"fromRole,omitempty"`
	// Receipt 只由 relay 在广播给网页时填：与 MCP 回执同一个名字（pending / waiting / committed / queued / delivered /
	// not_confirmed / failed）。daemon 不填，老 relay 也不会有。
	Receipt string `json:"receipt,omitempty"`
}

type TermDeliveryCancel struct {
	SessionID  string `json:"sessionId"`
	DeliveryID string `json:"deliveryId"`
}

// 附件上限（I31）：网页、relay、daemon 读这一处。单个 50 MB，一次最多 10 个。
const (
	MaxAttachmentBytes   = 50 << 20
	MaxDeliverAttachment = 10
)

// 送达事务的三层时限：锁 < 配对 < 网页等回执。
const (
	TermLockStepTimeout    = 400 * time.Millisecond // 锁内每一步等屏幕变化的上限
	TermLockMax            = 1500 * time.Millisecond
	TermLockCursorStall    = 2500 * time.Millisecond
	DeliverPairTimeout     = 15 * time.Second // 解锁后等原生记录里出现这一条
	DeliverReceiptWait     = 20 * time.Second // 网页等回执
	InterruptConfirmWindow = 20 * time.Second
)

// A delivery lock must finish before its record-pairing deadline.
var _ [DeliverPairTimeout - TermLockMax - TermLockCursorStall - 1]struct{}
