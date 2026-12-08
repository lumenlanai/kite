// Package notify 是云鸢站内信 / 通知中心的领域核心：个人通知 fan-out-on-write、
// 系统公告广播（lazy 物化）、未读计数、已读态。存储与推送都抽成接口（Store / Pusher），
// 由 relay（package main）注入 MySQL 实现 + WS 推送实现——本包不依赖 sql / wire / gin，可独立单测。
//
// 一致性红线（fleet-authoritative 教训直接套）：
//   - DB 是未读数唯一权威，WS（Pusher）仅加速；
//   - 离线 / 关 web 期间事件全落库（Store.Insert），下次拉取补齐，不依赖 WS 重放；
//   - 越权读 / 写他人通知一律由调用方 owner 守门（account_id 即 actor），不在本包放行。
package notify

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// Category 是给人的通知分类；会话与智能体动态独立于系统公告。
type Category string

const (
	CategorySession Category = "session" // 会话与智能体动态
	// CategoryLegacySystem 仅供旧客户端查询：合并 system + session，不是可投递分类。
	CategoryLegacySystem Category = "legacy-system"
	CategorySystem       Category = "system"   // 系统公告 tab：只收运营公告（lazy 合并的公告行）；别的类型一律不许落到这里
	CategoryShare        Category = "share"    // 机器分享 tab（有人分享机器 / 分享被收回）
	CategorySecurity     Category = "security" // 安全 tab（新设备登录 / 越权拦截）
	// CategoryOther 没有明确归属的通知。系统公告只收运营公告，其余都不许落到 system：
	// 类型认不出、调用方没写分类、写了非法分类，一律进这里（「其他」页签）。
	CategoryOther Category = "other"
)

// AllCategories 是渲染 tab / 计数遍历用的固定顺序分类集。
var AllCategories = []Category{CategorySession, CategorySystem, CategoryShare, CategorySecurity, CategoryOther}

// Valid 报告分类是否合法（非法 → 按类型归位，见 ResolveCategory，绝不回落 system）。
func (c Category) Valid() bool {
	switch c {
	case CategorySession, CategorySystem, CategoryShare, CategorySecurity, CategoryOther:
		return true
	}
	return false
}

// Matches 统一内存与 MySQL 查询的旧客户端分类视图。
func (c Category) Matches(actual Category) bool {
	return c == "" || c == actual || (c == CategoryLegacySystem && (actual == CategorySystem || actual == CategorySession))
}

// ActionState 是操作型通知的处理态：处理后转「已处理」灰态**不消失**（留痕、不删数据）。
type ActionState string

const (
	ActionNone      ActionState = ""          // 非操作型（无行内 CTA）
	ActionPending   ActionState = "pending"   // 待处理（如 share.granted：可「接受」）
	ActionAccepted  ActionState = "accepted"  // 已接受（卡片转灰、CTA 收起）
	ActionDismissed ActionState = "dismissed" // 已忽略
)

// 常用通知类型（type 列；urgent 判定 + 邮件渠道分工据此）。
const (
	// agent 想让你看一眼某台机器上某个端口的调试页。它只能申请——开不开由你点。
	TypeDebugTunnelAsk      = "debug.tunnel.ask"
	TypeShareGranted        = "share.granted"         // 有人把机器分享给你（操作型：可接受）
	TypeSecurityCrossTenant = "security.cross_tenant" // 越权操控他人机器被拦
	TypeTurnDone            = "turn.done"             // agent 一轮完成（信息类；每一轮独立留痕）
	TypeSessionDone         = "session.done"          // agent 会话进程结束（信息类；durable delivery 幂等）
	TypeLaneStarted         = "session.lane_started"  // 有主持的行动里开了新的分路（信息类；按会话幂等，不受成员静默影响）
	TypeSessionBlocked      = "session.blocked"       // 会话等待用户处理（操作类；文案由 attentionKind 统一生成）
	TypeAgentNotice         = "agent.notice"          // 会话里的智能体主动告诉你的进展 / 完成 / 卡住（notify_user）
	TypeCreateJobDone       = "create.job_done"
	TypeCreateJobFailed     = "create.job_failed"
	TypeDecisionRequested   = "decision.requested" // 智能体请你决定一件事（持久待决项；操作类）
	// TypeActionDecisionRequested —— 行动项目的领队在等用户决定（操作类）。此前这类等待只落在
	// 领队自己的收件箱里，用户既收不到站内信也收不到锁屏提醒，项目就一直停着没人知道。
	TypeActionDecisionRequested = "action.decision_requested"
	// TypeActionSettled —— 一场行动跑到终态（信息类）。跑完不说一声，就等于要求用户每隔几分钟
	// 回来看一眼，而那正是「把活交出去」本该消除的负担。
	TypeActionSettled = "action.settled"

	// 发布推进器：完成 / 已退回 / 没有上线（信息类）。
	TypeReleaseDone = "release.done"
	// 发布需要你处理（退回失败、发布用的电脑离线太久、连接被限制、暂停太久）。
	TypeReleaseAttention = "release.attention"
	// 智能体请你确认发布或退回（操作类）。
	TypeReleaseRequest = "release.request"
	// TypeSecretRequested 会话里的智能体请用户补一个密钥（汇流 KY；操作类）：点开进入「密钥」页的那条请求，
	// 处理完或过期后撤回（标已读）。推送只带标题，锁屏上不出现会话名与密钥名。
	TypeSecretRequested = "secret.requested"
	// Content keys are rendered by W1; relay sends only stable codes and metadata.
	TypeAgentKeyMachineUsed = "agent_key.machine_used"
	// TypeAccessRequested 有一项授权请求在等用户（汇流 DC-5b；操作类）：智能体请求控制另一台电脑，或请求在另一台电脑上
	// 执行一项操作。点开进入「等你决定」里的那张卡；卡结清（放行 / 拒绝 / 过期）后撤回（标已读）。正文不带原文与理由。
	TypeAccessRequested  = "access.requested"
	TypeAdminRunExecuted = "admin.run.executed"
)

// Notification 是一条个人通知（fan-out-on-write，迁移 0020 notifications 表一行）。
type Notification struct {
	ID          string          `json:"id"`
	AccountID   string          `json:"-"` // 拥有者（actor）；不下发给前端（前端只看自己的）
	Type        string          `json:"notifType"`
	Category    Category        `json:"category"`
	Title       string          `json:"title"`
	Body        string          `json:"body,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Target      *Target         `json:"target,omitempty"`
	ActionState ActionState     `json:"actionState,omitempty"`
	Urgent      bool            `json:"urgent"`
	DedupeKey   string          `json:"-"` // 站内 / 邮件共用去重键；不下发
	ReadAt      *time.Time      `json:"readAt,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
}

// Record projects the stored notification into the outbound delivery contract.
func (n *Notification) Record() *wire.NotificationRecord {
	return &wire.NotificationRecord{
		ID:          n.ID,
		AccountID:   n.AccountID,
		Type:        n.Type,
		Category:    string(n.Category),
		Title:       n.Title,
		Body:        n.Body,
		Payload:     n.Payload,
		Target:      (*wire.NotificationTarget)(n.Target),
		ActionState: string(n.ActionState),
		Urgent:      n.Urgent,
		DedupeKey:   n.DedupeKey,
		ReadAt:      n.ReadAt,
		CreatedAt:   n.CreatedAt,
	}
}

// FromRecord restores the domain view for delivery and transactional storage.
func FromRecord(n *wire.NotificationRecord) *Notification {
	return &Notification{
		ID:          n.ID,
		AccountID:   n.AccountID,
		Type:        n.Type,
		Category:    Category(n.Category),
		Title:       n.Title,
		Body:        n.Body,
		Payload:     n.Payload,
		Target:      (*Target)(n.Target),
		ActionState: ActionState(n.ActionState),
		Urgent:      n.Urgent,
		DedupeKey:   n.DedupeKey,
		ReadAt:      n.ReadAt,
		CreatedAt:   n.CreatedAt,
	}
}

// Read 报告该通知是否已读。
func (n *Notification) Read() bool { return n.ReadAt != nil }

// Audience 是系统公告受众定向规则：序列化进 announcements.audience JSON。
//   - kind=all                      —— 所有用户。
//   - kind=daemon_version value=v.. —— 名下任一机器 daemon 版本命中。
//   - kind=os value=windows         —— 名下任一机器操作系统命中。
//   - kind=accounts accounts=[..]   —— 指定 account 列表。
type Audience struct {
	Kind     string   `json:"kind"`
	Value    string   `json:"value,omitempty"`
	Accounts []string `json:"accounts,omitempty"`
}

// Announcement 是一条系统公告（广播，lazy 物化，不预写每用户行；迁移 0021 announcements 表一行）。
type Announcement struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	// Audience `json:"-"`：受众规则是**运营定向元数据**，绝不下发给收件人（红线：不泄露存在性 / 不泄露同批
	// 其他收件人 account id）。kind=accounts 时 accounts 列表含同批所有收件人，kind=os/daemon_version 暴露运营
	// 定向意图——任一都不该让收件人看到。存储经 InsertAnnouncement 显式 Marshal、回读经 ActiveAnnouncements
	// 显式 Unmarshal 到本字段供 audienceMatches 服务端内部匹配，序列化隐藏不影响这两条路径（同 CreatedBy 隐藏理由）。
	Audience  Audience   `json:"-"`
	StartsAt  *time.Time `json:"startsAt,omitempty"`
	EndsAt    *time.Time `json:"endsAt,omitempty"`
	CreatedBy string     `json:"-"`
	CreatedAt time.Time  `json:"createdAt"`
	// Read 由合并层（按 announcement_reads）回填，存储层不写。
	Read bool `json:"read"`
}

// Unread 是某账号的未读聚合（个人通知；公告未读由调用方合并进来）。
type Unread struct {
	Total      int
	ByCategory map[Category]int
	Urgent     bool // 存在安全 / 账单失败类未读
}

// TypeSinceLister optionally reads notices by account, type and lower time bound.
type TypeSinceLister interface {
	ListByTypeSince(ctx context.Context, accountID, kind string, since time.Time, limit int) ([]Notification, error)
}

// Store 是通知 / 公告持久层（MySQL 实现在 relay，内存实现见 mem.go）。
// 所有方法以 accountID 为 owner 边界——调用方传入已验签 actor，越权天然隔离（WHERE account_id=actor）。
type Store interface {
	// Insert 落一条个人通知。dedupeKey 非空时按 (account_id, dedupe_key) 去重：已存在则 inserted=false、不重插
	//（同 dedupe_key 站内只一条）。dedupeKey 空 → 总是新插一条。
	Insert(ctx context.Context, n *Notification) (inserted bool, err error)
	// Get 取单条（owner 守门：account_id 必须匹配，否则 found=false → 调用方回 404 不泄露存在性）。
	Get(ctx context.Context, accountID, id string) (*Notification, bool, error)
	// MarkRead 标某条已读（owner 守门）。affected=true 表示确有该账号此条且本次置读（已读再标 → false）。
	MarkRead(ctx context.Context, accountID, id string) (bool, error)
	// SetActionState 改操作型通知处理态（owner 守门）。affected=false → 无此条 / 非本人。
	SetActionState(ctx context.Context, accountID, id string, st ActionState) (bool, error)
	// SetActionStateIf 条件更新处理态：仅当当前处理态仍是 from 时才改成 to，判定与写入是同一条原子语句。
	// changed=false → 无此条 / 非本人 / 当前处理态已不是 from（被并发动作先落定），调用方需回读权威状态。
	SetActionStateIf(ctx context.Context, accountID, id string, from, to ActionState) (changed bool, err error)
	// IsReadByDedupe 报告某账号是否已读过某 dedupe_key 的通知（邮件去重抑制：站内已读 → 抑制邮件）。
	IsReadByDedupe(ctx context.Context, accountID, dedupeKey string) (bool, error)
	// MarkReadByDedupe 在问询答复或作废后，按账号和 dedupe_key 将对应通知标记为已读。
	// affected 为 true 表示本次标记了一条通知。
	MarkReadByDedupe(ctx context.Context, accountID, dedupeKey string) (bool, error)
	// ListPending 按时间倒序列出账号下指定类型尚未处理（action_state=pending）的通知。
	// 「调试」页的「等你看的」和 agent 重复申请的去重都靠它——按类型直接查，不靠翻整个分类列表碰运气。
	ListPending(ctx context.Context, accountID, typ string, limit int) ([]Notification, error)
	// UpdatePendingContent 就地改一条**还没处理**的通知的正文与 payload（owner 守门）。
	// 已处理的通知用于留痕。同一端口的调试请求合并到尚未处理的条目。
	UpdatePendingContent(ctx context.Context, accountID, id, body string, payload json.RawMessage) (bool, error)

	// InsertAnnouncement 落一条系统公告。
	InsertAnnouncement(ctx context.Context, a *Announcement) error
	// ActiveAnnouncements 取 now ∈ [starts,ends] 的公告（受众匹配 + created_at 截断由调用方做）。
	ActiveAnnouncements(ctx context.Context, now time.Time) ([]Announcement, error)
	// AnnouncementReadSet 取某账号已读过的公告 id 集合。
	AnnouncementReadSet(ctx context.Context, accountID string) (map[string]bool, error)
	// MarkAnnouncementRead 标某账号读过某公告（幂等 upsert）。
	MarkAnnouncementRead(ctx context.Context, accountID, announcementID string) error

	// PurgeExpired 物删过期通知：已读且 read_at < readBefore 删；未读且 created_at < unreadBefore 删。
	// 返回删除条数。红线：不删未到期数据。
	PurgeExpired(ctx context.Context, readBefore, unreadBefore time.Time) (int64, error)
	// PurgeExpiredAnnouncements 物删 ends_at 早于 endedBefore 的公告 + 其关联 announcement_reads（
	// 公告侧留缺口补强）：否则 announcements 永不删、announcement_reads 随 用户数×公告数 单调增长。ends_at 为 NULL
	// （长期公告）不删。返回删除的公告条数。
	PurgeExpiredAnnouncements(ctx context.Context, endedBefore time.Time) (int64, error)
}

// LocalCenterStore is the in-memory notification center used by local development
// and unit tests. Production's MySQL business store deliberately does not implement
// these methods: notification-center reads and bulk read state belong to Platform.
type LocalCenterStore interface {
	Store
	// List 取某账号某分类的通知（category 空 = 全部），按 created_at 倒序、id 游标分页（beforeID 空 = 首页）。
	List(ctx context.Context, accountID string, category Category, beforeID string, limit int) ([]Notification, error)
	// UnreadByAccount 统计某账号各分类未读数 + 是否有紧急未读（安全 / 账单失败类）。
	UnreadByAccount(ctx context.Context, accountID string) (Unread, error)
	// MarkAllRead 批量标某账号某分类（空 = 全部）未读为已读，返回置读条数。
	MarkAllRead(ctx context.Context, accountID string, category Category) (int, error)
	// MarkAllReadIDs 在同一原子操作中返回本次变为已读的精确 ID，供新旧分类视图共享状态同步。
	MarkAllReadIDs(ctx context.Context, accountID string, category Category) ([]string, error)
}

// Pusher 把通知态加速推给某账号在线的 web 连接（WS 仅加速，DB 权威）。relay 用 hub 实现之。
type Pusher interface {
	// PushNew 给 accountID 在线 web 连接推一条 notification.new（乐观插入 + 角标 +1）。
	PushNew(accountID string, n *Notification)
	// RefreshUnread 计算 accountID 的**权威**未读（个人 + 命中公告）并推 notification.unread-count 纠偏。
	RefreshUnread(ctx context.Context, accountID string)
}

// Service 编排「写库 → 推送」：Emit 个人 fan-out、Broadcast 公告广播。
type Service struct {
	Rules  Rules
	store  Store
	pusher Pusher
	log    *zap.Logger
	now    func() time.Time
}

// New 构建通知服务。pusher 可为 nil（无在线推送，仅落库，DB 权威下次拉取补齐）；log 可为 nil。
func New(store Store, pusher Pusher, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{store: store, pusher: pusher, log: log, now: time.Now}
}

// Store 暴露底层存储给 relay 的 API handler 直接读 / 标已读（owner 守门在 handler）。
func (s *Service) Store() Store { return s.store }

// EmitInput 是 Emit 的入参（命名字段避免长位参列）。
type EmitInput struct {
	AccountID   string
	Type        string
	Category    Category
	Title       string
	Body        string
	Payload     json.RawMessage
	ActionState ActionState
	Urgent      bool
	DedupeKey   string
	// Read=true 让通知**落库即已读**：用户此刻正开着云鸢网页，眼看着会话结束这类知会不该再留一个
	// 红点等他回头清（用户 2026-07-24 反馈：在线时的会话通知不该打扰）。条目照常进通知中心、照常
	// 推 notification.new，只是不计未读。待办类（有人在等你回复）绝不置此位——那本就是要被看见的。
	Read bool
}

// Emit 给某账号 fan-out 一条个人通知：落库（dedupe）→ 在线则推 notification.new + 未读纠偏。
// 返回新建的通知与 inserted（false = dedupe 命中、未重复插入也未推送）。accountID 空 / dev 逃生由调用方过滤。
func (s *Service) Emit(ctx context.Context, in EmitInput) (*Notification, bool, error) {
	// 写入端不变量：system 只给运营公告；分类缺省 / 非法按类型归位，认不出的进 other。
	cat := s.Rules.ResolveCategory(in.Category, in.Type)
	// 安全类及提供方指定的类型恒紧急（红点）；其余按入参。
	urgent := in.Urgent || cat == CategorySecurity || s.Rules.UrgentTypes[in.Type]
	n := &Notification{
		ID:          "ntf_" + uuid.NewString(),
		AccountID:   strings.TrimSpace(in.AccountID),
		Type:        in.Type,
		Category:    cat,
		Title:       in.Title,
		Body:        in.Body,
		Payload:     in.Payload,
		ActionState: in.ActionState,
		Urgent:      urgent,
		DedupeKey:   strings.TrimSpace(in.DedupeKey),
		CreatedAt:   s.now(),
	}
	n.Payload = s.Rules.WithTarget(n.Type, n.ID, n.Payload)
	if in.Read {
		read := n.CreatedAt
		n.ReadAt = &read
	}
	inserted, err := s.store.Insert(ctx, n)
	if err != nil {
		return nil, false, err
	}
	if inserted && s.pusher != nil {
		s.pusher.PushNew(n.AccountID, n)
		s.pusher.RefreshUnread(ctx, n.AccountID)
	}
	return n, inserted, nil
}

// Broadcast 写一条系统公告。lazy 物化：不预写每用户行，命中由 GET /announcements 时合并。
// 在线 web 的角标纠偏由调用方（relay）在广播后对各连接 RefreshUnread（公告未读计入个人未读合并）。
func (s *Service) Broadcast(ctx context.Context, a *Announcement) error {
	if a.ID == "" {
		a.ID = "ann_" + uuid.NewString()
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = s.now()
	}
	if a.Audience.Kind == "" {
		a.Audience.Kind = "all"
	}
	return s.store.InsertAnnouncement(ctx, a)
}
