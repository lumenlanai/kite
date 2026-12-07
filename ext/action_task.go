package ext

import "time"

// AgentTask is the relay's persisted action record.
type AgentTask struct {
	GovernanceJSON    string
	Origin            string
	LaunchClient      string
	LaunchRequestHash string `json:"-"`
	LaunchPending     bool   `json:"-"`
	ID                string
	Owner             string
	TitleCustom       bool `json:"-"`
	Title             string
	MainSessionID     string
	// 主对话用的智能体与思考深度（Effort 空 = 智能体默认）。交接新开的继任主对话沿用同一深度。
	Agent  string
	Effort string
	// Model：主对话用的模型，空 = 智能体默认；交接新开的继任主对话沿用。
	Model     string
	CreatedAt time.Time
	UpdatedAt time.Time
	// 结束由用户、智能体或空行动扫描持久化；自动收尾使用 sessions_ended。
	// 尚未落库时，taskStatusOf 仍可根据成员现状推导显示状态。
	EndedAt *time.Time
	// HistoryAt 是历史分组的排序键：结束时 = 结束时间，打开时 = 打开时刻；
	// 起止时间一个字不动（R5）。nil = 旧行未回填（按 ended_at 读）。
	HistoryAt *time.Time
	EndReason string
	EndNote   string
	EndedBy   string
	// Record 是结束时写下的行动记录（taskRecordDoc 的 JSON）：收尾记录、它从哪来、提取出的产出。
	Record string

	// ── 行动代号与档案。Codename 为空时是普通陪同行动，以下字段不起作用。──
	Codename      string // 展示写法
	CodenameKey   string // 规范化后的比较键；(owner, key) 永久唯一，真相在 agent_task_codenames
	State         string // draft / active / unhosted / ended（只对带代号的行动有意义）
	Brief         string // 一句话简介 ≤ 120 字
	GoalDocPath   string // 档案里「目标」文件的路径
	LaunchJSON    string // 启动设定（建议的机器、目录、智能体、模型、深度），「继续」对话框按它预填
	DossierRev    uint64 // 档案变更游标，只增；并发核对本次触及对象的 rev
	BriefRev      uint64
	LaunchRev     uint64
	CodenameRev   uint64
	GovernanceRev uint64
	RefsPrunedRev uint64 `json:"-"`
	// NoticeCursor：成员事件已经交给主对话的游标；新主对话第一次不带游标等事件时从这里开始，没人主持期间的事件一条不漏。
	NoticeCursor uint64
	// UnhostedAt 进入「没人主持」的时刻；UnhostedRemindedAt 是 24 小时提醒发出的时刻（只提醒一次）。
	UnhostedAt         *time.Time
	UnhostedRemindedAt *time.Time
	// DeletedAt：草稿被删除（软删除）；代号保留 30 天后才释放。
	DeletedAt *time.Time
}

const ActionStateEnded = "ended"

// CodenameState reports the lifecycle state for a named action.
func (t AgentTask) CodenameState() string {
	if t.Codename == "" {
		return ""
	}
	if t.DeletedAt != nil {
		return ActionStateEnded
	}
	if t.EndedAt != nil {
		return ActionStateEnded
	}
	switch t.State {
	case ActionStateDraft, ActionStateUnhosted, ActionStateActive, ActionStateEnded:
		return t.State
	}
	return ActionStateActive
}
