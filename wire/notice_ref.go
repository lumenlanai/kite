package wire

// 通知背后的编号种类。取值是封闭的：网页遇到不认识的取值就不画，工具照原样返回。
const (
	NoticeRefSession      = "session"       // 对话（s_…）
	NoticeRefAction       = "action"        // 会话（tk_…）
	NoticeRefDecision     = "decision"      // 待决项（dc_ / ap_ / cc_ …）
	NoticeRefSubmission   = "submission"    // 交审（sb_…）
	NoticeRefIntake       = "intake"        // 插单（in_…）
	NoticeRefCriterion    = "criterion"     // 达成条件（c_…）
	NoticeRefEventCursor  = "event_cursor"  // 成员动静的事件游标，只给智能体
	NoticeRefDigestCursor = "digest_cursor" // 行动摘要的游标，只给智能体
)

// NoticeRef 是一条通知背后的一个编号。通知正文里不再写编号；编号随这个结构送到网页（对话页的小标签）
// 和智能体（get_notice_refs）。
type NoticeRef struct {
	Kind   string `json:"kind"`             // 见上面的常量，取值封闭
	ID     string `json:"id"`               // 编号原文（s_… / tk_… / dc_… / 游标数字…）
	Label  string `json:"label,omitempty"`  // 给人看的名字：对话标题、会话代号、问题摘要；不含编号，可以为空
	Parent string `json:"parent,omitempty"` // 所属会话（tk_…）：只有 submission / intake / criterion 填，网页据此知道去哪
}

// NoticeRefDrawn 说明这一种编号在网页上画不画小标签：游标类只给智能体看。
func NoticeRefDrawn(kind string) bool {
	switch kind {
	case NoticeRefSession, NoticeRefAction, NoticeRefDecision, NoticeRefSubmission, NoticeRefIntake, NoticeRefCriterion:
		return true
	}
	return false
}

// NoticeRefKnown 说明 kind 是不是封闭取值里的一种（仓储入口按它校验）。
func NoticeRefKnown(kind string) bool {
	return NoticeRefDrawn(kind) || kind == NoticeRefEventCursor || kind == NoticeRefDigestCursor
}
