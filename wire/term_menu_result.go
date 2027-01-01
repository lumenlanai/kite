package wire

// 网页点选 / MCP 应答菜单的结局回执：term.menu.select 带 requestId 时，daemon 在按完键（或判定不能按）后回一帧。
// applied 只表示按键序列已写进终端，菜单有没有真的收起以智能体自己的记录为准；failed 的 Reason 是原因码
// （relay / daemon 只回码，不回文案），网页按码查文案、必须有兜底。
const TypeTermMenuResult Type = "term.menu.result"

// CapTermMenuResultV1：daemon 会对带 requestId 的 term.menu.select 回 term.menu.result。旧 daemon 不声明，
// 也从不回——relay 只对声明了的 daemon 等结局，其余照旧直接交付，不让调用方白等一个永远不来的回执。
const CapTermMenuResultV1 = "term.menu-result.v1"

const (
	TermMenuApplied     = "applied"
	TermMenuFailed      = "failed"
	TermMenuUnconfirmed = "unconfirmed" // relay 等不到 daemon 的回执
)

// 原因码。daemon 侧：menu_changed / option_out_of_range / unsupported / write_failed；
// relay 侧：not_found / execution_denied / observe_only / machine_offline / internal。
type TermMenuResult struct {
	SessionID string `json:"sessionId"`
	MenuID    string `json:"menuId,omitempty"`
	RequestID string `json:"requestId"`
	Result    string `json:"result"` // applied / failed / unconfirmed
	Reason    string `json:"reason,omitempty"`
}

// daemon 侧原因码（relay 侧见 TermMenuResult 注释）。
const (
	MenuReasonChanged     = "menu_changed"        // 屏上的菜单已不是点选时的那一张
	MenuReasonOutOfRange  = "option_out_of_range" // 选项编号不在这张菜单里
	MenuReasonUnsupported = "unsupported"         // 这家智能体没有可点的菜单
	MenuReasonWriteFailed = "write_failed"        // 按键没能写进终端
	MenuReasonSessionGone = "session_gone"        // 会话已经不在了
	MenuReasonBusy        = "busy"                // 这个会话的操作队列满了
	MenuReasonAnswerTaken = "answer_taken"        // 这一框已经有人答过了
	MenuReasonNotWritten  = "not_written"         // 答复确定没送到智能体（钩子没收到完整一行），随即换出新卡

	// relay 侧：这一项要用户本人确认过才办，什么都没送出。
	MenuReasonConfirmRequired = "confirm_required"
	// MenuReasonConfirmInvalid / Unavailable：带了确认票但没对上 / 此刻核对不了。都是确定没送出。
	MenuReasonConfirmInvalid     = "confirm_invalid"
	MenuReasonConfirmUnavailable = "confirm_unavailable"

	MenuReasonTextRequired     = "text_required"      // 这一项要填写内容，没带
	MenuReasonTextRejected     = "text_rejected"      // 内容没能写进那一行（或这一项不收内容）
	MenuReasonPicksInvalid     = "picks_invalid"      // 多选的勾选项不对（越界 / 重复 / 空 / 单选带了勾选）
	MenuReasonSubmitNotReached = "submit_not_reached" // 多选勾好了，但没走到提交前的确认页，没有再往下按
)
