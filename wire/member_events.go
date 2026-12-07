package wire

const (
	CapMemberEventsV1            = "member.events.v1"
	TypeMemberNotice        Type = "member.notice"
	TypeMemberNoticeReceipt Type = "member.notice.receipt"
	TypeSessionQuiet        Type = "session.quiet"
	// TypeSessionModelSignal carries model-side signals independent of turn completion (daemon→relay).
	TypeSessionModelSignal Type = "session.model_signal"
)

// SessionModelSignal.Signal 取值。
const (
	ModelSignalReviewCapacity = "review_capacity" // 自动审批服务撞容量上限，动作没执行
	ModelSignalReviewDeadline = "review_deadline" // 自动审批没在时限内完成
	ModelSignalLoginOK        = "login_ok"
)

type MemberNoticeEntry struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type MemberNotice struct {
	Entries    []MemberNoticeEntry `json:"entries,omitempty"`
	Generation string              `json:"generation,omitempty"`
	// Join：收件对话这一轮还在跑，提醒沿用当前这一轮的代际写进去，交给终端自己排队（不等这一轮结束）。
	// NativeQueue：同时允许走智能体原生排队（Codex queue）。旧 daemon 不认这两项，照旧回 busy 等空闲。
	Join        bool   `json:"join,omitempty"`
	NativeQueue bool   `json:"nativeQueue,omitempty"`
	SessionID   string `json:"sessionId"`
	NoticeID    string `json:"noticeId"`
	Text        string `json:"text"`
}
type MemberNoticeReceipt struct {
	Generation string `json:"generation,omitempty"`
	SessionID  string `json:"sessionId"`
	NoticeID   string `json:"noticeId"`
	Status     string `json:"status"` // injected | busy | draft | unknown_screen | ended | failed | unconfirmed（注入后读屏仍是草稿）
}
type SessionQuiet struct {
	SessionID string `json:"sessionId"`
	Since     string `json:"since"`
	Quiet     bool   `json:"quiet"`
}

type SessionModelSignal struct {
	SessionID string `json:"sessionId"`
	Vendor    string `json:"vendor"`
	Signal    string `json:"signal"`
	At        string `json:"at"`
}
