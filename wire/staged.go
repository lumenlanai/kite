package wire

// 忙时暂存：智能体在跑一轮时，网页发的话先存在 relay 里，一轮结束再逐条送。
// 网页与 MCP 看到、改的是同一份列表；帧格式以 apps/kite-web/src/wire/events.ts 为对照逐字段对齐，
// 改一处要改两处（internal/wire/staged_web_test.go 用反射对照）。
const (
	// TypeSessionStaged：relay → web。一个会话的暂存列表整份推送（每次改动都推，不推增量）。
	TypeSessionStaged Type = "session.staged"
)

// StagedMax 是一个会话最多先存几条。网页（events.ts 的 STAGED_MAX）与 relay 读同一个数。
const StagedMax = 20

// 暂存列表的三种模式。
const (
	StagedModeAuto  = "auto"  // 一轮结束送队首一条
	StagedModeHeld  = "held"  // 用户按了停止、或会话续上：留着，不自动送，由用户定
	StagedModeEnded = "ended" // 会话结束：留着的这些没送到，只能复制
)

// 被拒原因码：网页与 MCP 共用一套，网页按码查文案、必有兜底，界面上不出现码本身。
const (
	StagedStale         = "stale"          // 列表版本对不上：另一个页面或智能体先改过了，读最新再来
	StagedFull          = "full"           // 已经存了 StagedMax 条
	StagedSent          = "sent"           // 这一条已经写进终端
	StagedVoid          = "void"           // 这一条已被合并掉
	StagedMissing       = "missing"        // 没有这一条
	StagedEditing       = "editing"        // 这一条正在编辑
	StagedMixedMentions = "mixed_mentions" // 不同占位语义的正文不能合并
	StagedTooFew        = "too_few"        // 合并至少要两条
	StagedEmpty         = "empty"          // 空消息不收
	StagedNotHeld       = "not_held"       // 没有处在停止状态，不用恢复
	StagedEnded         = "ended"          // 会话已结束
)

// StagedItem 是列表里的一条。
type StagedItem struct {
	// ID 同时是送达的幂等键：编辑不换，合并出来的那条是新的。
	ID   string `json:"id"`
	Text string `json:"text"`
	// DisplayText 是最终送达的正文；ExpandMentions 决定 Text 中的占位是否有提及语义。
	DisplayText    string              `json:"displayText"`
	ExpandMentions bool                `json:"expandMentions"`
	Attachments    []DeliverAttachment `json:"attachments,omitempty"`
	At             int64               `json:"at"`
	// From 是经 MCP 带「等这一轮结束」发来的那个会话；FromName 是它给人看的名字（拿不到就缺省）。
	From     string `json:"from,omitempty"`
	FromName string `json:"fromName,omitempty"`
	// FromRole 是发来的那个会话在行动里的角色（orchestrator 主持 / worker 成员），不在行动里就缺省。
	FromRole string `json:"fromRole,omitempty"`
	// Editing 为真表示有页面正拿着这条的编辑租约；LeaseUntil（毫秒）是租约到期时刻。
	Editing    bool  `json:"editing,omitempty"`
	LeaseUntil int64 `json:"leaseUntil,omitempty"`
}

// StagedList 是 session.staged 帧的载荷，也是 GET /v1/sessions/:id/staged 的回包。
type StagedList struct {
	SessionID string `json:"sessionId"`
	// Rev 是列表版本，每个改动都要带；对不上就拒（stale）。
	Rev         uint64 `json:"rev"`
	Mode        string `json:"mode"`
	Busy        bool   `json:"busy"`
	SendNow     bool   `json:"sendNow"`
	SendNowMode string `json:"sendNowMode,omitempty"`
	// SendNowInTurn 与 SendNowMode 成对，含义见 RuntimeOptions。
	SendNowInTurn bool   `json:"sendNowInTurn,omitempty"`
	WaitFor       string `json:"waitFor,omitempty"`
	UpdateUntil   int64  `json:"updateUntil,omitempty"`
	// Owed 为真：轮结束时队首在编辑，欠着一次送出，保存或取消编辑后补送。
	Owed  bool         `json:"owed,omitempty"`
	Items []StagedItem `json:"items"`
	// UndoMerged 是刚合并出来的那条的编号：有值才能撤销紧挨着的这一步合并。
	UndoMerged string `json:"undoMerged,omitempty"`
	Max        int    `json:"max"`
}
