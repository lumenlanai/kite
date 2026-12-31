package wire

const (
	// CapMenuApprovalV1：电脑端（hello.Caps）给审批菜单打 approval 标记；服务端（hello.ack.Caps）认得这个标记。
	// 电脑端没收到服务端的声明时，被收起的确认框仍按认不出处理（菜单帧不带可点项）。
	CapMenuApprovalV1 = "menu.approval.v1"
	// CapDeviceConfirmV1：应用的长连接（caps=…）认得 confirm_required 等原因码；没声明的旧应用收到的是 execution_denied。
	CapDeviceConfirmV1 = "device_confirm.v1"
)

// 审批框的风险，开卡时定下，之后不变。
const (
	ApprovalRiskNormal  = "normal"
	ApprovalRiskHigh    = "high"
	ApprovalRiskUnknown = "unknown" // 没认出警示区
)

// TermApproval 是命令审批框的标记。
type TermApproval struct {
	Risk string `json:"risk"`
	// OwnerOnly：只能由用户本人回答（风险不是 normal，或这一框被终端收起过）。
	OwnerOnly bool `json:"ownerOnly"`
	// DenyIndex 是「拒绝」那一项的编号；认不准时不带。
	DenyIndex *int `json:"denyIndex,omitempty"`
}

// TermMenuOption 是探测到的菜单项。Index 从 0 开始，按渲染顺序排列。
// Key=可直接按下跳选的字符（编号菜单为 "1".."9"，箭头菜单为 ""）；Label=去 ANSI 后的可读文案。
type TermMenuOption struct {
	Index int    `json:"index"`
	Key   string `json:"key,omitempty"`
	Label string `json:"label"`
	// Kind：free_text=自由输入行（点它要带 text）；chat=「聊聊这个问题」（作废提问、回到输入框）；
	// submit=多选的提交行（不单独点选，由 picks 一次答完）；普通选项为空。旧网页不认就当没有这几行。
	Kind string `json:"kind,omitempty"`
	// Checked：多选里此刻是否已勾上。
	Checked bool `json:"checked,omitempty"`
	// Widens：「以后不再询问」这类扩大后续权限的项；智能体不能代点。
	Widens bool `json:"widens,omitempty"`
}

// TermMenu 描述 daemon 从交互式终端探测到的菜单，实时转发且不持久化。
// 借用与 QuestionOption 同形态便于 web 复用 chips 渲染。
type TermMenu struct {
	SessionID string `json:"sessionId"`
	// MenuID 是 style + prompt + 各 option.Label 的稳定短哈希（fnv64a hex）：web 回选时带回，daemon 注入前
	// 重探校验，防对已变更/消失的菜单误注入（stale guard）。
	MenuID string `json:"menuId"`
	// Style: "numbered"=编号菜单（按数字跳选）；"arrow"=箭头高亮菜单（按方向键移动高亮）。
	Style   string           `json:"style"`
	Prompt  string           `json:"prompt,omitempty"`
	Options []TermMenuOption `json:"options"`
	// HighlightIndex 当前高亮项（arrow 风格用于算方向键步数）；未知/编号风格为 -1。
	HighlightIndex int `json:"highlightIndex"`
	// Multi：多选题。答的时候带 picks（勾选的选项编号），不逐项点选。
	Multi bool `json:"multi,omitempty"`
	// Approval：有它表示这是一个命令审批框，没有表示普通提问或其他菜单。只在电脑端产生，服务端原样转发。
	Approval *TermApproval `json:"approval,omitempty"`
	// ConvMenuID 是同一框在对话里那张确认卡的编号（conv:<代>:<签名>，签名按完整命令或工具参数算，与 MenuID 不同）。
	// 电脑端对得上记录时才带；服务端靠它认出点卡和点菜单是同一框。
	ConvMenuID string `json:"convMenuId,omitempty"`
}
