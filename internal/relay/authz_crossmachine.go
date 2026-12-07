package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// authz_crossmachine.go —— 跨机委派「四粒度授权」判定的 store（地基给）。
//
// 授权模型 SSOT：。核心原则：
//
//	一个授权 = 授权对象 + 生效范围/期限。命令永远只是「触发」或「单事件的对象」，绝不进预授权门。
//
// 四粒度（从窄到宽）：
//   - ① 单事件：本次调用（命令即对象）。未命中任何预授权时**生成一个待授权事件**（PendingEvent），
//     由 授权中心逐条批（op_password 门在，本层只生成事件）。
//   - ② 命令规则：该路由(owner+origin+target+action)上这条命令原文**精确匹配**（不通配）。
//   - ③ 点对点委派：一台机器整台开放给某一台指定控制机（controller▶target，带 expiry）。
//   - ④ 全机群解锁：整个自有机群 + 时长（owner，带 expiry）。
//
// **本 plan 只做内存实现 + Decide + 基础 CRUD**；op_password 门、MySQL 持久化、HTTP API、web、红点推送
// 都归。接口留干净， 换持久化 backend + 叠门控即可接上。
//
// 判定只在**同一 owner 上下文**内进行——owner 一致强校验（比对 originMachine / targetMachine 的 owner）
// 在 relay 侧（remote_routing.go）先做，不一致直接拒；Decide 拿到的 req.Owner 已是校验过的同一 owner。

// CrossDecision 是 Decide 的判定结论。
type CrossDecision string

const (
	// CrossAllow 命中任一预授权（②③④）→ 直接放行执行。
	CrossAllow CrossDecision = "allow"
	// CrossPending 未命中任何预授权 → 撞门：回 op_password_required + 生成一个单事件待授权（逐条批）。
	CrossPending CrossDecision = "pending"
)

// CrossMachineReq 是一次跨机写类调用的授权判定输入（read 类 remote_list 免门、不进 Decide）。
//
// Owner / OriginMachine 由 relay **以连接登记身份为准**填入（不信 daemon 自报，见 remote_routing.go）。
// Command：remote_exec 为命令原文；remote_agent 为 prompt 原文（②命令规则按此精确匹配）。
type CrossMachineReq struct {
	Owner         string
	OriginMachine string
	TargetMachine string
	Action        string // wire.RemoteActionExec / wire.RemoteActionAgent
	Command       string
}

// CommandRule —— ②命令规则：该路由上这条命令原文精确放行（[design ②]）。
type CommandRule = ext.CommandRule

// Delegation —— ③点对点委派：整台 target 开放给控制机 controller（[design ③]）。
// Expiry 为零值 = 长期（不过期，"直到锁定" / "长期"）；非零 = 到期失效。
type Delegation = ext.Delegation

// 委派来源形态。只有 attach-linked 是「临时、随会话/接入终结收回」，其余均持久
// （仅显式撤销 / Expiry 到期失效，绝不随会话终结联动删除）。
const (
	// DelegationAuthzCenter 授权中心手动设立：持久委派。
	DelegationAuthzCenter = ext.DelegationAuthzCenter
	// DelegationAttachLinked 接管联动 / 审批「允许一次」：**临时**委派，随本 attach/会话终结 reclaim 收回。
	DelegationAttachLinked = ext.DelegationAttachLinked
)

// delegationPersistent 报告某来源形态是否「持久」（不随会话/接入终结收回）——除 attach-linked 外皆持久。
// 空来源缺省按持久对待（旧数据/未标行安全侧默认，绝不被会话终结误收）。
func delegationPersistent(provenance string) bool {
	return provenance != DelegationAttachLinked
}

// AttachDelegationReclaim 是 RevokeAttachDelegation 的处置结论：
// reclaim 路审计据此区分「真撤 / 被其它接入保住 / 常设保留 / 无行」——#561 验收 🟢5 的可辨性补齐。
type AttachDelegationReclaim string

const (
	// AttachReclaimRevoked 临时(attach-linked)行已真撤（最后一个持有者离场，或行本无持有者的兜底主动收）。
	AttachReclaimRevoked AttachDelegationReclaim = "revoked"
	// AttachReclaimHeld 其它在途 attach 仍持有该行 → 只解除本 attach 的持有，行保留（放行不断）。
	AttachReclaimHeld AttachDelegationReclaim = "held"
	// AttachReclaimKeptPersistent 该路由是常设行（authz-center / attach-approved）→ 绝不随会话/接入终结动。
	AttachReclaimKeptPersistent AttachDelegationReclaim = "persistent"
	// AttachReclaimNone 该路由无委派行（已到期消失 / 已被显式撤销）。
	AttachReclaimNone AttachDelegationReclaim = "none"
)

// delegationRoute 委派行的路由键（同 AddDelegation upsert 口径）。
type delegationRoute struct {
	owner, controller, target string
}

// FleetUnlock —— ④全机群解锁：owner 整个自有机群放行 + 时长（[design ④]）。
// Expiry 为零值 = 长期；非零 = 到期失效。
type FleetUnlock = ext.FleetUnlock

// PendingEvent —— ①单事件待授权：未命中任何预授权时生成，进授权中心「待授权」逐条批（[design ①]）。
// Command 是命令原文（remote_exec）/ prompt 摘要（remote_agent）——单事件卡显示命令即对象。
type PendingEvent struct {
	ID            string
	Owner         string
	OriginMachine string
	TargetMachine string
	Action        string
	Command       string
	CreatedAt     time.Time
	TTL           time.Duration // 事件存活窗口（过期视作作废， 红点据此清零）
	// Snapshot 是事件首次创建时冻结的展示快照（[汇流 DC-5b · V2-3]）：之后复用这个事件的请求不改它。
	// 只用于展示，不参与匹配，也不决定执行时用哪个智能体。
	Snapshot PendingSnapshot
}

// SnapValue 是展示快照里的一个字段：Recorded=false 表示这条路径拿不到它（卡上如实写「未记录」，不猜）；
// Recorded=true 时 Value 为原样的值，空串就是请求里确实没写。
type SnapValue = ext.SnapValue

// snapOf 记一个确实拿到的值（空串原样记为空）。
func snapOf(v string) *SnapValue { return &SnapValue{Value: v, Recorded: true} }

// PendingSnapshot —— 单事件待授权的展示快照（[汇流 DC-5b · V2-3]）。指针字段为 nil 表示这个动作不涉及该项
// （shell 与文件动作没有智能体，文件动作没有工作目录）。
type PendingSnapshot = ext.PendingSnapshot

// 单事件待授权的来源（决定卡上的范围说明，见 6.12 V2-1）。
const (
	pendingSourceDaemon = "daemon" // 电脑上的智能体经 daemon 发起：匹配文本是命令或 prompt 原文
	pendingSourceMCP    = "mcp"    // 远程凭据经 MCP 发起：匹配文本是整份请求参数的规范 JSON
)

// ExpiresAt 返回事件的到期时刻（CreatedAt+TTL）；ok=false 表示 TTL<=0 永不过期。
func (p PendingEvent) ExpiresAt() (time.Time, bool) {
	if p.TTL <= 0 {
		return time.Time{}, false
	}
	return p.CreatedAt.Add(p.TTL), true
}

// PendingTerminalOutcome 是单事件待授权离开 pending 的终态（[汇流 DC-5b · V2-3]）。
type PendingTerminalOutcome string

const (
	PendingOutcomeAllowOnce PendingTerminalOutcome = "allow_once"
	PendingOutcomeAlways    PendingTerminalOutcome = "always"
	PendingOutcomeRejected  PendingTerminalOutcome = "rejected"
	PendingOutcomeCovered   PendingTerminalOutcome = "covered" // 同路由的接入批准装了委派，顺带结清
	PendingOutcomeExpired   PendingTerminalOutcome = "expired"
	// PendingStillPending 不是终态：PendingOutcome 用它报告「仍在等」。
	PendingStillPending PendingTerminalOutcome = "pending"
)

// PendingTerminal 是单事件待授权的有界终态记录（[汇流 DC-5b · V2-3]）：只留最小元数据——不存匹配文本、目录与快照。
// 纯内存，保留 pendingTerminalRetention、最多 pendingTerminalMax 条；relay 重启后丢失，按编号查回 not_found。
type PendingTerminal struct {
	ID            string
	Owner         string
	Sub           string // 恒为 accessSubCommand（与 A 类接入请求区分）
	OriginMachine string
	TargetMachine string
	Action        string
	CreatedAt     time.Time
	ExpiresAt     time.Time // 零值 = 永不过期（TTL<=0）
	Outcome       PendingTerminalOutcome
	SettledAt     time.Time
}

const (
	pendingTerminalRetention = 24 * time.Hour
	pendingTerminalMax       = 4096
	// routeEpochRetention 路由版本表的有界清理窗口：超过它没有变动的路由被删，下次读到 0（最多多触发一次重跑）。
	routeEpochRetention = 30 * time.Minute
)

// AuthzEpoch 是授权纪元（[汇流 DC-5b · V2-2]）：owner 级版本 + 路由版本。任一授权装上时在 store 的锁里变化，
// park 登记后复核它，就能知道 Decide 与登记之间有没有装过授权（对应的唤醒可能错过了这一条）。
type AuthzEpoch struct {
	Owner uint64 // SetFleetUnlock 改它
	Route uint64 // 一次性 grant、命令规则、委派装在这条路由上时改它
}

// DecideResult 是 DecidePark 的结论（[汇流 DC-5b]）。
type DecideResult struct {
	Decision CrossDecision
	Pending  *PendingEvent // 仅 CrossPending
	// Fresh=true 表示这次新建了事件（只在这时提示用户：推红点帧、建站内通知、外发 webhook）；复用已有事件为 false。
	Fresh bool
	// Epoch 是判定那一刻（同一把锁里）的授权纪元。
	Epoch AuthzEpoch
}

// PendingRecord 是按编号查到的单事件待授权现态：仍在等（Pending=true，Event 有效）或已结清（Terminal 有效）。
type PendingRecord struct {
	Pending  bool
	Event    PendingEvent
	Terminal PendingTerminal
}

// routeEpochKey 是路由版本表的键。
type routeEpochKey struct {
	owner, origin, target string
}

type routeEpochEntry struct {
	v  uint64
	at time.Time
}

// Req 还原这个事件的授权判定元组（结清后装授权 / 唤醒 park 按它匹配）。
func (p PendingEvent) Req() CrossMachineReq {
	return CrossMachineReq{
		Owner: p.Owner, OriginMachine: p.OriginMachine, TargetMachine: p.TargetMachine,
		Action: p.Action, Command: p.Command,
	}
}

// PendingSettlement 是单事件待授权的结清方式（[汇流 DC-5a · SR-1]）。
type PendingSettlement string

const (
	// PendingSettleAllowOnce 允许这次：同元组装一个一次性精确 grant。
	PendingSettleAllowOnce PendingSettlement = "allow_once"
	// PendingSettleAlways 始终允许：同路由同原文设 ②命令规则。
	PendingSettleAlways PendingSettlement = "always"
	// PendingSettleReject 拒绝：只作废，不装任何授权。
	PendingSettleReject PendingSettlement = "reject"
)

// Expired 报告待授权事件在 now 是否已过期（TTL<=0 视作不过期）。
func (p PendingEvent) Expired(now time.Time) bool {
	if p.TTL <= 0 {
		return false
	}
	return !now.Before(p.CreatedAt.Add(p.TTL)) // 到期判定统一为 now>=expiresAt（与 A 类、grant、委派同口径）
}

// CrossMachineAuthz 是跨机四粒度授权 store 接口（地基给 接持久化 + op_password 门）。
//
// 将提供：MySQL 持久化 backend（实现本接口）、op_password 门（Add* 前置二次确认）、
// HTTP API（授权中心 CRUD）、web（三页签）、红点推送（ListPending 计数）。本层不含以上，只做判定 + 基础 CRUD。
type CrossMachineAuthz interface {
	// Decide 判定一次跨机写类调用：命中 ②③④ 任一 → (CrossAllow, nil)；均未命中 → 生成并登记一个
	// 待授权事件，返回 (CrossPending, event)。read 类 remote_list 免门、不经此。
	Decide(req CrossMachineReq) (CrossDecision, *PendingEvent)
	// DecidePark 与 Decide 同一判定（[汇流 DC-5b]），另外：新建事件时冻结展示快照 snap，并回报 Fresh 与判定那一刻的纪元。
	DecidePark(req CrossMachineReq, snap PendingSnapshot) DecideResult
	// Epoch 读 owner 在 origin→target 路由上的当前授权纪元（park 登记后复核用）。
	Epoch(owner, origin, target string) AuthzEpoch
	// PendingOutcome 报告 owner 名下事件 id 的现态：PendingStillPending / 某个终态；查不到回 ""。
	// 已过期还没清扫的就地按过期结清。
	PendingOutcome(owner, id string) PendingTerminalOutcome
	// LookupPending 按编号查现态（投影用，纯读）：先查 pending（已过期未清扫的也按 pending 返回），再查终态记录；
	// 都没有回 false。非本人的事件视作不存在。
	LookupPending(owner, id string) (PendingRecord, bool)
	// ListTerminals 列 owner 名下仍保留着的终态记录。
	ListTerminals(owner string) []PendingTerminal
	// SweepExpired 清掉全部已过期事件（各自产出 expired 终态）。由后台 30 秒清扫调用。
	SweepExpired()
	// SetTerminalSink 装终态投递函数：每次有事件离开 pending，store 在锁外按发生顺序把终态交给它。启动时装一次。
	SetTerminalSink(sink func([]PendingTerminal))
	// PreauthorizedRoute 只读判断机器路由是否已被 ③点对点委派 / ④全机群解锁覆盖。
	// 不检查命令规则/一次性 grant，也绝不生成 pending，供 request_attach 幂等短路。
	PreauthorizedRoute(owner, origin, target string) bool

	// 预授权 CRUD 负责存取。调用方先通过 op_password 校验。
	AddCommandRule(rule CommandRule)
	AddDelegation(d Delegation)
	SetFleetUnlock(u FleetUnlock)
	// AddAttachDelegation 装「接管联动」(attach-linked) 临时委派并登记持有者 attachID。
	// 同路由并发多个 attach 共享同一行：每个 attach 各登记一个持有者，行 Expiry 取全体持有者的最长窗口
	// （任一零值=长期）。撞上持久行（authz-center / attach-approved）→ 保留持久行、不登记持有
	// （attach 复用其放行；持久行被显式撤后该 attach 自然回逐条审批）。attachID 为空 = 只装行不登记持有
	// （行由自身 Expiry backstop 收，approve-once 兜底口径）。
	AddAttachDelegation(d Delegation, attachID string)
	RevokeCommandRule(owner, origin, target, action, command string) bool
	RevokeDelegation(owner, controller, target string) bool
	// RevokeAttachDelegation 解除 attachID 对该路由 attach-linked 委派的持有：
	// 会话/接入终结 reclaim 专用。仍有其它持有者 → 只解除本 attach 持有、不撤行（held）；最后一个持有者
	// 离场（或行本无持有者）→ 真撤（revoked）；常设行绝不动（persistent）。
	RevokeAttachDelegation(owner, controller, target, attachID string) AttachDelegationReclaim
	ClearFleetUnlock(owner string) bool

	// ListCommandRules / ListDelegations / GetFleetUnlock 供 授权中心「授权管理」页签罗列 owner 现存预授权。
	ListCommandRules(owner string) []CommandRule
	ListDelegations(owner string) []Delegation
	GetFleetUnlock(owner string) (FleetUnlock, bool)

	// —— 单事件待授权（①）——
	ListPending(owner string) []PendingEvent // 某 owner 未过期待授权事件（ 红点 + 列表）
	// SettlePending 是单事件待授权**唯一**的逐条结清点（[汇流 DC-5a · SR-1]）：同一把锁里核对 id 属于 owner、
	// 尚未结清且未过期，摘除它，并按 how 装上对应授权（allow_once → 一次性 grant，onceTTL<=0 用默认；
	// always → ②命令规则；reject → 不装）。同一事件并发结清只有一个赢家；输家（已被结清 / 已过期 / 非本人 /
	// 不存在 / how 不认得）回 false，**零授权副作用**——调用方据此不唤醒、不记成功审计。
	SettlePending(owner, id string, how PendingSettlement, onceTTL time.Duration) (PendingEvent, bool)
	// SettlePendingOnRoute 结清 owner 在 origin→target 路由上的全部待授权（接入批准已装覆盖整条路由的委派后调），
	// 与 SettlePending 共用同一状态转换，返回被结清的事件。
	SettlePendingOnRoute(owner, origin, target string) []PendingEvent

	// AllowOnce 装一个**一次性精确 grant**（「允许这次」执行语义）：批准一个待授权事件后，
	// 装一个同 (owner,origin,target,action,command) 元组、短 TTL、单次消费的 grant。agent 收到
	// op_password_required 后**重试**（工具描述提示重试）→ Decide 命中该一次性 grant → 放行一次 → 消费掉。
	// 与②命令规则的分野：②持久放行「今后此类命令」，一次性 grant 只放行这一次（消费即失效）。
	AllowOnce(req CrossMachineReq, ttl time.Duration)
	ListOnceGrants(owner string) []OnceGrant
	RevokeOnceGrant(owner, origin, target, action, command string) bool
}

// defaultPendingTTL 单事件待授权默认存活窗口（过期作废； 可覆盖）。
const defaultPendingTTL = 30 * time.Minute

// onceGrant —— 「允许这次」的一次性精确 grant：同 CrossMachineReq 元组、单次消费、短 TTL。
type OnceGrant struct {
	Req       CrossMachineReq
	Expiry    time.Time
	CreatedAt time.Time
}

// memCrossMachineAuthz 是 CrossMachineAuthz 的内存实现（sync.Mutex 保护）。
//
// expiry / TTL 判定一律用**注入的 clock**（now 字段）——不散落直呼 time.Now，便于单测控时。
// 换 MySQL backend 时照实现本接口即可，判定语义（Decide 命中顺序 / 过期口径）不变。
type memCrossMachineAuthz struct {
	mu sync.Mutex

	commandRules []CommandRule           // ② 精确规则表（量小，线性扫； 持久化可换索引）
	delegations  []Delegation            // ③ 点对点委派
	fleetUnlocks map[string]FleetUnlock  // ④ owner → 全机群解锁
	pending      map[string]PendingEvent // ① 待授权事件 id → 事件
	onceGrants   []OnceGrant             // 「允许这次」一次性精确 grant（单次消费、短 TTL）
	// attachHolders —— attach-linked 委派行的持有者集合（纯内存——attach-linked
	// 本就不落库）：路由 → attachID → 该持有者的授权窗到期（零值=长期）。同路由并发多个 attach 共享
	// 同一行，reclaim 只解除本 attach 的持有、最后一个持有者离场才真撤行。
	attachHolders map[delegationRoute]map[string]time.Time

	// terminals —— 单事件待授权的有界终态记录（[汇流 DC-5b · V2-3]）；outbox 是待在锁外投递的终态。
	terminals     map[string]PendingTerminal
	outbox        []PendingTerminal
	sink          func(context.Context, []PendingTerminal)
	terminalPrune time.Time
	// 授权纪元（[汇流 DC-5b · V2-2]）：版本号取自全局单调序列 epochSeq，被清理的路由重新出现时也不会撞回旧值。
	epochSeq    uint64
	ownerEpochs map[string]uint64
	routeEpochs map[routeEpochKey]routeEpochEntry
	epochPrune  time.Time

	now        func() time.Time
	newID      func() string
	pendingTTL time.Duration
}

// newMemCrossMachineAuthz 构建内存授权 store（now/newID 可注入，测试控时 / 定 id）。
func newMemCrossMachineAuthz() *memCrossMachineAuthz {
	return &memCrossMachineAuthz{
		fleetUnlocks:  map[string]FleetUnlock{},
		pending:       map[string]PendingEvent{},
		attachHolders: map[delegationRoute]map[string]time.Time{},
		terminals:     map[string]PendingTerminal{},
		ownerEpochs:   map[string]uint64{},
		routeEpochs:   map[routeEpochKey]routeEpochEntry{},
		now:           time.Now,
		newID:         newRandomToken,
		pendingTTL:    defaultPendingTTL,
	}
}

// Decide 命中检查顺序 ④→③→② 均等价（任一命中即放行）；未命中生成/复用待授权事件。
func (s *memCrossMachineAuthz) Decide(req CrossMachineReq) (CrossDecision, *PendingEvent) {
	r := s.DecidePark(req, PendingSnapshot{})
	return r.Decision, r.Pending
}

// DecidePark 见接口注释。纪元与判定在同一个临界区里读，保证「判定时没看到的授权」一定让纪元变化。
func (s *memCrossMachineAuthz) DecidePark(req CrossMachineReq, snap PendingSnapshot) DecideResult {
	s.mu.Lock()
	defer s.unlockAndDeliver()
	now := s.now()
	res := DecideResult{Epoch: s.epochLocked(req.Owner, req.OriginMachine, req.TargetMachine)}

	// ④ 全机群解锁：owner 整机群 + 未过期。
	if u, ok := s.fleetUnlocks[req.Owner]; ok && !expired(u.Expiry, now) {
		res.Decision = CrossAllow
		return res
	}
	// ③ 点对点委派：控制机(origin)▶target + 未过期。
	for _, d := range s.delegations {
		if d.Owner == req.Owner && d.ControllerMachine == req.OriginMachine &&
			d.TargetMachine == req.TargetMachine && !expired(d.Expiry, now) {
			res.Decision = CrossAllow
			return res
		}
	}
	// ② 命令规则：该路由上这条命令原文精确匹配。
	for _, r := range s.commandRules {
		if r.Owner == req.Owner && r.OriginMachine == req.OriginMachine &&
			r.TargetMachine == req.TargetMachine && r.Action == req.Action && r.Command == req.Command {
			res.Decision = CrossAllow
			return res
		}
	}
	// 「允许这次」一次性精确 grant：命中 → 放行一次并消费掉（单事件执行语义）。
	// 先清过期，再找同元组未过期 grant；命中即摘除返回放行（不落规则，仅这一次）。
	s.pruneOnceGrantsLocked(now)
	for i, g := range s.onceGrants {
		if g.Req == req && !expired(g.Expiry, now) {
			s.onceGrants = append(s.onceGrants[:i], s.onceGrants[i+1:]...)
			res.Decision = CrossAllow
			return res
		}
	}

	// 均未命中 → 撞门。复用同 (owner,origin,target,action,command) 的未过期待授权事件（防重复撞门刷爆），
	// 否则生成新事件登记。
	res.Decision = CrossPending
	s.prunePendingLocked(now)
	for _, ev := range s.pending {
		if ev.Owner == req.Owner && ev.OriginMachine == req.OriginMachine &&
			ev.TargetMachine == req.TargetMachine && ev.Action == req.Action && ev.Command == req.Command {
			e := ev
			res.Pending = &e
			return res
		}
	}
	ev := PendingEvent{
		ID:            s.newID(),
		Owner:         req.Owner,
		OriginMachine: req.OriginMachine,
		TargetMachine: req.TargetMachine,
		Action:        req.Action,
		Command:       req.Command,
		CreatedAt:     now,
		TTL:           s.pendingTTL,
		Snapshot:      snap,
	}
	s.pending[ev.ID] = ev
	e := ev
	res.Pending, res.Fresh = &e, true
	return res
}

// PreauthorizedRoute 是 request_attach 的无副作用授权探针：只认机器级的 ③/④，语义与 Decide 的
// 对应两层完全一致，但未命中时不会制造单事件 pending。调用方已经完成 origin/target 同 owner 校验。
func (s *memCrossMachineAuthz) PreauthorizedRoute(owner, origin, target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if u, ok := s.fleetUnlocks[owner]; ok && !expired(u.Expiry, now) {
		return true
	}
	for _, d := range s.delegations {
		if d.Owner == owner && d.ControllerMachine == origin && d.TargetMachine == target && !expired(d.Expiry, now) {
			return true
		}
	}
	return false
}

func (s *memCrossMachineAuthz) AddCommandRule(rule CommandRule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addCommandRuleLocked(rule)
}

// addCommandRuleLocked 设一条 ②命令规则（调用方持锁）。
func (s *memCrossMachineAuthz) addCommandRuleLocked(rule CommandRule) {
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = s.now()
	}
	s.bumpRouteLocked(rule.Owner, rule.OriginMachine, rule.TargetMachine)
	// 去重：同 (owner,origin,target,action,command) 已存在则不重复追加。
	for _, r := range s.commandRules {
		if r.Owner == rule.Owner && r.OriginMachine == rule.OriginMachine &&
			r.TargetMachine == rule.TargetMachine && r.Action == rule.Action && r.Command == rule.Command {
			return
		}
	}
	s.commandRules = append(s.commandRules, rule)
}

func (s *memCrossMachineAuthz) AddDelegation(d Delegation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = s.now()
	}
	// 缺省来源 = authz-center（持久）：旧数据 / 未标来源的行按常设对待，绝不被会话终结误收（安全侧默认）。
	if d.Provenance == "" {
		d.Provenance = DelegationAuthzCenter
	}
	s.bumpRouteLocked(d.Owner, d.ControllerMachine, d.TargetMachine)
	// 同 (owner,controller,target) 覆盖（续期 / 改 expiry），不叠多条。
	for i, ex := range s.delegations {
		if ex.Owner == d.Owner && ex.ControllerMachine == d.ControllerMachine && ex.TargetMachine == d.TargetMachine {
			// 不许弱授权覆盖/降级强授权（治缺陷①）：已有持久委派（authz-center / attach-approved）
			// + 来的是接管联动(attach-linked) → 保留持久行不动（attach 复用其放行即可），既不降级、也不因该 attach
			// 终结被误收。其余情形照常升级/续期（含 attach-linked→持久的「升级」、持久续期、attach 续期）。
			if delegationPersistent(ex.Provenance) && d.Provenance == DelegationAttachLinked {
				return
			}
			// attach-linked → 持久的「升级」：行不再是临时形态，清持有者集合
			// （持有者语义只对 attach-linked 行成立；升级后 reclaim 收不动，由显式撤销/到期终结）。
			if !delegationPersistent(ex.Provenance) && delegationPersistent(d.Provenance) {
				delete(s.attachHolders, delegationRoute{d.Owner, d.ControllerMachine, d.TargetMachine})
			}
			s.delegations[i] = d
			return
		}
	}
	s.delegations = append(s.delegations, d)
}

// AddAttachDelegation 装 attach-linked 临时委派并登记持有者（语义见接口注释）。
func (s *memCrossMachineAuthz) AddAttachDelegation(d Delegation, attachID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = s.now()
	}
	d.Provenance = DelegationAttachLinked
	s.bumpRouteLocked(d.Owner, d.ControllerMachine, d.TargetMachine)
	key := delegationRoute{d.Owner, d.ControllerMachine, d.TargetMachine}
	for i, ex := range s.delegations {
		if ex.Owner == d.Owner && ex.ControllerMachine == d.ControllerMachine && ex.TargetMachine == d.TargetMachine {
			// 降级守卫（同 AddDelegation）：持久行不动、不登记持有——attach 复用其放行；持久行被显式撤后
			// 该 attach 自然回逐条审批（fail-closed，与既有语义一致）。
			if delegationPersistent(ex.Provenance) {
				return
			}
			// 已有 attach-linked 行：登记持有者，行窗口取「既有窗口 ∪ 新持有者窗口」的最长者
			// （零值=长期恒赢）——并发多 attach 互不截短彼此的授权窗。
			s.registerAttachHolderLocked(key, attachID, d.Expiry)
			s.delegations[i].Expiry = mergeDelegationExpiry(ex.Expiry, d.Expiry)
			return
		}
	}
	s.registerAttachHolderLocked(key, attachID, d.Expiry)
	s.delegations = append(s.delegations, d)
}

// registerAttachHolderLocked 登记一个 attach 持有者（调用方持锁）。attachID 空 = 不登记（backstop-only 行）。
func (s *memCrossMachineAuthz) registerAttachHolderLocked(key delegationRoute, attachID string, expiry time.Time) {
	if attachID == "" {
		return
	}
	hs := s.attachHolders[key]
	if hs == nil {
		hs = map[string]time.Time{}
		s.attachHolders[key] = hs
	}
	hs[attachID] = expiry
}

// mergeDelegationExpiry 取两个授权窗的最长者（零值=长期恒赢）。
func mergeDelegationExpiry(a, b time.Time) time.Time {
	if a.IsZero() || b.IsZero() {
		return time.Time{}
	}
	if b.After(a) {
		return b
	}
	return a
}

// mergedHoldersExpiry 取全体持有者授权窗的最长者（任一零值=长期）。持有者为空由调用方先行处理。
func mergedHoldersExpiry(holders map[string]time.Time) time.Time {
	var out time.Time
	first := true
	for _, e := range holders {
		if e.IsZero() {
			return time.Time{}
		}
		if first || e.After(out) {
			out = e
			first = false
		}
	}
	return out
}

func (s *memCrossMachineAuthz) SetFleetUnlock(u FleetUnlock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = s.now()
	}
	// 全机群解锁只改 owner 级版本：不必枚举 owner 名下的路由，刚出现的路由也不会漏。
	s.epochSeq++
	s.ownerEpochs[u.Owner] = s.epochSeq
	s.fleetUnlocks[u.Owner] = u
}

func (s *memCrossMachineAuthz) RevokeCommandRule(owner, origin, target, action, command string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.commandRules {
		if r.Owner == owner && r.OriginMachine == origin && r.TargetMachine == target &&
			r.Action == action && r.Command == command {
			s.commandRules = append(s.commandRules[:i], s.commandRules[i+1:]...)
			return true
		}
	}
	return false
}

func (s *memCrossMachineAuthz) RevokeDelegation(owner, controller, target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, d := range s.delegations {
		if d.Owner == owner && d.ControllerMachine == controller && d.TargetMachine == target {
			// 显式撤销认所有形态：行没了，持有者集合一并清（避免残迹误导后续 reclaim 判定）。
			delete(s.attachHolders, delegationRoute{owner, controller, target})
			s.delegations = append(s.delegations[:i], s.delegations[i+1:]...)
			return true
		}
	}
	return false
}

// RevokeAttachDelegation 解除 attachID 对该路由 attach-linked 委派的持有：
// 会话/接入终结的 reclaim 路专用——常设(authz-center / attach-approved)委派**绝不随会话终结被收**（persistent）；
// 同路由并发多个 attach 时只解除本 attach 的持有（held），最后一个持有者离场才真撤行（revoked）；
// 行本无持有者（approve-once backstop 行 / 旧路装的行）→ 维持既有语义主动收（revoked）。
func (s *memCrossMachineAuthz) RevokeAttachDelegation(owner, controller, target, attachID string) AttachDelegationReclaim {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := delegationRoute{owner, controller, target}
	for i, d := range s.delegations {
		if d.Owner == owner && d.ControllerMachine == controller && d.TargetMachine == target {
			if d.Provenance != DelegationAttachLinked {
				return AttachReclaimKeptPersistent // 常设行：不随会话/接入终结联动删除
			}
			holders := s.attachHolders[key]
			if attachID != "" {
				delete(holders, attachID)
			}
			if len(holders) > 0 {
				// 其它在途 attach 仍持有：只解除本 attach 的持有，行保留；窗口收敛为余下持有者的最长窗口
				// （离场者的窗口贡献随之退出，不再虚撑行的有效期）。
				s.delegations[i].Expiry = mergedHoldersExpiry(holders)
				return AttachReclaimHeld
			}
			delete(s.attachHolders, key)
			s.delegations = append(s.delegations[:i], s.delegations[i+1:]...)
			return AttachReclaimRevoked
		}
	}
	// 行已不在（到期消失 / 已被显式撤销）：清持有者残迹，如实报 none。
	delete(s.attachHolders, key)
	return AttachReclaimNone
}

func (s *memCrossMachineAuthz) ClearFleetUnlock(owner string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.fleetUnlocks[owner]; !ok {
		return false
	}
	delete(s.fleetUnlocks, owner)
	return true
}

func (s *memCrossMachineAuthz) ListCommandRules(owner string) []CommandRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CommandRule
	for _, r := range s.commandRules {
		if r.Owner == owner {
			out = append(out, r)
		}
	}
	return out
}

func (s *memCrossMachineAuthz) ListDelegations(owner string) []Delegation {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []Delegation
	for _, d := range s.delegations {
		// 过期委派不再列出（已失效；口径与 Decide 一致）。
		if d.Owner == owner && !expired(d.Expiry, now) {
			out = append(out, d)
		}
	}
	return out
}

func (s *memCrossMachineAuthz) GetFleetUnlock(owner string) (FleetUnlock, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.fleetUnlocks[owner]
	if !ok || expired(u.Expiry, s.now()) {
		return FleetUnlock{}, false
	}
	return u, true
}

// AllowOnce 装一个一次性精确 grant（去重：同元组已有未过期 grant 则续期，不叠多条）。
func (s *memCrossMachineAuthz) AllowOnce(req CrossMachineReq, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowOnceLocked(req, ttl, s.now())
}

// allowOnceLocked 装 / 续一个一次性精确 grant（调用方持锁）。
func (s *memCrossMachineAuthz) allowOnceLocked(req CrossMachineReq, ttl time.Duration, now time.Time) {
	s.pruneOnceGrantsLocked(now)
	if ttl <= 0 {
		ttl = defaultAuthzOnceTTL
	}
	s.bumpRouteLocked(req.Owner, req.OriginMachine, req.TargetMachine)
	exp := now.Add(ttl)
	for i, g := range s.onceGrants {
		if g.Req == req {
			s.onceGrants[i].Expiry = exp
			return
		}
	}
	s.onceGrants = append(s.onceGrants, OnceGrant{Req: req, Expiry: exp, CreatedAt: now})
}

func (s *memCrossMachineAuthz) ListOnceGrants(owner string) []OnceGrant {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneOnceGrantsLocked(s.now())
	out := []OnceGrant{}
	for _, g := range s.onceGrants {
		if g.Req.Owner == owner {
			out = append(out, g)
		}
	}
	return out
}

func (s *memCrossMachineAuthz) RevokeOnceGrant(owner, origin, target, action, command string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneOnceGrantsLocked(s.now())
	for i, g := range s.onceGrants {
		r := g.Req
		if r.Owner == owner && r.OriginMachine == origin && r.TargetMachine == target && r.Action == action && r.Command == command {
			s.onceGrants = append(s.onceGrants[:i], s.onceGrants[i+1:]...)
			return true
		}
	}
	return false
}

func (s *memCrossMachineAuthz) ListPending(owner string) []PendingEvent {
	s.mu.Lock()
	defer s.unlockAndDeliver()
	now := s.now()
	s.prunePendingLocked(now)
	var out []PendingEvent
	for _, ev := range s.pending {
		if ev.Owner == owner {
			out = append(out, ev)
		}
	}
	return out
}

// SettlePending 逐条结清（语义见接口注释）。核对、摘除与装授权在同一个临界区里完成：赢家装上授权之前，
// 别的结清、过期清扫和撞门复用都看不到一个「已摘除却还没装好」的中间态。
func (s *memCrossMachineAuthz) SettlePending(owner, id string, how PendingSettlement, onceTTL time.Duration) (PendingEvent, bool) {
	switch how {
	case PendingSettleAllowOnce, PendingSettleAlways, PendingSettleReject:
	default:
		return PendingEvent{}, false
	}
	s.mu.Lock()
	defer s.unlockAndDeliver()
	now := s.now()
	ev, ok := s.pending[id]
	if !ok || ev.Owner != owner {
		return PendingEvent{}, false // 非本人的事件视作不存在，也不动它
	}
	if ev.Expired(now) {
		s.takePendingLocked(id, PendingOutcomeExpired, now) // 过期的不能再被批准：就地按过期结清
		return PendingEvent{}, false
	}
	outcome := PendingOutcomeRejected
	switch how {
	case PendingSettleAllowOnce:
		outcome = PendingOutcomeAllowOnce
	case PendingSettleAlways:
		outcome = PendingOutcomeAlways
	}
	s.takePendingLocked(id, outcome, now)
	switch how {
	case PendingSettleAllowOnce:
		s.allowOnceLocked(ev.Req(), onceTTL, now)
	case PendingSettleAlways:
		r := ev.Req()
		s.addCommandRuleLocked(CommandRule{
			Owner: r.Owner, OriginMachine: r.OriginMachine, TargetMachine: r.TargetMachine,
			Action: r.Action, Command: r.Command, CreatedAt: now,
		})
	}
	return ev, true
}

// SettlePendingOnRoute 整路由结清（语义见接口注释）。过期的一并清掉，但不算进返回值。
func (s *memCrossMachineAuthz) SettlePendingOnRoute(owner, origin, target string) []PendingEvent {
	s.mu.Lock()
	defer s.unlockAndDeliver()
	now := s.now()
	var out []PendingEvent
	for id, ev := range s.pending {
		if ev.Owner != owner || ev.OriginMachine != origin || ev.TargetMachine != target {
			continue
		}
		if ev.Expired(now) {
			s.takePendingLocked(id, PendingOutcomeExpired, now)
			continue
		}
		s.takePendingLocked(id, PendingOutcomeCovered, now)
		out = append(out, ev)
	}
	return out
}

// takePendingLocked 摘除一个待授权事件（调用方持锁）。这是单事件待授权离开 pending 的唯一一处状态转换：
// 逐条结清、整路由结清与过期清扫都经这里。它在锁内定下唯一终态，写进终态记录并放进待投递队列
// （[汇流 DC-5b · V2-3]）；调用方以 unlockAndDeliver 解锁，终态在锁外按发生顺序交给 sink。
func (s *memCrossMachineAuthz) takePendingLocked(id string, outcome PendingTerminalOutcome, now time.Time) (PendingEvent, bool) {
	ev, ok := s.pending[id]
	if !ok {
		return PendingEvent{}, false
	}
	delete(s.pending, id)
	t := PendingTerminal{
		ID: ev.ID, Owner: ev.Owner, Sub: accessSubCommand, OriginMachine: ev.OriginMachine, TargetMachine: ev.TargetMachine,
		Action: ev.Action, CreatedAt: ev.CreatedAt, Outcome: outcome, SettledAt: now,
	}
	if exp, ok := ev.ExpiresAt(); ok {
		t.ExpiresAt = exp
	}
	s.terminals[ev.ID] = t
	s.pruneTerminalsLocked(now)
	s.outbox = append(s.outbox, t)
	return ev, true
}

// pruneTerminalsLocked 维持终态记录的上界（调用方持锁）：超过保留期的按分钟粒度清，超过条数上限时淘汰最旧的。
func (s *memCrossMachineAuthz) pruneTerminalsLocked(now time.Time) {
	if now.Sub(s.terminalPrune) >= time.Minute {
		s.terminalPrune = now
		for id, t := range s.terminals {
			if now.Sub(t.SettledAt) > pendingTerminalRetention {
				delete(s.terminals, id)
			}
		}
	}
	for len(s.terminals) > pendingTerminalMax {
		oldestID := ""
		var oldest time.Time
		for id, t := range s.terminals {
			if oldestID == "" || t.SettledAt.Before(oldest) {
				oldestID, oldest = id, t.SettledAt
			}
		}
		delete(s.terminals, oldestID)
	}
}

// unlockAndDeliver 解锁，然后把这一段临界区里产出的终态交给 sink（锁外调用，sink 可以回头读 store）。
func (s *memCrossMachineAuthz) unlockAndDeliver() { s.unlockAndDeliverContext(context.Background()) }

func (s *memCrossMachineAuthz) unlockAndDeliverContext(ctx context.Context) {
	out, sink := s.outbox, s.sink
	s.outbox = nil
	s.mu.Unlock()
	if len(out) > 0 && sink != nil {
		sink(ctx, out)
	}
}

// SetTerminalSink 见接口注释。
func (s *memCrossMachineAuthz) SetTerminalSink(sink func([]PendingTerminal)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sink == nil {
		s.sink = nil
		return
	}
	s.sink = func(_ context.Context, ts []PendingTerminal) { sink(ts) }
}

func (s *memCrossMachineAuthz) SetTerminalSinkContext(sink func(context.Context, []PendingTerminal)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = sink
}

// prunePendingLocked 清过期待授权事件（调用方持锁），每条都产出 expired 终态。
func (s *memCrossMachineAuthz) prunePendingLocked(now time.Time) {
	for id, ev := range s.pending {
		if ev.Expired(now) {
			s.takePendingLocked(id, PendingOutcomeExpired, now)
		}
	}
}

// SweepExpired 见接口注释。
func (s *memCrossMachineAuthz) SweepExpired() { s.SweepExpiredContext(context.Background()) }

func (s *memCrossMachineAuthz) SweepExpiredContext(ctx context.Context) {
	s.mu.Lock()
	defer s.unlockAndDeliverContext(ctx)
	now := s.now()
	s.prunePendingLocked(now)
	s.pruneTerminalsLocked(now)
	s.pruneRouteEpochsLocked(now)
}

// PendingOutcome 见接口注释。
func (s *memCrossMachineAuthz) PendingOutcome(owner, id string) PendingTerminalOutcome {
	s.mu.Lock()
	defer s.unlockAndDeliver()
	now := s.now()
	if ev, ok := s.pending[id]; ok {
		if ev.Owner != owner {
			return ""
		}
		if ev.Expired(now) {
			s.takePendingLocked(id, PendingOutcomeExpired, now)
			return PendingOutcomeExpired
		}
		return PendingStillPending
	}
	if t, ok := s.terminals[id]; ok && t.Owner == owner {
		return t.Outcome
	}
	return ""
}

// LookupPending 见接口注释。纯读：已过期还没清扫的仍按 pending 记录返回（调用方按 ExpiresAt 呈现为过期），
// 不在这里就地结清——投影在分段锁里读它，不能回调终态投递。
func (s *memCrossMachineAuthz) LookupPending(owner, id string) (PendingRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev, ok := s.pending[id]; ok && ev.Owner == owner {
		return PendingRecord{Pending: true, Event: ev}, true
	}
	if t, ok := s.terminals[id]; ok && t.Owner == owner {
		return PendingRecord{Terminal: t}, true
	}
	return PendingRecord{}, false
}

// ListTerminals 见接口注释。
func (s *memCrossMachineAuthz) ListTerminals(owner string) []PendingTerminal {
	s.mu.Lock()
	defer s.unlockAndDeliver()
	now := s.now()
	s.prunePendingLocked(now)
	var out []PendingTerminal
	for _, t := range s.terminals {
		if t.Owner == owner && now.Sub(t.SettledAt) <= pendingTerminalRetention {
			out = append(out, t)
		}
	}
	return out
}

// ── 授权纪元（[汇流 DC-5b · V2-2]）──

// Epoch 见接口注释。
func (s *memCrossMachineAuthz) Epoch(owner, origin, target string) AuthzEpoch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epochLocked(owner, origin, target)
}

func (s *memCrossMachineAuthz) epochLocked(owner, origin, target string) AuthzEpoch {
	return AuthzEpoch{Owner: s.ownerEpochs[owner], Route: s.routeEpochs[routeEpochKey{owner, origin, target}].v}
}

// bumpRouteLocked 在路由上装了授权（一次性 grant、命令规则、委派）时改路由版本（调用方持锁）。
func (s *memCrossMachineAuthz) bumpRouteLocked(owner, origin, target string) {
	now := s.now()
	s.epochSeq++
	s.routeEpochs[routeEpochKey{owner, origin, target}] = routeEpochEntry{v: s.epochSeq, at: now}
	if now.Sub(s.epochPrune) >= time.Minute {
		s.pruneRouteEpochsLocked(now)
	}
}

// pruneRouteEpochsLocked 删掉超过 routeEpochRetention 没有变动的路由版本（调用方持锁）。被删的路由下次读到 0：
// 版本取自全局序列，不会撞回 park 时读到的旧值，至多让一个挂起项多重跑一次，不会漏掉唤醒。
func (s *memCrossMachineAuthz) pruneRouteEpochsLocked(now time.Time) {
	s.epochPrune = now
	for k, e := range s.routeEpochs {
		if now.Sub(e.at) > routeEpochRetention {
			delete(s.routeEpochs, k)
		}
	}
}

// pruneOnceGrantsLocked 清过期一次性 grant（调用方持锁）。
func (s *memCrossMachineAuthz) pruneOnceGrantsLocked(now time.Time) {
	kept := s.onceGrants[:0]
	for _, g := range s.onceGrants {
		if !expired(g.Expiry, now) {
			kept = append(kept, g)
		}
	}
	s.onceGrants = kept
}

// defaultAuthzOnceTTL 「允许这次」一次性 grant 默认存活窗口（短，agent 重试即消费）。
const defaultAuthzOnceTTL = 5 * time.Minute

// expired 报告 expiry 在 now 是否已过（零值 = 长期不过期，见 Delegation/FleetUnlock 语义）。
func expired(expiry, now time.Time) bool {
	if expiry.IsZero() {
		return false
	}
	return !now.Before(expiry)
}

// 编译期断言 memCrossMachineAuthz 满足接口（换 backend 时同款断言护栏）。
// 注：req.Action 取值应为 wire.RemoteActionExec / wire.RemoteActionAgent（调用方 remote_routing.go 填入）。
var _ CrossMachineAuthz = (*memCrossMachineAuthz)(nil)
