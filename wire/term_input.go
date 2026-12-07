package wire

// Optional receipt for native paste/Enter packets. Written means the PTY write
// succeeded, not that the agent has processed the input. No input text is echoed.
const TypeTermInputResult Type = "term.input.result"

// CapTermInputReceiptV1：daemon 会对带 requestId 的 term.input 回 term.input.result。旧 daemon 不声明，
// 也从不回这个结果——relay 只对声明了的 daemon 等回执，其余按「已交给 daemon」直接回 written，
// 不能让它们白等 10 秒再报「没能确认」。
const CapTermInputReceiptV1 = "term.input-result.v1"

type TermInputResult struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
	Result    string `json:"result"` // written / failed / unconfirmed
	Reason    string `json:"reason,omitempty"`
}
