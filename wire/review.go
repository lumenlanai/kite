package wire

import "time"

// review.go —— agent 阻塞信号 wire 帧。
//
// 背景：真 TUI 转向后 PTY 只有渲染好的终端字节，permission.request/question.request/turn.done
// 只有已弃用的 headless adapter 发——relay/web 无从得知「agent 正卡着等人」。本文件补三条通路：
//
//  1. **主路 · MCP 评审通道**（用户 2026-07-15 拍板「让原本需终端触发的评审操作变为调 kite 的 MCP
//     通知真的用户」）：agent 在语义检查点主动调 request_review（daemon MCP 工具面）→
//     review.request 上行 → relay 落 pending + 锁屏推送 → 用户在 web 答复 → review.response 回流
//     → MCP 工具返回答案、agent 续跑。**合作式、opt-in**——不解析 PTY 协议、不恢复强制逐条审批卡。
//  2. **兜底 · 会话阻塞信号**（session.blocked）：daemon 周期探测「卡在原生提示符」（awaitingInput
//     屏上菜单 = 活性判据）+ Claude transcript 尾部未配对 tool_use（= 语义：卡在什么工具上），上行
//     点亮牵丝金「等审批」灯。当前 Claude/Kimi 有可靠探测器；其余无信号时不臆造（红线 G1）。
//
// 红线：评审超时**诚实报超时、绝不默认放行**（G1）；OriginActor/MachineID 为 daemon 自报，relay
// 一律以认证连接登记身份为准（同 attach.* / remote.* 帧）。
const (
	// TypeReviewRequest —— agent 调 request_review 发起评审（daemon→relay，上行）。
	TypeReviewRequest Type = "review.request"
	// TypeReviewCancel —— 发起方撤销待评审（daemon→relay，上行）：发起侧等待窗超时 / 会话结束，
	// relay 据此清 pending、通知 web 收卡（不留幽灵卡）。
	TypeReviewCancel Type = "review.cancel"
	// TypeReviewResponse —— 用户答复评审（web→relay→daemon，下行回流）。
	TypeReviewResponse Type = "review.response"
	// TypeReviewResolved —— 一条评审已终结（relay→web，下行推送）：answered / timeout / cancelled，
	// 多端同步收卡（他端已答 / 发起方已撤，各端即时出队）。
	TypeReviewResolved Type = "review.resolved"
	// TypeReviewDelivered —— 一条已答复的待决项在发问会话里送到了哪儿（daemon→relay，上行）：
	// via=waiter（发问的那次调用还在等，直接交给它）/ inject（等待已结束，作为一条带来源标注的输入送进
	// 会话）/ none（会话已不在，没能送进去；答复仍可经 get_decision / wait_events 取到）。
	TypeReviewDelivered Type = "review.delivered"
	// TypeDecisionUpdated —— 待决项新增或状态变化（relay→web，按账号广播）：载荷是网页的待决项视图
	// 网页重连后以 GET /v1/decisions 纠偏，帧只做加速。
	TypeDecisionUpdated Type = "decision.updated"
	// TypeSessionBlocked —— 会话阻塞信号（daemon→relay，上行）：awaitingInput 活性 + transcript 语义
	// 的合成判据翻转时上报（true=卡着等人 / false=解除），relay 据此点亮/熄灭「等待中」灯。
	TypeSessionBlocked Type = "session.blocked"
)

// 评审终态（review.resolved.status，跨语言稳定字符串）。
const (
	ReviewStatusAnswered  = "answered"  // 用户已答复（answer 有值）
	ReviewStatusTimeout   = "timeout"   // 发起方等待窗超时，未获答复（诚实降级，绝不默认放行）
	ReviewStatusCancelled = "cancelled" // 发起方撤销（会话结束等）

	// 持久待决项的两种「没有答复就结束」：显式过期（发问时给了期限）与撤回（发问方或用户本人
	// 撤下）。二者都**不是拒绝**——拒绝是用户的一种答复，落在 answered 里。
	ReviewStatusExpired   = "expired"
	ReviewStatusWithdrawn = "withdrawn"
	// ReviewStatusPending —— 仍在等用户答复（request_review 同步等待到点时返回它，不是失败）。
	ReviewStatusPending      = "pending"
	ReviewStatusRoutedToHost = "routed_to_host"
)

// 已答复待决项送进发问会话的方式（review.delivered.via）。
const (
	ReviewDeliveredWaiter = "waiter"
	ReviewDeliveredInject = "inject"
	ReviewDeliveredNone   = "none"
)

// ReviewSyncWaitMax 是 request_review 单次同步等待的上限。
//
// 🔴 必须低于 MCP 客户端自己的单次调用上限（Claude Code 实测约 11 分钟）：超过它，客户端先把调用掐断，
// 智能体拿到的是一个传输错误，之后用户的答复就再也找不到人——那正是 1.30.4 F13 的形态。
// 到点返回 pending（「仍在等」），待决项本身不过期。
const ReviewSyncWaitMax = 9 * time.Minute

// ReviewDefaultSyncWait 是不传等待时长时的单次同步等待。
const ReviewDefaultSyncWait = 8 * time.Minute

// ReviewRequest —— agent 主动请求用户评审（daemon→relay）。
//
// 语义是「问真人一个问题并等答案」：question 必填；options 可选（给用户可点选的候选，用户也可自由
// 输入）；context 可选（agent 附的背景，展示给用户）。TimeoutMs 是**发起方**的等待窗（daemon 侧权威
// 超时）；ExpiresAt 由 relay 收帧时按本地钟推算填入（供 web 倒计时，避免 daemon/web 钟偏斜）。
type ReviewRequest struct {
	ReqID     string       `json:"reqId"`
	MachineID string       `json:"machineId,omitempty"` // relay 补全（以连接登记为准），便于 web 关联
	SessionID string       `json:"sessionId,omitempty"` // 发起会话（MCP 桥按会话绑定注入；空=未知会话）
	Question  string       `json:"question"`
	Options   []string     `json:"options,omitempty"`
	Context   string       `json:"context,omitempty"`
	Brief     *ReviewBrief `json:"brief,omitempty"`
	TimeoutMs int64        `json:"timeoutMs,omitempty"`
	ExpiresAt *time.Time   `json:"expiresAt,omitempty"` // relay 填（relay 钟），web 据此倒计时

	// Persistent：这是一条持久待决项。发起方的同步等待到点**不撤销**它（不发
	// review.cancel），它一直挂在用户的待决队列里，直到用户答复、发问方撤回，或到了 ExpireAfterMs 给的期限。
	// 老 daemon 不带此字段：沿用「等待窗到点即撤销」的旧语义。
	Persistent bool `json:"persistent,omitempty"`
	// ExpireAfterMs 是发问方显式给的期限（从发起起算）；0 = 不过期，等到答复或撤回为止。
	ExpireAfterMs int64 `json:"expireAfterMs,omitempty"`
	// CreatedAt 由 relay 收帧时填（relay 钟），上行帧不带。
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

type ReviewBrief struct {
	Points []ReviewPoint `json:"points"`
}

type ReviewPoint struct {
	Point     string   `json:"point"`
	Recommend string   `json:"recommend"`
	Basis     []string `json:"basis"`
}

// ReviewAnswer —— 用户对评审的答复（web→relay→daemon，帧类型 review.response）。
// Answer 是答复原文：点选选项时为该选项文本，自由输入时为输入原文。
type ReviewAnswer struct {
	SubmissionID string `json:"submissionId,omitempty"`
	ReqID        string `json:"reqId"`
	SessionID    string `json:"sessionId,omitempty"`
	Answer       string `json:"answer"`
	// Error 非空表示这条求助**没有送到人手上**（例如行动收件箱拒收），Answer 里是同一句话的
	// 人读版本（给不认识这个字段的旧 daemon 看）。收到它的一端要把它当错误交给调用方，
	// 绝不能当成用户的答复（此前拒收只在 relay 记一行 warn，执行体白等到超时）。
	Error string `json:"error,omitempty"`

	// Status 为空或 answered = 用户答复了；expired / withdrawn = 待决项没有答复就结束了
	// （不是拒绝）。老 daemon 不认这个字段——relay 只在 answered 时给老 daemon 发帧。
	Status string `json:"status,omitempty"`
	// Inject = true：发问的那次调用若已不在等，把 InjectText 作为一条输入送进发问会话（带来源标注，
	// 由 relay 定稿），送完回 review.delivered。relay 只在没有别的等待方接走这条答复时置 true。
	Inject     bool   `json:"inject,omitempty"`
	InjectText string `json:"injectText,omitempty"`
}

// ReviewDelivered —— 已结束的待决项在发问会话里的送达回执（daemon→relay，帧类型 review.delivered）。
type ReviewDelivered struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId,omitempty"`
	Via       string `json:"via"` // waiter | inject | none
	// Reason 只在 via=none 时有：session_gone（会话已不在）/ not_tui（不是交互会话）/ inject_failed。
	Reason string `json:"reason,omitempty"`
}

// ReviewCancel —— 发起方撤销待评审（daemon→relay，帧类型 review.cancel）。
type ReviewCancel struct {
	ReqID  string `json:"reqId"`
	Reason string `json:"reason,omitempty"` // timeout | session-ended
}

// ReviewResolved —— 一条评审已终结（relay→web，帧类型 review.resolved）。
type ReviewResolved struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId,omitempty"`
	Status    string `json:"status"`           // answered | timeout | cancelled | expired | withdrawn
	Answer    string `json:"answer,omitempty"` // status=answered 时的答复原文（多端同步显示）
}

// SessionBlocked —— 会话阻塞信号（daemon→relay，帧类型 session.blocked）。
//
// Blocked=true 的判据（daemon 侧）：屏尾探出 vendor 官方结构化菜单（awaitingInput，活性 =「卡着」
// 而非「在跑」）；Claude 另可用 transcript 尾部未配对 tool_use 补充 Tool（语义 =「卡在什么上」，可空）。
// 长命令在跑（有未配对 tool_use 但屏上无菜单）**不报**——
// 误报会点亮假灯，宁可不报。
type SessionBlocked struct {
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"` // relay 补全
	Blocked   bool   `json:"blocked"`
	Tool      string `json:"tool,omitempty"`   // 未配对 tool_use 工具名（如 AskUserQuestion / Bash），可空
	Source    string `json:"source,omitempty"` // menu | menu+transcript（判据来源，审计/调试用）
	// Detail 是等待内容的简短摘要（菜单 prompt / hook message / OSC9 动态内容），daemon 侧已
	// 单行化+截断；relay 推送前再过 redact。空 = 无可用摘要，各端用回落文案。
	Detail string `json:"detail,omitempty"`
}
