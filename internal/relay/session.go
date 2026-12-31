package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/kit/termmark"
	"github.com/lumenlanai/kite/wire"
)

type terminalSessionFacts struct {
	Fingerprint   string `json:"hostKeyFingerprint,omitempty"`
	CredentialRev uint64 `json:"credentialRev,omitempty"`
}

// Session 是一个 agent 会话的 relay 侧视图（[architecture SessionStore]）。
type Session struct {
	convDiagnostics map[string]wire.ConvShape `json:"-"`
	terminalFacts   terminalSessionFacts
	ResumeFailure   string `json:"resumeFailure,omitempty"`
	// Watchlist 是云鸢托管的等待项（观察、待叫醒、定时器）；视图派生，没有等待项时不带。
	Watchlist        *wire.SessionWatchlist `json:"watchlist,omitempty"`
	BackgroundShells int                    `json:"backgroundShells,omitempty"`
	SyncState        string                 `json:"syncState,omitempty"`
	syncObservedAtMs int64
	// resumableUnconfirmed：relay 重启后回填的已结束会话，可恢复标注还没经所属电脑重连对账确认。
	resumableUnconfirmed bool
	ID                   string                 `json:"id"`
	MachineID            string                 `json:"machineId"`
	ServerID             string                 `json:"serverId,omitempty"`
	Target               *wire.TerminalTarget   `json:"target,omitempty"`
	LastCommand          *wire.LastCommand      `json:"lastCommand,omitempty"` // live terminal metadata; never persisted
	Operator             string                 `json:"operator,omitempty"`
	Phase                wire.SessionPhaseValue `json:"phase"`
	RunID                string                 `json:"runId,omitempty"`
	PhaseLegacy          bool                   `json:"-"`
	PhaseGeneration      string                 `json:"generation,omitempty"`
	// StartRequestID 是开这个对话的请求编号（relay 热状态：十分钟后不再带，重启后不复活）。
	// 名字以网页 wire/view.ts 的 session.startRequestId 为准。
	StartRequestID   string    `json:"startRequestId,omitempty"`
	startRequestIDAt time.Time `json:"-"`
	// DaemonTurnSeq 是已接受的 daemon 自签代际水位（ACP）：只有序号严格更大的 d: 代际才能关本轮，
	// 旧的迟到代际一律不认（A3 修法 A）。随会话快照持久化，relay 重启后仍然有效。
	DaemonTurnSeq uint64            `json:"daemonTurnSeq,omitempty"`
	PhaseFailure  *wire.TurnFailure `json:"failure,omitempty"`
	PhaseWaiting  bool              `json:"phaseWaiting"`
	// PhaseAt 是 Phase / PhaseWaiting / BackgroundShells 三者最近一次变化的时刻（毫秒，同一会话严格递增）。
	// session.phase 帧的 at 与快照的 phaseAt 取同一个值，网页据此比较帧与快照谁更新。
	// 只在内存里：不进数据库列，relay 重启后装入时重置为装入时刻。
	PhaseAt             int64      `json:"phaseAt,omitempty"`
	PhaseWaitStartedAt  *time.Time `json:"-"`
	PhaseWaitNotifiedAt *time.Time `json:"-"`
	// ArchiveMachineID 是归档的机器锚点：对话被合并改挂到另一台电脑后，归档与回收站状态仍按原来的电脑定位。空 = 就是 MachineID。
	ArchiveMachineID string `json:"-"`
	Agent            string `json:"agent"`
	Vendor           string `json:"vendor"`
	// AgentLocale 是这个对话开始时记下的账号语言（design v2）：
	// 之后改账号语言不影响已有对话。空串 = 改动之前的旧对话，按 zh 读。**已持久化**（sessions.agent_locale 列，migration 0254）。
	AgentLocale string `json:"agentLocale,omitempty"`
	Workspace   string `json:"workspace"`
	Title       string `json:"title"` // 可读标题：首条 prompt 自动派生 / 用户手动改名；空则 web 回退 id
	// TitleSource is captured when the title is written; legacy titles remain protected.
	TitleSource string `json:"-"`
	// daemon 确认的启动 effort；对外只读会话自身快照。
	Effort string `json:"effort,omitempty"`
	// daemon 确认的启动模型，可含 CLI 别名；未知的具体名称不得在对外视图中冒充事实。
	Model string `json:"model,omitempty"`
	// EffortState 是启动深度的确认进度（OpenCode 2.x）：requested / confirmed / rejected。
	// 空 = 这一家不报（claude / codex 的深度在启动参数里，没有异步确认这一步）。
	EffortState string `json:"effortState,omitempty"`
	// ToolsAttached / MCPState 是 OpenCode 2.x 插件读回的云鸢工具面连接结果（名字 → 状态词）。
	// 仅内存态：relay 重启后等 daemon 重报；读不到就不说，不猜「已接上」。
	ToolsAttached    *bool                  `json:"toolsAttached,omitempty"`
	MCPState         map[string]string      `json:"mcpState,omitempty"`
	UnappliedOptions []string               `json:"unappliedOptions,omitempty"`
	UnappliedDetails []wire.UnappliedDetail `json:"unappliedDetails,omitempty"`
	// 运行观察和已确认启动值复用 session_events.payload JSON 持久化，无 SQL 迁移。
	RuntimeOptions *wire.RuntimeOptions `json:"runtimeOptions,omitempty"`
	// SwitchSlot 是对话中途换模型 / 思考深度的切换槽（C33，session_switch.go）：同样复用 session_events.payload
	// 持久化，不加列；对外只下发下面三个视图派生字段。值按不可变处理：改它一律换一份新的。
	SwitchSlot *switchSlot `json:"-"`
	// PermissionRecord 是换权限记录（permission_request.go），与 SwitchSlot 同一条快照持久化。
	PermissionRecord *permissionRecord `json:"-"`
	// SwitchModel / PendingSwitch / LastSwitch —— **视图派生态**（decorateSessionView 现算，不入库）：
	// 能不能换、正在排队或生效中的请求、最近一次结束的请求。
	SwitchModel   *switchModelView `json:"switchModel,omitempty"`
	PendingSwitch *switchView      `json:"pendingSwitch,omitempty"`
	LastSwitch    *switchView      `json:"lastSwitch,omitempty"`
	// PermissionSwitch —— 视图派生态（decorateSessionView 现算，不入库）：换模式还没有结论时才有。
	PermissionSwitch *wire.SessionPermissionSwitch `json:"permissionSwitch,omitempty"`
	// PermissionControl —— 视图派生态：对话中换权限的现状，不入库。
	PermissionControl *wire.SessionPermissionControl `json:"permissionControl,omitempty"`
	// TUI 标记本会话跑在「真·交互 TUI 进 PTY」模式：随 session.started 由 daemon 权威
	// 落入，进 fleet 快照让 web 刷新/重连也据此渲染 xterm 终端镜像而非 headless 聊天流。
	// **已持久化**（sessions.tui 列）：relay 重启 Hydrate
	// 回填时仍取回真值，已结束 TUI 会话不再被误当 headless 渲染。
	TUI bool `json:"tui,omitempty"`
	// SecretEligible 是 daemon 按核对记录给出的逐会话结论；旧 daemon 不报。**不入库**：服务端重启后先是 false
	// （按不开放处理），电脑重连时在 hello 里补报后恢复（SecretReason、PermissionMode 同）；旧 daemon 不补报。
	SecretEligible bool   `json:"secretEligible,omitempty"`
	SecretReason   string `json:"secretReason,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
	// Kind 标记会话类别：wire.SessionKindShell=远端原生 shell 终端；空=agent 会话。
	// 随 session.started 由 daemon 权威落入，进 fleet 快照让 web 把 shell 格与 agent 格视觉区分；
	// 也供 session.done 时判定是否落 shell.close 审计。**已持久化**（sessions.kind 列，同 TUI
	// migration 0013）：relay 重启 Hydrate 回填仍取回真值。
	Kind string `json:"kind,omitempty"`
	// Transport 是 daemon 权威上报的实际承载。DSH 的承载持久化到 sessions.transport，
	// relay 重启后 Hydrate 恢复该值；运行状态仍由 daemon 重连认领，ACP 会话不渲染 xterm。
	Transport wire.SessionTransport `json:"transport,omitempty"`
	// PendingResumeRequestID / PendingResumeAt：relay 发出、还没被 daemon 确认的那一次续接（只有走 ACP 的 DSH 才有）。
	// 持久化在会话记录里（sessions.pending_resume_request_id / pending_resume_at），relay 重启后仍认得自己发出的续接；
	// 有效期 pendingResumeTTL，只用一次——确认它的 session.started 落库时，这两个字段在同一条写入里清空。
	PendingResumeRequestID string    `json:"-"`
	PendingResumeAt        time.Time `json:"-"`
	// StartedBy —— 发起本会话的 account：daemon 回流的 SessionStarted.StartedBy 落入，
	// 归档时 AccountID 取它（grantee 起的归 grantee）。**已持久化**（sessions.started_by 列，[ WS-5 /
	// migration 0026]）：relay 重启 Hydrate 经 LoadSessions 回填仍取回真值——治此前「重启丢内存态 → 归档归属
	// 回落 OwnerOf=owner，grantee 起的会话归档被误归 owner」（BUG#2 修复④）。仅 dev/旧档无 StartedBy 时
	// 归档回落 OwnerOf（优雅降级）。
	StartedBy string `json:"startedBy,omitempty"`
	// Action* 是 relay 权威校验后的行动中心身份。普通 web session.start 的同名字段会被清空；
	// 只有行动协调器发起的 attended PTY 能写入。
	ActionProjectID   string          `json:"actionProjectId,omitempty"`
	ActionWorkOrderID string          `json:"actionWorkOrderId,omitempty"`
	ActionRole        wire.ActionRole `json:"actionRole,omitempty"`
	ActionAttempt     uint32          `json:"actionAttempt,omitempty"`
	// Purpose 是 relay 权威校验后的会话用途：
	// 目前只有 memory-govern（用户从记忆页点「让智能体整理一下」开的那个会话）。
	// web 自报的同名字段一律先清空，只有校验通过才由 relay 写入；
	// **已持久化**（sessions.purpose 列，migration 0088）——治理会话可能聊上半小时，
	// 横跨一次 relay 重启不是稀奇事，而这一版收的正是「跑完了没人认」。
	Purpose string `json:"purpose,omitempty"`
	// StartedVia —— 这个会话是从哪里起的：web 网页 / action 行动 / mcp 智能体经 MCP /
	// delegate 生态委托。relay 权威判定（见 resolveSessionStartedVia），daemon 回流值不作数；空 = 更早的
	// 会话或无从判定，如实留空不猜。**已持久化**（sessions.started_via 列，migration 0118）。
	StartedVia string `json:"startedVia,omitempty"`
	// 派发归属：谁派的、为了什么。relay 按调用身份记录（见 noteSessionDispatch），
	// 调用方自报的派发者不作数；空 = 用户自己起的或更早的会话。**已持久化**（migration 0126）。
	// DispatchedBySession —— 派它的会话（会话内智能体经本地 MCP 起会话）；DispatchedByCredential ——
	// 派它的远程智能体凭据；DispatchRef —— 外部引用（如计划条目编号）；Goal —— 一句话目的。
	// 视图层（fleet 快照 / 会话工具）另行组装 dispatchedBy{name}，这里不直接序列化凭据标识。
	DispatchedBySession    string `json:"-"`
	DispatchedByCredential string `json:"-"`
	DispatchRef            string `json:"ref,omitempty"`
	Goal                   string `json:"goal,omitempty"`
	// DispatchedBy —— **视图派生态**（同 AttachControlled）：快照 / 会话工具组装时由 decorateSessionView 现算，
	// 不入库。LastNotice —— 会话里的智能体最近一次给用户发的通知（notify_user），仅内存态。
	DispatchedBy *sessionDispatcher `json:"dispatchedBy,omitempty"`
	// NotifyDispatcher —— **视图派生态**：派出的会话有动静时是否提醒派发它的会话、最近一次的下落。
	NotifyDispatcher *dispatcherNotice `json:"notifyDispatcher,omitempty"`
	// LastStatus —— **视图派生态**：会话经 report_status 最近一次的自述。
	LastStatus *sessionStatus `json:"lastStatus,omitempty"`
	LastNotice *sessionNotice `json:"lastNotice,omitempty"`
	// 陪同行动归属：TaskID —— 属于哪个任务；TaskRole —— main 主对话 / member 任务对话 /
	// former 交接前的主对话。relay 权威、**已持久化**（migration 0127）。Task 是**视图派生态**
	// （decorateSessionView 现算：角色以任务当前的主对话为准）。Context —— 上下文用量（daemon 从智能体自己的
	// 记录里读出来上报），仅内存态：relay 重启后等下一次上报，读不到就没有、不估算。
	taskFreshLight bool
	taskUpdateFrom string
	TaskID         string `json:"-"`
	TaskRole       string `json:"-"`
	// TaskLane：会话属于行动的哪一路（牵线 J1，仅带代号的行动用；relay 写、已持久化）。
	TaskLane       string                   `json:"-"`
	LaneSnapshot   *laneStartSnapshot       `json:"-"`
	Action         *sessionActionView       `json:"action,omitempty"`
	Task           *sessionTaskView         `json:"task,omitempty"`
	Context        *sessionContextUsage     `json:"context,omitempty"`
	ModelStop      *wire.ModelStopView      `json:"modelStop,omitempty"` // memory projection from session_model_stops
	SubtaskSummary *wire.ConvSubtaskSummary `json:"-"`                   // transient, reported only by capable daemon
	Running        bool                     `json:"running"`
	// Blocked / BlockedTool —— 会话阻塞信号：daemon session.blocked 上行落入。
	// true = agent 卡在原生提示等人（仅 claude 有探测器；codex/opencode 诚实无信号恒 false）。
	// **仅内存态**（灯的实时态，relay 重启回落 false、daemon 探测环 10s 内重报）。BlockedTool =
	// transcript 判出的未配对 tool_use 工具名（可空——只有屏尾菜单活性判据时）。
	Blocked           bool               `json:"blocked,omitempty"`
	BlockedTool       string             `json:"-"` // 内部诊断/派生专用；用户可见快照只下发 attentionKind
	StartedAt         time.Time          `json:"startedAt"`
	UpdatedAt         time.Time          `json:"updatedAt"`
	EndedAt           *time.Time         `json:"endedAt,omitempty"`    // 结束时间（持久化 + UI 显示「已结束」）
	ArchivedAt        *time.Time         `json:"archivedAt,omitempty"` // 收起归档的时刻；归档后只读
	Code              string             `json:"code,omitempty"`       // 结束原因（done.code / machine_offline 等）
	AutoUpgradeResume *autoUpgradeResume `json:"autoUpgradeResume,omitempty"`

	archivedBackfillNotice *string // 回填时原样保留成员快照的 last_notice_json

	// SuspendedAt —— 会话「挂起·可重连」起点（[修 #13]）：daemon 离线超 grace 但未超 suspend TTL 时由 Suspend 置、
	// 复活/真结束时清。suspended 语义 = SuspendedAt!=nil && EndedAt==nil（Running 仍由 phase 推导，web 显「离线·
	// 重连中」而非「已结束」，DELETE 因 Running=false 不 409）。**仅内存态**（同 Effort 不持久化；relay 重启
	// Hydrate 对 Running=false && EndedAt==nil 的回填重置此起点，继续可重连）。
	SuspendedAt *time.Time `json:"suspendedAt,omitempty"`
	// AttachControlled —— 本会话此刻是某在途接入的镜像会话（「被控中」）。
	// **视图派生态**：buildFleetSnapshot 每次构建时据 attach registry（byMirror）现算，不入 SessionStore、
	// 不持久化——接入收回（含 attach.closed 各路）后下一帧快照自然消失。web 据此在机器会话列表打
	// 「被控中」徽标 + 禁点击激活（观察/接手走 PiP 与互换，防双视图对同一 PTY 争抢 resize/input 的显示混乱）。
	AttachControlled bool `json:"attachControlled,omitempty"`
	// TermSnapshot —— TUI 会话结束时的最终屏快照：daemon 在 emitDone 前上行
	// term.snapshot.persist，relay 落此列（base64 的 PTY 回滚缓冲，有界 ≤ daemon ring 256KB）。web
	// 点开 ended TUI 会话时，relay 随 history 回灌成 term.snapshot.response 渲染最终画面（取代空白）。
	// **不进 fleet 快照 JSON**（json:"-"）——体量大且只在点开单会话时按需用，不该随高频机群广播。
	TermSnapshot string `json:"-"`
	// TermSnapshotSeq —— 上面快照截止处的 term.output 序号（去重用，随回灌的 lastSeq 透传）。
	TermSnapshotSeq int64 `json:"-"`
	// termSnapshotClean —— TermSnapshot 已按现行规则脱敏过（写入时洗过，或读出口洗过并写回）；只存内存。
	termSnapshotClean bool
	taskEndDeferred   bool
	// Resumable —— 本已终结会话是否**可经 vendor 原生 resume 真恢复上下文**。daemon 权威
	// 计算（session.done.Resumable / Hello.ResumableSessions），relay 落此进 fleet 快照，web 据此在「已结束
	// （只读）」卡亮/灰「恢复会话」入口。
	//
	// 持久化口径（写清取舍）：json tag **必须保留**——fleet 快照直接序列化本结构体，web
	// 读的就是 `resumable` 键；MySQL repo（session_repo_mysql.go）按显式列存取、无 resumable 列 → 真持久层
	// **不落此字段**；内存 repo（memSessionRepo）保存整结构体快照，但其生命周期 = relay 进程内，跨重启必空。
	// 语义上仍是**内存态**：权威来源只有 daemon 回流，relay 重启后由 Hydrate **防御性重置 false**（见
	// Hydrate 注）、等 daemon 重连 hello 的 ResumableSessions 回填；重启空窗内回落 false=不可恢复，零冒充（G1）。
	// 只对 EndedAt!=nil 的会话有意义。
	Resumable bool `json:"resumable,omitempty"`
}

// StoredEvent 是持久化的一条会话事件，带单调 seq（取代环形缓存）。
type StoredEvent struct {
	SessionID string
	Seq       int64
	Type      wire.Type
	Frame     wire.Frame
	// DeliveryID 只对 daemon P0 终态事件非空；持久层唯一索引把 inbox 重试收敛到
	// 同一条历史事件，旧事件保持 NULL/空串。
	DeliveryID string
	Generation string
	At         time.Time
}

func sessionEventGeneration(frame wire.Frame) string {
	switch frame.Type {
	case wire.TypeTurnStarted:
		var event wire.TurnStarted
		if frame.Decode(&event) == nil {
			return event.Generation
		}
	case wire.TypeTurnDone:
		var event wire.TurnDone
		if frame.Decode(&event) == nil {
			return event.Generation
		}
	}
	return ""
}

// SessionRepo 是会话与事件的持久化后端。
// DSN 空时退回内存实现（保本地 / 单测可跑）；接真 RDS 时才有「relay 重启不丢」。
type SessionRepo interface {
	// SaveSession upsert 一条会话快照（含 endedAt/code）。
	SaveSession(s Session) error
	UpdateSession(s Session, update sessionUpdate) error
	// SaveEvent 落一条会话事件，relay 分配的单调 seq 一并存。
	// 返回 (saved=false, nil) 表示该 (sessionID, seq) 已存在被去重吞掉（MySQL INSERT IGNORE
	// 命中）；调用方据此打 warn（撞号被吞不许继续静默丢事件造历史空洞）。
	SaveEvent(e StoredEvent) (saved bool, err error)
	// LoadEventByDelivery 查同一会话里已由可靠 inbox 落过的事件。deliveryID 为空恒未命中。
	LoadEventByDelivery(sessionID, deliveryID string) (StoredEvent, bool, error)
	// LoadEventByGeneration 走 (session_id,type,generation) 定向索引；用于 relay 重启
	// 校验 generation 与 legacy→reliable 语义去重，禁止分页扫描长历史。
	LoadEventByGeneration(sessionID string, typ wire.Type, generation string) (StoredEvent, bool, error)
	// LoadLifecycleEventAfter checks whether a persisted session.started has been
	// superseded by a later start/end incarnation.  This is the durable tombstone
	// used when an applied inbox row has already aged out but the daemon replays its
	// old outbox delivery.
	LoadLifecycleEventAfter(sessionID string, afterSeq int64) (StoredEvent, bool, error)
	// HasSessionDoneInCurrentLifecycle reports whether a done boundary exists after the
	// most recent session.started.  Synthetic finalization reconciliation uses it to
	// recover a missing terminal history row without duplicating real daemon history.
	HasSessionDoneInCurrentLifecycle(sessionID string) (bool, error)
	// LoadEvents 取某会话 seq > sinceSeq 的事件（按 seq 升序），limit<=0 用调用方默认。
	LoadEvents(sessionID string, sinceSeq int64, limit int) ([]StoredEvent, error)
	// LoadEventsBefore 按反向游标取历史尾页：beforeSeq<=0 从最新事件开始，
	// 否则只取 seq < beforeSeq；返回值必须按 seq 降序。
	LoadEventsBefore(sessionID string, beforeSeq int64, limit int) ([]StoredEvent, error)
	// LoadStateEvents 只取构建会话最新状态投影所需的稀疏事件，按 seq 升序。
	// limit / maxBytes 是应用内存硬顶；complete=false 表示事件曾被淘汰或超顶，
	// 调用方必须把 state 标为 omitted，不得用截断结果冒充完整当前态。
	LoadStateEvents(sessionID string, limit, maxBytes int) (events []StoredEvent, complete bool, err error)
	sessionWaitRepository
	// LoadSessions 取全部会话快照（relay 启动回填热缓存用；内存实现可返回空）。
	LoadSessions() ([]Session, error)
	ArchiveSession(id string, at time.Time) error
	LoadArchivedSession(id string) (Session, bool, error)
	ListArchivedSessionsByTask(taskID, after string, limit int) ([]Session, error)
	ListArchivedSessionIDsByTask(taskID string) ([]string, error)
	ListArchivedSessionIDsByMachine(machineID string) ([]string, error)
	InsertArchivedSessionIfAbsent(Session) (bool, error)
	DeleteArchivedSessionIfUnreferenced(id string) (bool, error)
	// MaxSeq 返回 repo 里已落事件的最大 seq（无事件返回 0）。relay 启动据此恢复 seq 水位，
	// 续接不撞 DB 旧 seq。
	MaxSeq() (int64, error)
	// DeleteSession 物理删一个会话及其全部事件；审计流水不在此删。
	DeleteSession(id string) error
	DeleteSessionKeepingConversation(id string) error
}

// memSessionEventCap 是内存 fallback 每会话事件的**硬上界**（超界淘汰最旧）。
// 取比典型 hotCap（200）宽裕的值，让无 RDS 时也能回看一段较长 transcript；
// 但**必须有界**——内存 fallback 长跑不能无限增长（否则 OOM，见 G1 / major C）。
// 真正「超长不丢 / 重启不丢」靠接真 RDS（MySQL repo），内存 fallback 只是有界易失兜底。
const memSessionEventCap = 5000

const (
	// latest-state 会在打开/刷新最新历史窗口时构建。即使会话极长或
	// 持久层被写入异常大帧，一次请求也不得无界占用 relay 内存。
	historyStateMaxEvents = 4096
	historyStateMaxBytes  = 8 << 20
)

// memSessionRepo 是 SessionRepo 的内存实现（DSN 空 / 单测 fallback）。
//
// 诚实标注（G1）：纯内存 = 仅 relay 进程内存活、**重启即丢**；且每会话事件**有界**
// （上界 memSessionEventCap，超界淘汰最旧）——长跑不会无界增长 OOM，但超长会话会丢最旧段。
// 「重启不丢 / 超长完整持久」需真 RDS（MySQL repo）；内存实现绝不假装完整持久（见 plan 红线 G1）。
type memSessionRepo struct {
	mu              sync.RWMutex
	sessions        map[string]Session
	events          map[string][]StoredEvent // sessionId -> 按 seq 升序（有界，超 memSessionEventCap 淘汰最旧）
	eventsTruncated map[string]bool          // 只要淘汰过即不再声称 latest-state 完整
	waits           map[string]map[string]sessionWait
	waitPositions   map[string]sessionWaitPosition
	eventCap        int
}

// seenSeq 报告某会话 seq 是否已在热缓存里（撞号检测；调用方持锁）。
func (r *memSessionRepo) seenSeq(sessionID string, seq int64) bool {
	for _, e := range r.events[sessionID] {
		if e.Seq == seq {
			return true
		}
	}
	return false
}

// NewMemSessionRepo 构建内存会话仓（DSN 空时的诚实 fallback：不持久、重启丢、每会话事件有界）。
func NewMemSessionRepo() *memSessionRepo {
	return &memSessionRepo{
		sessions:        make(map[string]Session),
		events:          make(map[string][]StoredEvent),
		eventsTruncated: make(map[string]bool),
		eventCap:        memSessionEventCap,
	}
}

func (r *memSessionRepo) SaveSession(s Session) error {
	s.LastCommand = nil
	normalizeSessionPhase(&s)
	s.PhaseFailure = safePhaseFailure(s.PhaseFailure)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[s.ID] = s
	return nil
}

func (r *memSessionRepo) SaveEvent(e StoredEvent) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// 撞号检测（与 MySQL INSERT IGNORE 对齐）：同 (sessionID, seq) 已存在 → 去重不落、返回 saved=false
	// 供调用方 warn（别静默丢造历史空洞）。
	if r.seenSeq(e.SessionID, e.Seq) {
		return false, nil
	}
	if e.DeliveryID != "" {
		for _, existing := range r.events[e.SessionID] {
			if existing.DeliveryID == e.DeliveryID {
				return false, nil
			}
		}
	}
	buf := append(r.events[e.SessionID], e)
	// 有界淘汰：超上界丢最旧（无 RDS 时防长跑无界增长 OOM，见 G1 / major C）。
	if r.eventCap > 0 && len(buf) > r.eventCap {
		buf = buf[len(buf)-r.eventCap:]
		if r.eventsTruncated == nil {
			r.eventsTruncated = make(map[string]bool)
		}
		r.eventsTruncated[e.SessionID] = true
	}
	r.events[e.SessionID] = buf
	return true, nil
}

func (r *memSessionRepo) LoadEventByDelivery(sessionID, deliveryID string) (StoredEvent, bool, error) {
	if deliveryID == "" {
		return StoredEvent{}, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, event := range r.events[sessionID] {
		if event.DeliveryID == deliveryID {
			return event, true, nil
		}
	}
	return StoredEvent{}, false, nil
}

func (r *memSessionRepo) LoadEventByGeneration(sessionID string, typ wire.Type, generation string) (StoredEvent, bool, error) {
	if sessionID == "" || generation == "" {
		return StoredEvent{}, false, nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	events := r.events[sessionID]
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.Type != typ {
			continue
		}
		got := event.Generation
		if got == "" {
			got = sessionEventGeneration(event.Frame)
		}
		if got == generation {
			return event, true, nil
		}
	}
	return StoredEvent{}, false, nil
}

func (r *memSessionRepo) LoadLifecycleEventAfter(sessionID string, afterSeq int64) (StoredEvent, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, event := range r.events[sessionID] {
		if event.Seq > afterSeq && (event.Type == wire.TypeSessionStarted || event.Type == wire.TypeTurnStarted ||
			event.Type == wire.TypeSessionDone) {
			return event, true, nil
		}
	}
	return StoredEvent{}, false, nil
}

func (r *memSessionRepo) HasSessionDoneInCurrentLifecycle(sessionID string) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var lastStart int64
	for _, event := range r.events[sessionID] {
		if event.Type == wire.TypeSessionStarted && event.Seq > lastStart {
			lastStart = event.Seq
		}
	}
	for _, event := range r.events[sessionID] {
		if event.Type == wire.TypeSessionDone && event.Seq > lastStart {
			return true, nil
		}
	}
	return false, nil
}

// MaxSeq 返回内存里已落事件的最大 seq（无事件返回 0）。 seq 水位恢复用。
func (r *memSessionRepo) MaxSeq() (int64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var max int64
	for _, evs := range r.events {
		for _, e := range evs {
			if e.Seq > max {
				max = e.Seq
			}
		}
	}
	return max, nil
}

func (r *memSessionRepo) LoadEvents(sessionID string, sinceSeq int64, limit int) ([]StoredEvent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	all := r.events[sessionID]
	out := make([]StoredEvent, 0, len(all))
	for _, e := range all {
		if e.Seq <= sinceSeq || (e.Type == switchSlotEvent || e.Type == dshAskStateEvent) { // 槽快照是内部状态，不进回放
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *memSessionRepo) LoadEventsBefore(sessionID string, beforeSeq int64, limit int) ([]StoredEvent, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 {
		return nil, nil
	}
	all := r.events[sessionID]
	capacity := limit
	if capacity > len(all) {
		capacity = len(all)
	}
	out := make([]StoredEvent, 0, capacity)
	for i := len(all) - 1; i >= 0; i-- {
		e := all[i]
		if beforeSeq > 0 && e.Seq >= beforeSeq || (e.Type == switchSlotEvent || e.Type == dshAskStateEvent) {
			continue
		}
		out = append(out, e)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *memSessionRepo) LoadStateEvents(sessionID string, limit, maxBytes int) ([]StoredEvent, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 || maxBytes <= 0 || r.eventsTruncated[sessionID] {
		return nil, false, nil
	}
	all := r.events[sessionID]
	out := make([]StoredEvent, 0, min(limit, len(all)))
	totalBytes := 0
	for _, event := range all {
		if historyStateEventType(event.Type) {
			if len(out) >= limit || len(event.Frame.Payload) > maxBytes-totalBytes {
				return nil, false, nil
			}
			out = append(out, event)
			totalBytes += len(event.Frame.Payload)
		}
	}
	return out, true, nil
}

func (r *memSessionRepo) LoadSessions() ([]Session, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		if s.ArchivedAt == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *memSessionRepo) ArchiveSession(id string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[id]; ok && s.ArchivedAt == nil {
		s.ArchivedAt = &at
		r.sessions[id] = s
		r.deleteMemoryWaitsLocked(id)
	}
	return nil
}

func (r *memSessionRepo) LoadArchivedSession(id string) (Session, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sessions[id]
	if !ok || s.ArchivedAt == nil {
		return Session{}, false, nil
	}
	return s, true, nil
}

func (r *memSessionRepo) ListArchivedSessionsByTask(taskID, after string, limit int) ([]Session, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Session
	for _, s := range r.sessions {
		if s.ArchivedAt != nil && s.TaskID == taskID && s.ID > after {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memSessionRepo) ListArchivedSessionIDsByTask(taskID string) ([]string, error) {
	return r.archivedSessionIDs(func(s Session) bool { return s.TaskID == taskID }), nil
}

func (r *memSessionRepo) ListArchivedSessionIDsByMachine(machineID string) ([]string, error) {
	return r.archivedSessionIDs(func(s Session) bool { return s.MachineID == machineID }), nil
}

func (r *memSessionRepo) archivedSessionIDs(matches func(Session) bool) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var ids []string
	for _, s := range r.sessions {
		if s.ArchivedAt != nil && matches(s) {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func (r *memSessionRepo) InsertArchivedSessionIfAbsent(s Session) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.sessions[s.ID]; ok {
		return false, nil
	}
	r.sessions[s.ID] = s
	return true, nil
}

// Storage trash and its archive references use MySQL. The memory repository
// has no storage-trash references to check.
func (r *memSessionRepo) DeleteArchivedSessionIfUnreferenced(id string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[id].ArchivedAt == nil {
		return false, nil
	}
	r.deleteSessionLocked(id)
	return true, nil
}

// DeleteSession 删一个会话及其事件。
func (r *memSessionRepo) DeleteSessionKeepingConversation(id string) error {
	return r.DeleteSession(id)
}

func (r *memSessionRepo) DeleteSession(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteSessionLocked(id)
	return nil
}

func (r *memSessionRepo) deleteSessionLocked(id string) {
	delete(r.sessions, id)
	delete(r.events, id)
	r.deleteMemoryWaitsLocked(id)
	delete(r.eventsTruncated, id)
}

// SessionStore 维护会话注册表 + 路由映射（sessionId→machineId）+ 单调 seq 事件热缓存，
// 背后挂 SessionRepo 写穿落库。
//
// 退化为「热缓存 + 写穿」：内存 hotEvents 保最近 hotCap 条供低延迟回灌，权威历史在 repo；
// History 优先走 repo（含 relay 重启前历史），repo 缺命中再兜底热缓存。
type endedTicket struct {
	StartedBy      string
	ArchiveMachine string
	EndedAt        time.Time
}

type lifecycleDispatch struct {
	machineID, runID string
	gen              uint64
}

type SessionStore struct {
	mu sync.RWMutex
	// endHook 在对话结束（含细化）落库之后调用；持有写锁，实现必须自己转异步。
	endHook func(sessionID string, resumable bool)
	// DB writes are serialized per session without holding mu.  A slow RDS operation
	// for session A must never block Get/routing/input for unrelated session B.
	writeMu      [64]sync.Mutex
	seqMu        sync.Mutex
	sessions     map[string]*Session
	dispatched   map[string]lifecycleDispatch
	endedTickets map[string]endedTicket
	hotEvents    map[string][]StoredEvent // sessionId -> 最近事件热缓存（capped）
	hotCap       int
	seq          int64 // 全局单调序号源（跨会话单增即可，回灌按会话过滤）
	repo         SessionRepo
	now          func() time.Time
	onWork       func(string, time.Time)
	// hydrated 记 relay 启动时从持久层回填的会话 ID（跨重启幸存）。可见性兜底据此 fail-close：
	// 持久会话 + 其机器 owner 解不出（重启 owner 丢）→ 不当公开。
	hydrated         map[string]struct{}
	sessionsHydrated bool // Automatic action endings require a complete session census.
	// recoveryTombstones 记清点不完整期间被删掉的会话：补回填时库里的旧快照不能把它们复活（-2）。
	recoveryTombstones map[string]struct{}
	// pendingDaemonEnds 记清点不完整期间 daemon 以 hello.EndedSessions **明确报告已结束**、而本进程缓存里
	// 还没有的会话：sessionID → 报告它的机器集合。库里的旧 running 快照比这条报告旧，补回填时不能把它盖掉
	// （REVIEW-KITE-1345 -2）。机器归属在补回填拿到库里快照时核验：快照的 MachineID 必须在报告集合里。
	pendingDaemonEnds map[string]map[string]struct{}
	// recoveredDaemonEnds 是补回填时按上面的报告落了终态的会话，等 App 侧做终态收敛（历史终态行、通知）。
	recoveredDaemonEnds []string
	// pendingApprovalSessions 记「有待决审批的会话」（main 在 Hydrate 前由 ApprovalStore 注入）。
	// reconcile 据此**排除**这些会话——卡审批会话不该被误判幽灵 Done，否则 daemon 子进程悬挂
	// 等审批响应永不回。
	pendingApprovalSessions map[string]bool
	// log 供撞号 warn / reconcile info；nil-safe，构造默认 Nop，main 注入真 logger。
	log *zap.Logger
	// runTracker projects content-free lifecycle intervals for internal operations.
	// It is deliberately separate from SessionRepo so session history and content can
	// never leak into the operations table by an accidental SELECT/join.
	runTracker *sessionRunTracker
	// pendingDispatch 记 relay 自己派发、还没等到 session.started 的会话是谁派的：
	// sessionID → sessionDispatch。首登记时落到会话上并删掉；派发失败由调用方撤回。
	pendingDispatch sync.Map
	// startSelections 记 relay 下发 session.start 前定下的模型 / 深度来由（explicit / tier + 档位键）：
	// sessionID → startSelection。session.started 首登记时取走写进快照；十分钟后自然过期。
	startSelections sync.Map
	// deleteHook 在会话被删之前调用（陪同行动的记录要留下这个对话）。约束挂在仓储入口：
	// 用户移除、机器移除、账号注销清会话都经过 Delete，换一条删的路也不会漏。
	deleteHook      func(Session) error
	archiveHook     func(Session) error
	afterDeleteHook func(Session)
	// removedHook 在会话删净之后调用（所有删除路径都经 DeleteDurable，约束挂在仓储入口）：通知网页「这个会话没了」。
	removedHook func(Session)
	// startAdmit：session.started 登记前的准入钩子（见 SetStartAdmission）。
	resetDSHAsks      func(string, string) error // lifecycle reset, called under session write lock
	phaseOtherWaiting func(string) bool
	startAdmit        func(wire.SessionStarted) (func(error), error)
	// localeResolver 在 session.started 登记前取账号当前语言（见 SetLocaleResolver）：
	// 在 SessionStore 锁外调用一次，只读 ui_prefs，不得回调任何 SessionStore 方法；出错返回 ""（按 zh）。
	localeResolver func(owner string) string
	afterStart     func(string)
	lightActions   *sessionActionPolicy
	// turnWatch：等某个会话下一次 turn.done 落库（见 session_turn_watch.go）。
	turnWatch turnDoneWatch
}

// SetDeleteHook 装删除前钩子（App 装配时调用一次）。
func (s *SessionStore) SetDeleteHook(fn func(Session) error) { s.deleteHook = fn }
func (s *SessionStore) SetAfterDeleteHook(fn func(Session))  { s.afterDeleteHook = fn }
func (s *SessionStore) SetRemovedHook(fn func(Session))      { s.removedHook = fn }

// sessionDispatch 是派发归属的四个字段（见 Session 同名字段），外加起会话时就定下的任务归属。
type sessionDispatch struct {
	LaneSnapshot       *laneStartSnapshot
	LaneOverrideReason string
	BySession          string
	ByCredential       string
	Ref                string
	Goal               string
	TaskID             string
	TaskRole           string
	TaskLane           string
	// At：登记时刻。起了却一直没回 session.started 的登记超过 pendingDispatchTTL 就不再算「在派」（见 HasPendingTaskDispatch）。
	At time.Time
	// FailedCode：会话还没登记，daemon 的终态（起不来 / 秒退）就先到了，这里记下它的结束码。
	// 非空 = 这次派发已经确定起不来：不再算「在派」，等就绪的一方立刻得到答复，不必等满超时。
	FailedCode string
}

// pendingDispatchTTL：派发登记等 session.started 的最长时间。daemon 一直不回的会话，不能让行动永远被当作「有人在派」。
var pendingDispatchTTL = 3 * time.Minute

// NoteDispatch 在派发前登记派发归属（daemon 回 session.started 可能比调用方往下走得还快）。
func (s *SessionStore) NoteDispatch(sessionID string, d sessionDispatch) {
	if sessionID == "" || (d.BySession == "" && d.ByCredential == "" && d.Ref == "" && d.Goal == "" && d.TaskID == "") {
		return
	}
	if d.At.IsZero() {
		d.At = time.Now()
	}
	s.pendingDispatch.Store(sessionID, d)
}

// ForgetDispatch 撤回派发失败的那一条登记。
func (s *SessionStore) ForgetDispatch(sessionID string) { s.pendingDispatch.Delete(sessionID) }

// startSelection 是一次起会话请求定下的模型 / 深度来由。
type startSelection struct {
	Origin string
	Tier   string
	At     time.Time
}

// startSelectionTTL：登记之后等 session.started 的上限；过了就不再影响快照（避免同名会话重放旧来由）。
const startSelectionTTL = 10 * time.Minute

// NoteStartSelection 在 relay 下发 session.start 前登记这次请求的模型来由。
// 只有确实指定了模型或深度（显式或档位）时才登记；智能体默认不登记，由快照自然落成 agent_default。
func (s *SessionStore) NoteStartSelection(sessionID, origin, tier string) {
	if sessionID == "" || origin == "" {
		return
	}
	s.startSelections.Store(sessionID, startSelection{Origin: origin, Tier: tier, At: time.Now()})
}

// takeStartSelection 取走这次首登记的来由；超过 TTL 的登记不再生效。
func (s *SessionStore) takeStartSelection(sessionID string) (startSelection, bool) {
	value, ok := s.startSelections.LoadAndDelete(sessionID)
	if !ok {
		return startSelection{}, false
	}
	sel, ok := value.(startSelection)
	if !ok || time.Since(sel.At) > startSelectionTTL {
		return startSelection{}, false
	}
	return sel, true
}

// FailDispatch 记下「终态先于登记到达」：relay 派出的会话还没等到 session.started，它的终态就到了。
// 登记不删（会话随后登记时仍要靠它补上行动归属），只标上结束码；没有这条登记（不是 relay 派的）返回 false。
func (s *SessionStore) FailDispatch(sessionID, code string) (sessionDispatch, bool) {
	value, ok := s.pendingDispatch.Load(sessionID)
	if !ok {
		return sessionDispatch{}, false
	}
	d, ok := value.(sessionDispatch)
	if !ok {
		return sessionDispatch{}, false
	}
	if code == "" {
		code = "exited"
	}
	d.FailedCode = code
	s.pendingDispatch.Store(sessionID, d)
	return d, true
}

// DispatchFailure 返回这次派发是否已经确定起不来，以及结束码。
func (s *SessionStore) DispatchFailure(sessionID string) (string, bool) {
	value, ok := s.pendingDispatch.Load(sessionID)
	if !ok {
		return "", false
	}
	d, ok := value.(sessionDispatch)
	if !ok || d.FailedCode == "" {
		return "", false
	}
	return d.FailedCode, true
}

// SetLastNotice 记下会话里的智能体最近一次给用户发的通知（起落库：已结束行动的记录要靠它）。
func (s *SessionStore) SetLastNotice(sessionID string, n sessionNotice) (bool, error) {
	return s.updateSession(sessionID, sessionUpdateNotice, func(next *Session) bool { next.LastNotice = &n; return true })
}

// SetTask 落会话的任务归属与角色。返回会话是否存在。
func (s *SessionStore) SetTask(sessionID, taskID, role string) (bool, error) {
	return s.updateSession(sessionID, sessionUpdateTask, func(next *Session) bool { next.TaskID, next.TaskRole = taskID, role; return true })
}

// SetTaskLane 落会话所属的路（牵线 J1）。返回会话是否存在。
func (s *SessionStore) SetTaskLane(sessionID, lane string) (bool, error) {
	return s.updateSession(sessionID, sessionUpdateLane, func(next *Session) bool { next.TaskLane = lane; return true })
}

// SetContext 记下上下文用量（仅内存态）。changed 只在百分比的整数位或窗口大小变了时为真——
// 每一轮都会上报，但只有用户看得出的变化才值得广播一次机群快照。
func (s *SessionStore) SetContext(sessionID string, used, window int64, at time.Time) (changed bool) {
	if used < 0 || window <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		return false
	}
	prev := sess.Context
	next := &sessionContextUsage{Used: used, Window: window, At: at.UTC()}
	sess.Context = next
	return prev == nil || prev.Window != window || prev.Used*100/prev.Window != used*100/window
}

func (s *SessionStore) SetModelStop(sessionID string, view *wire.ModelStopView) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.ModelStop == nil && view == nil {
		return false
	}
	before, _ := json.Marshal(sess.ModelStop)
	after, _ := json.Marshal(view)
	if string(before) == string(after) {
		return false
	}
	sess.ModelStop = view
	return true
}

func (s *SessionStore) sessionWriteLock(sessionID string) *sync.Mutex {
	var hash uint32 = 2166136261
	for i := 0; i < len(sessionID); i++ {
		hash ^= uint32(sessionID[i])
		hash *= 16777619
	}
	return &s.writeMu[hash%uint32(len(s.writeMu))]
}

func (s *SessionStore) nextSeq() int64 {
	s.seqMu.Lock()
	s.seq++
	seq := s.seq
	s.seqMu.Unlock()
	return seq
}

// SetPendingApprovalSessions 注入「有待决审批的会话」集合（main 在 sessions.Hydrate 前调，
// 由先 Hydrate 的 ApprovalStore.PendingSessionIDs() 提供）。
func (s *SessionStore) SetPendingApprovalSessions(ids map[string]bool) {
	s.mu.Lock()
	s.pendingApprovalSessions = ids
	s.mu.Unlock()
}

// NewSessionStore 构建会话存储；hotCap 是每会话热缓存的事件上限（仅低延迟兜底，非权威）。
// repo 为 nil 时退回内存实现（DSN 空 / 单测）。
func NewSessionStore(hotCap int, repo SessionRepo) *SessionStore {
	if hotCap <= 0 {
		hotCap = 200
	}
	freshMemory := repo == nil
	if repo == nil {
		repo = NewMemSessionRepo()
	}
	return &SessionStore{
		sessions:         make(map[string]*Session),
		dispatched:       make(map[string]lifecycleDispatch),
		hotEvents:        make(map[string][]StoredEvent),
		hotCap:           hotCap,
		repo:             repo,
		now:              time.Now,
		hydrated:         make(map[string]struct{}),
		sessionsHydrated: freshMemory,
		log:              zap.NewNop(),
	}
}

// MarkLifecycleDispatched records only successful enqueue on a known connection.
func (s *SessionStore) MarkLifecycleDispatched(sessionID, runID string, gen uint64) {
	if gen == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.RunID != runID {
		return
	}
	if old, ok := s.dispatched[sessionID]; ok && old.runID == runID && old.gen >= gen {
		return
	}
	s.dispatched[sessionID] = lifecycleDispatch{machineID: sess.MachineID, runID: runID, gen: gen}
}

func (s *SessionStore) HelloMayJudge(sessionID string, helloGen uint64) bool {
	if helloGen == 0 {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	dispatch, recorded := s.dispatched[sessionID]
	sess, exists := s.sessions[sessionID]
	return !recorded || !exists || dispatch.runID != sess.RunID || dispatch.gen < helloGen
}

func (s *SessionStore) PruneLifecycleDispatch(machineID string, belowGen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, dispatch := range s.dispatched {
		if dispatch.machineID == machineID && dispatch.gen < belowGen {
			delete(s.dispatched, id)
		}
	}
}

// SetLogger 注入真 logger（main 在装配后调）；nil 容忍退回 Nop。
// 撞号 warn / reconcile info 走它，单测不注入即静默（Nop）。
func (s *SessionStore) SetLogger(log *zap.Logger) {
	if log == nil {
		log = zap.NewNop()
	}
	s.mu.Lock()
	s.log = log
	s.mu.Unlock()
}

func (s *SessionStore) SetRunTracker(tracker *sessionRunTracker) {
	s.mu.Lock()
	s.runTracker = tracker
	s.mu.Unlock()
}

func (s *SessionStore) trackRunStart(sess Session, reason string) {
	s.mu.RLock()
	tracker := s.runTracker
	s.mu.RUnlock()
	if tracker != nil {
		tracker.Start(sess, reason)
	}
}

func (s *SessionStore) trackRunTransition(sessionID, reason, state string) {
	s.mu.RLock()
	tracker := s.runTracker
	s.mu.RUnlock()
	if tracker != nil {
		tracker.Transition(sessionID, reason, state)
	}
}

func (s *SessionStore) ReconcileRuns() {
	s.mu.RLock()
	tracker := s.runTracker
	snapshots := make(map[string]Session, len(s.sessions))
	for id, sess := range s.sessions {
		snapshots[id] = *sess
	}
	s.mu.RUnlock()
	if tracker != nil {
		tracker.Reconcile(snapshots)
	}
}

// Correct activity times written by older versions when they refreshed ended sessions.
func restoreSessionActivityTime(session *Session) {
	if session.EndedAt != nil && session.UpdatedAt.After(*session.EndedAt) {
		session.UpdatedAt = *session.EndedAt
	}
}

// Hydrate 用 repo 里的会话快照回填会话注册表（relay 启动调一次）。
// 仅恢复会话表（路由 / 列表 / 只读展示）；事件按需经 History 分页拉，不预热全部。
//
// 收口：
//   - ② seq 水位：启动从 repo MaxSeq 恢复全局 seq，续接事件不撞 DB 旧 seq（→ INSERT IGNORE 静默丢）。
//   - ① reconcile：对回填的 `Running && EndedAt==nil` 会话——relay 刚重启、此刻无 live daemon，这些
//     「运行中」是 DB 里的陈旧态（幽灵运行中会话），标「挂起·可重连」（保留 phase，EndedAt 仍 nil，
//     SuspendedAt=now，写穿 repo）——web 显「离线·重连中」；
//     daemon 重连经 reconcileDaemonSessions 按上报存活集 Resume 复活或收尸，久不回由 reapSuspendedStale
//     超 SuspendTTL 真 Done（取代此前一刀切 Done(relay_restart) 误杀在跑会话的行为——
//     那正是 fix(b)「留宽限期待 daemon 重连认领续跑」的落地形态）。
//   - hydrated 标记与 reconcile 正交：先标 hydrated（可见性 fail-close 据此），
//     再 reconcile Running 态——reconcile 置挂起不动 hydrated 标记、不影响 owner 可见性 fail-close。
func (s *SessionStore) Hydrate() error {
	s.mu.Lock()
	s.sessionsHydrated = false
	s.mu.Unlock()
	rows, err := s.repo.LoadSessions()
	if err != nil {
		return err
	}
	maxSeq, err := s.repo.MaxSeq()
	if err != nil {
		return err
	}

	s.seqMu.Lock()
	// ② 恢复 seq 水位：续接事件从 DB MAX(seq) 之后续号，绝不撞旧（否则 INSERT IGNORE 静默丢）。
	if maxSeq > s.seq {
		s.seq = maxSeq
	}
	s.seqMu.Unlock()

	s.mu.Lock()
	var hostedGhosts []string
	var ghosts []string // ① 待挂起的幽灵运行中会话（Running && EndedAt==nil）：relay 重启瞬间的陈旧 Running（ 标 suspended 待重连复活，不再一刀切 Done）。
	for i := range rows {
		cp := rows[i]
		restoreSessionActivityTime(&cp)
		// 防御性重置 Resumable：权威来源只有 daemon 回流（session.done / hello 重连回填）。
		// MySQL repo 无该列本就回 false；内存 repo 的结构体快照可能带着结束后写穿（改名/快照）时的陈旧 true——
		// 重启空窗内一律回落「不可恢复」（零冒充，G1），等 ReconcileResumable 重建。
		cp.Resumable = false
		cp.resumableUnconfirmed = cp.EndedAt != nil
		cp.PhaseAt = s.now().UnixMilli() // 阶段时刻不持久化：装入时刻即「此刻之前的任何帧都更旧」
		s.sessions[cp.ID] = &cp
		s.hydrated[cp.ID] = struct{}{} // 标记跨重启幸存，供可见性 fail-close 区分
		// 红线：只挑「仍标 Running 且没结束时间」的——已 Done（有 EndedAt）的正常会话绝不碰。
		// 再排除「有待决审批的会话」——它此刻虽 Running，但卡在审批等用户决定，
		// 误 reconcile（挂起/Done）会让 daemon 子进程悬挂；保持 Running，待决审批回填后用户可继续点四态。
		if cp.ServerID != "" && cp.MachineID == "" && cp.EndedAt == nil {
			hostedGhosts = append(hostedGhosts, cp.ID)
		} else if cp.Running && cp.EndedAt == nil && !s.pendingApprovalSessions[cp.ID] {
			ghosts = append(ghosts, cp.ID)
		} else if !cp.Running && cp.EndedAt == nil {
			// 挂起·可重连会话（[修 #13]）跨 relay 重启幸存：SuspendedAt 不持久化，回填时重置 suspended 起点，
			// 让它继续「离线·可重连」并重新计 TTL（daemon 回来经 reconcile 复活；久不回经 SuspendedStale 真 Done）。
			now := s.now()
			s.sessions[cp.ID].SuspendedAt = &now
		}
	}
	log := s.log
	s.mu.Unlock()

	// ① reconcile 幽灵：在锁外逐个标「挂起·可重连」（Suspend 自持锁 + 写穿 repo）。重启瞬间虽无 live
	// daemon，但 daemon 多半只是 WS 瞬断、PTY 仍活——**不能一刀切 Done 误杀在跑会话**（
	// 根治滚级把在跑会话判死→daemon 侧孤儿 PTY→卡自更新）。标 suspended（EndedAt==nil）：
	// web 显「离线·重连中」而非「已结束」；daemon 重连经 reconcileDaemonSessions 分支②按上报存活集 Resume
	// 复活（会话不中断）/ 收尸；久不回由 reapSuspendedStale 超 SuspendTTL 才真 Done。与 daemon 断连超 grace
	// 的 suspendRunningSessions 同一套挂起态语义（那条路径额外向 web 广播 session.suspended——启动期无
	// web 订阅者，这里只落库即可）。
	for _, sid := range hostedGhosts {
		if _, _, err := s.DoneDurable(sid, "relay_restart", false); err != nil {
			return err
		}
	}
	for _, sid := range ghosts {
		s.Suspend(sid, "relay_restart")
	}
	if len(ghosts) > 0 {
		log.Info("kite-relay: 重启回填 reconcile 幽灵运行中会话为挂起·可重连（relay_restart，待 daemon 重连复活/收尸）",
			zap.Int("count", len(ghosts)), zap.Int64("seq_watermark", maxSeq))
	}
	s.mu.Lock()
	s.sessionsHydrated = true
	s.mu.Unlock()
	return nil
}

// HydrationReady distinguishes unknown session state from a complete census.
func (s *SessionStore) HydrationReady() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionsHydrated
}

// RecoverHydration 补齐启动时失败的会话回填（REVIEW-KITE-1345 -2）。
//
// 启动回填失败后进程照常服务，本进程收到的帧照样建会话、改状态，所以内存里已有的会话比库里的快照新：
// 一律以内存为准、不覆盖；清点不完整期间删掉的会话也不复活。和启动回填不同，这里**不改任何会话状态**——
// 不把库里"运行中"的会话挂起：此刻 daemon 多半早已连上并上报过存活集，按启动时的口径挂起会误伤在跑的会话。
//
// 唯一的例外是 daemon 在清点不完整期间**明确报告已结束**的会话（NoteDaemonEndedWhileUnready）：那条报告比库里
// 的旧快照新，补回填把快照放回缓存后立刻按它落终态（ended_no_resume，与 hello 对账同一口径），且只在快照的
// 机器就是报告它的机器时才认（-2）。终态写穿失败则整次补齐失败、保持未就绪，下一轮重试再落。
// 补齐之后清点才算完整，依赖它的自动结算（行动领队结算扫描、空行动收尾）随之恢复。已就绪时什么也不做。
func (s *SessionStore) RecoverHydration() error {
	if s.HydrationReady() {
		return nil
	}
	rows, err := s.repo.LoadSessions()
	if err != nil {
		return err
	}
	maxSeq, err := s.repo.MaxSeq()
	if err != nil {
		return err
	}
	s.seqMu.Lock()
	if maxSeq > s.seq {
		s.seq = maxSeq
	}
	s.seqMu.Unlock()

	s.mu.Lock()
	if s.sessionsHydrated {
		s.mu.Unlock()
		return nil
	}
	for i := range rows {
		cp := rows[i]
		if _, deleted := s.recoveryTombstones[cp.ID]; deleted {
			continue
		}
		if _, known := s.sessions[cp.ID]; known {
			continue
		}
		cp.Resumable = false // 同启动回填：可恢复与否只认 daemon 回流
		cp.PhaseAt = s.now().UnixMilli()
		if !cp.Running && cp.EndedAt == nil {
			now := s.now()
			cp.SuspendedAt = &now // 挂起·可重连会话重新计 TTL，与启动回填同一口径
		}
		s.sessions[cp.ID] = &cp
		s.hydrated[cp.ID] = struct{}{}
	}
	// daemon 已明确报告结束的会话：快照放回缓存后按报告落终态。归属与"有没有被更新的启动取代"都在
	// applyPendingDaemonEnd 里、持该会话写锁时核对，这里只取候选。
	ends := make([]string, 0, len(s.pendingDaemonEnds))
	for id := range s.pendingDaemonEnds {
		ends = append(ends, id)
	}
	s.mu.Unlock()

	for _, id := range ends {
		if err := s.applyPendingDaemonEnd(id); err != nil {
			return fmt.Errorf("补回填时落 daemon 报告的结束事实失败（%s）：%w", id, err)
		}
	}

	s.mu.Lock()
	s.recoveryTombstones = nil
	s.pendingDaemonEnds = nil
	s.sessionsHydrated = true
	s.mu.Unlock()
	return nil
}

// applyPendingDaemonEnd 把一条暂存的 daemon 结束报告落成终态（REVIEW-KITE-1345 -2 / -1）。
//
// 持该会话的写锁——与 Start / Reopen / Resume 同一把——再核对一次：报告仍在（被接受的更新启动 / 恢复会把它删掉）、
// 会话在缓存里且未结束、快照的机器就是报告它的机器。任一条不成立就只丢弃报告、不动会话：报告说的是旧生命周期，
// 不能压过其后已接受的启动。写锁挡住"选入候选之后、落终态之前"又来一次启动的窗口。写穿失败时保留报告，由调用方重试。
func (s *SessionStore) applyPendingDaemonEnd(sessionID string) error {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	s.mu.Lock()
	machines, pending := s.pendingDaemonEnds[sessionID]
	sess, cached := s.sessions[sessionID]
	verified := false
	if pending && cached && sess.EndedAt == nil {
		_, verified = machines[sess.MachineID]
	}
	if !verified {
		delete(s.pendingDaemonEnds, sessionID)
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if _, _, err := s.doneDurableLocked(sessionID, "ended_no_resume", false); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.pendingDaemonEnds, sessionID)
	s.recoveredDaemonEnds = append(s.recoveredDaemonEnds, sessionID)
	s.mu.Unlock()
	return nil
}

// NoteDaemonEndedWhileUnready 在会话清点不完整、缓存里又没有这个会话时，记下 daemon 的权威结束报告
// （hello.EndedSessions，REVIEW-KITE-1345 -2）。此刻无从核验归属，所以只记"哪台机器说它结束了"，
// 补回填拿到库里快照时再核：快照属于这台机器才落终态。返回是否记下；清点已完整或会话已在缓存里时
// 不记（调用方走正常对账）。
func (s *SessionStore) NoteDaemonEndedWhileUnready(sessionID, machineID string) bool {
	if sessionID == "" || machineID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionsHydrated {
		return false
	}
	if _, known := s.sessions[sessionID]; known {
		return false
	}
	if s.pendingDaemonEnds == nil {
		s.pendingDaemonEnds = make(map[string]map[string]struct{})
	}
	if s.pendingDaemonEnds[sessionID] == nil {
		s.pendingDaemonEnds[sessionID] = make(map[string]struct{})
	}
	s.pendingDaemonEnds[sessionID][machineID] = struct{}{}
	return true
}

// TakeRecoveredDaemonEnds 取走补回填时按 daemon 报告落了终态的会话号（取一次清一次），由 App 侧做与
// hello 对账相同的终态收敛。
func (s *SessionStore) TakeRecoveredDaemonEnds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.recoveredDaemonEnds
	s.recoveredDaemonEnds = nil
	return out
}

func (s *SessionStore) HasPendingTaskDispatch(taskID string) bool {
	found := false
	s.pendingDispatch.Range(func(_, value any) bool {
		dispatch, ok := value.(sessionDispatch)
		if ok && dispatch.TaskID == taskID {
			if !dispatch.At.IsZero() && time.Since(dispatch.At) > pendingDispatchTTL {
				return true // 过期的登记不算在派
			}
			if dispatch.FailedCode != "" {
				return true // 终态已先到：这次派发起不来，不算在派
			}
			found = true
			return false
		}
		return true
	})
	return found
}

// WasHydrated 报告某会话是否在 relay 启动时从持久层回填（跨重启幸存）。
// 可见性兜底据此对「持久会话 + owner 解不出」fail-close。
func (s *SessionStore) WasHydrated(sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.hydrated[sessionID]
	return ok
}

// Start 登记会话开始（session.started）。权威 repo 成功前不更新热状态；调用方若
// 丢弃错误，会制造“web 看见已启动、relay 重启后 session 消失”的 crash 窗。
func (s *SessionStore) Start(ev wire.SessionStarted) error {
	return s.startWithTerminalFacts(ev, terminalSessionFacts{})
}

func (s *SessionStore) startWithTerminalFacts(ev wire.SessionStarted, facts terminalSessionFacts) (err error) {
	defer func() {
		if err == nil && s.afterStart != nil {
			s.afterStart(ev.SessionID)
		}
	}()
	// 语言在这里取一次：不持任何 SessionStore 锁，也不在 startAdmit 里面。
	locale := ""
	if s.localeResolver != nil {
		locale = s.localeResolver(ev.StartedBy)
	}
	if s.startAdmit == nil {
		return s.start(ev, locale, facts)
	}
	// 准入钩子（行动成员占位）：入表与「占位改 consumed」在同一把行动锁里；占位已围栏的拒绝登记。
	done, err := s.startAdmit(ev)
	if err != nil {
		return err
	}
	err = s.start(ev, locale, facts)
	done(err)
	return err
}

// SetLocaleResolver 装「账号当前语言」的读取器（App 装配时调用一次）。
func (s *SessionStore) SetLocaleResolver(fn func(owner string) string) { s.localeResolver = fn }

// SetStartAdmission 装 session.started 的准入钩子（App 装配时调用一次）。
func (s *SessionStore) SetStartAdmission(fn func(wire.SessionStarted) (func(error), error)) {
	s.startAdmit = fn
}

func (s *SessionStore) start(ev wire.SessionStarted, locale string, terminalFacts ...terminalSessionFacts) error {
	writeLock := s.sessionWriteLock(ev.SessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	now := s.now()
	var facts terminalSessionFacts
	if len(terminalFacts) != 0 {
		facts = terminalFacts[0]
	}
	sess := &Session{
		StartRequestID:    ev.RequestID,
		startRequestIDAt:  now,
		ID:                ev.SessionID,
		MachineID:         ev.MachineID,
		ServerID:          ev.ServerID,
		Target:            ev.Target,
		Operator:          ev.Operator,
		terminalFacts:     facts,
		Agent:             ev.Agent,
		Vendor:            ev.Vendor,
		AgentLocale:       locale,
		Workspace:         ev.Workspace,
		Effort:            ev.Effort, // 进快照供 web 刷新/重连回显「思考强度」
		Model:             ev.Model,  // 进快照供 web / MCP 回显实际模型
		EffortState:       ev.EffortState,
		ToolsAttached:     copyBoolPtr(ev.ToolsAttached),
		MCPState:          sanitizeMCPState(ev.MCPState),
		UnappliedOptions:  append([]string(nil), ev.UnappliedOptions...),
		UnappliedDetails:  append([]wire.UnappliedDetail(nil), ev.UnappliedDetails...),
		RuntimeOptions:    receivedRuntimeOptions(ev.RuntimeOptions, now, ev.Agent),
		TUI:               ev.TUI, // 进快照供 web 刷新/重连据此渲染终端镜像
		SecretEligible:    ev.SecretEligible,
		SecretReason:      ev.SecretReason,
		PermissionMode:    ev.PermissionMode,
		Kind:              ev.Kind, // 进快照供 web 区分 shell 格与 agent 格
		Transport:         ev.Transport,
		StartedBy:         ev.StartedBy, // 发起 actor：归档 AccountID 据此归 grantee
		ActionProjectID:   ev.ActionProjectID,
		ActionWorkOrderID: ev.ActionWorkOrderID,
		ActionRole:        ev.ActionRole,
		ActionAttempt:     ev.ActionAttempt,
		Purpose:           ev.Purpose,
		StartedVia:        ev.StartedVia,
		StartedAt:         now,
		UpdatedAt:         now,
	}
	// 重挂同 ID 会话（daemon 重连/重启复用 sessionID）时保留用户已设标题（自动默认 / 手动改名），
	// 否则 Start 整体覆盖会清空标题（修 #5：默认标题与手动改名不应因重挂被清）。
	s.mu.RLock()
	prev, hadPrev := s.sessions[ev.SessionID]
	phaseOnSessionStarted(sess, prev)
	if ev.AwaitReady && (prev == nil || prev.Phase == wire.PhasePreparing || prev.EndedAt != nil) {
		sess.Phase = wire.PhasePreparing
		sess.Running = true
	}
	stampPhaseAt(prev, sess, now)
	if sess.Target != nil {
		sess.Title, sess.TitleSource = sess.Target.Name, "default"
	}
	startReason := "started"
	if hadPrev {
		if !prev.Running || prev.EndedAt != nil || prev.SuspendedAt != nil {
			startReason = "resumed"
		}
		if startReason != "resumed" {
			sess.SyncState, sess.syncObservedAtMs = prev.SyncState, prev.syncObservedAtMs
			sess.LastCommand = prev.LastCommand
		}
		// 同一次启动的可靠重试可能晚于插件回执：不要把已确认/已拒绝的深度状态打回 requested。
		if prev.EffortState == "confirmed" || prev.EffortState == "rejected" {
			sess.EffortState = prev.EffortState
		}
		if ev.ToolsAttached == nil {
			sess.ToolsAttached = prev.ToolsAttached
		}
		if len(ev.MCPState) == 0 {
			sess.MCPState = prev.MCPState
		}
		if prev.Target != nil {
			sess.Target = prev.Target
			sess.terminalFacts = prev.terminalFacts
		}
		if prev.Title != "" {
			sess.Title = prev.Title
			sess.TitleSource = prev.TitleSource // 沿标题自动/手改属性：重挂不破坏「AI 名可覆盖 vs 手改受保护」判定
		}
		// 重挂保留首登记的发起 actor：重连 ev.StartedBy 可能空，不覆盖既有归属。
		if sess.StartedBy == "" {
			sess.StartedBy = prev.StartedBy
		}
		// 同理保留会话用途：daemon 重启重挂时回流值为空，
		// 不能因此把「这是一场记忆整理」这件事抹掉——抹掉了结束时就又没有人认领它。
		if sess.Purpose == "" {
			sess.Purpose = prev.Purpose
		}
		// 发起渠道同理：恢复 / 重挂回流时 relay 判不出渠道，保留首登记的那一次。
		if prev.StartedVia != "" {
			sess.StartedVia = prev.StartedVia
		}
		// 派发归属同理：只在首登记那一次由 relay 记下，重挂 / 恢复不丢。
		sess.DispatchedBySession = prev.DispatchedBySession
		sess.DispatchedByCredential = prev.DispatchedByCredential
		sess.DispatchRef = prev.DispatchRef
		sess.Goal = prev.Goal
		sess.LastNotice = prev.LastNotice
		// 语言只在新建时记：同一个会话 ID 再次 Start（续接）保留首登记的值，包括旧会话的空串（按 zh 读）。
		sess.AgentLocale = prev.AgentLocale
		sess.PermissionRecord = prev.PermissionRecord
		// 任务归属同理：重挂 / 恢复不丢；上下文用量等 daemon 下一次上报。
		sess.TaskID, sess.TaskRole, sess.TaskLane = prev.TaskID, prev.TaskRole, prev.TaskLane
		sess.AutoUpgradeResume = prev.AutoUpgradeResume
		sess.Context = prev.Context
		// 复活一个**已终结**会话（用户点「恢复会话」→ daemon resume → 重发 session.started）：
		// 保留原 StartedAt（用户视角是「同一个会话活回来」，非新会话），并清 Resumable（已在跑、不再是「可恢复的
		// 已结束会话」）。EndedAt/Code 由新建 sess 天然为零（=清结束态）。
		// 同 sessionID 的重挂/可靠重试都保留首次时间；重复 apply 不应每次刷新 StartedAt。
		sess.StartedAt = prev.StartedAt
	}
	startup := &wire.RuntimeOptions{Model: ev.Model, Effort: ev.Effort, Source: "startup", At: now}
	if ev.EffortState != "" || wire.VendorOf(ev.Vendor) == "opencode" {
		// OpenCode 的 Effort 是「请求」，不是实际档位（2.x 由插件读回、1.x 根本不开放）；
		// 由 daemon 的实际档位经 runtime_options 再落。这里不种，避免 rejected 且读回为空时
		// 被当成已生效，也覆盖恢复会话（它的 SessionStarted.EffortState 可能为空）。
		startup.Effort = ""
	}
	// 快照不被空值覆盖：只有旧记录确实有快照时才沿用；否则取本次 session.started 的值。
	if hadPrev && prev.RuntimeOptions != nil && prev.RuntimeOptions.Source != wire.RuntimeSourceUnknown &&
		!(isACPSession(*sess) && ev.RuntimeOptions != nil && ev.RuntimeOptions.Choices != nil) {
		sess.RuntimeOptions = prev.RuntimeOptions
	} else if sess.RuntimeOptions == nil {
		sess.RuntimeOptions = receivedRuntimeOptions(startup, now, ev.Agent)
	}
	// 智能体默认还没有证据：先如实写「未知（第一轮还没出现）」，不写「默认」、不拿配置推测（I-4）。
	if sess.RuntimeOptions == nil {
		sess.RuntimeOptions = &wire.RuntimeOptions{
			Source:        wire.RuntimeSourceUnknown,
			ModelUnknown:  wire.RuntimeUnknownEvidencePending,
			EffortUnknown: wire.RuntimeUnknownEvidencePending,
			At:            now,
		}
	}
	if hadPrev && prev.RuntimeOptions != nil {
		imageConn := prev.RuntimeOptions.ImageConn
		if ev.RuntimeOptions != nil && ev.RuntimeOptions.ImageConn != nil {
			imageConn = ev.RuntimeOptions.ImageConn
		}
		next := *sess.RuntimeOptions
		next.Permission, next.PermissionSource = prev.RuntimeOptions.Permission, prev.RuntimeOptions.PermissionSource
		// relay 自己发起的续接先把记录转回启动中，所以两种都算进程重新启动。
		if startReason == "resumed" || prev.Phase == wire.PhasePreparing {
			resetPermissionReadback(&next, ev.RuntimeOptions)
		}
		next.ImageConn = copyBoolPtr(imageConn)
		next.SendNowMode, next.SendNowInTurn = prev.RuntimeOptions.SendNowMode, prev.RuntimeOptions.SendNowInTurn
		next.TakeSendNow(ev.RuntimeOptions)
		next.Commands = nil
		next.Choices = prev.RuntimeOptions.Choices
		if ev.RuntimeOptions != nil {
			next.Commands = slices.Clone(ev.RuntimeOptions.Commands)
			if ev.RuntimeOptions.Choices != nil && isACPSession(*sess) {
				next.Choices = wire.CopyRuntimeChoicesForAgent(ev.RuntimeOptions.Choices, sess.Agent)
			}
		}
		sess.RuntimeOptions = &next
		if prev.RuntimeOptions.Origin != "" {
			sess.RuntimeOptions.Origin = prev.RuntimeOptions.Origin
		}
		if prev.RuntimeOptions.Tier != "" {
			sess.RuntimeOptions.Tier = prev.RuntimeOptions.Tier
		}
	}
	// 服务端重启后权限档只能从快照读回：本次启动带了档就以它为准（换档在这里生效），不沿用上一次的。
	if ev.PermissionMode != "" {
		sess.RuntimeOptions.Permission = ev.PermissionMode
	}
	// 创建时的来由由 relay 在发 session.start 前登记；daemon 回显的取值不改变来由。
	if sel, ok := s.takeStartSelection(ev.SessionID); ok {
		if sess.RuntimeOptions.Origin == "" {
			sess.RuntimeOptions.Origin = sel.Origin
		}
		if sess.RuntimeOptions.Tier == "" {
			sess.RuntimeOptions.Tier = sel.Tier
		}
	}
	if sess.RuntimeOptions.Origin == "" {
		if sess.RuntimeOptions.Model == "" && sess.RuntimeOptions.Effort == "" {
			sess.RuntimeOptions.Origin = wire.RuntimeOriginAgentDefault
		} else {
			sess.RuntimeOptions.Origin = wire.RuntimeOriginExplicit
		}
	}

	s.mu.RUnlock()
	// 派发归属只在首登记那一次落：重挂 / 恢复沿用上面保留的那份。
	if pending, ok := s.pendingDispatch.Load(ev.SessionID); ok {
		if d, typed := pending.(sessionDispatch); typed {
			if sess.DispatchedBySession == "" && sess.DispatchedByCredential == "" {
				sess.DispatchedBySession, sess.DispatchedByCredential = d.BySession, d.ByCredential
				sess.DispatchRef, sess.Goal = d.Ref, d.Goal
			}
			if sess.TaskID == "" && d.TaskID != "" {
				sess.TaskID, sess.TaskRole, sess.TaskLane = d.TaskID, d.TaskRole, d.TaskLane
			}
			if d.LaneSnapshot != nil {
				sess.LaneSnapshot = d.LaneSnapshot
			}
		}
	}
	action, err := s.prepareLightAction(sess)
	if err != nil {
		return err
	}
	snap := *sess
	// Preparing registration is already a session row, but has no runtime
	// observation. Persist the first real snapshot before publishing startup;
	// reconnects only append when the canonical snapshot actually changed.
	if !hadPrev || !reflect.DeepEqual(prev.RuntimeOptions, snap.RuntimeOptions) {
		if err := s.persistRuntimeOptions(snap); err != nil {
			return err
		}
	}
	if isDSHVendor(sess.Agent) && s.resetDSHAsks != nil {
		if err := s.resetDSHAsks(ev.SessionID, waitLifecycleStart); err != nil {
			return err
		}
	}
	if err := s.persistSessionStart(&snap, action); err != nil {
		return err
	}
	*sess = snap
	if s.lightActions != nil && s.lightActions.invalidate != nil {
		s.lightActions.invalidate(snap.TaskID)
	}
	s.mu.Lock()
	s.sessions[ev.SessionID] = sess
	// 更新的启动被接受：此前（清点不完整期间）暂存的结束报告说的是上一个生命周期，作废（-1）。
	delete(s.pendingDaemonEnds, ev.SessionID)
	s.mu.Unlock()
	s.pendingDispatch.Delete(ev.SessionID)
	s.trackRunStart(snap, startReason)
	return nil
}

// MachineOf 返回某会话所属机器（命令路由用）。
func (s *SessionStore) MachineOf(sessionID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if sess, ok := s.sessions[sessionID]; ok {
		return sess.MachineID, true
	}
	return "", false
}

// Get 返回某会话的快照副本。
func (s *SessionStore) Get(sessionID string) (Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if sess, ok := s.sessions[sessionID]; ok {
		return *sess, true
	}
	return Session{}, false
}

// ActiveIDs 返回当前在跑（Running=true）会话的 ID（新订阅 web 推送活跃近况用）。
// 已结束会话不主动回放（web 点开才发 history.request 拉历史）。
func (s *SessionStore) ActiveIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.sessions))
	for id, sess := range s.sessions {
		if sess.Running {
			out = append(out, id)
		}
	}
	return out
}

// Done 标记会话结束（session.done / error / 机器离线），落 endedAt + code 并持久化。
// code 复用 wire.SessionDone.Code（正常结束）或调用方给的原因（machine_offline 等）。
func (s *SessionStore) Done(sessionID, code string) {
	// Compatibility helper for older call sites/tests.  Never publish a hot ended
	// state that the repository rejected; production paths use DoneDurable directly
	// so they can retain the lifecycle event for retry.
	_, _, _ = s.DoneDurable(sessionID, code, false)
}

func syntheticSessionEndCode(code string) bool {
	switch code {
	case reconcileAbsentCode, "daemon_restart", "ended_no_resume", "machine_offline", "relay_restart", "daemon_replaced", "run_cancel_unconfirmed":
		return true
	default:
		return false
	}
}

// DoneDurable 与 Done 的区别是：权威 repo 写成功后才更新热状态，并把失败显式返回给
// reliable terminal inbox。真实 session.done 允许细化 reconnect/reaper 先写入的 synthetic
// 终态，但不会覆盖另一条已经落定的真实终态。transitioned 仅表示本次从未结束→结束，
// refined 表示 synthetic code/resumable 被真实结果修正；副作用只能由 transitioned 门控。
func (s *SessionStore) DoneDurable(sessionID, code string, resumable bool) (transitioned, refined bool, err error) {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	return s.doneDurableLocked(sessionID, code, resumable)
}

// doneDurableLocked 是 DoneDurable 的主体，调用方须已持有该会话的写锁（sessionWriteLock）。
func (s *SessionStore) doneDurableLocked(sessionID, code string, resumable bool) (transitioned, refined bool, err error) {
	s.mu.RLock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		s.mu.RUnlock()
		return false, false, nil
	}
	now := s.now()
	snap := *sess
	s.mu.RUnlock()
	if code != reconcileAbsentCode && isDSHVendor(snap.Agent) && s.resetDSHAsks != nil {
		if err := s.resetDSHAsks(sessionID, code); err != nil {
			return false, false, err
		}
	}
	if snap.EndedAt == nil {
		transitioned = true
		applyPhase(&snap, phaseProcessExited)
		snap.EndedAt = &now
		snap.SuspendedAt = nil
		if code != reconcileAbsentCode {
			snap.Blocked, snap.BlockedTool = false, ""
		}
		if code != "" {
			snap.Code = code
		}
		snap.Resumable = resumable
	} else if syntheticSessionEndCode(snap.Code) {
		refined = true
		if code != reconcileAbsentCode {
			snap.Blocked, snap.BlockedTool = false, ""
		}
		if code != "" {
			snap.Code = code
		}
		snap.Resumable = resumable
	} else if (code == "" || code == snap.Code) && snap.Resumable != resumable {
		// legacy→reliable 同一真实终态补到时，code 已一致但 resumable 可能尚未
		// 写穿；这是幂等元数据细化，不重复生命周期副作用。
		refined = true
		snap.Resumable = resumable
	}
	if !transitioned && !refined {
		return false, false, nil
	}
	if transitioned {
		snap.UpdatedAt = now
	}
	if err := s.saveSession(snap); err != nil {
		return false, false, err
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		current.SyncState, current.syncObservedAtMs = "", 0
		// Preserve concurrently changed presentation fields (title/snapshot) while
		// committing only the lifecycle fields owned by this operation.
		snap.BackgroundShells = 0
		stampPhaseAt(current, &snap, now)
		current.PhaseAt = snap.PhaseAt
		current.Running = snap.Running
		current.Phase = snap.Phase
		current.PhaseWaiting = snap.PhaseWaiting
		current.PhaseFailure = snap.PhaseFailure
		current.RunID, current.PhaseGeneration = snap.RunID, snap.PhaseGeneration
		current.PhaseWaitStartedAt, current.PhaseWaitNotifiedAt = snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt
		current.EndedAt = snap.EndedAt
		current.LastCommand = nil
		if current.EndedAt != nil && current.SubtaskSummary != nil {
			summary := *current.SubtaskSummary
			summary.Stopped += summary.Running
			summary.Running = 0
			summary.LongestRunningSince = 0
			current.SubtaskSummary = &summary
		}
		current.SuspendedAt = snap.SuspendedAt
		current.BackgroundShells = 0
		current.Blocked, current.BlockedTool = snap.Blocked, snap.BlockedTool
		current.Code = snap.Code
		current.Resumable = snap.Resumable
		current.resumableUnconfirmed = false
		if transitioned {
			current.UpdatedAt = snap.UpdatedAt
		}
	}
	s.mu.Unlock()
	if transitioned {
		s.trackRunTransition(sessionID, code, sessionRunStateEnded)
	}
	saNotifySessionSA(s, sessionID)
	// 合成的结束（重连对账、电脑离线等）只是暂定：不在这里收口等待项，等最终确认不可恢复时再收口。
	if (transitioned || refined) && s.endHook != nil && !syntheticSessionEndCode(snap.Code) {
		s.endHook(sessionID, resumable)
	}
	return transitioned, refined, nil
}

// SetResumable 落某已终结会话的可恢复标注：daemon session.done.Resumable / Hello
// ResumableSessions 权威计算，relay 据此让 web 亮/灰「恢复会话」。内存态语义（持久化口径见 Session.Resumable
// 字段注， 更正：此前注释误写 json:"-"——tag 实为 resumable,omitempty，快照需要它）。
// 会话不存在 / 未结束（EndedAt==nil）→ 忽略（只对已结束会话有意义，不给活会话打标）。
func (s *SessionStore) SetResumable(sessionID string, resumable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt == nil {
		return
	}
	was := sess.Resumable || sess.resumableUnconfirmed
	sess.Resumable = resumable
	sess.resumableUnconfirmed = false
	if was && !resumable && s.endHook != nil {
		s.endHook(sessionID, false)
	}
}

// Reopen starts a new lifecycle for an ended session. legacy is decided by the caller
// from the target daemon's resume protocol version.
func (s *SessionStore) Reopen(sessionID string, legacy bool, purposes ...string) (Session, bool) {
	return s.reopen(sessionID, legacy, nil, purposes...)
}

type revivedRun struct {
	RunID string
	Ready bool
}

// Revive restores an ended session for a run still alive on the daemon.
func (s *SessionStore) Revive(sessionID, runID string, ready, legacy bool) (Session, bool) {
	return s.reopen(sessionID, legacy, &revivedRun{RunID: runID, Ready: ready})
}

// purposes is only honoured for a new run (keep == nil); a revived run keeps its purpose.
func (s *SessionStore) reopen(sessionID string, legacy bool, keep *revivedRun, purposes ...string) (Session, bool) {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	s.mu.RLock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt == nil {
		s.mu.RUnlock()
		return Session{}, false
	}
	now := s.now()
	snap := *sess
	s.mu.RUnlock()
	if keep == nil {
		applyPhase(&snap, phaseResume)
		if len(purposes) > 0 {
			snap.Purpose = purposes[0]
		}
	} else {
		applyPhase(&snap, phaseRevive)
		if snap.RunID == "" {
			snap.RunID = keep.RunID
		}
		if keep.Ready {
			applyPhase(&snap, phaseStarted)
		}
	}
	snap.PhaseLegacy = legacy
	snap.StartRequestID, snap.startRequestIDAt = "", time.Time{}
	snap.EndedAt = nil
	snap.Code = ""
	snap.SuspendedAt = nil
	snap.Resumable = false // 已在跑，不再是「可恢复的已结束会话」
	snap.UpdatedAt = now
	if err := s.saveSession(snap); err != nil {
		return Session{}, false
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		snap.BackgroundShells = 0
		stampPhaseAt(current, &snap, now)
		current.PhaseAt = snap.PhaseAt
		current.Running = snap.Running
		current.Phase = snap.Phase
		current.PhaseWaiting = snap.PhaseWaiting
		current.PhaseFailure = snap.PhaseFailure
		current.PhaseWaitStartedAt, current.PhaseWaitNotifiedAt = snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt
		current.EndedAt = snap.EndedAt
		current.Code = snap.Code
		current.RunID, current.PhaseGeneration = snap.RunID, snap.PhaseGeneration
		current.PhaseLegacy = snap.PhaseLegacy
		current.Purpose = snap.Purpose
		current.StartRequestID, current.startRequestIDAt = snap.StartRequestID, snap.startRequestIDAt
		current.ResumeFailure = ""
		current.SuspendedAt = snap.SuspendedAt
		current.BackgroundShells = 0
		current.Resumable = snap.Resumable
		current.UpdatedAt = snap.UpdatedAt
	}
	delete(s.pendingDaemonEnds, sessionID) // 被接受的恢复同样压过此前暂存的结束报告（-1）
	s.mu.Unlock()
	s.trackRunStart(snap, "resumed")
	return snap, true
}

// DoneIfSuspended 仅当会话**此刻仍是**「挂起·可重连」态（未复活、未结束）才落 Done，check-and-act 同一把锁
// 收尸 sweep 从「算挂起超时列表」到「逐个收尸」之间，daemon 可能恰好重连把它
// Resume 了——无此原子门会把刚复活的活会话误 Done。返回是否真收了尸（false = 已复活/已结束/不存在，调用方跳过）。
func (s *SessionStore) DoneIfSuspended(sessionID, code string) bool {
	ended, _ := s.DoneIfSuspendedDurable(sessionID, code)
	return ended
}

// DoneIfSuspendedDurable is the save-before-hot CAS used by the stale-suspension
// reaper.  Resume/Suspend use the same per-session lock, so a daemon cannot revive
// the session between this predicate and the durable write.
func (s *SessionStore) DoneIfSuspendedDurable(sessionID, code string) (bool, error) {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	s.mu.RLock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt != nil || sess.SuspendedAt == nil {
		s.mu.RUnlock()
		return false, nil
	}
	snap := *sess
	s.mu.RUnlock()
	now := s.now()
	applyPhase(&snap, phaseProcessExited)
	snap.UpdatedAt = now
	snap.EndedAt = &now
	snap.SuspendedAt = nil
	if code != reconcileAbsentCode {
		snap.Blocked, snap.BlockedTool = false, ""
	}
	snap.Resumable = false
	if code != "" {
		snap.Code = code
	}
	if err := s.saveSession(snap); err != nil {
		return false, err
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		current.SyncState, current.syncObservedAtMs = "", 0
		snap.BackgroundShells = 0
		stampPhaseAt(current, &snap, now)
		current.PhaseAt = snap.PhaseAt
		current.Running = snap.Running
		current.Phase = snap.Phase
		current.PhaseWaiting, current.PhaseFailure = snap.PhaseWaiting, snap.PhaseFailure
		current.PhaseWaitStartedAt, current.PhaseWaitNotifiedAt = snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt
		current.UpdatedAt = snap.UpdatedAt
		current.EndedAt = snap.EndedAt
		current.SuspendedAt = snap.SuspendedAt
		current.BackgroundShells = 0
		current.Blocked, current.BlockedTool = snap.Blocked, snap.BlockedTool
		current.Resumable = snap.Resumable
		current.resumableUnconfirmed = false
		current.Code = snap.Code
	}
	s.mu.Unlock()
	s.trackRunTransition(sessionID, code, sessionRunStateEnded)
	return true, nil
}

func (s *SessionStore) setLastCommand(sessionID, machineID string, command wire.LastCommand) bool {
	lock := s.sessionWriteLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.MachineID != machineID || sess.EndedAt != nil ||
		!wire.IsTerminalKind(sess.Kind) || sess.Operator != "" {
		return false
	}
	if sess.LastCommand != nil && command.At <= sess.LastCommand.At {
		return false
	}
	sess.LastCommand = &command
	return true
}

func (s *SessionStore) applyDaemonLastCommand(machineID, sessionID string, command wire.LastCommand) bool {
	if machineID == "" || command.At < 0 || len(command.Text) > 800 ||
		(command.At == 0 && (command.Text != "" || command.Running || command.ExitCode != nil)) ||
		(command.At > 0 && command.Text == "") {
		return false
	}
	command.Text = termmark.SafeText(command.Text)
	return s.setLastCommand(sessionID, machineID, command)
}

// restoreLaunchFacts 按电脑重连时的补报恢复不入库的启动结论；没报的项保持现值。
func (s *SessionStore) restoreLaunchFacts(machineID string, state wire.SessionLiveState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[state.SessionID]
	if sess == nil || sess.MachineID != machineID || sess.EndedAt != nil {
		return false
	}
	eligible, reason, mode := sess.SecretEligible, sess.SecretReason, sess.PermissionMode
	if state.SecretEligible != nil {
		eligible, reason = *state.SecretEligible, state.SecretReason
	}
	if state.PermissionMode != "" {
		mode = state.PermissionMode
	}
	if eligible == sess.SecretEligible && reason == sess.SecretReason && mode == sess.PermissionMode {
		return false
	}
	sess.SecretEligible, sess.SecretReason, sess.PermissionMode = eligible, reason, mode
	return true
}

func (s *SessionStore) SetSyncState(id, state string, atMs int64) bool {
	if (state != wire.SyncStatePaused && state != wire.SyncStateFollowing) || atMs <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil || sess.EndedAt != nil || atMs <= sess.syncObservedAtMs {
		return false
	}
	sess.syncObservedAtMs = atMs
	value := ""
	if state == wire.SyncStatePaused {
		value = state
	}
	changed := sess.SyncState != value
	sess.SyncState = value
	return changed
}

// EndedReportedAlive 返回 ids（daemon hello 上报的存活集）中「属于该机且 relay 侧已 Ended」的会话——即
// daemon 侧孤儿 PTY。判定收在 store 一把锁内，与 GhostRunningByMachine /
// SuspendedByMachine 同层，防生命周期谓词在调用方内联漂移。
func (s *SessionStore) EndedReportedAlive(machineID string, ids []string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, id := range ids {
		if id == "" {
			continue
		}
		if sess, ok := s.sessions[id]; ok && sess.MachineID == machineID && sess.EndedAt != nil {
			out = append(out, id)
		}
	}
	return out
}

// Suspend 把存活会话标「挂起·可重连」：保留 phase 和 Running，EndedAt 仍为 nil，记 SuspendedAt + Code。
// 重复挂起不重置时限；web 据 suspended 显「离线·重连中」。已结束会话不碰。
func (s *SessionStore) Suspend(sessionID, code string) bool {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	s.mu.RLock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt != nil || sess.SuspendedAt != nil {
		s.mu.RUnlock()
		return false
	}
	now := s.now()
	snap := *sess
	s.mu.RUnlock()
	snap.SuspendedAt = &now
	snap.BackgroundShells = 0
	if code != "" {
		snap.Code = code
	}
	if err := s.saveSession(snap); err != nil {
		return false
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		stampPhaseAt(current, &snap, now)
		current.PhaseAt = snap.PhaseAt
		current.Running = snap.Running
		current.SuspendedAt = snap.SuspendedAt
		current.BackgroundShells = 0
		current.Code = snap.Code
	}
	s.mu.Unlock()
	s.trackRunTransition(sessionID, code, sessionRunStateSuspended)
	saNotifySessionSA(s, sessionID)
	return true
}

// Resume 复活一个挂起会话（[修 #13]）：daemon 回来且如实上报该会话仍活（网络抖动 PTY 没死 / 重启重挂）→
// Running=true、清 SuspendedAt。返回会话快照供调用方重广播 session.started 让 web 重新接终端。非挂起态不碰。
func (s *SessionStore) Resume(sessionID string) (Session, bool) {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	s.mu.RLock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.SuspendedAt == nil || sess.EndedAt != nil {
		s.mu.RUnlock()
		return Session{}, false
	}
	now := s.now()
	snap := *sess
	s.mu.RUnlock()
	snap.SuspendedAt = nil
	if err := s.saveSession(snap); err != nil {
		return Session{}, false
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		snap.BackgroundShells = 0
		stampPhaseAt(current, &snap, now)
		current.PhaseAt = snap.PhaseAt
		current.Running = snap.Running
		current.SuspendedAt = snap.SuspendedAt
		current.BackgroundShells = 0
	}
	delete(s.pendingDaemonEnds, sessionID) // 被接受的恢复同样压过此前暂存的结束报告（-1）
	s.mu.Unlock()
	s.trackRunStart(snap, "resumed")
	return snap, true
}

// SuspendedByMachine 返回某机所有「挂起·可重连」会话（SuspendedAt!=nil && EndedAt==nil，[修 #13]）。
func (s *SessionStore) SuspendedByMachine(machineID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for id, sess := range s.sessions {
		if sess.MachineID == machineID && sess.SuspendedAt != nil && sess.EndedAt == nil {
			out = append(out, id)
		}
	}
	return out
}

// SuspendedStale 返回挂起超过 ttl 仍未复活的会话（[修 #13]）：daemon 很久回不来 → 真 Done 收尸，避免挂起会话
// 无限堆积。判据 SuspendedAt 早于 now-ttl。
func (s *SessionStore) SuspendedStale(ttl time.Duration) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now()
	var out []string
	for id, sess := range s.sessions {
		if sess.SuspendedAt != nil && sess.EndedAt == nil && now.Sub(*sess.SuspendedAt) > ttl {
			out = append(out, id)
		}
	}
	return out
}

// SetTermSnapshot 落 TUI 会话结束时的最终屏快照：daemon emitDone 前上行
// term.snapshot.persist 时调，写穿持久层（含 endedAt 那次 SaveSession 之外单独落，故跨 relay 重启
// 仍能回看最终画面）。会话不存在则忽略（会话已被删 / 未登记，不凭空造记录）。
func (s *SessionStore) SetTermSnapshot(sessionID, dataB64 string, lastSeq int64) error {
	if sessionID == "" || dataB64 == "" {
		return nil
	}
	dataB64 = redactSnapshotB64(dataB64)
	if dataB64 == "" {
		return nil
	}
	_, err := s.updateSession(sessionID, sessionUpdateTerminal, func(next *Session) bool {
		next.TermSnapshot, next.TermSnapshotSeq, next.termSnapshotClean = dataB64, lastSeq, true
		return true
	})
	return err
}

// TermSnapshotOf 返回某会话已持久化的最终屏快照：web 点开 ended TUI 会话拉
// history 时，relay 据此合成一帧 term.snapshot.response 随页回灌。空 string = 无快照（非 TUI /
// 未产出输出 / 旧会话），调用方据此不合成快照帧。
//
// 读出来的快照一律脱敏：存量行是脱敏上线前落的库，网页回灌、读屏、读内容都走这一个出口（牵线 KR-SNAP）。
// 洗过的值写回内存里的会话并打上「已洗」标记：同一份快照只洗一次；也不会在这条会话下一次存库时
// 把 Hydrate 读进内存的原文又写回库里。
func (s *SessionStore) TermSnapshotOf(sessionID string) (dataB64 string, lastSeq int64, ok bool) {
	s.mu.RLock()
	sess, found := s.sessions[sessionID]
	if !found || sess.TermSnapshot == "" {
		s.mu.RUnlock()
		return "", 0, false
	}
	raw, seq, clean := sess.TermSnapshot, sess.TermSnapshotSeq, sess.termSnapshotClean
	s.mu.RUnlock()
	if clean {
		return raw, seq, true
	}
	cleaned := s.cleanSnapshot(sessionID, raw)
	if cleaned == "" {
		return "", 0, false
	}
	return cleaned, seq, true
}

// cleanSnapshot 脱敏 raw（会话 sessionID 内存里的快照原值），并在内存里的值仍是 raw 时写回洗过的值、打已洗标记。
// 返回洗过的值；解不开返回空串。脱敏在锁外做（几十毫秒级），只有写回持锁。
func (s *SessionStore) cleanSnapshot(sessionID, raw string) string {
	cleaned := redactSnapshotB64(raw)
	if cleaned == "" {
		return ""
	}
	s.mu.Lock()
	if cur, still := s.sessions[sessionID]; still && cur.TermSnapshot == raw {
		cur.TermSnapshot, cur.termSnapshotClean = cleaned, true
	}
	s.mu.Unlock()
	return cleaned
}

// saveSession persists lifecycle snapshots; metadata setters use column updates.
// 快照列在这里再把一道关：Hydrate 装进内存的存量原文、或更早取走的旧会话拷贝，不会经任何一条普通更新路径
// 原样写回库里（这些路径本来只想改标题 / 状态，却会把整行 term_snapshot 一起 upsert）。
// 洗过的值同时写回内存，同一份快照不会每存一次洗一次。解不开的（无法证明干净也读不出来）原样保留。
func (s *SessionStore) saveSession(snap Session) error {
	snap.LastCommand = nil
	snap.taskEndDeferred = s.HasPendingTaskDispatch(snap.TaskID) || reconcileAbsentRecoverable(snap, s.now())
	if s.lightActions != nil && s.lightActions.invalidate != nil {
		s.lightActions.invalidate(snap.TaskID)
	}
	if handled, err := s.persistLightLifecycle(snap); handled || err != nil {
		return err
	}
	if snap.TermSnapshot != "" && !snap.termSnapshotClean {
		if cleaned := s.cleanSnapshot(snap.ID, snap.TermSnapshot); cleaned != "" {
			snap.TermSnapshot, snap.termSnapshotClean = cleaned, true
		}
	}
	return s.repo.SaveSession(snap)
}

// redactSnapshotB64 对 base64 编码的终屏快照做脱敏；没有改动时原样返回入参（不重新编码）。
// 解不开返回空串（调用方当作没有快照）。
func redactSnapshotB64(dataB64 string) string {
	raw, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil {
		return ""
	}
	raw, stripped := termmark.StripCommandLines(raw)
	clean, dirty := redact.TerminalDirty(raw)
	if !dirty && !stripped {
		return dataB64
	}
	return base64.StdEncoding.EncodeToString(clean)
}

// SetTitleIfEmpty 仅当会话尚无标题时设标题（首条 prompt 自动派生用）。
// 返回是否真的写了（不存在 / 已有标题 → false，不覆盖、不写库）。
func (s *SessionStore) SetTitleIfEmpty(sessionID, title string) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return false, nil
	}
	return s.updateSession(sessionID, sessionUpdateTitle, func(next *Session) bool {
		if next.Title != "" {
			return false
		}
		next.Title, next.TitleSource = title, "default"
		return true
	})
}

// SetActionTitle 用行动图中的权威任务标题给领队/执行会话定名。它可以升级空标题或旧版自动默认标题，
// 但绝不覆盖用户手改/既有已定标题；写入后标记 action 来源，避免 daemon 的 AI title 把稳定任务名改掉。
func (s *SessionStore) SetActionTitle(sessionID, title string) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return false, nil
	}
	return s.updateSession(sessionID, sessionUpdateTitle, func(next *Session) bool {
		if next.Title != "" && next.TitleSource != "default" {
			return false
		}
		next.Title, next.TitleSource = title, "action"
		return true
	})
}

// SetCLITitle 应用用户在 CLI 里亲自起的会话名（Codex /rename）：与网页手改同级、最新一次为准，
// 之后自动名不再覆盖。同名不写不广播。
func (s *SessionStore) SetCLITitle(sessionID, title string) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return false, nil
	}
	return s.updateSession(sessionID, sessionUpdateTitle, func(next *Session) bool {
		if next.Title == title && next.TitleSource == titleSourceUser {
			return false
		}
		next.Title, next.TitleSource = title, titleSourceUser
		return true
	})
}

// SetAITitle 应用最新的自动名。用户名、行动名与旧数据中来源未知的标题受保护。
// 仅实际更新时返回 true，调用方据此广播。
func (s *SessionStore) SetAITitle(sessionID, title string) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return false, nil
	}
	return s.updateSession(sessionID, sessionUpdateTitle, func(next *Session) bool {
		if next.Title == title || next.TitleSource == titleSourceUser ||
			(next.Title != "" && next.TitleSource != "default" && next.TitleSource != "ai") {
			return false
		}
		next.Title, next.TitleSource = title, "ai"
		return true
	})
}

// SetTitle 应用用户手动指定的标题。返回是否写入，权限由调用方判断。
func (s *SessionStore) SetTitle(sessionID, title string) (bool, error) {
	title = strings.TrimSpace(title)
	found := false
	changed, err := s.updateSession(sessionID, sessionUpdateTitle, func(next *Session) bool {
		found = true
		if next.Title == title && next.TitleSource == titleSourceUser {
			return false
		}
		next.Title, next.TitleSource = title, titleSourceUser
		return true
	})
	if !found && err == nil {
		return false, errSessionNotFound
	}
	return changed, err
}

// Delete 物理删一个会话：清内存态（sessions/hotEvents/hydrated 三个 map）+ 写穿删库
// 返回会话此前是否存在（用于 API 区分 404）。owner 守门 + 拒删 running
// 在 API 层做；此处只管删。审计流水不在此删（审计不可篡改是安全基线）。
func (s *SessionStore) Delete(sessionID string) bool {
	existed, err := s.DeleteDurable(sessionID)
	return err == nil && existed
}

// DeleteDurable preserves the hot and stored conversation if its task record or
// repository deletion fails. User-facing callers can report a retryable failure.
func (s *SessionStore) DeleteDurable(sessionID string) (bool, error) {
	return s.deleteDurable(sessionID, false, s.repo.DeleteSession)
}

func (s *SessionStore) DeleteDurableKeepingConversation(sessionID string) (bool, error) {
	return s.deleteDurable(sessionID, false, s.repo.DeleteSessionKeepingConversation)
}

// DeleteEndedDurable retains an unexpired arrival ticket for an ended session.
func (s *SessionStore) DeleteEndedDurable(sessionID string) (bool, error) {
	return s.deleteDurable(sessionID, true, s.repo.DeleteSession)
}

func (s *SessionStore) ArchiveEndedDurable(sessionID string) (bool, error) {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	snap, found := s.Get(sessionID)
	if !found || snap.EndedAt == nil || snap.Running {
		return false, nil
	}
	if s.archiveHook != nil {
		if err := s.archiveHook(snap); err != nil {
			return false, err
		}
	}
	archivedAt := s.now()
	if err := s.repo.ArchiveSession(sessionID, archivedAt); err != nil {
		return false, err
	}
	snap.ArchivedAt = &archivedAt
	s.evictSession(snap, true)
	return true, nil
}

func (s *SessionStore) GetArchived(ctx context.Context, sid string) (Session, bool, error) {
	if err := ctx.Err(); err != nil {
		return Session{}, false, err
	}
	return s.repo.LoadArchivedSession(sid)
}

func (s *SessionStore) ListArchivedByTask(ctx context.Context, taskID, after string, limit int) ([]Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.repo.ListArchivedSessionsByTask(taskID, after, limit)
}

func (s *SessionStore) ArchivedIDsByTask(ctx context.Context, taskID string) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ids, err := s.repo.ListArchivedSessionIDsByTask(taskID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func (s *SessionStore) DeleteArchivedIfUnreferenced(ctx context.Context, sid string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	writeLock := s.sessionWriteLock(sid)
	writeLock.Lock()
	defer writeLock.Unlock()
	return s.repo.DeleteArchivedSessionIfUnreferenced(sid)
}

func (s *SessionStore) RecentlyEnded(sessionID string) (endedTicket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, ticket := range s.endedTickets {
		if !now.Before(ticket.EndedAt.Add(recordArrivalWindow())) {
			delete(s.endedTickets, id)
		}
	}
	ticket, ok := s.endedTickets[sessionID]
	return ticket, ok
}

func (s *SessionStore) deleteDurable(sessionID string, keepEndedTicket bool, deleteSession func(string) error) (bool, error) {
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	s.mu.RLock()
	sess, existed := s.sessions[sessionID]
	var snap Session
	if existed {
		snap = *sess
	}
	s.mu.RUnlock()
	if !existed {
		return false, nil
	}
	if s.deleteHook != nil {
		if err := s.deleteHook(snap); err != nil {
			return false, err
		}
	}
	if err := deleteSession(sessionID); err != nil {
		return false, err
	}
	s.evictSession(snap, keepEndedTicket)
	return true, nil
}

func (s *SessionStore) evictSession(snap Session, keepEndedTicket bool) {
	sessionID := snap.ID
	s.mu.Lock()
	now := s.now()
	for id, ticket := range s.endedTickets {
		if !now.Before(ticket.EndedAt.Add(recordArrivalWindow())) {
			delete(s.endedTickets, id)
		}
	}
	if keepEndedTicket && snap.EndedAt != nil && now.Before(snap.EndedAt.Add(recordArrivalWindow())) {
		if s.endedTickets == nil {
			s.endedTickets = make(map[string]endedTicket)
		}
		s.endedTickets[sessionID] = endedTicket{StartedBy: snap.StartedBy, ArchiveMachine: snap.ArchiveMachineOf(), EndedAt: *snap.EndedAt}
	}
	delete(s.sessions, sessionID)
	if snap.ArchivedAt != nil {
		delete(s.dispatched, sessionID)
	}
	delete(s.hotEvents, sessionID)
	delete(s.hydrated, sessionID)
	if !s.sessionsHydrated {
		if s.recoveryTombstones == nil {
			s.recoveryTombstones = make(map[string]struct{})
		}
		s.recoveryTombstones[sessionID] = struct{}{}
	}
	s.mu.Unlock()
	if s.afterDeleteHook != nil {
		s.afterDeleteHook(snap)
	}
	if s.removedHook != nil {
		s.removedHook(snap)
	}
	saNotifySessionSA(s, sessionID)
}

// Append 把一条上行事件分配单调 seq、进热缓存、写穿落库。
func (s *SessionStore) Append(sessionID string, f wire.Frame) int64 {
	if sessionID == "" {
		return 0
	}
	s.mu.Lock()
	seq := s.nextSeq()
	ev := StoredEvent{
		SessionID: sessionID,
		Seq:       seq,
		Type:      f.Type,
		Frame:     f,
		At:        s.now(),
	}
	buf := append(s.hotEvents[sessionID], ev)
	if len(buf) > s.hotCap {
		buf = buf[len(buf)-s.hotCap:]
	}
	s.hotEvents[sessionID] = buf
	if sess, ok := s.sessions[sessionID]; ok && sess.EndedAt == nil {
		sess.UpdatedAt = ev.At
	}
	log := s.log
	s.mu.Unlock()

	saved, err := s.repo.SaveEvent(ev)
	if err != nil {
		// 落库失败（连接/超时等）：热缓存仍有这条供低延迟回灌，但权威历史缺一条 → warn 可观测。
		// 与 warn 同处自增落库失败计数器（运维据 increase()>0 告降级）。
		Metrics().eventPersistFailures.Inc()
		log.Warn("kite-relay: 会话事件落库失败",
			zap.String("session", sessionID), zap.Int64("seq", ev.Seq),
			zap.String("type", string(ev.Type)), zap.Error(err))
		return ev.Seq
	}
	if !saved {
		// ③ 撞号被吞（INSERT IGNORE 命中 / mem 去重）：别再静默丢造历史空洞，打 warn 兜底。
		// 正常分配不会出现重复 seq。遇到冲突时记录警告，以定位序列来源的异常。
		log.Warn("kite-relay: 会话事件 seq 撞号被去重吞掉（疑历史空洞，检查 seq 水位）",
			zap.String("session", sessionID), zap.Int64("seq", ev.Seq),
			zap.String("type", string(ev.Type)))
	}
	if saved && f.Type == wire.TypeTurnDone {
		s.turnWatch.signal(sessionID)
	}
	return ev.Seq
}

// EventByDelivery 查询可靠终态事件是否已经写入权威历史。它是 inbox 在“历史已落、
// 后续通知/mark-applied 前崩溃”后重试的幂等锚。
func (s *SessionStore) EventByDelivery(sessionID, deliveryID string) (StoredEvent, bool, error) {
	return s.repo.LoadEventByDelivery(sessionID, deliveryID)
}

// TurnDoneByGeneration 查找 legacy 路径已写入、但 delivery_id 为空的等价完成事件。
// 用于 daemon 从 legacy relay 切到 durable relay 后重投本地 outbox：generation 是 relay
// 签发的逐轮唯一键，不能因旧历史缺 delivery_id 就把已消费轮次永久卡在 inbox 队首。
func (s *SessionStore) TurnDoneByGeneration(sessionID, generation string) (StoredEvent, bool, error) {
	return s.repo.LoadEventByGeneration(sessionID, wire.TypeTurnDone, generation)
}

// LifecycleEventAfter returns the first later lifecycle boundary.  Reliable
// session.started retry uses this to distinguish "history inserted, Start crashed"
// from a genuinely stale delivery whose original incarnation has since ended.
func (s *SessionStore) LifecycleEventAfter(sessionID string, afterSeq int64) (StoredEvent, bool, error) {
	return s.repo.LoadLifecycleEventAfter(sessionID, afterSeq)
}

func (s *SessionStore) HasSessionDoneInCurrentLifecycle(sessionID string) (bool, error) {
	return s.repo.HasSessionDoneInCurrentLifecycle(sessionID)
}

// AppendRequired 是 relay 自己生成的顺序边界（当前为 turn.started）的强持久化入口。
// 与历史 Append 的 best-effort 兼容语义不同，失败不会污染热缓存，并由调用方停止下发输入。
func (s *SessionStore) AppendRequired(sessionID string, f wire.Frame) (int64, error) {
	if sessionID == "" {
		return 0, errors.New("required event needs sessionId")
	}
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	event := StoredEvent{SessionID: sessionID, Seq: s.nextSeq(), Type: f.Type, Frame: f, At: s.now()}
	saved, err := s.repo.SaveEvent(event)
	if err != nil {
		Metrics().eventPersistFailures.Inc()
		return 0, err
	}
	if !saved {
		return 0, fmt.Errorf("required session event seq collision: session=%s seq=%d", sessionID, event.Seq)
	}
	s.mu.Lock()
	buf := append(s.hotEvents[sessionID], event)
	if len(buf) > s.hotCap {
		buf = buf[len(buf)-s.hotCap:]
	}
	s.hotEvents[sessionID] = buf
	if sess, ok := s.sessions[sessionID]; ok && sess.EndedAt == nil {
		sess.UpdatedAt = event.At
	}
	s.mu.Unlock()
	return event.Seq, nil
}

// AppendDurable 在 repo 成功前不更新 hotEvents/UpdatedAt；同 deliveryId 已存在时返回原 seq
// 与 inserted=false。任何非 delivery 去重的 seq 撞号都作为错误返回，禁止可靠 worker 把
// 历史空洞误标 applied。
func (s *SessionStore) AppendDurable(sessionID string, f wire.Frame, deliveryID string) (seq int64, inserted bool, err error) {
	if sessionID == "" || deliveryID == "" {
		return 0, false, errors.New("durable event requires sessionId and deliveryId")
	}
	writeLock := s.sessionWriteLock(sessionID)
	writeLock.Lock()
	defer writeLock.Unlock()
	if existing, found, loadErr := s.repo.LoadEventByDelivery(sessionID, deliveryID); loadErr != nil {
		return 0, false, loadErr
	} else if found {
		return existing.Seq, false, nil
	}
	event := StoredEvent{
		SessionID: sessionID, Seq: s.nextSeq(), Type: f.Type, Frame: f,
		DeliveryID: deliveryID, At: s.now(),
	}
	saved, saveErr := s.repo.SaveEvent(event)
	if saveErr != nil {
		Metrics().eventPersistFailures.Inc()
		return 0, false, saveErr
	}
	if !saved {
		if existing, found, loadErr := s.repo.LoadEventByDelivery(sessionID, deliveryID); loadErr != nil {
			return 0, false, loadErr
		} else if found {
			return existing.Seq, false, nil
		}
		return 0, false, fmt.Errorf("durable session event seq collision: session=%s seq=%d", sessionID, event.Seq)
	}
	s.mu.Lock()
	buf := append(s.hotEvents[sessionID], event)
	if len(buf) > s.hotCap {
		buf = buf[len(buf)-s.hotCap:]
	}
	s.hotEvents[sessionID] = buf
	if sess, ok := s.sessions[sessionID]; ok && sess.EndedAt == nil {
		sess.UpdatedAt = event.At
	}
	s.mu.Unlock()
	if f.Type == wire.TypeTurnDone {
		s.turnWatch.signal(sessionID)
	}
	return event.Seq, true, nil
}

// defaultHistoryPage 是 history 单页默认上限（limit<=0 时用）。
// 取一个宽裕值：足够一次回灌整段普通会话；超长会话（>limit 事件）web 据返回的
// nextSeq + hasMore 以 sinceSeq=nextSeq 续拉下一页，多页拼成完整 transcript。
const defaultHistoryPage = 1000

// HistoryPage 取某会话 seq > sinceSeq 的**一页**历史事件帧（按 seq 升序），供 web 分页续拉。
// 优先走 repo（含 relay 重启前的完整历史）；repo 异常 / 无命中再兜底热缓存。
// 返回：本页帧 + nextSeq（本页末 seq，续拉游标）+ hasMore（本页取满 limit 即可能还有，
// web 据此以 sinceSeq=nextSeq 续拉下一页直到取尽）。空页时 nextSeq 沿用 sinceSeq、hasMore=false。
func (s *SessionStore) HistoryPage(sessionID string, sinceSeq int64, limit int) ([]wire.Frame, int64, bool) {
	if limit <= 0 {
		limit = defaultHistoryPage
	}
	evs, err := s.repo.LoadEvents(sessionID, sinceSeq, limit)
	if err != nil || len(evs) == 0 {
		// repo 异常 / 无命中 → 兜底热缓存（仍按 seq 过滤）。
		evs = s.hotSince(sessionID, sinceSeq, limit)
	}
	frames := make([]wire.Frame, 0, len(evs))
	nextSeq := sinceSeq
	for _, e := range evs {
		frames = append(frames, e.Frame)
		if e.Seq > nextSeq {
			nextSeq = e.Seq
		}
	}
	// 本页取满 limit ⇒ 可能还有下一页（让 web 据 nextSeq 续拉）；不满即取尽。
	hasMore := len(evs) >= limit
	return frames, nextSeq, hasMore
}

// HistoryBefore 从最新端向旧取有界候选事件，返回 seq 降序。主路走 repo 的
// ORDER BY seq DESC，repo 异常 / 无命中时才用同样反向语义的热缓存兜底。
// 字节预算由上层在完整 history.window JSON 信封上执行，本层只负责有界候选集。
func (s *SessionStore) HistoryBefore(sessionID string, beforeSeq int64, limit int) []StoredEvent {
	if limit <= 0 {
		return nil
	}
	evs, err := s.repo.LoadEventsBefore(sessionID, beforeSeq, limit)
	if err == nil && len(evs) > 0 {
		return evs
	}
	return s.hotBefore(sessionID, beforeSeq, limit)
}

func (s *SessionStore) HistoryState(sessionID string) ([]StoredEvent, bool) {
	events, complete, err := s.repo.LoadStateEvents(sessionID, historyStateMaxEvents, historyStateMaxBytes)
	if err != nil || !complete {
		// 持久层失败时 hot cache 只是尾段，无法恢复累计 usage/文件折叠。
		// 宁可显式 unavailable，不把残片当作当前真值。
		return nil, false
	}
	return events, true
}

func historyStateEventType(t wire.Type) bool {
	switch t {
	case wire.TypeTodoUpdate, wire.TypeSessionFileEvent, wire.TypeTurnDone:
		return true
	default:
		return false
	}
}

// History 取某会话 seq > sinceSeq 的一页历史帧 + 本段最大 seq（兼容旧调用方）。
// 注意：单次只回一页（受 limit 约束）；超长会话完整回灌靠调用方按 nextSeq 续拉，
// 见 HistoryPage。Replay 走 ReplayAll 取尽全段。
func (s *SessionStore) History(sessionID string, sinceSeq int64, limit int) ([]wire.Frame, int64) {
	frames, nextSeq, _ := s.HistoryPage(sessionID, sinceSeq, limit)
	return frames, nextSeq
}

// HotReplay 返回当前 relay 内存中该会话最新的有界事件尾段。它专供活跃会话新 web 连接的
// 即时补流：不能改走 History(sessionID, 0, 0)，后者从持久层最早一页开始，超长会话会漏掉
// 用户此刻最需要看到的最新输出。返回副本，调用方可在锁外安全遍历。
func (s *SessionStore) HotReplay(sessionID string) []wire.Frame {
	s.mu.RLock()
	buf := s.hotEvents[sessionID]
	frames := make([]wire.Frame, len(buf))
	for i := range buf {
		frames[i] = buf[i].Frame
	}
	s.mu.RUnlock()
	return frames
}

// HasUnconsumedTurnGeneration 报告该 generation 是否曾由 relay 以 turn.started 写入此会话历史，
// 且历史中尚无同 generation 的 turn.done。主要用于 relay 重启后的在途完成校验：既证明它不是
// daemon 任意自造值，也防重启后重放已完成 generation 再次触发通知。普通热路径走 App 内存索引。
// startRequestIDTTL：开对话的请求编号只作「这一次起成功了」的回执凭据，十分钟后不再带给网页。
const startRequestIDTTL = 10 * time.Minute

// liveStartRequestID 去掉过期的开对话请求编号（零时刻 = 从库里恢复的旧快照，一律视为过期）。
func liveStartRequestID(s Session) string {
	if s.StartRequestID == "" {
		return ""
	}
	if s.startRequestIDAt.IsZero() || time.Since(s.startRequestIDAt) > startRequestIDTTL {
		return ""
	}
	return s.StartRequestID
}

// SetDaemonTurnSeq 只在序号前进时更新水位；返回是否真的前进了。
func (s *SessionStore) SetDaemonTurnSeq(sessionID string, seq uint64) bool {
	if sessionID == "" || seq == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.sessions[sessionID]
	if cur == nil || seq <= cur.DaemonTurnSeq {
		return false
	}
	cur.DaemonTurnSeq = seq
	if cur.EndedAt == nil {
		cur.UpdatedAt = s.now()
	}
	return true
}

func (s *SessionStore) HasUnconsumedTurnGeneration(sessionID, generation string) bool {
	if sessionID == "" || generation == "" {
		return false
	}
	started, found, err := s.repo.LoadEventByGeneration(sessionID, wire.TypeTurnStarted, generation)
	if err != nil || !found || started.Type != wire.TypeTurnStarted {
		return false
	}
	_, consumed, err := s.repo.LoadEventByGeneration(sessionID, wire.TypeTurnDone, generation)
	return err == nil && !consumed
}

// TurnOpenedBy 返回尚未结束的代际对应的开轮送达编号；读取失败时不允许撤销。
func (s *SessionStore) TurnOpenedBy(sessionID, generation string) (string, bool) {
	if sessionID == "" || generation == "" {
		return "", false
	}
	started, found, err := s.repo.LoadEventByGeneration(sessionID, wire.TypeTurnStarted, generation)
	if err != nil || !found || started.Type != wire.TypeTurnStarted {
		return "", false
	}
	_, consumed, err := s.repo.LoadEventByGeneration(sessionID, wire.TypeTurnDone, generation)
	if err != nil || consumed {
		return "", false
	}
	var event wire.TurnStarted
	if started.Frame.Decode(&event) != nil {
		return "", false
	}
	return event.OpenedBy, true
}

// TurnStartedBy 返回开出这个代际的送达编号，不要求这一轮还没结束（旧 daemon 的回执代际为空时用它对账）。
func (s *SessionStore) TurnStartedBy(sessionID, generation string) (string, bool) {
	if sessionID == "" || generation == "" {
		return "", false
	}
	started, found, err := s.repo.LoadEventByGeneration(sessionID, wire.TypeTurnStarted, generation)
	if err != nil || !found || started.Type != wire.TypeTurnStarted {
		return "", false
	}
	var event wire.TurnStarted
	if started.Frame.Decode(&event) != nil {
		return "", false
	}
	return event.OpenedBy, true
}

// LatestTurnGeneration 取会话历史里最近一次 turn.started 的 generation。complete=false 表示扫到上限（最近的事件里
// 没有 turn.started、但历史还有更早的）或读历史失败——调用方不得把空结果当成「没有一轮在跑」。
func (s *SessionStore) LatestTurnGeneration(sessionID string) (generation string, complete bool) {
	const window = 500
	events, err := s.repo.LoadEventsBefore(sessionID, 0, window)
	if err != nil {
		return "", false
	}
	for _, e := range events {
		if e.Type != wire.TypeTurnStarted {
			continue
		}
		g := e.Generation
		if g == "" {
			g = sessionEventGeneration(e.Frame)
		}
		return g, true
	}
	return "", len(events) < window
}

// Replay 返回某会话的**全部**历史事件帧（REST /sessions/:id/replay 兼容入口）。
// 内部按页续拉直到取尽（超长会话也完整回放，不止一页），含 relay 重启前历史。
func (s *SessionStore) Replay(sessionID string) []wire.Frame {
	var all []wire.Frame
	var since int64
	for {
		frames, next, hasMore := s.HistoryPage(sessionID, since, 0)
		all = append(all, frames...)
		if !hasMore || next <= since {
			break
		}
		since = next
	}
	return all
}

// hotSince 从热缓存取 seq > sinceSeq 的事件（repo 兜底）。
func (s *SessionStore) hotSince(sessionID string, sinceSeq int64, limit int) []StoredEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	buf := s.hotEvents[sessionID]
	out := make([]StoredEvent, 0, len(buf))
	for _, e := range buf {
		if e.Seq <= sinceSeq {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (s *SessionStore) hotBefore(sessionID string, beforeSeq int64, limit int) []StoredEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		return nil
	}
	buf := s.hotEvents[sessionID]
	out := make([]StoredEvent, 0, min(limit, len(buf)))
	for i := len(buf) - 1; i >= 0; i-- {
		e := buf[i]
		if beforeSeq > 0 && e.Seq >= beforeSeq {
			continue
		}
		out = append(out, e)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// List 返回全部会话快照，按更新时间倒序。
func (s *SessionStore) List() []Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, *sess)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

// SetBlocked 落会话阻塞信号：daemon session.blocked 翻转上行时调。
// 返回是否有实际变化（决定要不要广播 fleet）。已结束 / 不存在的会话忽略（灯只对活会话有意义）。
func (s *SessionStore) SetBlocked(sessionID string, blocked bool, tool string) bool {
	changed, _ := s.SetBlockedTransition(sessionID, blocked, tool)
	return changed
}

// SetBlockedTransition 与 SetBlocked 同步落态，并额外报告本次是否是 false→true。relay 的等待推送
// 只消费 becameBlocked；阻塞期间 tool/source 细化仍可广播 fleet，但不能再给同一等待周期追加推送。
func (s *SessionStore) SetBlockedTransition(sessionID string, blocked bool, tool string) (changed, becameBlocked bool) {
	lock := s.sessionWriteLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	s.mu.Lock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt != nil {
		s.mu.Unlock()
		return false, false
	}
	if sess.Blocked == blocked && sess.BlockedTool == tool {
		needsClear := !blocked && sess.PhaseWaitStartedAt != nil
		s.mu.Unlock()
		if needsClear {
			if err := s.setPhaseWaitingLocked(sessionID); err != nil {
				s.log.Warn("relay: 保存等待状态失败", zap.Error(err))
				return false, false
			}
			if current, ok := s.Get(sessionID); ok && current.PhaseWaitStartedAt != nil {
				return false, false
			}
			return true, false
		}
		return false, false
	}
	becameBlocked = !sess.Blocked && blocked
	sess.Blocked = blocked
	sess.BlockedTool = tool
	s.mu.Unlock()
	if err := s.setPhaseWaitingLocked(sessionID); err != nil {
		s.log.Warn("relay: 保存等待状态失败", zap.Error(err))
	}
	return true, becameBlocked
}

func copyBoolPtr(in *bool) *bool {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}

// SetEffortState 落 OpenCode 2.x 插件对启动深度的确认结果。返回是否有实际变化（决定广播）。
// 已结束 / 不存在的会话忽略：这条状态只对活会话有意义。
func (s *SessionStore) SetEffortState(sessionID, state, effective string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt != nil {
		return false
	}
	state = strings.TrimSpace(state)
	if sess.EffortState == state {
		return false
	}
	sess.EffortState = state
	// 实际档位只由 daemon 的 session.runtime_options 落库（单一真相源）；这里只写确认进度。
	// effective 仍由调用方按 wire.EffortValueValid 校验，非法按「读不到」处理后再进来。
	_ = effective
	return true
}

// NoteConvShape 记下会话的对话诊断，包括已结束的会话。重报只保留更强的事实。
func (s *SessionStore) NoteConvShape(sessionID string, c wire.ConvShape) bool {
	if len(c.RecordType) > 96 || len(c.Field) > 96 || len(c.Vendor) > 64 || len(c.Version) > 64 {
		return false
	}
	c.SessionID = ""
	c.Count = max(0, c.Count)
	key := c.RecordType + "\x00" + c.Field
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok {
		return false
	}
	if prev, exists := sess.convDiagnostics[key]; exists {
		if prev.Fatal && !c.Fatal || prev.Fatal == c.Fatal && prev.Count >= c.Count {
			return false
		}
	} else if len(sess.convDiagnostics) >= 32 {
		return false
	}
	if sess.convDiagnostics == nil {
		sess.convDiagnostics = make(map[string]wire.ConvShape)
	}
	sess.convDiagnostics[key] = c
	return true
}

func (s *SessionStore) ConvDiagnostics(sessionID string) []wire.ConvShape {
	s.mu.RLock()
	sess := s.sessions[sessionID]
	var out []wire.ConvShape
	if sess != nil {
		for _, c := range sess.convDiagnostics {
			out = append(out, c)
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].RecordType == out[j].RecordType {
			return out[i].Field < out[j].Field
		}
		return out[i].RecordType < out[j].RecordType
	})
	return out
}

// SetMCPState 落 OpenCode 2.x 插件读回的云鸢工具面状态。nil 的 toolsAttached 表示这一家没装桥，
// 不冒充「没接上」。返回是否有实际变化（决定广播）。
func (s *SessionStore) SetMCPState(sessionID string, toolsAttached *bool, mcp map[string]string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.EndedAt != nil {
		return false
	}
	changed := false
	if toolsAttached != nil {
		if sess.ToolsAttached == nil || *sess.ToolsAttached != *toolsAttached {
			value := *toolsAttached
			sess.ToolsAttached = &value
			changed = true
		}
	}
	if len(mcp) > 0 {
		copied := make(map[string]string, len(mcp))
		for name, state := range mcp {
			copied[name] = state
		}
		sess.MCPState = copied
		changed = true
	}
	return changed
}

func (s *SessionStore) noteUnapplied(event wire.SessionUnapplied) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[event.SessionID]
	if !ok || sess.EndedAt != nil {
		return false
	}
	options := append([]string(nil), sess.UnappliedOptions...)
	details := append([]wire.UnappliedDetail(nil), sess.UnappliedDetails...)
	for _, detail := range event.UnappliedDetails {
		if !slices.Contains(details, detail) {
			details = append(details, detail)
		}
		if !slices.Contains(options, detail.Code) {
			options = append(options, detail.Code)
		}
	}
	if len(details) == len(sess.UnappliedDetails) && len(options) == len(sess.UnappliedOptions) {
		return false
	}
	sess.UnappliedOptions, sess.UnappliedDetails = options, details
	return true
}

// RunningByMachine 返回某机当前在跑的会话 ID 列表（机器离线时批量 Done 用）。
func (s *SessionStore) RunningByMachine(machineID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for id, sess := range s.sessions {
		if sess.Running && sess.MachineID == machineID {
			out = append(out, id)
		}
	}
	return out
}

// UpgradeBlockingByMachine is separate from RunningByMachine: idle live
// processes still need reconciliation, but they do not block a planned drain.
func (s *SessionStore) UpgradeBlockingByMachine(machineID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for id, sess := range s.sessions {
		if sess.MachineID != machineID {
			continue
		}
		if sess.Phase.BlocksDrain() || (sess.Phase == "" && sess.Running) {
			out = append(out, id)
		}
	}
	return out
}

// GhostRunningByMachine 对账某机现存会话集，返回「库里仍 Running 但 daemon 没上报存活」的僵尸会话 ID
//
// daemon (重)连 hello 上报 RunningSessions（它此刻实际还活着 / 已重挂的 sessionId）；本机库里仍标
// Running 但**不在**该上报集里的会话 = daemon 重启后真没了的僵尸 running（持有 ptmx 的 daemon 一退、
// 子进程收 SIGHUP 退出，会话已死却没人发 session.done）。调用方（app.handleDaemonHello）据返回 ID
// 逐个 Done(daemon_restart) + 广播 session.done，与 grace 收尸（machine_offline）/Hydrate（relay_restart）
// 同一收口语义、不打架——三者都只动「Running && 该机」的会话、绝不碰已 Done 的。
//
// 排除卡审批会话（pendingApprovalSessions）：同 Hydrate reconcile——卡在审批等用户决定的会话此刻虽
// Running，但 daemon 子进程悬挂等审批响应；若它没在上报集里（daemon 重启确把它弄没了）也要收，但
// 若 daemon 仍报它存活则保留。这里只做「不在上报集」的差集，卡审批与否由是否在 live 集决定，无需另排。
//
// 入参 live 是 daemon 上报的存活集（O(1) 查重用 map）。
func (s *SessionStore) GhostRunningByMachine(machineID string, live map[string]struct{}) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for id, sess := range s.sessions {
		if !sess.Running || sess.SuspendedAt != nil || sess.MachineID != machineID {
			continue
		}
		if _, alive := live[id]; alive {
			continue // daemon 报它还活着（短暂断连续接 / 重启重挂）→ 保持 Running，不收
		}
		out = append(out, id)
	}
	return out
}

// RebindMachine 把 from 名下的会话改挂到 to，并把归档锚点钉在 from 上（已有锚点保持）。库里的改动已在合并事务内提交，
// 这里只同步内存；返回被改挂的会话号。
func (s *SessionStore) RebindMachine(from, to string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var moved []string
	for id, sess := range s.sessions {
		if sess.MachineID != from {
			continue
		}
		if sess.ArchiveMachineID == "" {
			sess.ArchiveMachineID = from
		}
		sess.MachineID = to
		moved = append(moved, id)
	}
	return moved
}

// ArchiveMachineOf 是归档按哪台电脑定位：改挂前的原电脑，没改挂过就是当前电脑。
func (s Session) ArchiveMachineOf() string {
	if s.ArchiveMachineID != "" {
		return s.ArchiveMachineID
	}
	return s.MachineID
}

// ListByMachine 返回某机的会话。
func (s *SessionStore) ListByMachine(machineID string) []Session {
	all := s.List()
	out := make([]Session, 0, len(all))
	for _, sess := range all {
		if sess.MachineID == machineID {
			out = append(out, sess)
		}
	}
	return out
}

// SetResumeFailure is volatile presentation state for the current resume attempt.
func (s *SessionStore) SetResumeFailure(id, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[id]; sess != nil {
		sess.ResumeFailure = code
	}
}
