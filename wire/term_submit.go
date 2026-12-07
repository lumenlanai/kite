package wire

// 提交一段文字到交互终端并核实（追加-3，10-13 实撞：给忙碌的 Claude Code 会话发单行长文本，回车被当成换行，
// 文字留在输入框里、回执却写 submitted:true）。
//
// 老做法由 relay 在两帧 term.input 之间计 80ms 的停顿，经公网和 daemon 转发后高负载下停顿消失，TUI 一次读到
// 「正文 + \r」。新做法把整件事交给 daemon：正文写进 PTY → 在本地等回显（停顿随回显速度拉长，设上限）→ 再写 \r →
// 读屏确认输入框已清空；回车没生效时只补一次（输入框里是别人的草稿时绝不补）。结果经 term.submit.result 回给 relay。
const (
	// CapTermSubmitV1：daemon 认得 term.submit，会自己计停顿并读屏确认。旧 daemon 不声明，relay 回落到旧做法。
	CapTermSubmitV1 = "term.submit.v1"

	TypeTermSubmit       Type = "term.submit"
	TypeTermSubmitResult Type = "term.submit.result"
)

// 提交结果。confirmed：输入框已清空（正文离开了输入框）；unconfirmed：回车写了但输入框里仍是本次正文，
// 如实说没能确认；sent：写了，但这家智能体的屏幕认不出输入框，无从确认（旧语义）；failed：没写成。
const (
	TermSubmitConfirmed   = "confirmed"
	TermSubmitUnconfirmed = "unconfirmed"
	TermSubmitSent        = "sent"
	TermSubmitFailed      = "failed"
)

// TermSubmit：relay → daemon。Text 是原文（relay 已拒绝 ESC / NUL / 裸 CR），粘贴标记由 daemon 按终端当前模式加。
// Generation 是 relay 为这次提交预先签发的一轮；daemon 只在确认（或无法确认）之后才登记它。
type TermSubmit struct {
	SessionID  string `json:"sessionId"`
	RequestID  string `json:"requestId"`
	Text       string `json:"text"`
	Generation string `json:"generation,omitempty"`
}

// TermSubmitResult：daemon → relay。Generation 非空 = daemon 已登记这一轮；为空 = 没有新的一轮（relay 取消预签发的边界）。
type TermSubmitResult struct {
	SessionID  string `json:"sessionId"`
	RequestID  string `json:"requestId"`
	Submit     string `json:"submit"`
	Retried    bool   `json:"retried,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Generation string `json:"generation,omitempty"`
}
