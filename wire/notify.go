package wire

import (
	"encoding/json"
	"time"
)

// 站内信 / 通知中心 wire 帧。复用 web↔relay 既有 WS 连接（终端字节那条），
// **只加帧类型、不新开连接**。三条下行帧：
//   - notification.new          —— 在线即插入一条新通知（角标乐观 +1，web 端 store 直接插条目）。
//   - notification.unread-count —— 权威未读计数纠偏（DB 权威，WS 仅加速；web 每次重连主动 refetch 纠 stale）。
//   - notification.read-state   —— 任一客户端成功置读后的条目范围 + 同时刻权威未读，供 App/Web 双向收敛。
//
// 红线：未读计数 DB 权威、WS 仅加速。notification.new 只做乐观插入，真未读数永远以
// notification.unread-count（或 REST /unread-count）为准；二者不一致时以计数帧为准。
const (
	TypeNotificationNew    Type = "notification.new"
	TypeNotificationUnread Type = "notification.unread-count"
	TypeNotificationRead   Type = "notification.read-state"
	// TypeNotificationReceived —— web → relay：「这条 notification.new 我收到了」。
	// 它不是已读，只是回执：relay 据此把 agent 的申请从「存下来了」升级为「已经到人眼前了」。
	TypeNotificationReceived Type = "notification.received"
	// TypeInboxSurfaced —— web → relay：「这一张待看记录的提醒真的出现在用户屏幕上了」（第二步数据合并起，取代 notification.received
	// 对调试页请求的回执）。只在顶栏入口实际播了到达提示、或牌堆把这一张翻到了顶上这两种渲染回调里发；
	// 标签页标题的数字变化、窄屏前台只改了标题都不算。只接受非委托的网页登录连接，且只收 vw_ 开头的编号。
	TypeInboxSurfaced Type = "inbox.surfaced"
)

// InboxSurfaced 是 inbox.surfaced 帧载荷。
type InboxSurfaced struct {
	ID string `json:"id"`
}

// NotificationReceived 是 notification.received 帧载荷。
type NotificationReceived struct {
	ID string `json:"id"`
	// Shown —— 这条通知要弹提示卡时（调试页请求），网页是否真的把卡显示出来了：窄屏不挂卡、
	// 标签页在后台都算没显示。缺省（旧网页 / 不弹卡的通知）按「收到」处理。
	Shown *bool `json:"shown,omitempty"`
}

// NotificationTarget is the navigation contract shared by notifications and outbound links.
// It identifies an object; it never authorizes an action on that object.
type NotificationTarget struct {
	BotID           string `json:"botId,omitempty"`
	Kind            string `json:"kind"`
	ContainerID     string `json:"containerId,omitempty"`
	Tab             string `json:"tab,omitempty"`
	MachineID       string `json:"machineId,omitempty"`
	SessionID       string `json:"sessionId,omitempty"`
	ActionProjectID string `json:"actionProjectId,omitempty"`
	DecisionID      string `json:"decisionId,omitempty"`
	ViewID          string `json:"viewId,omitempty"`
	AskID           string `json:"askId,omitempty"`
	Section         string `json:"section,omitempty"`
	NotificationID  string `json:"notificationId,omitempty"`
	RunID           string `json:"runId,omitempty"`
	// SecretRequestID 是「密钥」页里的一条密钥请求（汇流 KY）。
	SecretRequestID string `json:"secretRequestId,omitempty"`
	SeriesID        string `json:"seriesId,omitempty"`
	WorkID          string `json:"workId,omitempty"`
}

// NotificationRecord 是一条个人通知（fan-out-on-write，迁移 0020 notifications 表一行）。
type NotificationRecord struct {
	ID          string              `json:"id"`
	AccountID   string              `json:"-"` // 拥有者（actor）；不下发给前端（前端只看自己的）
	Type        string              `json:"notifType"`
	Category    string              `json:"category"`
	Title       string              `json:"title"`
	Body        string              `json:"body,omitempty"`
	Payload     json.RawMessage     `json:"payload,omitempty"`
	Target      *NotificationTarget `json:"target,omitempty"`
	ActionState string              `json:"actionState,omitempty"`
	Urgent      bool                `json:"urgent"`
	DedupeKey   string              `json:"-"` // 站内 / 邮件共用去重键；不下发
	ReadAt      *time.Time          `json:"readAt,omitempty"`
	CreatedAt   time.Time           `json:"createdAt"`
}

// NotificationNew 是 notification.new 帧载荷：一条新通知的展示态（camelCase 对前端契约）。
// Payload 与同账号 REST 列表保持同构，供在线乐观条目立即执行会话深链；DedupeKey 等内部字段仍不下发。
type NotificationNew struct {
	ID          string              `json:"id"`
	Type        string              `json:"notifType"`
	Category    string              `json:"category"`
	Title       string              `json:"title"`
	Body        string              `json:"body,omitempty"`
	Payload     json.RawMessage     `json:"payload,omitempty"`
	Target      *NotificationTarget `json:"target,omitempty"`
	ActionState string              `json:"actionState,omitempty"`
	Urgent      bool                `json:"urgent,omitempty"`
	CreatedAt   time.Time           `json:"createdAt"`
}

// NotificationUnread 是 notification.unread-count 帧载荷：权威未读计数（DB 真值）。
//   - Total      —— 个人未读 + 命中受众的未读公告（lazy 合并）。
//   - ByCategory —— 各分类未读（session/system/share/security（旧客户端按协商合并 session 到 system）），渲染子角标。
//   - Urgent     —— 是否存在安全 / 账单失败类未读（web 据此红点 vs 中性点）。
type NotificationUnread struct {
	Total      int            `json:"total"`
	ByCategory map[string]int `json:"byCategory"`
	Urgent     bool           `json:"urgent"`
}

// NotificationReadState 是 notification.read-state 帧载荷。Target 仅取 notification / announcement：
//   - 单条个人通知或公告：ID 非空、All=false；
//   - 个人通知批量置读：Target=notification、All=true，Category 空表示全部分类。
//
// Unread 与该次持久写在同一 handler 内随后重算，是 DB 权威快照。旧客户端忽略本帧仍会收到兼容的
// notification.unread-count；新客户端可同时收敛列表条目与红点，不必猜“下降的是哪一条”。
type NotificationReadState struct {
	ChangeID string `json:"changeId"`
	Target   string `json:"target"`
	ID       string `json:"id,omitempty"`
	All      bool   `json:"all,omitempty"`
	// Refresh 提示重拉列表；旧端忽略它，仍应用 unread，重开列表时收敛。
	Refresh  bool               `json:"refresh,omitempty"`
	Category string             `json:"category,omitempty"`
	Unread   NotificationUnread `json:"unread"`
}
