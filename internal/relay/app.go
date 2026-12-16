package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/cnworkday"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/lib/containerprovider"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// readinessProbe 是 readyz 就绪探针依赖：抽成接口便于注入 fake 测 503。
// *MySQLStore 实现之。
type readinessProbe interface {
	Ping(ctx context.Context) error
}

// App 是 relay 的依赖容器：聚合 hub 与各 store，承载上行帧 / 下行命令的处理逻辑
// （[architecture ]）。
type projectDocuments interface {
	ext.ProjectMaterials
	ext.ProjectUpdates
}

func (a *App) projectsSource() projectDocuments {
	if a.projectDocuments == nil {
		return ext.DisconnectedProjects{}
	}
	return a.projectDocuments
}

type App struct {
	bots                      *botStore
	botClock                  func() time.Time
	botWake                   atomic.Pointer[schedule.Handle]
	botWaiters                sync.Map
	botACPEvents              sync.Map
	botACPStarts              sync.Map
	botFollowUps              keyedLock
	botLeaderEpoch            func() uint64
	botRecoveredEpoch         uint64 // used by the global bot schedule only
	groups                    *groupService
	groupObjects              *objectStorage
	planBackend               ext.ProjectPlans
	noticeRules               notify.Rules
	toolRenames               sessiontools.ToolRenames
	firstActivityAt           func(context.Context, string) time.Time
	installCodeEnabled        func() bool
	installEnvironment        map[string]string
	delegatedPolicy           ext.DelegatedRequestPolicy
	containerTargets          ext.ContainerTargets
	catalog                   relayToolCatalog
	toolNamesOnce             sync.Once
	toolNames                 []string
	decisionFamilies          []ext.DecisionFamily
	contributedTools          map[string]installedMCPTool
	gatedTools                map[string]installedMCPTool
	gatedOrder                []string
	toolPolicies              []ext.ToolPolicy
	containerSessions         ext.ContainerSessions
	containerProduct          ext.ContainerProduct
	hostedLifecycle           ext.HostedContainerLifecycle
	firstEnrollHook           func(context.Context, string)
	resolveAgentKeyPlan       func(context.Context, string, string, string) (ext.DSHPlan, string)
	readinessKeyGapSource     func(ctx context.Context, owner, machine, agent string) (code string, handled bool)
	amendToolContract         func(sessiontools.Tool) sessiontools.Tool
	textOverlay               sessiontools.TextOverlay
	extraSkill                func(sessiontools.ProductSkill) sessiontools.ProductSkill
	appRuns                   *appRunStore
	runRecovery               ext.AppRunRecoveryProvider
	stopRunningCall           func(context.Context, string, string) bool
	containerRuntimeProvider  *ext.ContainerRuntimeHooks
	containerPlatformEnabled  func(context.Context) (bool, error)
	containerState            atomic.Pointer[containerRuntimeState]
	configuredProvider        containerprovider.Provider
	containerRuns             ext.ContainerRunMonitor
	containerStorage          *containerStorageService
	containerPlatformRejected atomic.Bool
	workdays                  *cnworkday.Calendar
	memberWaitingDone         *cache.External[memberWaitingCacheKey, time.Time]
	installCodes              *codeGate
	enrollQuotaMu             sync.Mutex
	enrollQuotaNotes          map[string]ext.EnrollQuotaNote
	serverInventory           ext.ServerInventory
	arbiterTurnLifecycle      arbiterTurnLifecycle // J15: 原生开轮的消费端，NewApp 装配 phaseArbiterTurnLifecycle
	waitSnapshotParts         waitSnapshotAssembler
	waitEventDigests          waitEventDigestCache
	atResolving               keyedLock
	infCLState
	infINState
	infDMState
	infUSState
	infSAState
	infSBState
	infCA1State
	infCA2State

	updateRecoverySchedule *schedule.Handle
	// identityMu serializes machine identity changes with daemon admission.
	identityMu sync.Mutex
	// afterDaemonOfflineCheck 只给测试用：在断线清理「判断已无连接」之后、「标离线」之前调用。
	afterDaemonOfflineCheck func()
	// afterDaemonAdmissionPublished is a test hook before hello reconciliation.
	afterDaemonAdmissionPublished func(machineID string)
	deliveries                    *sessionDeliveryStore
	noticeRefs                    *noticeRefStore // 通知背后的编号（NT）：先落库再发，对话页与 get_notice_refs 读它
	modelStops                    *modelStopStore
	modelStopRuntime              modelStopRuntime
	// agentInstallPending 记着「安装请求已下发、daemon 还没回报」的那几台（machineID+厂商 → 下发时间），
	// 让紧接着的第二个请求不再下发一遍，见 agent_install.go。
	agentInstallPending sync.Map
	customAgentWaits    customAgentWaitStore
	// autoRunOptionsSeen 记着「装好后已替这台机器读过一次可选模型」的机器×智能体×版本，
	// 让同一次转变的重复上报不再请求第二遍，见 agent_install.go readModelsAfterInstall。
	autoRunOptionsSeen sync.Map
	// Optional deterministic scheduler for install-expiry tests; production uses time.AfterFunc.
	agentInstallSchedule func(time.Duration, func())
	// decisionClock 是答复补送退避用的时钟；nil = 真实时间。只给测试推进时间用。
	decisionClock func() time.Time
	staged        *stagedStore // 忙时暂存的列表（session_staged*），见 session_staged.go
	stagedTimers  stagedTimers
	// stagedGates 是按会话的排队锁（I1/I3）：「忙不忙」的判定与进排队条、一轮结束出队在同一把锁里，
	// 不会出现判成忙之后这一轮刚好结束、消息进了没人来取的排队条。外于 deliveryLanes。
	stagedGates [128]sync.Mutex
	// queueForce 是终端排队「强制送达」的幂等记录与「由强制送达发起」的标记（session_queue_force.go）。
	queueForce         queueForceState
	dshAsks            dshAskCache
	switches           *switchManager // 对话中途换模型的切换槽（session_switch.go）
	deliveryLanes      keyedLock
	queueWithdrawWaits sync.Map
	deliveryWaiters    deliveryWaiterSet
	userMessageWaiters deliveryWaiterSet // 按收件账号与对话唤醒 wait_events
	deliveryReceipts   deliveryReceiptQueue
	interruptEndedAt   sync.Map // session ID → most recent native turn end observed by this relay
	// leadSweepMu / leadSweepCursor：领队结算维护扫描的键集游标（跨轮保留，见 reconcileActionLeadSettlements）。
	leadSweepMu     sync.Mutex
	leadSweepCursor string
	// historyBackfillAt / historyBackfillID：旧归档补算的进程内游标（archived_at, id），跨轮保留。
	historyBackfillAt time.Time
	historyBackfillID string

	promptEpisodes        *promptEpisodeStore
	agentAuth             *agentAuthStore
	derivedKeys           derivedKeyRegistry
	sessionCommands       *sessionCommandJournal
	controlPreviews       sessionControlPreviewCache
	restartPreviewLimiter *ratelimit.Keyed
	// Total preview budget per account across every credential source (S7): the
	// per-source buckets stay independent, this one bounds their sum.
	restartPreviewAccountLimiter *ratelimit.Keyed
	restartRecoverOnce           sync.Once
	restartStartupAuditOnce      sync.Once
	restartStartupAuditDone      chan struct{}
	restartRecoverSem            chan struct{}
	restartReceipts              restartReceiptStore
	restartReceiptSlots          chan struct{}
	restartAuditSlots            chan struct{}
	// Zero means the default attempt budget; tests shorten it.
	restartAttemptBudget time.Duration
	restartRetryBase     time.Duration
	// upgradeActionResumeConfirm：发出续接后，等对话重新起来（session.started 记成功）的上限。上下文很大的 Claude
	// 对话重新起来要几十秒（2026-11-08 生产主持约 36 秒才挂回），借用更短的窗口会先记失败、发出「接不上」，
	// 迟到的启动只能看着。字段而非常量：用例要把它调短。
	upgradeActionResumeConfirm time.Duration
	// upgradeShutdownForceDelay 是关停截止点（I2：CloseLimit + 10s）。字段而非常量：用例要把它调短。
	upgradeShutdownForceDelay time.Duration
	restartResultLocks        keyedLock
	restartAuditLimiter       *ratelimit.Keyed
	sessionSnapshotWaits      sync.Map
	// resumeTexts：resume_session 带的话送到哪一步了（内存态，见 session_resume_text.go）。
	resumeTexts    resumeTextTracker
	termInputWaits sync.Map
	// termMenuWaits：带 requestId 的菜单点选在等 daemon 的结局（见 term_menu_result.go）。
	termMenuWaits sync.Map
	// convAnswerWaits：对话页提问卡的作答在等 daemon 的结局（见 conv_answer.go）。
	convAnswerWaits sync.Map
	// convAnswerJoinHook 只给测试用：在调用方拿到作答组之后、挂进去之前执行，用来确定性地构造与结局的时序。
	convAnswerJoinHook func()
	// 二进制输入撞上机器不在线时的日志汇总：每机器每秒一条，带上这一秒里的条数。
	// 每个会话最近一次往里敲键的那条网页连接：daemon 回的无 requestId 失败回执（排队满、写失败）只送给它。
	inputOrigins     webInputOrigins
	binaryOfflineLog sync.Map // machineID -> *binaryOfflineTally
	// sessionOrigins 记 relay 自己派发的会话从哪里起：sessionID → web/mcp/…，
	// session.started 登记时取走。sessionMenus 记每个 PTY 会话此刻停着的选项菜单（最近一帧，
	// 空菜单即清），供 MCP 回答「是否在等人」与应答菜单时核对 menuId。都只在内存：两者都是实时态。
	sessionOrigins      sync.Map
	sessionMenus        sync.Map
	convRequests        convRequestRouter
	convIngress         convIngress
	convEdits           convEditRouter
	convSubtasks        convSubtaskRouter
	convDenials         convDenyAudit
	sessionQuestions    sync.Map
	sessionNativeQueues sync.Map
	// questionWaitLog：会话进入等待作答的日志限频（按会话）。
	questionWaitLog     ext.LogGate
	questionInputLocks  [64]sync.Mutex
	taskPromptMu        sync.Mutex
	nativeQuestionWaits sync.Map
	journey             *JourneyRepository
	bootAt              time.Time // 本进程启动时刻：daemon 重连宽限从它起算（action_reservations.go）
	cfg                 *Config
	plugins             []ext.RelayPlugin
	caps                ext.Caps // 这一版的能力，由装上的插件声明（relayCaps）
	log                 *zap.Logger
	hub                 *Hub
	onTrafficSample     func([]TrafficUsageRow)
	// tunnelStreams 是调试隧道的传输层：把「隧道 + streamId」包装成 net.Conn，
	// 供公网承载那一侧直接交给反向代理。
	tunnelStreams *tunnelStreamHub
	// tunnelStore 是隧道登记与凭据，tunnelEdge 是它的公网边缘（Host 分流 + 反代）。
	tunnelStore *tunnelStore
	tunnelEdge  *tunnelEdge
	// debugPorts 把 daemon 的端口列表回答按 reqId 送回等它的那个 HTTP 请求。
	debugPorts        *debugPortsRouter
	debugProbes       sync.Map // machine × port -> *debugProbeState; only live targets are retained
	debugProbeFlights sync.Map // machine -> *debugPortsFlight; concurrent inventories share one request
	// debugPrefsRepo 存工具条的个人偏好（快捷键），按账号落库、开隧道时注入带下来。
	debugPrefsRepo DebugPrefsRepo
	registry       *Registry
	purposes       *purposeService // 设备用途标签（账号级用途 + 机器引用），见 machine_purpose.go
	sessions       *SessionStore
	// agentOptions 是「这台机器上这一家能用哪些模型、哪些思考深度」的缓存。
	// 设置页那次刷新顺手落一份，领队拟计划时读它。没有库的部署走内存兜底——
	// 拟计划时就没有这一段，如实降级，不假装有。
	agentOptions                 agentRunOptionsStore
	sessionRuns                  SessionRunRepo
	terminalInbox                TerminalEventInbox
	terminalInboxKick            chan struct{}
	terminalInboxSchedule        atomic.Pointer[schedule.Handle]
	terminalInboxScheduleStarted atomic.Bool
	terminalInboxIngress         chan struct{}
	reliableIngressQueueSize     int
	terminalInboxWorkerID        string
	terminalInboxCountsAt        atomic.Int64 // last capacity aggregate (UnixNano); see terminalInboxCountsDue
	terminalPushOutbox           terminalPushOutbox
	terminalPushKick             chan struct{}
	terminalPushWorkerID         string
	notificationStreams          *sseStreamHub         // 通知推送流的连接表与唤醒点
	notificationLog              NotificationStreamLog // 通知推送流的持久事件日志
	viewReviews                  *reviewService
	views                        AgentViewStore     // 待看记录（ask_to_show）：与提问表分开的独立存储，门面按 ID 前缀 vw_ 分派
	decisions                    AgentDecisionStore // 持久待决项（ F13）：评审请求的权威状态，reviews 是它在内存里的待决索引
	memberQueue                  *memberNoticeQueue
	memberFollowups              *memberFollowups
	memberStalled                sync.Map
	memberPrefs                  *memberPrefsStore
	dispatchNotify               *dispatchNotifyStore       // 派出会话有动静时是否提醒派发者
	dispatchPolicies             *dispatchPolicyStore       // 账号派发分档策略（牵线 H-2）
	actionGrants                 *actionGrantStore          // 行动派发者与行动内授权票（牵线 H-3）
	uiPrefs                      *uiPrefsStore              // 账号的使用方式偏好：极客 / 对话（ui_prefs.go，S2-5）
	rules                        ruleRepo                   // 账号守则（account_rules.go）：独立于结论层记忆，不受其开关影响
	declared                     *declaredStatuses          // 会话经 report_status 的自述
	updateRunRepo                machineUpdateRunRepository // optional injected repository (tests); production uses MySQL
	upgradeWaiting               upgradeWaitingTracker      // 一直有会话在跑、更新在等的机器
	waitLeases                   *waitLeaseStore            // 在途等待的租约，relay 重启后恢复
	closeIntents                 sessionCloseIntents        // 谁请求关闭了哪个会话：派发者自己关的，结束时不再提醒它
	closeSettles                 closeSettles               // 已送到 daemon 的关闭：到点没结束由 relay 记成 close_forced
	releaseAccess                ext.ReleaseAccess
	webReleaseGate               releaseGate
	daemonRelease                *daemonReleaseCheck
	restrictedDaemons            restrictedDaemons
	draftActivity                draftActivity
	agentEvents                  AgentEventLog       // 可等待事件日志（ F15）
	toolNotices                  toolNoticeQueue     // 成员工具状态提醒在后台按序写出
	eventSettle                  atomic.Int64        // 行动结束后成员动态的稳定窗口（纳秒）；0 = 默认（测试里调短）
	agentEventWaiters            *agentEventHub      // wait_events 长轮询的唤醒点
	agentNotices                 *agentNoticeLimiter // notify_user 的限频与去重（ F14）
	// 陪同行动：任务存储、读缓存（机群快照每次广播都要问）、建任务的互斥、网页留给原主对话的交接请求、
	// 智能体确认交接的幂等结果。
	tasks             AgentTaskStore
	robinSyncWake     chan struct{}
	dossier           ActionDossierStore
	laneGit           laneGitStore
	laneGitHTTP       *laneGitHTTPClient // 装配的 Git 读客户端；nil 时匿名读取
	laneGitPolling    atomic.Bool
	laneGitBackoff    atomic.Int64 // UnixNano；限流时退避到 GitHub 给的 reset
	laneGitResetNanos atomic.Int64
	laneGitPRSeen     sync.Map // taskID+laneKey → 上次复查 PR 的时刻

	laneNames            laneNameCache // 分路名缓存，见 session_display_name.go
	taskCreateMu         sync.Mutex
	taskEndMu            sync.Mutex
	tidy                 taskTidyState // 结束行动时收起成员会话：正在处理的与因机器离线延后的
	tidyRestartDone      atomic.Bool   // 重启后的续做已完成
	tidyRestartPending   atomic.Bool   // 启动后续做还没完成（此刻不能把进行中的收起判成没收掉）
	tidyRestartRunning   atomic.Bool   // 续做正在跑
	tidyRecordMu         sync.Mutex    // 已结束行动 record_json 的读-改-写互斥
	taskEmptySweepMu     sync.Mutex
	taskEmptySweepLast   time.Time
	taskEmptySweepCursor string
	// 草稿的先后依赖（action_dependency.go）：成环检查、启动提交与依赖写入的互斥，兜底扫描的节拍与游标。
	// dependencyMu 是进程内锁：成环检查与写入靠它串行，MySQL 的 AddDependency 只锁了源草稿行。
	// 所以「A→B 与 B→A 并发也不会一起成环」成立的前提是 relay 单实例；将来 relay 多实例，改成同一个事务里按 task_id 顺序锁两边的任务行。
	// beforeLaunchCommit 是测试接缝：草稿启动在提交（草稿→进行中）之前调用，让用例在「检查依赖」与「提交」之间插一手。生产里恒为 nil。
	beforeLaunchCommit    func(taskID string)
	dependencyMu          sync.Mutex
	dependencySweepMu     sync.Mutex
	dependencySweepLast   time.Time
	dependencySweepCursor DependencyTaskRef

	handoffRequests               handoffRequestStore
	unhostedNotified              sync.Map   // 行动号 → 上次发「没人主持」通知的时刻（同一段 24 小时内不重复打扰）
	startKeyMu                    sync.Mutex // 保护 startKeys
	docUploadMu                   sync.Mutex // 保护 docUploads（行动档案大文件上传的暂存，牵线 J3）
	docUploads                    map[string]*docUpload
	startKeys                     map[string]*keyLockEntry // (行动, 启动钥匙) → 锁，用完即删，见 startKeyLock
	closeOnStart                  sync.Map                 // 会话号 → closeOnStartMark：多开出来的会话「起来即关」，见 closeWhenStarted
	handoffDone                   sync.Map
	taskEndRequests               sync.Map // 请主对话写收尾记录留下的请求（er_ → taskEndRequest）
	taskEndFailures               sync.Map // 收尾请求没送到主对话的失败标记（taskID → taskEndFailure，带时限）
	notificationStreamLocks       [notificationStreamLockStripes]sync.Mutex
	terminalFinalizationOutbox    terminalFinalizationOutbox
	terminalFinalizationKick      chan struct{}
	terminalFinalizationWorkerID  string
	terminalFinalizationHandoffMu sync.Mutex
	terminalFinalizationHandoffs  map[string]terminalFinalizationIntent
	phaseStarts                   sync.Map
	pendingStartKills             sync.Map // session ID -> closed startup run ID
	deviceShellStarts             *targetReplyRouter[wire.SessionError]
	// Bounded striped locks serialize compound session lifecycle transitions
	// (Done→finalization, old-finalization→Start/Delete/Reopen) without an unbounded
	// per-session mutex map.  Finalization stripes separately serialize ambiguous
	// TakeForget→Put handoffs for one lifecycle key.
	machineLifecycleLocks     [128]sync.Mutex
	sessionLifecycleLocks     [128]sync.Mutex
	terminalFinalizationLocks [128]sync.Mutex
	// terminalInboxReady 只在 SessionStore 从同一 MySQL 成功 Hydrate 后置 true；否则即使
	// inbox 表可写也不宣告 ACK，避免接管一个本进程无法应用的历史会话终态。
	terminalInboxReady bool
	approvals          *ApprovalStore
	reviews            *ReviewStore
	authn              Authn
	webAuthn           ext.Identity // web 端 account JWT 校验（替换 X-Kite-User 假鉴权）

	audit AuditSink

	blobs   *BlobStore
	db      readinessProbe // 就绪探针（readyz Ping；nil=内存态无 DB 依赖）。
	metrics *metrics       // 最小可观测性指标集（/metrics 暴露）。
	// startOutcomes 是起会话请求的结果闩：同一 requestId 只认第一个真相，内存、十分钟过期。
	startOutcomes startOutcomeLatch
	traffic       *TrafficMeter   // 三级流量计量（会员计价底座）：per-session 上下行字节，roll-up 机器 / 账号
	trafficRepo   TrafficRepo     // 流量月度持久层 traffic_monthly（明细账；nil → 不落库，仅内存计量）
	trafficLedger TrafficLedger   // 计费流水账 traffic_daily（PTY+OSS 双写记账 + 周期区间聚合；nil → 内存兜底）
	viewers       *viewerNotifier // 会话观众态下发：无人看则通知 daemon 停 term.output 上推

	reportTasks  map[string]reportTask
	flushAudit   func(context.Context) bool
	dispatchOps  func(context.Context, opsEvent) error
	pushNotifier ext.PushDispatcher // 已装插件负责锁屏派送、就绪探测和可靠意图。

	// git.exec 发起审计锚：reqId → 发起主体/op/workspace 快照。daemon 回响应帧
	// 不带 actor，靠此 map 找回发起主体补记结果审计（ok / refused / error）。有界防泄漏（仅 owner 可达
	// dispatch，量本就小；rememberGitExec 超阈清陈旧 + 硬顶兜底逐出）。gitExecMu 独立护此 map。
	gitExecMu      sync.Mutex
	gitExecPending map[string]gitExecAudit

	// issuedTurnGenerations 记 relay 为各会话签发的 generation（值=true 表示已消费）。边界先经
	// daemon 同一控制队列下发，daemon 在真实完成信号处原样回带；不能用“第 N 个 done 配第 N 个 Enter”
	// 的 FIFO（空 Enter/菜单不会产 done，relay 重启也会丢队列）。独立锁护并发 web 输入/daemon 上行。
	turnGenerationMu      sync.Mutex
	issuedTurnGenerations map[string]map[string]bool
	turnGenerationOrder   map[string][]string

	// 会话归档：archiveStore = OSS/local/Noop 对象后端；archiveRepo = 索引持久层（总非 nil，
	// 内存兜底，dev 也能列/读/删）。SessionArchiveEnable 关时收档端点直接 403。
	outputStorage      ext.ContainerOutputRepo
	storage            *trashStore
	archiveStore       archiveStore
	convStore          convStore
	convV1             convV1Converter
	convIngestQueue    convIngestQueue
	convArchiveIndexes convArchiveIndexCache
	fileXferObjects    fileXferObjectRepo
	fileXferSweep      fileXferSweepCursor
	archiveRepo        ArchiveRepo

	// 限流器：enroll/onboard 按 actor + IP、blob 按 actor + 字节配额。
	// nil = 该道不限流（env 参数 <=0 / 单测默认 Config）。
	enrollActorLimiter        *ratelimit.Keyed
	enrollIPLimiter           *ratelimit.Keyed
	blobActorLimiter          *ratelimit.Keyed
	blobByteWindow            *blobByteWindow
	convBlobByteWindow        *blobByteWindow
	presignedFileLimiter      *ratelimit.Keyed
	machineTokenSweepInterval time.Duration
	modelFiling               *platformModelFiling
	mediaQuotesConfigured     bool

	// rollout —— fleet 自更新 halt-on-error 状态机：聚合多机同版本失败 → halt。
	rollout *rolloutTracker
	// fleetCoalescer 合并短时间内的多次机群快照广播（见 fleet_coalesce.go）；nil = 每次立即广播（单测直接构造的 App）。
	fleetCoalescer *fleetCoalescer
	fleetSendMu    sync.Mutex // serializes fleet frame decisions and enqueue across broadcasts and connections opening
	// dualDetect —— 疑似双实例探测：同机活连接短窗高频被替换 → 审计告警 + 机群徽标。
	dualDetect *dualTracker
	// upgradeBackoff 对同一台机器和同一目标版本的升级下发做限频。
	upgradeBackoff *dispatchBackoff
	// upgradeScheduler 把候选 hello、起会话在途数与升级 drain 按机器收口：最后一个
	// 会话结束即自动升级，且 drain→下发→目标版本重连期间不允许新会话抢入。
	upgradeScheduler *daemonUpgradeScheduler

	// shares —— 机器分享授权层：grant 内存索引 + 写穿持久层。总非 nil（nil repo → 内存兜底）。
	// 与 machine_tokens.Owner 解耦（分享是独立授权层，绝不改 token owner）。
	shares *shareStore
	// accountHTTP —— 调 account /v1/me 解 phone（承接分享）的 HTTP 客户端。
	accountHTTP *http.Client
	// accountInternal 带服务断言调 account 内部监听（积分购买）；firstParty 向 account 申请一方委托票。
	// 都在 KITE_RELAY_ACCOUNT_INTERNAL_URL 与服务私钥齐备时才有，nil = 未配置。
	accountInternal ext.AccountInternal
	firstParty      ext.FirstPartyTickets
	// shareActorLimiter —— 发起分享 / 重发邀请 per-actor 限流。nil = 不限流。
	shareActorLimiter *ratelimit.Keyed

	// archiveReadLimiter / archiveSearchLimiter —— 归档工具面按 owner 限频：
	// 读归档要拉对象、烧的是用户自己的额度，不能被一次跑飞的循环把整库拉空。
	// 搜比读贵一个量级（一次要拉多条对象），单独一档更紧的。
	archiveReadLimiter   *ratelimit.Keyed
	archiveSearchLimiter *ratelimit.Keyed

	// notify —— 站内信 / 通知中心服务：个人 Emit fan-out + 公告 Broadcast。总非 nil
	// （NewAppWithDeps 装配；deps.Notify 为 nil 退内存兜底仓 → 本地 / 测试也能通，重启丢）。App 自身实现
	// notify.Pusher（WS 加速推送），故 notify 持 App 作 pusher。
	notify *notify.Service
	// notifyStore —— 通知持久层（与 notify.Service 内的 store 同一实例）：API handler 直接读 / 标已读 /
	// 列公告（owner 守门在 handler）。总非 nil（nil → 内存兜底）。
	offlineRecoveryMu        sync.Mutex
	offlineRecoveries        map[string]offlineRecoveryTask
	offlineRecoveryWake      chan struct{}
	notifyStore              notify.Store
	notifyCenter             ext.HostedNotificationCenter
	notifyForwardJobs        func() []schedule.Job
	notifyMaintenanceJobs    func() []schedule.Job
	notifyForward            ext.NotificationQueue
	notifyAnnouncementWake   chan struct{}
	notifySubscribeRefreshMu sync.Mutex
	notifySubscribeRefreshed map[string]time.Time

	// onboarding —— 首登激活引导状态持久层（onboarding_state 表，per-account）：
	// GET/PUT /v1/onboarding 读写它。总非 nil（nil → 内存兜底，dev / 测试也能跨设备一致地存进度，重启丢）。
	onboarding OnboardingRepo
	// agentSayHi —— owner 每日 schedule + machine×agent 开关 + 调度幂等账本。
	// 独立于 machine_tokens.scope，避免 token 轮换 / 重新入册丢用户自动化配置。总非 nil（nil → 内存兜底）。
	agentSayHi AgentSayHiRepo
	// methodologies resolves immutable ManagementMethodologyPack versions by exact content hash.
	// The built-in provider is always present unless a test injects an isolated provider.
	methodologies ManagementMethodologyProvider
	// actionRuntime —— 行动中心持久任务图与资源租约。所有 owner / project /
	// WorkOrder / claim 关系都在同一 repo 内校验；nil deps 时仅退内存实现供本地和单测。
	actionRuntime ActionRuntimeRepo

	// codeProjects —— 事实层记忆：用户的代码项目 × 机器 × 目录。
	// 🔴 与 actionRuntime 里的 project 不是一回事（那是一场行动），别在 join 时想岔。
	// 它记的是刚发生过的操作本身，因此不可关闭；nil 只表示依赖未装配，此处总非 nil。
	codeProjects codeProjectRepo
	// memories —— 上下文层记忆：称呼、搭配、习惯、画像。要过一次提炼、
	// 可能错，因此可关闭且默认关。**只当默认值，不当判据**——调度链路一行都不许读它。
	memories memoryRepo
	// actionImages —— 行动贴图：用户在新建行动时粘的截图。
	// 它跟着行动走，也跟着行动一起被删。
	actionImages actionImageRepo
	// internalDirLists —— relay 自己发起的 git 仓扫描的等待路由。
	// web 发起的那条照旧广播回 web，两条按 reqID 分流。
	internalDirLists *internalDirListRouter
	accountOps       ext.OperationHooks

	// fileReqs —— 文件请求来源路由：记 reqId→发起 web 连接 + 发起 Root，
	// 使文件**内容**响应（FileRead/Get/Put/Op/Write）只定向回发起连接（+ effectiveScope 复核），杜绝收窄
	// grantee 被动收到 owner 浏览的 scope 外文件内容。总非 nil。
	fileReqs     *fileReqRouter
	smallUploads sync.Map // nonce -> smallAttachmentSlot; bytes never retained here
	// agentQuotaReqs —— 额度读取的一次性响应关联：仅真实下发 daemon 的 reqId 可回投，且严格绑定
	// owner/machine/session/agent/vendor。TTL + 断连清理 + 硬上界保证内存有界。总非 nil。
	agentQuotaReqs *agentQuotaReqRouter
	// notifyAcks —— 网页对 notification.new 的回执账本：agent 的申请要等到「网页说收到了」
	// 才敢回「已经到人眼前」。
	notifyAcks *notifyAckBook
	// actionWorkspaceReqs correlates daemon-authoritative canonical workspace resolution.
	// It is bounded and one-shot; action claims are never minted from a relay-normalized path.
	actionWorkspaceReqs *actionWorkspaceReqRouter
	// actionWorkdirs —— 受控工作流行动的工作目录操作等待路由。
	actionWorkdirs *actionWorkdirRouter
	// workflows —— 受控工作流行动的持久层与引擎。
	workflows workflowRepo

	// agentRunOptionReqs 关联「问某台机器上的某一家 CLI 要可选模型清单」那次同步往返
	//
	agentRunOptionReqs *agentRunOptionsRouter
	agentReadiness     *readinessCoordinator
	actionStarts       *actionStartRouter
	actionQuotaReqs    *actionQuotaReqRouter
	headlessLeadReqs   *headlessLeadRouter

	// sessionStartRate 是账号级起会话频率闸（见 session_start_rate.go）。
	sessionStartRate *sessionStartLimiter
	// modelRefreshRate 是智能体经 MCP 重新读可选模型的频率闸（见 agent_model_refresh.go）。
	modelRefreshRate *modelRefreshLimiter
	// reportGuard 记「这张工单的这次尝试因为哪条规矩被退回过几次」。
	// 只影响退回还是纠正，不影响任何持久事实。
	reportGuard *reportGuardRegistry
	// actionHarnessRunning 保证一场行动同时只跑一个推进：领队调用是真金白银，
	// 两个协程同时推同一场行动会各问一次。
	//
	// 值是 `chan struct{}`：门放开时它被关闭，于是「等这一轮退出再叫新一轮」不必轮询
	// （见 runActionSingleFlight / kickActionHarnessAfterCurrentRound）。只由
	// runActionSingleFlight 写入。
	actionHarnessRunning sync.Map
	// backgroundCtx 是「不挂在任何一次请求上」的后台推进的根 ctx。
	//
	// 🔴 受理即返回之后领队的安排还要继续跑，所以它不能挂 HTTP 请求的 ctx（请求已经结束）；
	// 但也不该是一个谁都取消不了的 context.Background()——那样进程收到 SIGTERM 时，
	// 停止信号传导不到这些 goroutine 上。由 main 在起任何后台 worker 之前写入一次，此后只读。
	// 单元测试不写它，读到 nil 时回落 Background（测试进程没有信号语义要传导）。
	backgroundCtx context.Context
	// actionInboxWaits holds bounded, session-scoped long polls. Durable inbox rows remain truth;
	// this registry only provides low-latency wakeups without model polling.
	actionInboxWaits *actionInboxWaitRegistry
	// actionQueueDispatching keeps at most one bounded automatic queue pass per owner. Queue
	// dispatch runs outside the lease-renewal loop so slow quota probes cannot starve live claims.
	actionQueueDispatching sync.Map
	// actionOrphanSwept 记着哪些账号已经扫过遗留工单了（键是 owner）。
	//
	// 遗留是历史存量，扫一遍就够；产生它的那条路已经堵上（整场取消改成按终态判定）。
	// 每轮都扫要遍历该账号全部行动与工单，那是白花的开销。
	actionOrphanSwept sync.Map
	// dispatchFailureNotes 记着「这一步为什么派不出去」（键是 projectID\x00nodeID）。
	//
	// 🔴 它是**给下一轮领队看的**，不是日志。领队分不清「执行失败」与「压根没派出去」时，
	// 只会继续瞎改派——2026-09-02 实际运行验证（ap_036f1af2）连着改派三轮，每一轮都不知道
	// 上一次为什么没成。放在内存里够用：它只需要活到下一轮评估，relay 重启后那一步
	// 本来就会被重新派一次。
	dispatchFailureNotes sync.Map
	// nodeWorkspaceUnreachable 记着「这一步在**这台机器**上的目录，真派过、真不可达」
	// （键是 projectID\x00nodeID\x00machineID）。
	//
	// 🔴 只有目标机自己知道那条路径在不在，所以这件事只能靠真派一次才问得出来。
	// 问出来之后必须记住：2026-09-03 生产实撞，mac 上不存在 Linux 那条路径，
	// relay 每 20 秒建一张工单、被 daemon 回一次「工作区不可访问」、作废、退回待办，
	// 循环 24 次——每一轮都在重新发现同一件已经知道的事，而同场另一个能派的节点被它饿死。
	nodeWorkspaceUnreachable sync.Map
	// ── 持久生命周期──
	// 三个持久层同源：有 MySQL 用 MySQL，否则内存兜底（dev / 单测）。总非 nil。
	lifecycle       LifecycleActionRepo
	artifacts       ArtifactRepo
	ssotSync        writebackRepository
	writebackWorker func(context.Context) int

	// ── 三级等保核心──
	// box —— 敏感数据加密 SecretBox（E4）：token / 手机号 / TOTP secret 加密落库。nil = dev 未配密钥（明文兜底）。
	box            *SecretBox
	sshServersOn   bool
	sshDB          *sql.DB
	sshResolveIP   func(context.Context, string, string) ([]netip.Addr, error)
	sshDialContext func(context.Context, string, string) (net.Conn, error)
	hostedTerms    hostedTerminalState
	mcp            *mcpRuntime
	// opPassword —— 操作密码（二级密码）高危二次确认门（Path P·纯产品安全）：argon2id
	// 6 位口令 + 短时效放行 grant，挂删机器 / 发起分享。总非 nil。
	opPassword *OpPassword
	// stepUp —— account step-up 票据校验器（FaceID 代二级密码消费面）：与操作密码在门处
	// 等价（携有效票 = 视同新鲜二次确认，Grant 放行窗口）。未配 account JWKS（dev 逃生）→ nil（票据通道关闭）。
	stepUp ext.StepUpVerifier
	// authLockout —— 失败 N 次锁定（E6，账号 + IP 维度）。nil = 不启用（阈值 <=0）。
	authLockout *failureLockout

	// ── 跨机委派（「打破孤岛」）──
	// crossAuthz —— 四粒度授权判定 store（②命令规则 / ③点对点委派 / ④全机群解锁 / ①单事件待授权）。总非 nil
	// （内存实现兜底）。** 的地基**：换 MySQL 持久化 backend + 叠 op_password 门 + HTTP API + web 红点即接上。
	crossAuthz CrossMachineAuthz
	// remoteReqs —— 跨机请求 reqId→发起 daemon 连接的定向回投路由（仿 fileReqs，TTL+dropConn+硬上界回收）。总非 nil。
	remoteReqs *remoteReqRouter
	// remoteReqTimeout —— relay 侧看门狗：目标机在线却迟迟不回 remote.*.response → 超时回诚实 error（不 hang）。
	// 默认 defaultRemoteReqTimeout；单测短设以验超时诚实降级。
	remoteReqTimeout time.Duration
	// parkedRemote —— 跨机 exec/agent 撞授权门后的「park-等审批」挂起表。总非 nil。
	parkedRemote *remoteParkRouter
	// remoteParkWindow —— park 等审批窗口：批准→重跑闸放行 / 拒绝→终态 / 超时→回可重试。默认 defaultRemoteParkWindow；
	// 单测短设以验超时/唤醒。须 < daemon remoteApprovalBudget 以保 daemon 收到终态回执。
	remoteParkWindow time.Duration
	// parkAfterDecideHook / parkRecheckHook 只给确定性竞态测试用（[汇流 DC-5b · V2-2]）：分别在 Decide 回 pending 之后、
	// park 登记之前，以及 park 登记之后、复核之前调用。生产不设。
	parkAfterDecideHook func(reqID string)
	parkRecheckHook     func(reqID string)
	// accessLocks —— access 卡按 owner + 卡号的分段锁（[汇流 DC-5b · V2-3]）：同一张卡的建通知 / 推帧与终态投递串行。
	accessLocks [accessLockStripes]sync.Mutex
	adminRuns   adminRunStore

	// ── 委派任务一等对象──
	// delegations —— 委派任务存储（nil deps → 内存兜底）。总非 nil；记录旁路 + 只读 API 用。
	delegations delegatedTaskStore

	// resumeInflight —— session.resume 在途标记（见 resume_inflight.go）：reopenSession
	// 下发时 begin（重复请求幂等去重）；session.started/session.error 回流即 clear；重连对账分支③凭 active
	// 把「Ended 但 daemon 报活」的刚复活会话走 Reopen 补投而非误杀 kill。总非 nil（NewAppWithDeps 装配）。
	resumeInflight          *resumeInflightTracker
	resumeRuns              resumeRunTracker
	permissionSwitchMu      sync.Mutex
	permissionSwitching     map[string]*permissionSwitch
	permissionSwitchTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)

	// ── 通知外发（群机器人 webhook）──
	// outboundStore —— per-owner 外发渠道配置存储（nil deps → 内存兜底）。总非 nil。
	outboundStore outboundStore
	// outbound —— 外发派发器（待授权等事件出站扇出到群机器人 webhook）。总非 nil；无配置渠道时 no-op。
	outbound *outboundDispatcher
	// authzOnceTTL —— 授权中心「允许这次」一次性 grant 存活窗口：批准一个待授权事件后
	// 装的单次消费 grant 的 TTL（agent 重试即消费）。默认 defaultAuthzOnceTTL；env 可调。
	authzOnceTTL time.Duration

	// ── 接管其他机──
	// attaches —— 「接入其他机」接管会话 registry（授权窗 + 镜像会话绑定 + 接手态 + agent 主动请求接入待审批）。
	// 总非 nil（内存实现）。安全复用既有件：授权 = crossAuthz（③ Delegation）、owner 强校验 = ownsMachine、
	// 操作密码门 = requireOpPassword、input 门控查 mirrorInputOwner。
	attaches *attachRegistry
	// enrolls —— 接入新电脑的凭证与申请登记处（C13，设计）。只在 relay 内存里；重启后凭证与卡全部失效。
	enrolls *machineEnrollRegistry

	// inputDenyThr —— 到期锁输入被拒时 session.error 回投的按会话节流器（内存，总非 nil）。
	// 防逐按键（尤其二进制主路）洪泛 web；web 收首条即弹续费引导 + 遮罩挡后续输入。
	inputDenyThr *inputDenyThrottle

	profileRegistry          *releaseProfileRegistry
	accountReadableRepos     func(context.Context, string) (map[string]bool, error)
	resumePRReader           resumePRReader
	readRepositoryRuns       func(context.Context, string, time.Time, time.Time) (*int64, *int64)
	startLifecycleExtensions []func(context.Context, *lifecycleWorker)
	controlJobExtensions     []func(schedule.Budget) schedule.Job
	onMachineJobStatus       func(string, wire.JobStatus)

	projectDocuments        projectDocuments
	acceptancePlans         acceptancePlanCache
	secretDeliveryAvailable bool
	onSecretFrame           func(string, wire.Frame)
	agentKeys               *agentKeyService

	// mounts 是插件经可选接口登记的 daemon 上行帧与路由（host_mounts.go），装配时建好、之后只读。
	mounts pluginMounts

	// decisionEmitHook 只给测试用：在「提问已写进收件箱、『在等你拍板』通知还没发」的缝隙里插一脚，
	// 把作废卡在这条缝里复现（生产恒为 nil）。stage 见 emitDecisionAttention。
	decisionEmitHook func(stage string, event DecisionInboxEvent)

	// pluginLoops 是插件经 Loops() 登记的后台循环，组装插件时并入，startLoops 与核心循环表一起按相位起。
	pluginLoops []loopRegistration
	// bundledPlugins 是编进二进制的全部插件实例（装上的那几个就是 plugins 里的同一实例），转接期按它找插件实例。
	bundleOnce     sync.Once
	bundledPlugins []ext.RelayPlugin
	// pluginHooks 收插件经 Host 能力登记的调度组与参与点（host_capabilities.go）。
	pluginHooks hostPluginHooks
}

func stableLockStripe(key string) uint8 { return ext.StableLockStripe(key) }

func (a *App) lockSessionLifecycle(sessionID string) func() {
	lock := &a.sessionLifecycleLocks[stableLockStripe(sessionID)]
	lock.Lock()
	return lock.Unlock
}

func (a *App) lockMachineLifecycle(machineID string) func() {
	lock := &a.machineLifecycleLocks[stableLockStripe(machineID)]
	lock.Lock()
	return lock.Unlock
}

func lockStripedSet(locks *[128]sync.Mutex, keys []string) func() {
	var wanted [128]bool
	for _, key := range keys {
		wanted[stableLockStripe(key)] = true
	}
	var held []int
	for i := range wanted {
		if wanted[i] {
			locks[i].Lock()
			held = append(held, i)
		}
	}
	return func() {
		for i := len(held) - 1; i >= 0; i-- {
			locks[held[i]].Unlock()
		}
	}
}

func (a *App) lockMachineLifecycles(machineIDs []string) func() {
	return lockStripedSet(&a.machineLifecycleLocks, machineIDs)
}

func (a *App) lockSessionLifecycles(sessionIDs []string) func() {
	return lockStripedSet(&a.sessionLifecycleLocks, sessionIDs)
}

func (a *App) lockTerminalFinalization(key string) func() {
	lock := &a.terminalFinalizationLocks[stableLockStripe(key)]
	lock.Lock()
	return lock.Unlock
}

// AppDeps 聚合 relay 可注入的持久层依赖（接真 RDS 时由 main 装配；任一为 nil 退内存实现）。
// 「relay 重启不丢」只有传入真持久层（MySQL）时才成立（plan 红线 G1 /）。
type AppDeps struct {
	ObjectStore       ext.ObjectStore
	ContainerProvider containerprovider.Provider
	AgentKeys         agentKeyRepo
	AgentKeyKeytail   ext.AgentKeyVault
	ReleaseProfiles   ext.ReleaseProfiles

	AccountInternal ext.AccountInternal   // 带服务断言调 account 内部监听；nil = 未配置
	FirstParty      ext.FirstPartyTickets // 一方委托票客户端；nil = 未配置
	SessionCommands *sessionCommandJournal
	FileXferObjects fileXferObjectRepo
	// ActionImages 行动贴图落库（nil → 内存，重启丢图但链路通）。
	ActionImages actionImageRepo
	// LaneGit 是协理路的 GitHub 观测持久层（nil → 内存，重启丢观测但链路通；迁移 0250）。
	LaneGit laneGitStore
	Repo    SessionRepo // 会话历史持久层（nil → 内存，重启丢）
	// SessionRuns is the content-free operations projection. It never shares the
	// session history schema, preventing prompts or terminal content from entering ops queries.
	SessionRuns SessionRunRepo
	// TerminalInbox 只有 MySQL 实现可宣告 daemon.event-ack；nil/内存实现保持 legacy。
	TerminalInbox TerminalEventInbox
	// TerminalPushOutbox decouples reliable lifecycle apply from the external push gateway.
	// Production injects MySQL; nil falls back to process memory for local tests only.
	TerminalPushOutbox terminalPushOutbox
	// TerminalFinalizationOutbox durably settles session-end ops/traffic effects.
	TerminalFinalizationOutbox terminalFinalizationOutbox
	Audit                      AuditSink    // 审计持久层（nil → 内存）
	Authn                      Authn        // per-machine token / owner / scope 持久层（nil → memAuthn，重启丢 owner）
	MachineRepo                MachineRepo  // 机群注册表持久层（nil → 纯内存，重启不回填机器）
	Purposes                   PurposeRepo  // 设备用途标签持久层（nil → 内存，重启即丢）
	Approval                   ApprovalRepo // 审批 Inbox 持久层（nil → 内存，重启丢待决→会话悬挂）
	Traffic                    TrafficRepo  // 会话月度流量持久层 traffic_monthly（nil → 内存计量仅 Snapshot 可查、不落库出账）
	// TrafficLedger 按天按 owner 的计费流水账持久层（traffic_daily 表；nil → 内存兜底，重启丢但链路通）。
	TrafficLedger TrafficLedger
	Archive       ArchiveRepo    // 会话归档索引持久层（nil → 内存兜底，重启丢索引但链路通）。
	DB            readinessProbe // 就绪探针（readyz Ping；nil → 内存态无 DB 依赖）。
	// Shares 机器分享持久层（machine_shares + machine_share_invites 表；nil → 内存兜底，重启丢但链路通）。
	Shares ShareRepo
	// Notify 通知 / 公告持久层（notifications/announcements/announcement_reads 表；nil → 内存兜底，重启丢但链路通）。
	Notify notify.Store
	// NotificationStream 通知推送流的持久事件日志（nil → 内存兜底，重启丢但链路通）。
	NotificationStream NotificationStreamLog
	// Onboarding 首登激活引导状态持久层（onboarding_state 表；nil → 内存兜底，重启丢但链路通）。
	Onboarding OnboardingRepo
	// DebugPrefs 是调试页工具条的个人偏好；nil → 内存兜底（链路通，重启丢）。
	DebugPrefs DebugPrefsRepo
	// AgentSayHi 定时问候配置与运行槽（；nil → 内存兜底，重启丢但链路通）。
	AgentSayHi AgentSayHiRepo
	// Methodologies resolves immutable management packs. nil installs the built-in development pack.
	Methodologies ManagementMethodologyProvider
	// ActionRuntime 行动项目、WorkOrder 与资源 claim（M2；nil → 内存兜底，重启丢）。
	ActionRuntime ActionRuntimeRepo
	// Workflows 受控工作流行动与行动模板（nil → 内存兜底，重启丢）。
	Workflows workflowRepo

	// CodeProjects 代码项目与它在各机器上的目录（nil → 内存兜底，重启丢但链路通）。
	CodeProjects codeProjectRepo
	// Memories 上下文记忆与记忆设置（nil → 内存兜底）。
	Memories memoryRepo
	// SecretBox 敏感数据加密器（nil → dev 明文兜底）。main.go 据 cfg 密钥构建后注入，
	// 与 deps.Authn(mysqlAuthn)/deps.Shares(mysqlShareRepo) 共享同一 box（main.go 在构造后注入它们）。
	SecretBox *SecretBox
	// CrossAuthz 跨机四粒度授权 store（command_rule/delegation 表 ②③ 落库；④/①/一次性 grant
	// 内存）；nil → newMemCrossMachineAuthz 内存兜底（重启丢 ②③，dev / 测试也能判定 + 撞门）。
	CrossAuthz CrossMachineAuthz
	// OutboundChannels 通知外发渠道配置持久层（notify_outbound_channel 表；nil → 内存兜底，重启丢但链路通）。
	OutboundChannels outboundStore
	// Delegations 委派任务持久层（delegated_task 表；nil → 内存兜底，重启丢但链路通）。
	Delegations delegatedTaskStore
	// AgentDecisions / AgentEvents —— 持久待决项与可等待事件日志（F13 / F15；nil → 内存兜底）。
	AgentDecisions AgentDecisionStore
	// AgentViews —— 智能体「请你看一眼」的待看记录（独立表 agent_view_requests，KITE-SHOW-INBOX 第二步；nil → 内存兜底）。
	AgentViews  AgentViewStore
	AgentEvents AgentEventLog
	// AgentTasks —— 陪同行动（nil → 内存兜底）。
	AgentTasks AgentTaskStore
	// ActionDossier —— 代号行动的档案（文件、引用、分路、待办、运行记录；牵线 J1；nil → 内存兜底）。
	ActionDossier ActionDossierStore

	// Plugins —— 要装的插件（按安装顺序）；nil → 按配置的版本选（relayPluginsFor）。
	Plugins []ext.RelayPlugin
}

// NewApp 装配 relay 各部件（持久层走内存 fallback：DSN 空 / 本地 / 单测）。
func NewApp(cfg *Config, log *zap.Logger) *App {
	return NewAppWithDeps(cfg, log, AppDeps{})
}

// NewAppWithDeps 依赖反转入口：注入会话 / 审计 / token / 机群持久层（接真 RDS 时由 main 装配）。
// Authn 为 nil 即退回内存 memAuthn——owner 只活在进程内存、relay 重启即丢，使可见性兜底把
// 「无主」机器恒判公开 → 跨租读泄露。真持久化需传 mysqlAuthn。
func NewAppWithDeps(cfg *Config, log *zap.Logger, deps AppDeps) *App {
	if deps.Plugins == nil {
		deps.Plugins = relayPluginsFor(cfg.Edition)
	}
	if log != nil {
		for _, p := range deps.Plugins {
			if warner, ok := p.(ext.TierConfigWarner); ok {
				warner.WarnTierConfig(log, warnNonNumericLimit)
			}
		}
		warnConcurrencyConfig(cfg, log)
		warnRetiredActionUsageConfig(log)
	}
	return newAppWithBundle(cfg, log, deps, deps.Plugins)
}

func newAppWithBundle(cfg *Config, log *zap.Logger, deps AppDeps, bundle []ext.RelayPlugin) *App {
	deps.Plugins = slices.Clone(deps.Plugins)
	var accountOps ext.OperationHooks
	for _, plugin := range deps.Plugins {
		if provider, ok := plugin.(ext.OperationHooks); ok {
			accountOps = provider
			break
		}
	}
	caps := relayCaps(deps.Plugins)
	seedScope := MachineScope{}
	audit := deps.Audit
	if audit == nil {
		audit = NewMemAudit(5000)
	}
	// 审计结构化输出 + 高信号 kind 告警钩子：装饰器包既有 sink（落库 / 链 / 取证导出经委托透传，
	// 见 audit_alert.go）。配 KITE_RELAY_AUDIT_ALERT_WEBHOOK 则 httpAlerter 异步 POST，否则 zap.Warn 兜底。
	var output ext.AuditOutput = newAlertingAudit(audit, log, pickAlerter(cfg, log), cfg.AuditAlertKinds, gateAuditLabels(deps.Plugins).DeniedKind)
	//  审计日志上报：启用时再叠一层 forwardingAudit——落库同时转发 platform audit
	// ingest，对 ~50 处 a.audit.Log 调用点零改（Query/VerifyChain/Export 透传 inner）。未启用 → 不叠、零开销。
	for _, plugin := range deps.Plugins {
		if provider, ok := plugin.(ext.OutboundAuditWrapper); ok {
			var db *sql.DB
			if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
				db = pg.db
			}
			output = provider.WrapOutboundAudit(output, cfg.ReporterConfig(), db, log)
		}
	}
	for _, plugin := range deps.Plugins {
		if wrapper, ok := plugin.(ext.AuditWrapper); ok {
			output = wrapper.WrapAudit(output)
		}
	}
	audit = output
	authn := deps.Authn
	if authn == nil {
		// DSN 空 fallback：token / owner 走内存，relay 重启即丢（main.go 配 DSN 时装 mysqlAuthn）。
		authn = NewMemAuthn(cfg.BootstrapToken, cfg.BootstrapMachine, seedScope)
	}
	sessions := NewSessionStore(200, deps.Repo)
	sessions.SetLogger(log) // 撞号 warn / 重启 reconcile info 走真 logger。
	sessionRuns := deps.SessionRuns
	if sessionRuns == nil {
		sessionRuns = newMemSessionRunRepo()
	}
	sessions.SetRunTracker(newSessionRunTracker(sessionRuns, authn, log))
	// 通知持久层：nil → 内存兜底（dev / 无 DSN / 测试也能 Emit / 列 / 标已读，重启丢）。
	notificationLog := deps.NotificationStream
	if notificationLog == nil {
		notificationLog = newMemNotificationStreamLog()
	}
	agentViews := deps.AgentViews
	if agentViews == nil {
		agentViews = newMemAgentViewStore()
	}
	agentDecisions := deps.AgentDecisions
	if agentDecisions == nil {
		agentDecisions = newMemAgentDecisionStore()
	}
	agentEvents := deps.AgentEvents
	if agentEvents == nil {
		agentEvents = newMemAgentEventLog()
	}
	agentTasks := deps.AgentTasks
	if agentTasks == nil {
		agentTasks = newMemAgentTaskStore()
	}
	actionDossier := deps.ActionDossier
	if actionDossier == nil {
		actionDossier = newMemActionDossierStore()
	}
	laneGit := deps.LaneGit
	if laneGit == nil {
		laneGit = newMemLaneGitStore()
	}
	// 内存版档案存储在锁内核对写入前置条件（主持身份 / 行动没结束，复审 R1）时读任务库；MySQL 版直接在任务行锁里读。
	if m, ok := actionDossier.(*memActionDossierStore); ok && m.section == nil {
		m.section = taskSectionOf(agentTasks)
		m.tasks, _ = agentTasks.(*memAgentTaskStore)
	}
	notifyStore := deps.Notify
	if notifyStore == nil {
		notifyStore = notify.NewMemStore()
	}
	// 首登引导持久层：nil → 内存兜底（dev / 无 DSN / 测试也能 GET/PUT，重启丢但链路通）。
	onboarding := deps.Onboarding
	if onboarding == nil {
		onboarding = newMemOnboardingRepo()
	}
	debugPrefs := deps.DebugPrefs
	if debugPrefs == nil {
		debugPrefs = newMemDebugPrefsRepo()
	}
	agentSayHi := deps.AgentSayHi
	if agentSayHi == nil {
		agentSayHi = newMemAgentSayHiRepo()
	}
	methodologies := deps.Methodologies
	if methodologies == nil {
		methodologies = newBuiltinManagementMethodologies()
	}
	for _, plugin := range deps.Plugins {
		if preparer, ok := plugin.(ext.RuntimeDepsPreparer); ok {
			env := coreEnv(cfg)
			env.ASR = cfg.ASRConfig()
			preparer.PrepareRuntimeDeps(env, log)
		}
	}
	// 跨机四粒度授权 store：注入 MySQL backend（②③ 落库）时用之，否则内存兜底（重启丢 ②③）。
	crossAuthz := deps.CrossAuthz
	if crossAuthz == nil {
		crossAuthz = newMemCrossMachineAuthz()
	}
	// 通知外发渠道存储：nil → 内存兜底（dev / 无 DSN / 测试也能配 / 派发，重启丢但链路通）。
	outStore := deps.OutboundChannels
	if outStore == nil {
		outStore = newMemOutboundStore()
	}
	// 委派任务存储：nil → 内存兜底。
	delegations := deps.Delegations
	if delegations == nil {
		delegations = newMemDelegatedTaskStore()
	}
	codeProjects := deps.CodeProjects
	if codeProjects == nil {
		codeProjects = newMemCodeProjectRepo()
	}
	actionImages := deps.ActionImages
	if actionImages == nil {
		actionImages = newMemActionImageRepo()
	}
	memories := deps.Memories
	if memories == nil {
		memories = newMemMemoryRepo()
	}
	actionRuntime := deps.ActionRuntime
	if actionRuntime == nil {
		actionRuntime = newMemActionRuntimeRepo(delegations)
	}
	// 计费流水账（traffic_daily）：nil → 内存兜底（无 DSN / dev / 测试也能记账 + 周期聚合判定，重启丢）。
	trafficLedger := deps.TrafficLedger
	if trafficLedger == nil {
		trafficLedger = newMemTrafficLedger()
	}
	sessionCommands := deps.SessionCommands
	if sessionCommands == nil {
		sessionCommands = &sessionCommandJournal{}
	}
	terminalInbox := deps.TerminalInbox
	if terminalInbox == nil {
		terminalInbox = newMemTerminalEventInbox()
	}
	terminalPushOutbox := deps.TerminalPushOutbox
	if terminalPushOutbox == nil {
		terminalPushOutbox = newMemTerminalPushOutbox()
	}
	terminalFinalizationOutbox := deps.TerminalFinalizationOutbox
	if terminalFinalizationOutbox == nil {
		terminalFinalizationOutbox = newMemTerminalFinalizationOutbox(deps.Traffic, trafficLedger)
	}
	// 参数矩阵缓存与会话仓同源：mysql 部署下由 mysqlSessionRepo 实现（与
	// archiveRescrubStateStore 同一模式，装配处不必再多传一个依赖）。
	var agentOptions agentRunOptionsStore = newMemAgentRunOptionsStore()
	if store, ok := deps.Repo.(agentRunOptionsStore); ok {
		agentOptions = store
	}
	if !caps.PlatformPush && log != nil {
		log.Info("移动锁屏推送未启用；站内通知仍可用")
	}
	app := &App{
		configuredProvider:           deps.ContainerProvider,
		infCLState:                   newInfCLState(deps.DB),
		infCA2State:                  newInfCA2State(),
		bootAt:                       time.Now(),
		restartReceipts:              &memRestartReceipts{},
		restartReceiptSlots:          make(chan struct{}, restartRecoverConcurrency),
		restartAuditSlots:            make(chan struct{}, restartRecoverConcurrency),
		upgradeActionResumeConfirm:   3 * time.Minute,
		upgradeShutdownForceDelay:    wire.UpgradeShutdownCloseLimit + upgradeShutdownForceGrace,
		cfg:                          cfg,
		plugins:                      deps.Plugins,
		accountOps:                   accountOps,
		caps:                         caps,
		log:                          log,
		hub:                          NewHub(),
		registry:                     NewRegistryWithRepo(deps.MachineRepo, log),
		purposes:                     newPurposeService(deps.Purposes),
		sessions:                     sessions,
		convIngress:                  convIngress{lanes: make(map[string]*convLane)},
		agentOptions:                 agentOptions,
		sessionRuns:                  sessionRuns,
		sessionCommands:              sessionCommands,
		derivedKeys:                  derivedKeyRegistry{pg: sessionCommands.pg},
		restartPreviewLimiter:        ratelimit.NewKeyed(30, 5),
		restartPreviewAccountLimiter: ratelimit.NewKeyed(90, 15),
		restartAuditLimiter:          ratelimit.NewKeyed(6, 2),
		agentAuth:                    newAgentAuthStore(nil),
		workdays:                     cnworkday.Default(),
		terminalInbox:                terminalInbox,
		terminalInboxKick:            make(chan struct{}, 1),
		terminalInboxIngress:         make(chan struct{}, reliableIngressGlobalSlots),
		reliableIngressQueueSize:     256,
		terminalInboxWorkerID:        uuid.NewString(),
		terminalPushOutbox:           terminalPushOutbox,
		terminalPushKick:             make(chan struct{}, 1),
		terminalPushWorkerID:         uuid.NewString(),
		notificationStreams:          newNotificationStreamHub(),
		notificationLog:              notificationLog,
		views:                        agentViews,
		decisions:                    agentDecisions,
		memberPrefs:                  &memberPrefsStore{},
		dispatchNotify:               &dispatchNotifyStore{},
		dispatchPolicies:             &dispatchPolicyStore{},
		actionGrants:                 &actionGrantStore{},
		uiPrefs:                      &uiPrefsStore{},
		rules:                        newMemRuleRepo(),
		declared:                     &declaredStatuses{},
		waitLeases:                   &waitLeaseStore{},
		memberQueue:                  newMemberNoticeQueue(),
		memberFollowups:              newMemberFollowups(),
		agentEvents:                  agentEvents,
		agentEventWaiters:            newAgentEventHub(),
		agentNotices:                 newAgentNoticeLimiter(),
		tasks:                        agentTasks,
		dossier:                      actionDossier,
		laneGit:                      laneGit,
		terminalFinalizationOutbox:   terminalFinalizationOutbox,
		terminalFinalizationKick:     make(chan struct{}, 1),
		terminalFinalizationWorkerID: uuid.NewString(),
		terminalFinalizationHandoffs: make(map[string]terminalFinalizationIntent),
		approvals:                    NewApprovalStoreWithRepo(200, deps.Approval),
		reviews:                      NewReviewStore(),
		authn:                        authn,
		webAuthn:                     disabledWebAuthn{},
		audit:                        audit,

		blobs:                 NewBlobStore(10 * time.Minute),
		issuedTurnGenerations: make(map[string]map[string]bool),
		turnGenerationOrder:   make(map[string][]string),
		db:                    deps.DB,
		metrics:               Metrics(),
		traffic:               NewTrafficMeter(),
		trafficRepo:           deps.Traffic,
		trafficLedger:         trafficLedger,

		archiveRepo: archiveRepoOrMem(deps.Archive),
		// 限流器：参数 env 可调、<=0 关闭该道（ratelimit.NewKeyed 返回 nil）。
		enrollActorLimiter:   ratelimit.NewKeyed(cfg.EnrollRatePerMin, cfg.EnrollBurst),
		enrollIPLimiter:      ratelimit.NewKeyed(cfg.EnrollRatePerMin, cfg.EnrollBurst),
		blobActorLimiter:     ratelimit.NewKeyed(cfg.BlobRatePerMin, cfg.BlobBurst),
		blobByteWindow:       newBlobByteWindow(cfg.BlobActorWindowBytes, time.Minute),
		convBlobByteWindow:   newBlobByteWindow(cfg.BlobActorWindowBytes, time.Minute),
		presignedFileLimiter: ratelimit.NewKeyed(cfg.PresignedFileRatePerMin, cfg.PresignedFileBurst),
		rollout:              newRolloutTracker(cfg.DaemonUpgradeHaltThreshold, log),
		dualDetect:           newDualTracker(),
		upgradeBackoff:       newDispatchBackoff(),
		upgradeScheduler:     newDaemonUpgradeScheduler(),
		shares:               newShareStore(deps.Shares),
		accountHTTP:          &http.Client{Timeout: 6 * time.Second},
		accountInternal:      deps.AccountInternal,
		firstParty:           deps.FirstParty,
		shareActorLimiter:    ratelimit.NewKeyed(cfg.ShareRatePerMin, cfg.ShareBurst),
		offlineRecoveryWake:  make(chan struct{}, 1),
		notifyStore:          notifyStore,
		onboarding:           onboarding,
		debugPrefsRepo:       debugPrefs,
		agentSayHi:           agentSayHi,
		methodologies:        methodologies,
		actionRuntime:        actionRuntime,
		codeProjects:         codeProjects,
		memories:             memories,
		actionImages:         actionImages,
		internalDirLists:     newInternalDirListRouter(),
		fileReqs:             newFileReqRouter(),       // 文件请求来源路由
		agentQuotaReqs:       newAgentQuotaReqRouter(), // 额度响应 pending 关联安全门
		notifyAcks:           newNotifyAckBook(),
		actionWorkspaceReqs:  newActionWorkspaceReqRouter(),
		actionWorkdirs:       newActionWorkdirRouter(),
		agentRunOptionReqs:   newAgentRunOptionsRouter(),
		agentReadiness:       newReadinessCoordinator(deps),
		sessionStartRate:     newSessionStartLimiter(sessionStartPerMinute(cfg), nil),
		modelRefreshRate:     newModelRefreshLimiter(nil),
		actionStarts:         newActionStartRouter(),
		actionQuotaReqs:      newActionQuotaReqRouter(),
		headlessLeadReqs:     newHeadlessLeadRouter(),
		reportGuard:          newReportGuardRegistry(),
		actionInboxWaits:     newActionInboxWaitRegistry(),
		archiveReadLimiter:   ratelimit.NewKeyed(archiveToolReadPerMin, archiveToolReadBurst),
		archiveSearchLimiter: ratelimit.NewKeyed(archiveToolSearchPerMin, archiveToolSearchBurst),
		crossAuthz:           crossAuthz,                                  // 跨机四粒度授权 store（nil deps → 内存兜底；MySQL backend ②③ 落库）
		attaches:             newAttachRegistry(),                         // 接管其他机接入会话 registry（内存）
		enrolls:              newMachineEnrollRegistry(),                  // 接入新电脑的凭证与申请登记处（内存）
		inputDenyThr:         newInputDenyThrottle(5 * time.Second),       // 到期锁输入 denial 回投按会话节流
		remoteReqs:           newRemoteReqRouter(),                        // 跨机请求 reqId→发起连接回投路由
		remoteReqTimeout:     defaultRemoteReqTimeout,                     // relay 看门狗超时（测试可短设）
		parkedRemote:         newRemoteParkRouter(),                       // 跨机撞门 park-等审批挂起表
		remoteParkWindow:     cfg.RemoteParkWindow,                        // park 等审批窗口（env 可调；0 时 parkRemoteWrite 回落默认；测试可短设）
		authzOnceTTL:         cfg.AuthzOnceTTL,                            // 「允许这次」一次性 grant TTL（env 可调，默认短）
		outboundStore:        outStore,                                    // 通知外发渠道配置存储
		delegations:          delegations,                                 // 委派任务一等对象存储
		resumeInflight:       newResumeInflightTracker(resumeInflightTTL), // resume 在途标记
	}
	app.bundleOnce.Do(func() { app.bindPluginInstances(bundle) })
	if repo, ok := app.notificationLog.(*mysqlNotificationStreamLog); ok {
		repo.fence = app.operationHooks()
	}
	if repo, ok := app.terminalFinalizationOutbox.(*mysqlTerminalFinalizationOutbox); ok {
		repo.fence = app.operationHooks()
	}
	app.uiPrefs.cacheRegistry = app.cache
	app.uiPrefs.initCache()
	declareAppCaches(app)
	app.memberWaitingDone = newMemberWaitingHostCache(app.cache)
	// 调试隧道传输层：发帧要经 hub（逐机取当前连接 + 能力校验），故构造后赋值。
	app.tunnelStreams = newTunnelStreamHub(log, app.hub.SendTunnelToDaemon, app.traffic)
	app.tunnelStreams.sendEgress = app.hub.SendEgressToDaemon
	// 隧道登记与公网边缘。cookie 用审计链那把 HMAC 钥派生——它已是 prod 必填，
	// 不再多引入一个「忘了配就默默不安全」的密钥。
	app.debugPorts = newDebugPortsRouter()
	app.tunnelStore = newTunnelStore(deriveTunnelKey(cfg.AuditHMACKey))
	app.tunnelEdge = newTunnelEdge(cfg.TunnelDomain, cfg.WebAppBaseURL, app.tunnelStore, app.tunnelStreams, log)
	if caps.PortTunnel && cfg.TunnelMode == "port" {
		app.tunnelStore.configurePorts(cfg.TunnelPorts, cfg.TunnelPortsPerMember)
		app.tunnelEdge.portHost, app.tunnelEdge.portScheme = cfg.TunnelHost, cfg.TunnelScheme
		app.tunnelEdge.portProxy = teamTunnelPortProxy(cfg.TrustedProxies)
	}
	app.tunnelEdge.windowTicket = app.reissueDebugTunnelTicket
	// 用户在调试页上自己按关闭：收尾走与控制台删除完全同一个出口——
	// 分成两套迟早有一套少收一样东西。
	app.tunnelEdge.onSelfClose = func(tunnelID string) {
		rec, ok := app.tunnelStore.Get(tunnelID)
		app.closeDebugTunnel(tunnelID, "self")
		if ok {
			app.audit.Log(AuditEntry{
				Kind: AuditDebugTunnelClose, MachineID: rec.MachineID, Actor: rec.Owner,
				Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok",
				Detail: fmt.Sprintf("tunnel=%s reason=self lived=%s", tunnelID, time.Since(rec.CreatedAt).Round(time.Second)),
			})
		}
	}
	// 工具条偏好：注入时按 owner 带下来，改了就按 owner 存回去。
	// 读失败不致命——工具条会用它自己的默认快捷键，比让整页注入失败强。
	app.tunnelEdge.loadPrefs = func(owner string) json.RawMessage {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		prefs, err := app.debugPrefsRepo.Get(ctx, owner)
		if err != nil {
			log.Warn("relay: 读调试工具条偏好失败，用默认值", zap.Error(err))
			return nil
		}
		return prefs
	}
	app.tunnelEdge.savePrefs = func(owner string, raw json.RawMessage) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return app.debugPrefsRepo.Put(ctx, owner, raw)
	}
	// 交回对话：列目标、填草稿。两者都按 owner 过滤——凭据是隧道 cookie，
	// 它只能证明「你是这条隧道的持有者」，别人的会话在这条路上既列不到也填不进。
	app.tunnelEdge.listTargets = func(owner, machineID string) []tunnelTarget {
		out := []tunnelTarget{}
		for _, sess := range app.sessions.List() {
			if !sess.Running || sess.EndedAt != nil {
				continue
			}
			// 只列真 TUI 会话：另外两条承载没有「输入行」这个东西，列出来只会让用户
			// 选中一个填不进去的目标。
			if sess.Transport != "" && sess.Transport != wire.SessionTransportPTY {
				continue
			}
			if !app.sessionAccessibleTo(owner, sess.ID) {
				continue
			}
			out = append(out, tunnelTarget{
				SessionID: sess.ID, MachineID: sess.MachineID,
				MachineLabel: app.machineDisplayName(sess.MachineID),
				Agent:        sess.Agent,
				Title:        app.sessionDisplayTitle(sess), Workspace: sess.Workspace,
				SameMachine: sess.MachineID == machineID,
			})
		}
		// 同一台机器上的对话排前面：用户在看这台机器的调试页，多半就是要交给它。
		for i := 0; i < len(out); i++ {
			for j := i + 1; j < len(out); j++ {
				if !out[i].SameMachine && out[j].SameMachine {
					out[i], out[j] = out[j], out[i]
				}
			}
		}
		return out
	}
	app.tunnelEdge.deliverDraft = func(owner, sessionID, text string, attachments []wire.TermComposeAttachment) (string, error) {
		sess, ok := app.sessions.Get(sessionID)
		if !ok || !app.sessionAccessibleTo(owner, sessionID) {
			return "session.not_found", nil // 不区分「不存在」与「不是你的」
		}
		if !sess.Running || sess.EndedAt != nil {
			return "session.ended", nil
		}
		if !app.hub.DaemonOnline(sess.MachineID) {
			return "machine.offline", nil
		}
		if !app.hub.DaemonSupportsTermCompose(sess.MachineID) {
			return "machine.upgrade_required", nil
		}
		// 带上 canonical workspace jail：daemon 对每一条会碰到工作区的下行命令都要求
		// relay 已协商过 policy，没带就一律拒（`workspaceJailRejectMessage`）——term.compose 此前漏了
		// 这一步，于是每次「交给对话」都只在用户的终端里红一行，草稿与图一个字节也进不去。
		// 与 term.attach 走同一处收口（sessionWorkspacePolicy 顺带校验 scope 允许这个 workspace 与 agent）。
		policy, allowed, scopeErr := app.sessionWorkspacePolicy(owner, sess)
		if scopeErr != nil || !allowed {
			log.Warn("relay: 调试页草稿无法建立 canonical workspace jail，fail-close",
				zap.String("machine", sess.MachineID), zap.String("session", sessionID), zap.Error(scopeErr))
			return "workspace.jail_required", nil
		}
		staged := make([]wire.TermComposeAttachment, 0, len(attachments))
		for _, attachment := range attachments {
			data, err := base64.StdEncoding.DecodeString(attachment.DataB64)
			if err != nil {
				return "deliver.failed", err
			}
			url, err := app.stageAttachmentOSS(context.Background(), owner, attachment.Mime, data)
			if err != nil {
				return "deliver.failed", err
			}
			attachment.GetURL = url
			// Old daemons fail decoding this marker instead of creating an empty attachment.
			attachment.DataB64 = "oss-required!"
			staged = append(staged, attachment)
		}
		attachments = staged
		f, err := wire.NewFrame(wire.TypeTermCompose, wire.TermCompose{
			SessionID: sessionID, Text: text, Attachments: attachments,
			// 先换一行：用户的输入行里可能已经敲了半句话，直接写会黏在后面。
			LeadingNewline:  true,
			WorkspacePolicy: policy,
		})
		if err != nil {
			return "deliver.failed", err
		}
		f.MachineID = sess.MachineID
		if !app.hub.SendToDaemon(sess.MachineID, f) {
			return "machine.offline", nil
		}
		app.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDeliver, MachineID: sess.MachineID, Actor: owner,
			SessionID: sessionID, Result: "ok",
			Detail: fmt.Sprintf("shots=%d text=%d", len(attachments), len(text)),
		})
		return "", nil
	}
	// 名下没有在跑的对话时也能把图交出去：列出能起会话的机器 × agent，就地起一个再填。
	app.tunnelEdge.listStarters = func(owner, machineID string) []debugStartTarget {
		out := []debugStartTarget{}
		for _, m := range app.buildFleetSnapshotFor(owner).Machines {
			if !m.Owned {
				continue // 被分享来的机器不在这条路上起会话
			}
			if !m.Dispatchable {
				continue // 环境机 / 生产机不开新会话：不把一个注定被拒的目标摆给用户
			}
			agents := []string{}
			for _, ag := range m.Agents {
				if ag.Installed {
					agents = append(agents, ag.Name)
				}
			}
			if len(agents) == 0 {
				continue
			}
			out = append(out, debugStartTarget{
				MachineID: m.ID, Label: m.Hostname, Online: m.Online,
				Agents: agents, Workspace: m.Workspace,
			})
		}
		// 这条隧道所在的机器排前面：用户在看它的调试页，多半就是要在它上面起。
		for i := 0; i < len(out); i++ {
			for j := i + 1; j < len(out); j++ {
				if out[i].MachineID != machineID && out[j].MachineID == machineID {
					out[i], out[j] = out[j], out[i]
				}
			}
		}
		return out
	}
	app.tunnelEdge.machineLabel = app.machineDisplayName
	app.tunnelEdge.startSession = app.startDebugSession
	app.tunnelEdge.waitReady = func(sessionID string) bool {
		// 20 秒：起 TUI 要拉起进程、装 MCP，慢机器上确实要几秒；再久就是出了别的问题，
		// 与其一直转圈不如如实回一个「没起来」。
		return app.waitSessionReady(sessionID, 20*time.Second)
	}
	app.tunnelEdge.onDenied = func(tunnelID, reason, sourceIP string) {
		app.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, Result: "denied", SourceIP: sourceIP,
			Target: "tunnel=" + tunnelID, Detail: reason,
		})
	}
	// 外发派发器：与 outboundStore 同实例，拼深链用 cfg.WebAppBaseURL。
	app.outbound = newOutboundDispatcher(outStore, cfg.WebAppBaseURL, log)
	// 会话观众态下发：需 app 自身（读 hub/sessions/authz），故构造后赋值。
	app.viewers = newViewerNotifier(app)
	// 通知服务：App 自身实现 notify.Pusher（WS 加速），故传 app 作 pusher。store 与 app.notifyStore
	// 同一实例（API handler 读的行 Emit 必须当场可见，仿 subs/resolver 共享）。
	for _, plugin := range deps.Plugins {
		if installer, ok := plugin.(ext.OutboundServiceInstaller); ok {
			installer.InstallOutboundServices(app)
		}
	}
	app.notify = notify.New(notifyStore, app, log)
	for _, plugin := range deps.Plugins {
		if p, ok := plugin.(notify.RulesProvider); ok {
			app.noticeRules = p.NotificationRules()
			app.notify.Rules = app.noticeRules
			break
		}
	}
	// 会话归档对象后端：OSS/local/Noop 按配置选；初始化失败（如 OSS 凭据坏）不致命，
	// 回落 Noop（链路通但不持久），让 relay 仍能起、其余功能不受影响。
	store, err := newArchiveStore(cfg, log, installedArchiveOpener(deps.Plugins))
	if err != nil {
		log.Warn("kite-relay: 会话归档后端初始化失败，回落 Noop", zap.Error(err))
		store = &noopArchiveStore{}
	}
	for _, p := range deps.Plugins {
		if wrapper, ok := p.(ext.ArchiveWrapper); ok {
			store = wrapper.WrapArchive(store, log)
		}
	}
	app.archiveStore = store
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		app.convStore = mysqlConvStore{db: pg.db}
		app.storage = &trashStore{db: pg.db, store: store, bucket: orDefault(cfg.StorageBucketAlias, "private")}
		app.storage.onArchivePurged = func(sid string) {
			unlock := app.lockSessionLifecycle(sid)
			defer unlock()
			if _, err := app.sessions.DeleteArchivedIfUnreferenced(context.Background(), sid); err != nil {
				app.log.Warn("relay: 清除最后一条归档后删除对话行失败", zap.String("session", sid), zap.Error(err))
			}
		}
		if r, ok := app.actionRuntime.(*mysqlActionRuntimeRepo); ok {
			r.trash = app.storage
			r.beforeAccountDelete = nil
		}
		if d, ok := app.dossier.(*mysqlActionDossierStore); ok {
			d.beforeAccountDelete = nil
			d.observePut = nil
		}
		for _, plugin := range bundle {
			if installer, ok := plugin.(ext.ArchiveStorageInstaller); ok {
				app.archiveStore = installer.InstallArchiveStorage(app, app.storage.StorageBindings())
				if runtime, ok := app.actionRuntime.(*mysqlActionRuntimeRepo); ok {
					app.storage.observeRuntime(runtime)
				}
				if dossier, ok := app.dossier.(*mysqlActionDossierStore); ok {
					app.storage.observeDossier(dossier)
				}
			}
		}
	}
	reviewRepo := newReviewStore(nil, app.cache)
	reviewRepo.views = app.views
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		reviewRepo.db = pg.db
	}
	app.viewReviews = newReviewService(app, reviewRepo)
	app.fileXferObjects = deps.FileXferObjects
	if app.fileXferObjects == nil {
		app.fileXferObjects = newMemFileXferObjects()
	}

	// ── 三级等保核心装配──
	// box（E4 敏感数据加密）：优先用 main.go 注入的（与 mysqlAuthn/mysqlShareRepo 共享同一把钥）；
	// 否则据 cfg 密钥构建（NewApp / 内存态；密钥空 → nil → dev 明文兜底）。非法密钥静默回 nil（main.go 启动期已 fail-fast）。
	if feature, exists := installedOperation[ext.SSHServersFeature](app.plugins); exists {
		app.sshServersOn = feature.SSHServers()
	}
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		app.sshDB = pg.db
	}
	app.deviceShellStarts = newTargetReplyRouter(512, func(e wire.SessionError) string { return e.RequestID })
	app.box = deps.SecretBox
	if app.box == nil {
		if b, err := NewSecretBox(cfg.EncryptionKey, cfg.SecretHMACKey); err == nil {
			app.box = b
		}
	}
	app.initMCP()
	app.installPromptEpisodes(deps)
	app.installJourney()
	//  原 step-up（E1 TOTP 二次鉴别）已退役——全部门重构为下方操作密码门。
	// 操作密码门：argon2id 哈希直落库（无需 SecretBox），有 MySQL 用之、否则内存兜底（dev）。
	var opPwRepo OpPasswordRepo = newMemOpPasswordRepo()
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		app.restartReceipts = &mysqlRestartReceipts{pg: pg}
		app.memberPrefs.db = pg.db
		app.dispatchNotify.db = pg.db
		app.dispatchPolicies.db = pg.db
		app.actionGrants.db = pg.db
		app.uiPrefs.db = pg.db
		app.appRuns.db = pg.db
		app.rules = newMysqlRuleRepo(pg.db)
		app.handoffRequests.db = pg.db
		app.waitLeases.db = pg.db
		app.upgradeWaiting.db = pg.db
		app.agentAuth = newAgentAuthStore(pg)

		app.installCodes = &codeGate{store: &serverCodeStore{db: pg.db}, fetchLimiter: ratelimit.NewKeyed(10, 10)}
		app.installCodes.limiter.exempt = app.containerEgressIP
		opPwRepo = newMysqlOpPasswordRepo(pg)
	}
	app.opPassword = newOpPassword(opPwRepo, cfg.OpPasswordTTL, cfg.OpPasswordRequired, cfg.IsProd())
	// 失败锁定（E6）：阈值 <=0 → nil（不启用）。
	app.authLockout = newFailureLockout(cfg.AuthLockoutThreshold, cfg.AuthLockoutWindow, cfg.AuthLockoutCooldown)

	// 一次 headless 调用走完（或被停掉）时，把它走过的过程落库。
	//
	// 接在 router 的收尾钩子上，而不是逐个调用点补：离开 pending 有三条路，
	// 逐处补意味着下一条新路径又会漏，而漏掉的那次往往正是最该留的那次。
	// 异步：落库是 IO，不该挡住结果回投——过程留存是给人看的辅助材料，
	// 任何失败都只记日志（同 recordWorkerTurn 的口径）。
	app.headlessLeadReqs.onSettle = func(call HeadlessCall) {
		go app.recordCallTurns(call)
	}

	// 持久生命周期装配。条件判定要查 WorkOrder 的当前状态，故注入 actionRuntime 的查询——
	// 查不到时 conditionSatisfied 会 fail closed，不会把"查不出来"当成"条件成立"。
	app.modelStops = newModelStopStore(nil)
	app.deliveries = newSessionDeliveryStore(nil)
	app.noticeRefs = newNoticeRefStore(nil)
	app.staged = newStagedStore(nil)
	app.stagedTimers.at = map[string]*time.Timer{}
	app.switches = newSwitchManager() // poll-ok: daemon 回的切换结果帧是主信号；里面的定时器只是「迟迟不回」时收口的上限
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		app.modelStops = newModelStopStore(pg.db)
		app.deliveries = newSessionDeliveryStore(pg.db)
		app.noticeRefs = newNoticeRefStore(pg.db)
		app.staged = newStagedStore(pg.db)
	}
	app.installLifecycleRepos(deps)
	app.prepareActionRepositories(deps)
	bundledPlugins := prepareBundledPlugins(app)
	app.installAgentKeys(deps)

	// 受控工作流行动：DSN 空时走内存（重启即丢，与其它持久层同一口径）。
	app.workflows = deps.Workflows
	if app.workflows == nil {
		app.workflows = newMemWorkflowRepo()
	}

	// 删会话的路都经过 SessionStore.Delete：属于陪同行动的会话，删之前先把它写进行动记录。
	app.sessions.SetDeleteHook(app.noteTaskSessionRemoved)
	app.sessions.archiveHook = app.noteTaskSessionArchived
	app.sessions.SetStartAdmission(app.admitSessionStart)
	app.sessions.SetLocaleResolver(app.sessionLocaleResolver)
	app.sessions.afterStart = app.reconcileDSHOrphanTurn
	app.sessions.resetDSHAsks = app.clearDSHAsks
	app.arbiterTurnLifecycle = phaseArbiterTurnLifecycle{a: app}
	app.sessions.phaseOtherWaiting = app.phaseOtherWaiting
	app.approvals.common = app
	if err := app.restoreSessionWaits(); err != nil {
		panic(err)
	}
	app.sessions.lightActions = &sessionActionPolicy{tasks: app.tasks, grants: app.actionGrants, invalidate: func(id string) { app.invalidateTaskCA2(id) }, owner: func(s Session) (string, error) {
		return app.containerSessionActionOwner(s)
	}}
	app.sessions.SetAfterDeleteHook(app.endCompanionAfterSessionRemoval)
	app.sessions.SetRemovedHook(app.notifySessionRemoved)
	app.fleetCoalescer = newFleetCoalescer(fleetBroadcastWindow, app.broadcastFleetNow)
	// [汇流 DC-1 复审 S2] 行动转入终态的唯一收口：还开着的提问作废、通知收掉。
	if hooker, ok := actionRuntime.(actionProjectTerminalHookSetter); ok {
		hooker.setProjectTerminalHook(app.onActionProjectEnteredTerminal)
	}
	// [汇流 DC-5b] 接入请求、跨机单条待授权离开 pending 时推 access 卡终态、结清站内通知。
	app.installAccessDecisionSinks()
	app.robinSyncWake = make(chan struct{}, 1)
	if s, ok := app.dossier.(*mysqlActionDossierStore); ok {
		s.syncWake = app.wakeRobinSync
		s.robinSyncLabel = app.textOverlay.Unit("eco.rt.robin_sync.log", nil)
	}
	app.startRestartReceiptAuditRecovery()
	app.registry.onRemoved = func(machineID string) {
		app.forgetMachinePurposes(machineID)
		_, prior := app.replaceRestrictedDaemon(machineID, nil, false)
		if prior != nil {
			prior.close()
		}
	}
	if daemonReleaseKey != nil {
		versions := []string{cfg.DaemonVersion, cfg.DaemonManualVersion}
		if cfg.DaemonMinVersion != "" {
			versions = append(versions, latestDaemonRelease)
		}
		app.daemonRelease = newDaemonReleaseCheck(daemonReleaseKey, cfg.DaemonReleaseBase, versions, time.Now)
	}
	if err := app.initInfStates(); err != nil {
		panic(err)
	}
	// 首次接机钩子默认什么都不做；装上的会员提供方在 Start 里接上自己的（公网版：送一次试用）。
	app.firstEnrollHook = func(context.Context, string) {}
	app.startRelayPlugins(bundledPlugins)
	if cfg.CloudServersEnabled && app.serverInventory != nil && app.serverInventory.Available() {
		if p, ok := installedOperation[ext.WorkloadScheduler](app.plugins); ok {
			p.StartWorkloadDeadlines()
		}
	}
	app.runRecovery = installedProvider[ext.AppRunRecoveryProvider](app.plugins, nil)
	app.recoverAppRuns()
	// 发布已完成装配的 App，供通用指标与插件指标抓取。
	app.metrics.registerAppCollector(app)
	app.groupObjects = newObjectStorage(deps.ObjectStore, cfg.groupObjects.bucket)
	app.planBackend = &builtinProjectPlans{objects: app.groupObjects}
	pg, _ := deps.DB.(*MySQLStore)
	app.groups = newGroupService(pg, app.plugins)
	app.bots = newBotStore(pg)
	switch events := app.agentEvents.(type) {
	case *memAgentEventLog:
		events.suppress = app.routeAutomationEvent
	case *mysqlAgentEventLog:
		events.suppress = app.routeAutomationEvent
	}
	if pg != nil {
		app.planBackend.(*builtinProjectPlans).db = pg.db
	}
	for _, plugin := range app.plugins {
		if provider, ok := plugin.(ext.ProjectPlansProvider); ok {
			if plans := provider.ProjectPlans(); plans != nil {
				app.planBackend = plans
				break
			}
		}
	}
	return app
}

func installedOperation[T any](plugins []ext.RelayPlugin) (T, bool) {
	for _, p := range plugins {
		if operation, ok := p.(T); ok {
			return operation, true
		}
	}
	var zero T
	return zero, false
}

func (a *App) listenTeamTunnelPorts(ctx context.Context) error {
	if !a.hasTeamPolicy() || a.cfg.TunnelMode != "port" {
		return nil
	}
	return a.tunnelEdge.listenPorts(ctx, a.cfg.TunnelPorts)
}

// archiveRepoOrMem 返回注入的归档索引仓，nil 时挂内存兜底（dev / 无 DSN 也能列/读/删，重启丢）。
func archiveRepoOrMem(r ArchiveRepo) ArchiveRepo {
	if r != nil {
		return r
	}
	return newMemArchiveRepo()
}

// reapplyScopesAfterHydrate 对每台回填的机器按其 token scope 重过滤可见 agents。
// Hydrate 回填的可见 agents 先以完整能力集兜底（registry 无 authn 上下文）；此处补上 scope 过滤，
// 让离线机重启后也只显示「已装 ∩ scope」的 agents，与在线机一致。无 scope（无主 / 无 token）→ 保持完整集。
func (a *App) reapplyScopesAfterHydrate() {
	for _, m := range a.registry.List() {
		scope, ok, scopeErr := lookupMachineScope(a.authn, m.ID)
		if scopeErr != nil {
			// Hydrate initially restores the complete reported capability set. Until the
			// token scope can be confirmed, project no executable capability rather than
			// treating an unavailable DB as an unlimited scope.
			a.registry.ApplyScope(m.ID, MachineScope{Agents: []string{scopeNoneSentinel}})
			a.log.Warn("relay: hydrate 后 scope 暂不可用，机器能力投影已 fail-close",
				zap.String("machine", m.ID), zap.Error(scopeErr))
			continue
		}
		if ok {
			a.registry.ApplyScope(m.ID, scope)
		}
	}
}

// ===================== 视图快照（relay → web）=====================

type fleetSnapshot struct {
	Machines []Machine `json:"machines"`
	Sessions []Session `json:"sessions"`
	Online   int       `json:"online"`
	Running  int       `json:"running"`
	Pending  int       `json:"pending"`
	// EndedTotal 只在「瘦身快照」里出现（推给网页的那一份）：此时 Sessions 只含没结束的会话 + 最近
	// 若干条已结束的，较早已结束的会话改走 GET /v1/sessions 按页取；EndedTotal 是可见范围内已结束会话的
	// 全量准数。指针：0 也要带出去——字段在 = 这是瘦身快照，字段缺 = 全量（服务端内部用、旧版本）。
	EndedTotal *int `json:"endedTotal,omitempty"`
	// EndedNext 是「接着快照里最后一条已结束会话往后取」的游标（GET /v1/sessions?state=ended&after=）；
	// 已结束会话都已带全时缺省。网页第一次滚到底按它取下一页，不必把快照里已有的几条再取一遍。
	EndedNext   string `json:"endedNext,omitempty"`
	AgentsSplit bool   `json:"agentsSplit,omitempty"`
}

type approvalSnapshot struct {
	Pending  []PendingApproval  `json:"pending"`
	Resolved []ResolvedApproval `json:"resolved"`
	Count    int                `json:"count"`
}

// keepAllEnded：快照里保留全部已结束会话（服务端内部读取用，行为同瘦身前）。
const keepAllEnded = -1

// fleetSnapshotRecentEnded 推给网页的快照里随带的「最近已结束会话」条数：刚结束的那几条要实时出现在列表里，
// 更早的由网页滚动时按页取（GET /v1/sessions?state=ended）。
const fleetSnapshotRecentEnded = 20

// trimEndedSessions 保留全部没结束的会话 + 按「更新时间从新到旧、同刻按编号升序」（与 GET /v1/sessions 的
// 分页次序一致）的前 keepEnded 条已结束会话，返回新切片、已结束会话总数、以及接着最后一条往后取的游标
// （已结束的都带全时为空）；不改入参。keepEnded<0 表示全留。
func trimEndedSessions(sessions []Session, keepEnded int) ([]Session, int, string) {
	live := make([]Session, 0, len(sessions))
	ended := make([]Session, 0, len(sessions))
	for _, s := range sessions {
		if s.EndedAt == nil {
			live = append(live, s)
		} else {
			ended = append(ended, s)
		}
	}
	total := len(ended)
	if keepEnded < 0 || total <= keepEnded {
		return append(live, ended...), total, ""
	}
	sort.Slice(ended, func(i, j int) bool { return sessionPageLess(ended[i], ended[j]) })
	next := ""
	if keepEnded > 0 {
		next = encodeCursor(ended[keepEnded-1].UpdatedAt.UnixNano(), ended[keepEnded-1].ID)
	}
	return append(live, ended[:keepEnded]...), total, next
}

// buildFleetSnapshotFromKeeping：运行数 / 阻塞灯等统计一律按全量会话算；keepEnded>=0 时只对保留下来的会话
// 做视图装饰（装饰要查凭据名、行动归属，对几千条已结束会话做是白费）。
func (a *App) buildFleetSnapshotFromKeeping(machines []Machine, sessions []Session, keepEnded int) fleetSnapshot {
	online, running := 0, 0
	visible := map[string]bool{}
	for _, m := range machines {
		visible[m.ID] = true
		if m.Online {
			online++
		}
	}
	pendingByMachine := a.approvals.PendingByMachine()
	runningAgents := map[string]map[string]struct{}{}
	blockedAgents := map[string]map[string]string{}
	for _, session := range sessions {
		if session.Running {
			running++
			if runningAgents[session.MachineID] == nil {
				runningAgents[session.MachineID] = map[string]struct{}{}
			}
			runningAgents[session.MachineID][session.Agent] = struct{}{}
		}
		if session.Blocked && session.EndedAt == nil {
			if blockedAgents[session.MachineID] == nil {
				blockedAgents[session.MachineID] = map[string]string{}
			}
			if old, ok := blockedAgents[session.MachineID][session.Agent]; !ok || old == "" {
				blockedAgents[session.MachineID][session.Agent] = session.BlockedTool
			}
		}
	}
	waitingAgents := a.fleetWaitingAgents(visible, blockedAgents)

	for i := range machines {
		m := &machines[i]
		if m.DeviceKind == "" {
			m.DeviceKind = "computer"
		}
		capabilitiesConfirmed := true
		m.Pending = pendingByMachine[m.ID]
		// 「有更新在等这台机器空下来」：按 relay 权威事实现算，不靠 daemon 事件时序——
		// deferred 事件会因 relay 重启或机器重连而丢，但「该不该升」这件事不该跟着丢。
		m.UpgradePendingTarget = a.upgradePendingTargetFor(m)
		if !a.releaseHooks().RolloutOpen() {
			m.UpgradePendingTarget = a.manualPendingTargetFor(m)
			m.UpdateHeld = m.UpgradePendingTarget != ""
		}
		m.Purposes, m.Dispatchable, m.PurposesUnknown = a.machinePurposeView(m.ID)
		m.DeliveryNeedsUpdate = a.hub.DaemonOnline(m.ID) && !a.hub.DaemonSupportsTermDeliver(m.ID)
		if m.UpgradePendingTarget != "" && m.UpgradeBlockersKnown {
			m.UpgradeWaitingSessions = a.snapshotWorkingSessions(*m) // B：会话活动与在途启动的并集
		}
		// 疑似双实例徽标的**过期撤除**：置位路只在
		// 「新连接干净接入」时撤标——但用户清理后幸存实例保持长连、不再有接入事件，徽标永远卡住。
		// 快照构建时按 tracker 动态复核：hold 窗口（10min）内无新互顶即撤（含清 registry 粘滞位）。
		if m.DualInstanceSuspect && !a.dualDetect.suspect(m.ID, time.Now()) {
			m.DualInstanceSuspect = false
			a.registry.SetDualInstanceSuspect(m.ID, false)
		}
		// 智能体使用终端需要显式授权，无 scope 时默认为关。
		m.ShellAllowed = false
		scope, ok, scopeErr := lookupMachineScope(a.authn, m.ID)
		if scopeErr != nil {
			projectNoExecutableCapabilities(m)
			capabilitiesConfirmed = false
		} else if ok {
			m.ShellAllowed = scope.AgentShellAllowed()
			// 工作区前缀 scope 回填（接入后按机器设置工作区）：供 web 回显现态 + 新建终端联动。
			// 空=不限（scope.Workspaces 为空）；omitempty 时不下发空数组。
			m.Workspaces = scope.Workspaces
			// [B9] 默认 agent 回填：供 web 机器设置回显 + 新建终端/委派预选并标「默认」。
			m.DefaultAgent = scope.DefaultAgent
			// 默认工作目录：Workspace 在快照里是生效值（用户设的优先），并附来源，设备页 / 机器设置据此说明。
			applyDefaultWorkspaceView(m, scope)
			m.AgentOrder = append([]string(nil), scope.AgentOrder...)
			m.AgentPermissions = scope.AgentPermissions
			// 回填可驱动的智能体，剔除终端设置项。
			m.AllowedAgents = agentsOnly(scope.Agents)
		} else {
			// A missing active scope is unrestricted only for a genuinely unowned
			// bootstrap machine.  Revoked/removed credentials retain their durable owner
			// identity for tenant isolation, but expose no executable capability while a
			// cleanup retry may still leave the registry/session projection visible.
			_, owned, ownerErr := lookupMachineOwner(a.authn, m.ID)
			if ownerErr != nil || owned {
				projectNoExecutableCapabilities(m)
				capabilitiesConfirmed = false
			}
		}
		// 「可驱动智能体」弹窗数据：支持全集(S) ⋈ 本机已装(I)。owner-only（grantee 在
		// projectGrantView 清空）。放在 scope 分支外——无 scope 记录（A 不限）时也要列全 S 供勾选。
		if capabilitiesConfirmed {
			m.SupportedAgents = a.buildSupportedAgents(m.ID, m.ReportedAgents)
		}
		// agent 运行态实时派生：未装→「未安装」（不参与运行态）；有待审批→wait；有在跑会话→run；
		// 否则 idle（能力清单缺省）。未装项保持 idle 但 Detail 标「未安装」，web 据 installed 置灰。
		for j := range m.Agents {
			ag := &m.Agents[j]
			applyReadinessFleetAgent(ag, m.SupportedAgents)
			switch {
			case !ag.Installed:
				ag.State = AgentIdle
				ag.AttentionKind = ""
				ag.Detail = "未安装"
			case hasDetail(waitingAgents[m.ID], ag.Name):
				ag.State = AgentWaiting
				ag.AttentionKind = waitingAgents[m.ID][ag.Name]
				ag.Detail = attentionCompatDetail(ag.AttentionKind)
			case has(runningAgents[m.ID], ag.Name):
				ag.State = AgentRunning
				ag.AttentionKind = ""
				ag.Detail = "运行中"
			default:
				ag.State = AgentIdle
				ag.AttentionKind = ""
				ag.Detail = "空闲"
			}
		}
	}

	var endedTotal *int
	endedNext := ""
	if keepEnded >= 0 {
		trimmed, n, next := trimEndedSessions(sessions, keepEnded)
		sessions, endedTotal, endedNext = trimmed, &n, next
	}
	a.decorateSessionsForWeb(sessions)
	catalogs := make(map[string]map[string]string)
	for _, machine := range machines {
		for _, row := range machine.SupportedAgents {
			if len(row.ModelLabels) > 0 {
				catalogs[agentRunOptionsKey(machine.ID, row.Name)] = row.ModelLabels
			}
		}
	}
	for i := range sessions {
		session := &sessions[i]
		if session.RuntimeOptions == nil {
			continue
		}
		labels := catalogs[agentRunOptionsKey(session.MachineID, session.Agent)]
		if label := labels[session.RuntimeOptions.Model]; label != "" {
			session.RuntimeOptions.ModelLabel = label
		}
	}

	return fleetSnapshot{
		Machines: machines,
		Sessions: sessions,
		Online:   online,
		Running:  running,
		Pending:  a.approvals.PendingCount(),

		EndedTotal: endedTotal,
		EndedNext:  endedNext,
	}
}

// decorateSessionsForWeb 把会话原地装饰成网页看到的样子（机群快照与按页取会话共用，两处口径不漂移）。
func (a *App) decorateSessionsForWeb(sessions []Session) {
	// BlockedTool is internal diagnostic state. Fleet consumers only receive
	// AgentInfo.attentionKind, never raw daemon tool/protocol keys.
	for i := range sessions {
		sessions[i].BlockedTool = ""
		sessions[i] = a.decorateSessionView(sessions[i])
	}
	// 「被控中」标：视图派生态，据 attach registry 现算——该会话是某在途接入的镜像
	// 会话即 true。web 据此在机器会话列表打徽标 + 禁点击激活；接入收回后下一帧自然消失。
	if mirrors := a.attaches.mirrorSessionIDs(); len(mirrors) > 0 {
		for i := range sessions {
			if _, ok := mirrors[sessions[i].ID]; ok {
				sessions[i].AttachControlled = true
			}
		}
	}
}

// fleetWaitingAgents derives attention only for machines selected by the caller.
func (a *App) fleetWaitingAgents(visible map[string]bool, blockedAgents map[string]map[string]string) map[string]map[string]AttentionKind {
	// 每机「等人」的 (machine, agent) → 结构化语义（派生 agent 等待态，点亮牵丝金灯）。三路数据源
	// headless 审批 Inbox（存量）/ MCP 评审 pending（主路）/ 会话阻塞信号（兜底）。
	// 先到先占（审批 > 评审 > 阻塞的登记序）：同 agent 多路等人时详情取最强语义，灯只有一盏。
	waitingAgents := make(map[string]map[string]AttentionKind)
	markWaiting := func(machineID, agent string, kind AttentionKind) {
		if agent == "" || !visible[machineID] {
			return
		}
		set := waitingAgents[machineID]
		if set == nil {
			set = make(map[string]AttentionKind)
			waitingAgents[machineID] = set
		}
		if _, ok := set[agent]; !ok {
			set[agent] = kind
		}
	}
	for _, p := range a.approvals.Pending() {
		markWaiting(p.MachineID, p.Agent, AttentionApproval)
	}
	for _, p := range a.reviews.Pending() {
		if !visible[p.MachineID] {
			continue
		}
		// 持久待决项可以比发问会话活得久：会话已不在跑时它只挂在「等你决定」里，
		// 不再点亮那家智能体的等待灯（灯说的是「这台机器上有个会话停着等你」）。
		if p.Req.Persistent && !a.sessionRunning(p.Req.SessionID) {
			continue
		}
		markWaiting(p.MachineID, p.Agent, AttentionReview)
	}
	for machineID, agents := range blockedAgents {
		for agent, tool := range agents {
			markWaiting(machineID, agent, attentionKindForBlockedTool(tool))
		}
	}

	return waitingAgents
}

// projectNoExecutableCapabilities keeps a retained machine visible to its owner
// while making an unavailable/inactive scope unambiguously deny-all. In
// particular, nil Workspaces means "unrestricted" elsewhere in the protocol, so
// an error projection must use the established impossible-path sentinel instead.
func projectNoExecutableCapabilities(m *Machine) {
	m.Workspace = ""
	m.DefaultWorkspace, m.WorkspaceSource, m.ReportedWorkspace, m.DefaultWorkspaceStale = "", "", "", false
	m.ShellAllowed = false
	m.Agents = []AgentInfo{}
	m.AllowedAgents = nil
	m.SupportedAgents = nil
	m.CustomAgentsRev = nil
	m.Workspaces = []string{scopeNonePathSentinel}
	m.DefaultAgent = ""
	m.AgentOrder = nil
	m.AgentPermissions = nil
}

// buildFleetSnapshotFor 构建按 owner 过滤后的机群快照：
// 只含 actor 拥有 / 无主的机器与会话，统计数随之只算可见范围。dev 逃生身份不过滤、返回全量。
func (a *App) buildFleetSnapshotFor(actor string) fleetSnapshot {
	return a.buildFleetSnapshotForKeeping(actor, keepAllEnded)
}

// buildWebFleetSnapshotFor 是推给网页的那一份：会话只带没结束的 + 最近几条已结束的（见 fleetSnapshotRecentEnded）。
func (a *App) buildWebFleetSnapshotFor(actor string) fleetSnapshot {
	return a.buildFleetSnapshotForKeeping(actor, fleetSnapshotRecentEnded)
}

func (a *App) buildFleetSnapshotForKeeping(actor string, keepEnded int) fleetSnapshot {
	owned, filter := a.snapshotMachineIDsFor(actor)
	selected := []Machine{}
	for id := range owned {
		if m, ok := a.registry.Get(id); ok {
			selected = append(selected, m)
		}
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].ID < selected[j].ID })
	a.withMentionNamesFor(actor, selected)
	rawSessions := a.sessions.ListForMachines(owned)
	kept := rawSessions[:0]
	for _, session := range rawSessions {
		if (!filter && !sessionRequiresMachineOwner(session)) || a.sessionAccessibleTo(actor, session.ID) {
			kept = append(kept, session)
		}
	}
	rawSessions = kept
	for _, session := range a.sessions.ListForMachines(map[string]struct{}{"": {}}) {
		if visible, _ := a.hostedTerminalAccess(actor, session.ID); visible {
			rawSessions = append(rawSessions, session)
		}
	}
	scoped := a.buildFleetSnapshotFromKeeping(selected, rawSessions, keepEnded)
	markForeignTasks(scoped.Sessions, actor)
	if !filter {
		// dev 逃生：全量可见、全部视为本人拥有（无隔离）。
		for i := range scoped.Machines {
			scoped.Machines[i].Owned = true
			scoped.Machines[i].AdminRun, scoped.Machines[i].AdminRunActive = nil, nil
		}
		return scoped
	}
	machines := make([]Machine, 0, len(scoped.Machines))
	online := 0
	for _, m := range scoped.Machines {
		// per-actor 视图：区分本人拥有 vs 经分享可见。分享机重投影 effectiveScope（grant∩token）
		// + 来源徽标——否则对 grantee 显 owner 完整 scope（P0-B1 fleet 投影漏点）。
		ownerOf, hasOwner, ownerErr := lookupMachineOwner(a.authn, m.ID)
		if ownerErr != nil {
			continue // 归属答不出时整机从本 actor 快照隐藏，绝不误标 Owned=true
		}
		if !hasOwner || ownerOf == strings.TrimSpace(actor) {
			m.Owned = true
			if hasOwner && !isDevEscapeActor(actor) {
				m.AdminRunActive = a.adminRunActiveView(actor, m.ID)
			} else {
				m.AdminRun, m.AdminRunActive = nil, nil
			}
			a.ca1AgentKeyProjection(actor, &m)
		} else {
			m.Owned = false
			// The shared view can show the device kind but not its owner's server ID.
			m.ServerID = ""
			a.projectGrantView(&m, actor)
		}
		machines = append(machines, m)
		if m.Online {
			online++
		}
	}
	pending := 0
	for _, p := range a.approvals.Pending() {
		if _, ok := owned[p.MachineID]; ok {
			pending++
		}
	}
	return fleetSnapshot{
		Machines: machines,
		Sessions: scoped.Sessions,
		Online:   online,
		Running:  scoped.Running,
		Pending:  pending,

		EndedTotal: scoped.EndedTotal,
		EndedNext:  scoped.EndedNext,
	}
}

// projectGrantView 把分享机器的快照视图重投影到 grantee 的 effectiveScope：
// Workspaces 和可见的常规智能体按 grant∩token 重算，终端与自定义智能体仅供机主使用。
//
// [should-fix F2] 撤销竞态 fail-closed：若取来源徽标时 ActiveGrant 已落空（grant 在 machineIDsOwnedBy 与本调用
// 间被撤销 / 到期），**不沿用 owner 完整 scope 投影**（effectiveScope 此刻会回落 owner token scope = 泄漏），
// 改投空集 + 哨兵目录（grantee 即便看到该机一帧也碰不到任何 agent / 目录）。先取 grant、据此决定。
func (a *App) projectGrantView(m *Machine, actor string) {
	m.AdminRun, m.AdminRunActive = nil, nil
	// 「可驱动智能体」弹窗（编辑允许集 A）是 owner-only；grantee 不得见全 S / A 编辑数据。
	m.SupportedAgents = nil
	m.AllowedAgents = nil
	m.CustomAgentsRev = nil
	m.ShellAllowed = false
	m.Agents = registeredAgentInfos(m.Agents)
	m.ReportedAgents = registeredAgentInfos(m.ReportedAgents)
	// 授权待办与凭证存储降级都是 owner 机器的内部基础设施状态（grantee 既修不了
	// 也不在 grant 范围内）——一律不下发（与路径级响应过滤同向收口）。
	m.FsAuthPending = nil
	m.CredFileFallback = false
	grant, granted, _ := a.activeShareGrant(actor, m.ID)
	if !granted {
		// 撤销竞态：fail-closed，不投 owner 完整 scope。
		projectNoExecutableCapabilities(m)
		m.SharedFrom = &ShareFrom{PhoneMasked: ""}
		return
	}
	// 默认目录的设置与来源是 owner 的配置，被分享者只看到生效的目录本身。
	m.DefaultWorkspace, m.ReportedWorkspace, m.DefaultWorkspaceStale, m.WorkspaceSource = "", "", false, ""
	if scope, ok, err := a.effectiveScope(actor, m.ID); err == nil && ok {
		m.Workspaces = scope.Workspaces
		if !scope.AllowsWorkspace(m.Workspace) && len(scope.Workspaces) > 0 {
			m.Workspace = scope.Workspaces[0]
		}
		filtered := make([]AgentInfo, 0, len(m.Agents))
		for _, ag := range m.Agents {
			if scope.AllowsAgent(ag.Name) {
				filtered = append(filtered, ag)
			}
		}
		m.Agents = filtered
	} else {
		// Owner visibility/grant identity may be cached while the active token scope DB
		// read fails (or the credential was revoked). Never project the owner-complete
		// capabilities in that split state.
		projectNoExecutableCapabilities(m)
	}
	m.SharedFrom = &ShareFrom{PhoneMasked: maskPhone(grant.SharerPhone)}
}

// has 报告 agent 是否在派生态集合里（nil 安全）。
func has(set map[string]struct{}, agent string) bool {
	if set == nil {
		return false
	}
	_, ok := set[agent]
	return ok
}

// hasDetail 报告详情表（waitingAgents 的 agent → 文案）是否含某 agent。
func hasDetail(set map[string]AttentionKind, agent string) bool {
	_, ok := set[agent]
	return ok
}

func (a *App) buildApprovalSnapshot() approvalSnapshot {
	return approvalSnapshot{
		Pending:  a.approvals.Pending(),
		Resolved: a.approvals.Resolved(),
		Count:    a.approvals.PendingCount(),
	}
}

// buildApprovalSnapshotFor 构建按 owner 过滤后的审批快照（pending + resolved 都只含可见机器）。
func (a *App) buildApprovalSnapshotFor(actor string) approvalSnapshot {
	owned, filter := a.snapshotMachineIDsFor(actor)
	if !filter {
		return a.buildApprovalSnapshot()
	}
	pending := make([]PendingApproval, 0)
	for _, p := range a.approvals.Pending() {
		if _, ok := owned[p.MachineID]; ok {
			pending = append(pending, p)
		}
	}
	resolved := make([]ResolvedApproval, 0)
	for _, r := range a.approvals.Resolved() {
		if _, ok := owned[r.MachineID]; ok {
			resolved = append(resolved, r)
		}
	}
	return approvalSnapshot{Pending: pending, Resolved: resolved, Count: len(pending)}
}

// broadcastFleet / broadcastApproval 把最新视图态按 owner 定向推给每条 web 连接
// 每条连接只收到其 actor 拥有 / 无主机器的快照，绝不泄露他人机群。
func (a *App) broadcastFleet() {
	if a.fleetCoalescer != nil {
		a.fleetCoalescer.Notify()
		return
	}
	a.broadcastFleetNow()
}

// notifySessionRemoved 告诉能看到这台机器的网页：某个会话被删了（见 wire.TypeSessionRemoved）。
func (a *App) notifySessionRemoved(sess Session) {
	if err := a.dropModelStop(context.Background(), sess); err != nil {
		a.log.Warn("remove model stop state failed", zap.Error(err))
	}
	a.stagedSessionRemoved(sess.ID) // 暂存跟着会话一起删
	a.dshAsks.forget(sess.ID)
	f, err := wire.NewFrame(wire.TypeSessionRemoved, wire.SessionRemoved{SessionID: sess.ID})
	if err != nil {
		return
	}
	// 只发给声明了会话分页的连接：它们的会话列表靠这一帧得知删除；其余客户端收的是全量快照，下一份快照自然没有它。
	a.hub.BroadcastWebConns(f, func(c *wsConn) bool {
		if !c.sessionPaging {
			return false
		}
		if isDevEscapeActor(c.actor) {
			return true
		}
		visible, err := a.machineVisibleToChecked(c.actor, sess.MachineID)
		return err == nil && visible
	})
}

// broadcastFleetNow 把机群快照按账号构建、按连接声明的能力选内容：声明了会话分页的连接收瘦身快照，
// 其余客户端（包括旧网页和手机应用）接收完整数据。同一账号的同类内容每轮只构建一次。
func (a *App) broadcastFleetNow() {
	a.fleetSendMu.Lock()
	defer a.fleetSendMu.Unlock()

	type key struct {
		actor      string
		paging     bool
		runtime    bool
		delegated  bool
		fleetDelta bool
	}
	type legacyResult struct {
		frame wire.Frame
		ok    bool
	}
	legacy := map[key]legacyResult{}
	builds := map[key]*fleetWireBuild{}
	for _, c := range a.hub.snapshotWebs() {
		k := key{c.actor, c.sessionPaging, c.agentRuntimeView, c.delegated, c.fleetDelta}
		a.sendFleetTo(c, func() (wire.Frame, bool) {
			result, cached := legacy[k]
			if !cached {
				frame, err := wire.NewFrame(wire.TypeFleetSnapshot, a.webFleetSnapshotFor(c))
				result = legacyResult{frame: frame, ok: err == nil}
				legacy[k] = result
			}
			return result.frame, result.ok
		}, func() *fleetWireBuild {
			build := builds[k]
			if build == nil {
				split := splitFleetForWire(a.webFleetSnapshotFor(c))
				build = &split
				builds[k] = build
			}
			return build
		})
	}
}

func (a *App) broadcastApproval() {
	a.broadcastSnapshotPerAccount(wire.TypeApprovalSnapshot, func(actor string) any { return a.buildApprovalSnapshotFor(actor) })
}

// pushSnapshots 给新接入的 web 只推**按 owner 过滤后**的两个轻量状态快照。
//
// 红线：连接时绝不主动回放任何会话历史。旧实现对每个 ActiveID 逐帧塞 HotReplay
// （每会话最多 1000 帧），3 个长会话在 writePump 来得及消费前就会灌爆 64 槽可靠
// 控制队列，立即自断并进入重连风暴。历史改由当前打开 / PiP 会话按需发
// session.history.window.request，一页一个有界信封。
func (a *App) pushSnapshots(c *wsConn) {
	a.fleetSendMu.Lock()
	a.sendFleetTo(c, func() (wire.Frame, bool) {
		frame, err := wire.NewFrame(wire.TypeFleetSnapshot, a.webFleetSnapshotFor(c))
		return frame, err == nil
	}, func() *fleetWireBuild {
		build := splitFleetForWire(a.webFleetSnapshotFor(c))
		return &build
	})
	a.fleetSendMu.Unlock()
	if f, err := wire.NewFrame(wire.TypeApprovalSnapshot, a.buildApprovalSnapshotFor(c.actor)); err == nil {
		c.enqueue(f)
	}
}

func (a *App) webFleetSnapshotFor(c *wsConn) fleetSnapshot {
	var snapshot fleetSnapshot
	if c.sessionPaging {
		snapshot = a.buildWebFleetSnapshotFor(c.actor)
	} else {
		snapshot = a.buildFleetSnapshotFor(c.actor)
	}
	snapshot = a.projectAgentRuntimeSnapshot(snapshot, c.agentRuntimeView)
	if c.delegated {
		for i := range snapshot.Machines {
			snapshot.Machines[i].AdminRun, snapshot.Machines[i].AdminRunActive = nil, nil
		}
	}
	return snapshot
}

// sendHistory 处理 web 的 session.history.request：从持久层分页拉某会话**一页**历史，
// 只回灌给请求的这条连接。含 relay 重启前历史 / 超长会话尾段。
//
// 回一个 session.history.page 信封（本页帧 + nextSeq 续拉游标 + hasMore）。
// 仅供旧 web 兼容；新 web 不再据 hasMore 自动拉尽，主路使用反向字节窗口。
func (a *App) sendHistory(c *wsConn, f wire.Frame) {
	var req wire.SessionHistoryRequest
	if f.Decode(&req) != nil || req.SessionID == "" {
		return
	}
	// legacy 协议仍可被旧 web 调用，安全边界必须与新 window 同源。不先守门
	// 就查库会让任意已登录账号凭猜中 sid 读到他人 transcript。
	if _, ok := a.sessions.Get(req.SessionID); !ok || !a.webSessionVisible(c.actor, req.SessionID) {
		return
	}
	frames, nextSeq, hasMore := a.sessions.HistoryPage(req.SessionID, req.SinceSeq, req.Limit)
	// ended TUI 会话最终屏回看：取尽历史的**最后一页**（!hasMore）末尾追加一帧
	// term.snapshot.response（合成自持久化的最终屏快照）——web 的 TerminalView 订阅同款 snapshot 路径，
	// 收到即一次性重放渲染最终画面（取代当前空白）。daemon 已退、web 请求不到 live snapshot，故由 relay
	// 据持久化记录代发。终端是有状态序列，只补「最终一屏」、放在 transcript 之后即可（来自 daemon 的回滚缓冲，通常几百 KB，不设固定上限）。
	if !hasMore {
		if data, lastSeq, ok := a.sessions.TermSnapshotOf(req.SessionID); ok {
			if sf, err := wire.NewFrame(wire.TypeTermSnapshotResp, wire.TermSnapshotResponse{
				SessionID: req.SessionID,
				DataB64:   data,
				LastSeq:   lastSeq,
			}); err == nil {
				frames = append(frames, sf)
			}
		}
	}
	page := wire.SessionHistoryPage{
		SessionID: req.SessionID,
		Frames:    frames,
		NextSeq:   nextSeq,
		HasMore:   hasMore,
	}
	if pf, err := wire.NewFrame(wire.TypeSessionHistoryPage, page); err == nil {
		c.enqueue(pf)
	}
}

// ===================== 上行：daemon 事件 =====================

// handleDaemonFrame 处理 daemon 上行的一帧：更新 store、广播给 web。
func (a *App) handleDaemonFrame(machineID string, f wire.Frame) {
	frameCtx := schedule.WithSource(context.Background(), frameSource(f.Type))
	defer a.observeContainerSessions(machineID)
	switch f.Type {
	case wire.TypeAdminRunPrepared:
		var event wire.AdminRunPrepared
		if f.Decode(&event) == nil {
			a.onAdminRunPrepared(machineID, event)
		}
	case wire.TypeAdminRunState:
		var event wire.AdminRunState
		if f.Decode(&event) == nil {
			a.onAdminRunState(machineID, event)
		}
	case wire.TypeAdminOutput:
		a.onAdminOutput(machineID, f)
	case wire.TypeContainerSnapshotResult:
		a.onSnapshotResult(machineID, f)
	case wire.TypeContainerRunIOResult:
		a.onRunIOResult(machineID, f)
	case wire.TypeContainerRepoStatusResult, wire.TypeContainerBackupResult, wire.TypeContainerHandoverPushResult:
		a.receiveContainerResult(machineID, f)
	case wire.TypeContainerRunStarted:
		var event wire.ContainerRunStarted
		if f.Decode(&event) == nil {
			go a.onRunStarted(frameCtx, machineID, event)
		}
	case wire.TypeContainerGatewayEvent:
		go a.onContainerGatewayEvent(frameCtx, machineID, f)
	case wire.TypeSessionReady:
		var ev wire.SessionReady
		if f.Decode(&ev) == nil {
			if err := a.applySessionReady(machineID, ev); err != nil {
				a.log.Warn("apply session.ready", zap.Error(err))
			}
		}
	case wire.TypeTurnStarted:
		a.handleLegacyArbiterTurnStarted(machineID, f)
	case wire.TypeDaemonRemoteWork, wire.TypeDaemonRemoteWorkSnapshot:
		a.handleRemoteWorkFrom(machineID, a.hub.restartConnection(machineID), f)
	case wire.TypeJourneyEvents:
		a.handleJourneyEvents(machineID, f)
	case wire.TypeSecretRequestCreate, wire.TypeSecretDelivered, wire.TypeSecretLeaseRenew, wire.TypeSecretUsed,
		wire.TypeSecretClosed, wire.TypeSecretDaemonReset, wire.TypeSecretGuardHit:
		// 密钥交付（汇流 KY）：要调密钥保管应用，不能挡住读循环。机器身份取自认证连接，不信帧里的任何自报。
		if a.onSecretFrame != nil {
			a.onSecretFrame(machineID, f)
		}
	case wire.TypeJobStatus:
		// 发布机任务的回执与主动上报：按机器 + 任务号合并，按 seq 取最新、终态粘性。
		if a.onMachineJobStatus != nil {
			var js wire.JobStatus
			if f.Decode(&js) == nil {
				a.onMachineJobStatus(machineID, js)
			}
		}

	case wire.TypeAgentInstallResult:
		var result wire.AgentInstallResult
		if f.Decode(&result) == nil && installableVendor(result.Agent) {
			if result.OK {
				a.invalidateReadiness(machineID)
				a.scheduleReadinessCheck(machineID)
			}
			detail, err := json.Marshal(result)
			if err == nil {
				outcome := "error"
				if result.OK {
					outcome = "ok"
				}
				a.audit.Log(AuditEntry{Kind: AuditAgentsInstall, MachineID: machineID, Actor: "daemon", Target: result.Agent, Result: outcome, Detail: string(detail)})
			}
		}
	case wire.TypeFsAuthUpdated:
		// 受保护目录授权状态变化（macOS TCC 预检）：daemon 预检发现待办 / 用户点了
		// 授权后收敛（含清空）→ 落机器态 + 刷机群视图，web 新开终端/选目录面的授权待办随之出现/消失。
		// daemon 每 60s 周期重报现态（自愈上行队列满丢帧的边沿丢失）——只在真变化时广播/记日志，稳态零噪声。
		var fa wire.FsAuthUpdated
		if f.Decode(&fa) == nil {
			if a.registry.SetFsAuthPending(machineID, fa.Pending) {
				a.broadcastFleet()
				a.log.Info("relay: 机器受保护目录授权待办更新", zap.String("machine", machineID),
					zap.Strings("pending", fa.Pending))
			}
		}

	case wire.TypeSessionUnapplied:
		var event wire.SessionUnapplied
		if f.Decode(&event) != nil {
			return
		}
		session, ok := a.daemonSessionForEvent(machineID, event.SessionID, f.Type)
		if !ok {
			return
		}
		// Compatibility: daemons before core kite 0.49 report the Kite tool connection as an
		// unapplied setting under code kite_tools, whatever the reason (not_ready_first_turn,
		// not_connected, unknown_option, managed_refused, version_too_old). It is the session's tool
		// connection state, so it becomes SetMCPState(false) and never reaches UnappliedDetails.
		// Only not_ready_first_turn can still recover in the same run; every other reason means the
		// tools will not attach, and the member notice says so.
		// Minimum compatible kite tag: 0.48.0. Remove in kite tag 0.51.0, once the production hello
		// statistics show no daemon whose core library is below 0.49.
		legacyTools, legacyUnavailable := false, false
		for _, detail := range event.UnappliedDetails {
			if detail.Code == "kite_tools" {
				legacyTools = true
				legacyUnavailable = legacyUnavailable || detail.Reason != "not_ready_first_turn"
			}
		}
		event.UnappliedDetails = slices.DeleteFunc(event.UnappliedDetails, func(detail wire.UnappliedDetail) bool {
			codeOK := slices.Contains([]string{"model", "effort", "schema", "permission", "hooks"}, detail.Code)
			reasonOK := slices.Contains([]string{"version_too_old", "unknown_option", "managed_refused"}, detail.Reason)
			return !codeOK || !reasonOK
		})
		if legacyTools {
			detached := false
			if a.applyToolsState(event.SessionID, &detached, nil, legacyUnavailable) {
				a.broadcastFleet()
			}
		}
		if len(event.UnappliedDetails) == 0 || !a.sessions.noteUnapplied(event) {
			return
		}
		event.UnappliedOptions = nil
		for _, detail := range event.UnappliedDetails {
			if !slices.Contains(event.UnappliedOptions, detail.Code) {
				event.UnappliedOptions = append(event.UnappliedOptions, detail.Code)
			}
		}
		a.streamToWeb(session.ID, f.Type, event)
	case wire.TypeCustomAgentResult:
		a.onCustomAgentResult(machineID, f)
		return
	case wire.TypeSessionStarted:
		var ev wire.SessionStarted
		if f.Decode(&ev) != nil {
			return
		}
		botCtx, cancelBot := context.WithTimeout(frameCtx, 3*time.Second)
		botAdmitted := a.botSessionStartAdmitted(botCtx, machineID, ev)
		cancelBot()
		if !botAdmitted {
			a.killDaemonSession(machineID, ev.SessionID)
			return
		}
		unlockMachine := a.lockMachineLifecycle(machineID)
		unlockLifecycle := a.lockSessionLifecycle(ev.SessionID)
		defer func() {
			unlockLifecycle()
			unlockMachine()
			a.upgradeScheduler.completeStart(machineID)
			a.maybeDispatchDeferredUpgrade(machineID)
			if a.refreshMachineUpdateSnapshot(machineID, time.Now()) {
				a.broadcastFleet()
			}
		}()
		runID := phaseFrameRunID(f)
		if a.ignoreEndedStart(machineID, ev.SessionID, runID) {
			return
		}
		switch a.admitSessionStartedLocked(machineID, ev, runID) {
		case startedKillThenACK:
			a.killDaemonSession(machineID, ev.SessionID)
			return
		case startedNACK:
			if s, ok := a.sessions.Get(ev.SessionID); ok && a.endedLeftoverStarted(machineID, s) &&
				a.phaseFrameVerdict(machineID, ev.SessionID, runID, wire.TypeSessionStarted) == "ended" {
				a.killDaemonSession(machineID, ev.SessionID)
			}
			return
		case startedACKDrop:
			return
		}
		// 已结束的 ACP 的 DSH 只认 relay 自己发出的那一次续接（RequestID 匹配、没用过、没过期）。
		if !a.dshStartedAdmitted(machineID, ev) {
			return
		}
		admissionCtx, admissionCancel := context.WithTimeout(frameCtx, 10*time.Second)
		admissionErr := a.validateTerminalSessionStartAdmissionLocked(admissionCtx, machineID, ev,
			a.cfg.IsProd())
		admissionCancel()
		if admissionErr != nil {
			a.log.Warn("relay: session.started admission 拒绝或暂不可用",
				zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(admissionErr))
			return
		}
		// session.started 既是新建也是同 ID resume 的入口。已有 ID 只能由原机器
		// 复活；否则另一台 daemon 可以用猜到/窃取的 sessionId 整体覆盖
		// MachineID，继而绕过后续 turn.done 的来源机器守门。
		if existing, exists := a.sessions.Get(ev.SessionID); exists && existing.MachineID != machineID {
			a.log.Warn("忽略跨机器覆盖已有会话的 session.started",
				zap.String("machine", machineID), zap.String("session", ev.SessionID),
				zap.String("sessionMachine", existing.MachineID))
			return
		}
		if existing, exists := a.sessions.Get(ev.SessionID); exists && existing.EndedAt != nil {
			ctx, cancel := context.WithTimeout(frameCtx, 10*time.Second)
			err := a.finalizeAndConvergeEndedSessionLocked(ctx, existing.ID, existing.Code, "", notifySessionOwner)
			cancel()
			if err != nil {
				a.log.Error("relay: session.started 前旧 lifecycle 未完整收敛，拒绝复活",
					zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(err))
				return
			}
		}
		ev.MachineID = machineID
		ev.TierFallback = nil
		ev.StartedVia = a.resolveSessionStartedVia(ev)
		if a.actionStarts != nil {
			if found, match := a.actionStarts.validate(ev.RequestID, ev); found && !match {
				if pending, taken := a.actionStarts.take(ev.RequestID); taken {
					a.failActionStart(pending)
				}
				a.log.Warn("relay: session.started 与在途行动启动意图不匹配，拒绝登记",
					zap.String("machine", machineID), zap.String("session", ev.SessionID),
					zap.String("requestId", ev.RequestID))
				return
			}
		}
		actionCtx, actionCancel := context.WithTimeout(frameCtx, 10*time.Second)
		actionErr := a.validateActionSessionStarted(actionCtx, machineID, ev)
		actionCancel()
		if actionErr != nil {
			if a.actionStarts != nil {
				if pending, taken := a.actionStarts.take(ev.RequestID); taken {
					a.failActionStart(pending)
				}
			}
			a.log.Warn("relay: session.started 行动身份校验失败，拒绝登记",
				zap.String("machine", machineID), zap.String("session", ev.SessionID),
				zap.String("project", ev.ActionProjectID), zap.String("workOrder", ev.ActionWorkOrderID),
				zap.String("role", string(ev.ActionRole)), zap.Error(actionErr))
			return
		}
		a.setDeviceTerminalTarget(&ev)
		if err := a.sessions.Start(ev); err != nil {
			if errors.Is(err, errReservationFenced) {
				// 行动成员的占位已经围栏（到期且已确认 / 判定没有起来）：迟到的启动不登记，让 daemon 终结它。
				a.fencedLateStart(machineID, ev)
				return
			}
			if a.actionStarts != nil {
				if pending, taken := a.actionStarts.take(ev.RequestID); taken {
					a.failAcceptedActionSession(ev.RequestID, pending)
				}
			}
			a.log.Error("relay: session.started 持久化失败，拒绝发布未落库会话",
				zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(err))
			return
		}
		ev.TierFallback = a.takeTeamStartNote(machineID, ev.RequestID)
		if ev.TierFallback != nil {
			owner, _, _ := lookupMachineOwner(a.authn, machineID)
			detail, _ := json.Marshal(map[string]any{"tierFallback": ev.TierFallback, "requestId": ev.RequestID})
			a.audit.Log(AuditEntry{Kind: AuditSessionStart, Actor: owner, MachineID: machineID, Target: ev.SessionID, Result: "ok", Detail: string(detail)})
		}
		// 起会话结果闩：先失败后成功照常广播成功，只记一次翻转，网页那边按成功收口。
		if !ev.AwaitReady {
			a.noteSessionStartSuccess(machineID, ev.SessionID, ev.RequestID)
		}
		if !ev.AwaitReady {
			a.finishPhaseStart(machineID, ev.RequestID, ev.SessionID)
		}
		a.initialSessionStarted(machineID, ev.SessionID)
		// 升级关停已经开始时，正在起的会话要在报到的这一刻补收一帧关停。
		a.noteSessionStartedDuringShutdown(machineID, ev.SessionID, ev.RunID)
		ev.InitialDeliveryID = ""
		if d, err := a.deliveries.initialForSession(context.Background(), ev.SessionID); err == nil {
			ev.InitialDeliveryID = d.DeliveryID
		}
		a.noteLegacyActionCarrier(ev)
		a.sessionOrigins.Delete(ev.SessionID)
		a.observeJourneySessionStart(frameCtx, machineID, ev.SessionID)
		if a.actionStarts != nil {
			a.actionStarts.complete(ev.RequestID, ev)
		}
		// resume 在途标记随 started 回流即清（恢复已完成，后续对账回归正常孤儿判据）。
		if a.resumeInflight.active(ev.SessionID) {
			if resumed, ok := a.sessions.Get(ev.SessionID); ok {
				a.reconcileContinuedTask(frameCtx, resumed)
			}
		}
		a.resumeInflight.clear(ev.SessionID)
		//  数据上报：会话开始运营事件（各 agent 使用分布 / 活跃度）。
		a.observeOpsEvent(opsEventSessionStart, map[string]any{
			"session_id": ev.SessionID,
			"machine_id": machineID,
			"agent":      ev.Agent,
			"vendor":     ev.Vendor,
			"kind":       string(ev.Kind),
		})
		// 真 TUI 会话无法从对话内容自动派生标题（term.input 裸字节、daemon 不解析对话；headless 的 deriveTitle
		// 挂在 session.prompt 上、TUI 路径不发，修 #5）。给一个可辨识默认标题（仅当空、不覆盖手动改名）。
		titleCtx, titleCancel := context.WithTimeout(frameCtx, 10*time.Second)
		a.setInitialSessionTitle(titleCtx, machineID, ev)
		titleCancel()
		// 开会话顺手把工作目录记成项目（C32）：新建页的项目下拉读的就是这张表。记不上不影响会话。
		a.rememberSessionWorkspace(frameCtx, machineID, ev)
		// agent 运行态不再写注册表（多实例会互相覆盖）——快照时从 SessionStore 派生。
		if started, ok := a.sessions.Get(ev.SessionID); ok {
			if !ev.AwaitReady && (ev.Resumed == nil || !*ev.Resumed) {
				a.attachReadyLane(started)
			}
			a.emitLaneStarted(frameCtx, started, ev.Resumed != nil && *ev.Resumed)
		}
		// This is relay-derived: do not trust a value received from the daemon.
		ev.MachineUpdateScheduled = nil
		if notice := a.machineUpdateNotice(machineID); notice != nil {
			if scheduled, ok := notice["scheduled"].(map[string]any); ok {
				target, _ := scheduled["target"].(string)
				until, _ := scheduled["until"].(string)
				ev.MachineUpdateScheduled = &wire.MachineUpdateScheduled{Target: target, Until: until}
			}
		}
		a.streamToWeb(ev.SessionID, wire.TypeSessionStarted, ev)
		_ = a.publishCurrentPhase(ev.SessionID)
		a.broadcastFleet()
		// Legacy producers report started after spawn. AwaitReady registrations
		// wait for session.ready (host ruling 15038), never charged here.
		if !ev.AwaitReady {
			go a.onContainerConversationStarted(a.backgroundParent(), machineID, ev)
		}
		a.consumeCloseOnStart(ev.SessionID) // 接手冲突里多开出来的会话：起来即关

	case wire.TypeTurnDelta:
		var ev wire.TurnDelta
		if f.Decode(&ev) != nil {
			return
		}
		a.streamToWeb(ev.SessionID, wire.TypeTurnDelta, ev)

	case wire.TypeToolCall:
		var ev wire.ToolCall
		if f.Decode(&ev) != nil {
			return
		}
		a.streamToWeb(ev.SessionID, wire.TypeToolCall, ev)

	case wire.TypeToolResult:
		var ev wire.ToolResult
		if f.Decode(&ev) != nil {
			return
		}
		a.streamToWeb(ev.SessionID, wire.TypeToolResult, ev)

	case wire.TypePermissionReq:
		var ev wire.PermissionRequest
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID
		// Recover authoritative snapshots before checking the session's source and carrier.
		if _, known := a.sessions.Get(ev.SessionID); !known && !a.sessions.HydrationReady() {
			if err := a.sessions.RecoverHydration(); err != nil {
				a.reportSessionPersistenceFailure(machineID, ev.SessionID, err)
				denial, _ := wire.NewFrame(wire.TypePermissionResp, wire.PermissionResponse{ReqID: ev.ReqID, Decision: wire.DecisionDenyOnce})
				a.routeToDaemon(machineID, denial)
				return
			}
		}
		// Reject requests from an ended session so the daemon can settle them.
		if a.dshEndedGateDrops(machineID, ev.SessionID, wire.TypePermissionReq) {
			denial, _ := wire.NewFrame(wire.TypePermissionResp, wire.PermissionResponse{ReqID: ev.ReqID, Decision: wire.DecisionDenyOnce})
			a.routeToDaemon(machineID, denial)
			return
		}
		sess, sessionOK := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypePermissionReq)
		// Only ACP sessions carry out-of-band approvals; stale headless requests
		// are rejected instead of recreating inline chat approval cards.
		if !sessionOK || !isACPSession(sess) || sess.EndedAt != nil {
			denial, _ := wire.NewFrame(wire.TypePermissionResp, wire.PermissionResponse{ReqID: ev.ReqID, Decision: wire.DecisionDenyOnce})
			a.routeToDaemon(machineID, denial)
			return
		}
		if !dshACPSession(sess) {
			ev.Vendor = wire.VendorOf(sess.Vendor)
		}
		if err := a.saveCommonPermission(ev, acpWaitCarrier(sess)); err != nil {
			a.reportSessionPersistenceFailure(machineID, ev.SessionID, err)
			denial, _ := wire.NewFrame(wire.TypePermissionResp, wire.PermissionResponse{ReqID: ev.ReqID, Decision: wire.DecisionDenyOnce})
			a.routeToDaemon(machineID, denial)
			return
		}
		a.refreshPhaseWaiting(ev.SessionID)
		// 「等审批」态由快照从 approvals.Pending() 派生，不再写注册表。
		a.streamToWeb(ev.SessionID, wire.TypePermissionReq, ev)
		a.broadcastApproval()
		a.broadcastFleet()
		if sessionOK {
			if recipient, ok, recipientErr := a.sessionNotificationRecipient(sess); recipientErr == nil && ok {
				a.emitSessionAttention(recipient, sess, AttentionApproval, "permission.request", ev.ReqID)
			}
		}

	case wire.TypePermissionAuto:
		// 「记住，同类不再问」命中后的自动放行 / 拒绝：daemon 已自动决断、
		// 未发 permission.request，故**不进审批 Inbox、不调 approvals**。但**必须**落 audit
		// （架构基线 day0 红线：自动放行不落 audit = 不合格），detail 标 auto-approved/auto-denied
		// + 命中类指纹 + 命令原文，并直播给 web（让用户看见「自动放了什么」）。
		var ev wire.PermissionAuto
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID
		a.botACPPermissionAuto(machineID, ev)
		a.audit.Log(AuditEntry{
			Kind: AuditPermissionDecision, MachineID: machineID, SessionID: ev.SessionID,
			Actor:  "system", // 非某 web 用户手点，是 daemon 按记忆自动决断
			Detail: autoDecisionDetail(ev),
		})
		a.streamToWeb(ev.SessionID, wire.TypePermissionAuto, ev)

	case wire.TypeQuestionReq:
		// AskUserQuestion 交互提问：补 machineId，按 owner 定向直播给 web
		// （同 permission.request 的 streamToWeb 路径）。**不进审批 Inbox**——它不是待批操作，
		// 答案经 question.answer 回传而非 allow/deny，故不调 approvals.Add / broadcastApproval。
		var ev wire.QuestionRequest
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID
		a.streamToWeb(ev.SessionID, wire.TypeQuestionReq, ev)
		// 结构化提问本身就是可信 input 阻塞信号；先落会话态，后续 daemon 的同义
		// session.blocked 只会幂等收敛，不会再生成第二条提醒。
		a.observePromptEpisode(ev.SessionID, true)
		if changed, _ := a.sessions.SetBlockedTransition(ev.SessionID, true, "request_user_input"); changed {
			_ = a.publishCurrentPhase(ev.SessionID)
			a.broadcastFleet()
		}
		// 站内、WS 乐观条目与锁屏推送共用固定 input 文案；动态问题正文只留在会话卡片。
		if sess, sessionOK := a.sessions.Get(ev.SessionID); sessionOK {
			if recipient, ok, recipientErr := a.sessionNotificationRecipient(sess); recipientErr == nil && ok {
				a.emitSessionAttention(recipient, sess, AttentionInput, "question.request", ev.ReqID)
			}
		}

	case wire.TypeReviewRequest:
		// agent 主动评审：落 pending → 会话流出卡 → 锁屏推送 → 等待灯亮。
		// 不进审批 Inbox（同 question：不是 allow/deny 待批操作，答案经 review.response 回流）。
		var ev wire.ReviewRequest
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID // 以连接登记身份为准（daemon 自报仅审计留证）
		if ev.TimeoutMs > 0 {
			exp := time.Now().Add(time.Duration(ev.TimeoutMs) * time.Millisecond)
			ev.ExpiresAt = &exp // relay 钟推算（web 据此倒计时，免 daemon/web 钟偏斜）
		}
		sess, sessionOK := a.sessions.Get(ev.SessionID)
		agent := ""
		if sessionOK {
			agent = sess.Agent
		}
		now := time.Now().UTC()
		ev.CreatedAt = &now
		if sessionOK {
			if a.routeDaemonMemberReview(machineID, sess, ev) {
				return
			}
		}
		// F13：落成持久待决项（行动执行体的一次性调用走行动收件箱，不在这里）。会话里的智能体
		// 问的事挂在用户的待决队列里，直到用户答复、撤回或到期——不再随发起方的等待窗消失。
		if sessionOK && !isHeadlessLeadReqID(ev.SessionID) {
			if owner, owned, ownerErr := lookupMachineOwner(a.authn, machineID); ownerErr == nil && owned {
				recordCtx, cancel := context.WithTimeout(frameCtx, 5*time.Second)
				if _, _, err := a.recordReviewDecision(recordCtx, owner, ev, "", attentionSessionLabel(a.withDisplayTitle(sess))); err != nil {
					a.log.Warn("relay: 待决项落库失败（本次只在内存里等）",
						zap.String("machine", machineID), zap.String("reqId", ev.ReqID), zap.Error(err))
				}
				cancel()
			}
		}
		a.reviews.Add(ev, agent)
		a.audit.Log(AuditEntry{
			Kind: AuditReviewRequest, MachineID: machineID, SessionID: ev.SessionID,
			Actor: "agent", Detail: textx.TruncForAudit(ev.Question),
		})
		a.streamToWeb(ev.SessionID, wire.TypeReviewRequest, ev)
		// 评审正文不进通知；同一固定 copy 同时用于站内、WS 与锁屏推送。
		if sessionOK {
			if recipient, ok, recipientErr := a.sessionNotificationRecipient(sess); recipientErr == nil && ok {
				a.emitSessionAttention(recipient, sess, AttentionReview, "review.request", ev.ReqID)
			}
		} else if isHeadlessLeadReqID(ev.SessionID) {
			// 无人值守执行体问人，走的不是会话那条路。
			//
			// 它是一次性调用，压根没有会话——MCP 桥在 sessionId 里填的是 `hl_…` reqId
			// （mcp_stdio.go 的 writeMCPHello 明写了这件事，并说「relay 侧按前缀分派身份解析」）。
			// 而这里此前只做了 sessions.Get()：查不到 → 推给一个不存在的会话流 → 上面那个
			// `if sessionOK` 再把通知挡掉。**问了，但那一问从设计上就到不了任何人眼前。**
			//
			// 2026-08-28 实际运行验证（行动 ap_4bfc3dd7 的 n8）：等满 10 分钟超时后放弃收口，
			// 整场 1 小时 23 分的产出停在最后一步，远端一个字节都没变。
			go a.askActionAboutWorkerReview(ev)
		}
		a.broadcastFleet()

	case wire.TypeReviewCancel:
		// 发起方撤销（超时 / 会话结束）：清 pending + 通知各端收卡（不留幽灵卡）+ 熄灯。
		var ev wire.ReviewCancel
		if f.Decode(&ev) != nil {
			return
		}
		// 持久待决项不认等待窗到点的撤销：新 daemon 本就不发，这里再挡一次乱序 / 重放。
		if pending, ok := a.reviews.Peek(ev.ReqID); ok && pending.Req.Persistent {
			break
		}
		if owner, owned, ownerErr := lookupMachineOwner(a.authn, machineID); ownerErr == nil && owned {
			// 老 daemon 的等待窗到点：待决项记为 expired（没有答复，不是拒绝）。
			recordCtx, cancel := context.WithTimeout(frameCtx, 5*time.Second)
			_, expired, _ := a.decisions.ResolveDecision(recordCtx, owner, ev.ReqID, decisionExpired, "", decisionByRelay, "wait_window", time.Now())
			if d, found, _ := a.decisions.GetDecision(recordCtx, owner, ev.ReqID); found {
				a.broadcastDecision(owner, d)
				if expired {
					a.settleTodosForDecision(recordCtx, owner, d)
				}
			}
			cancel()
		}
		if p, ok := a.reviews.Drop(ev.ReqID); ok {
			status := wire.ReviewStatusCancelled
			if ev.Reason == "timeout" {
				status = wire.ReviewStatusTimeout
			}
			a.streamToWeb(p.Req.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
				ReqID: ev.ReqID, SessionID: p.Req.SessionID, Status: status,
			})
			a.broadcastFleet()
			// 执行体不等了：收件箱里那条提问随即作废，行动不再为它停着。
			a.voidWorkerReviewQuestion(ev.ReqID, p.Req.SessionID, ev.Reason)
		}

	case wire.TypeReviewDelivered:
		// 已结束的待决项在发问会话里送到了哪儿（只记账与审计，不改结论）。
		var ev wire.ReviewDelivered
		if f.Decode(&ev) != nil || ev.ReqID == "" {
			return
		}
		if strings.HasPrefix(ev.ReqID, legacyNoticePrefix) {
			a.noteLegacyNoticeDelivered(machineID, ev)
			return
		}
		a.noteDecisionDelivered(machineID, ev)

	case wire.TypeTermInputResult:
		var ev wire.TermInputResult
		if f.Decode(&ev) == nil {
			a.noteWebTermInputResult(machineID, ev)
		}

	case wire.TypeTermMenuResult:
		var ev wire.TermMenuResult
		if f.Decode(&ev) == nil {
			a.noteDaemonTermMenuResult(machineID, ev)
		}

	case wire.TypeConvAnswerResult:
		var ev wire.ConvAnswerResult
		if f.Decode(&ev) == nil {
			a.noteDaemonConvAnswerResult(machineID, ev)
		}

	case wire.TypeTermQueueWithdrawResult:
		var result wire.TermQueueWithdrawResult
		if f.Decode(&result) == nil {
			a.noteQueueWithdrawResult(machineID, result)
		}
	case wire.TypeTermDelivered:
		var res wire.TermDelivered
		if f.Decode(&res) == nil {
			if strings.HasPrefix(res.DeliveryID, noticeBatchPrefix) {
				if s, ok := a.daemonSessionForEvent(machineID, res.SessionID, wire.TypeTermDelivered); ok && isACPSession(s) {
					a.noteACPMemberNoticeReceipt(s, res)
					return
				}
			}
			a.deliveryReceipts.enqueue(a, machineID, res)
		}
	case wire.TypeMemberNoticeReceipt:
		var ev wire.MemberNoticeReceipt
		if f.Decode(&ev) == nil {
			a.noteMemberNoticeReceipt(machineID, ev)
		}
	case wire.TypeSessionQuiet:
		var ev wire.SessionQuiet
		if f.Decode(&ev) == nil {
			a.noteMemberQuiet(machineID, ev)
		}
	case wire.TypeSessionBlocked:
		// 会话阻塞信号：翻转态落会话槽 → 等待灯亮/熄；false→true 同时发待输入/授权推送。
		var ev wire.SessionBlocked
		if f.Decode(&ev) != nil {
			return
		}
		sess, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionBlocked)
		if !ok {
			return
		}
		if a.dshEndedGateDrops(machineID, ev.SessionID, wire.TypeSessionBlocked) {
			return
		}
		if ev.Source == "turn-ended" && ev.Blocked {
			return // Stop can only clear a wait.
		}
		a.observePromptEpisode(ev.SessionID, ev.Blocked)
		if changed, becameBlocked := a.sessions.SetBlockedTransition(ev.SessionID, ev.Blocked, ev.Tool); changed {
			_ = a.publishCurrentPhase(ev.SessionID)
			a.broadcastFleet()
			if !becameBlocked {
				a.nativeQuestionWaits.Delete(ev.SessionID)
				a.emitLoopEvent(a.loopOwnerOf(sess), "session.resumed", &sess, "", "", map[string]any{"reason": "input", "source": ev.Source}, "")
			}
			if becameBlocked {
				if recipient, visible, recipientErr := a.sessionNotificationRecipient(sess); recipientErr == nil && visible {
					a.emitSessionAttention(recipient, sess, attentionKindForBlockedTool(ev.Tool), notify.TypeSessionBlocked, "")
				}
				// 执行智能体卡住时，领队也要知道——它派出去的活停在等人上了。
				a.emitWorkerBlocked(sess)
				// 派它的智能体（或任何在等它的协调会话）也要能被叫醒。
				if (sess.Vendor == "codex" && ev.Tool == "request_user_input" && ev.Source == "codex-osc9") || (sess.Vendor == "claude-code" && ev.Tool == "AskUserQuestion") {
					// poll-ok: 主信号是提问卡的结构化帧（到了就取消）；这里只给从不出结构化帧的面板留一次兜底。
					a.deferQuestionWaiting(sess, ev)
				} else {
					a.noteLoopSessionWaiting(sess, loopWaitingReason(ev.Tool), ev)
				}
			}
		}

	case wire.TypeSessionModelSignal:
		var signal wire.SessionModelSignal
		if f.Decode(&signal) != nil {
			return
		}
		if sess, ok := a.daemonSessionForEvent(machineID, signal.SessionID, wire.TypeSessionModelSignal); ok {
			if err := a.noteSessionModelSignal(frameCtx, sess, signal); err != nil {
				a.log.Warn("model signal persistence failed", zap.Error(err))
			}
		}

	case wire.TypeTurnDone:
		// 一个 turn 完成：会话**仍存活**（agent 进程常驻、可接下一句）。只落事件流 + 直播给
		// web（web 据此结束本轮流式、保持可输入），**不**调 sessions.Done()、不置 EndedAt
		// ——会话结束唯由进程真死 / kill 的 TypeSessionDone 触发。
		var ev wire.TurnDone
		if f.Decode(&ev) != nil {
			return
		}
		unlockLifecycle := a.lockSessionLifecycle(ev.SessionID)
		defer unlockLifecycle()
		sess, sessionOK := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeTurnDone)
		if !sessionOK {
			return
		}
		if !a.phaseFrameAllowed(machineID, ev.SessionID, phaseFrameRunID(f), wire.TypeTurnDone) {
			return
		}
		if !phaseTurnMatches(sess, ev.Generation) {
			// legacy 顶替之后（或 relay 重启后又起了新轮），旧代际的迟到 done 仍是一条真实发生过的完成：
			// 保留 PH 之前的行为——带着它自己的代际写进历史并直播，但不动阶段（I1：不得结束新一轮），
			// 也不发通知（那一轮已经被新一轮顶替）。
			if sess.PhaseLegacy && a.consumeArbiterTurnGeneration(machineID, ev) {
				a.streamToWeb(ev.SessionID, wire.TypeTurnDone, ev)
			}
			return
		}
		// generation 必须为空（旧 daemon）或确为 relay 给该 session 签发的值。合法完成可晚于
		// session.done / relay 重启到达：重启后会从已持久化 turn.started 历史恢复已知性。
		if !a.consumeArbiterTurnGeneration(machineID, ev) {
			a.log.Warn("忽略未由 relay 签发的 turn.done generation",
				zap.String("machine", machineID), zap.String("session", ev.SessionID))
			return
		}
		if err := a.phaseTurnDone(ev); err != nil {
			a.log.Warn("relay: 保存对话状态失败", zap.Error(err))
			return
		}
		a.invalidateReadinessForTurn(machineID, ev)
		a.resolveUnconfirmedOnIdle(machineID, ev.SessionID)
		a.hnHostTurnEnded(ev.SessionID)
		a.streamToWeb(ev.SessionID, wire.TypeTurnDone, ev)
		// 留下这一轮的过程：只对行动的执行智能体开，普通会话维持现状。
		// 验收时最需要的正是「它当时试了什么、为什么改主意」，而那段此前只活在直播通道里。
		a.recordWorkerTurn(sess, ev.Generation, ev.Message, ev.Code)
		// 执行智能体这一轮停了：不论它有没有交报告，领队都该被叫醒去看一眼，而不是等满超时。
		// 事件本身幂等，已交报告的那一轮领队也只是多收到一条「它停了」的事实。
		a.emitWorkerTurnIdle(sess, ev.Generation)
		if err := a.storeLoopTurnDone(frameCtx, sess, ev.Generation, ev.Message, ev.ModelStop, turnDoneSucceeded(ev), ev.Background...); err != nil {
			a.log.Warn("turn policy persistence failed", zap.Error(err))
		}
		if ev.ModelStop != nil {
			return
		}
		// 纵深守门：daemon 已用短仲裁窗让 blocked 优先；relay 再按当前会话态挡一次乱序/旧 daemon，
		// 避免同一 outcome 同时出现“完成”和“等你”两条推送。事件流仍保留，web 可正常收束流式态。
		if sess.Blocked {
			return
		}
		// 完成结果三路同源：①通知中心持久化；②notification.new 让在线网页即时 toast/角标；
		// ③锁屏 push-gateway 给移动端。站内写失败不阻断移动推送，反之亦然。
		if owner, ok, recipientErr := a.sessionNotificationRecipient(sess); recipientErr != nil {
			a.log.Warn("relay: turn.done 通知收件人查询失败，legacy 路径跳过本次通知",
				zap.String("session", ev.SessionID), zap.Error(recipientErr))
		} else if ok && !a.memberQuietUnderHost(sess) {
			ctx, cancel := context.WithTimeout(frameCtx, 3*time.Second)
			a.emitTurnDone(ctx, owner, sess, ev.Generation, ev.Message)
			// legacy 路也先落站内态再决定手机推送。网页在线时该条目落库即已读；若它已被
			// 用户读掉，同一 dedupe key 也会抑制推送。查询失败时 fail-closed，避免把可能
			// 已读的消息重新吵到手机；reliable 新路径由 durable outbox 负责重试。
			push := turnDonePushEvent(owner, ev.SessionID, ev.Generation, "", ev.Message)
			suppressed, suppressErr := a.terminalPushSuppressedByRead(ctx, push)
			if suppressErr != nil {
				a.log.Warn("relay: legacy turn.done 查询已读态失败，跳过手机推送",
					zap.String("session", ev.SessionID), zap.Error(suppressErr))
			} else if !suppressed {
				a.pushTurnDone(owner, ev.SessionID, ev.Generation, ev.Message)
			}
			cancel()
		}

	case wire.TypeSessionAITitle:
		// Claude transcript 与 Codex 取名线程提供 AI 标题。仍是自动名时以最新为准，写入才广播。
		var ev wire.SessionAITitle
		if f.Decode(&ev) != nil {
			return
		}
		if owner, ok := a.sessions.MachineOf(ev.SessionID); !ok || owner != machineID {
			return // 只认会话所属机器报的名字（ 与菜单同一条来源守门）
		}
		applied := false
		var persistErr error
		if ev.Explicit {
			// 用户在 CLI 里亲自改的名（Codex /rename）：与网页手改同级，最新一次为准。
			applied, persistErr = a.sessions.SetCLITitle(ev.SessionID, ev.Title)
		} else {
			applied, persistErr = a.sessions.SetAITitle(ev.SessionID, ev.Title)
		}
		if persistErr != nil {
			a.reportSessionPersistenceFailure(machineID, ev.SessionID, persistErr)
			return
		}
		if applied {
			a.broadcastFleet()
		}

	case wire.TypeSessionDone:
		var ev wire.SessionDone
		if f.Decode(&ev) != nil {
			return
		}
		unlockMachine := a.lockMachineLifecycle(machineID)
		unlockLifecycle := a.lockSessionLifecycle(ev.SessionID)
		triggerUpgrade := false
		defer func() {
			unlockLifecycle()
			if triggerUpgrade {
				a.maybeDispatchDeferredUpgradeLocked(machineID)
			}
			unlockMachine()
			if a.refreshMachineUpdateSnapshot(machineID, time.Now()) {
				a.broadcastFleet()
			}
		}()
		sess, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionDone)
		if !ok {
			return
		}
		if !a.phaseFrameAllowed(machineID, ev.SessionID, phaseFrameRunID(f), wire.TypeSessionDone) {
			return
		}
		// 幂等守门：已 Ended 会话的 done 回执直接吞掉——典型来源是重连对账下发
		// kill 后 daemon 回的 session.done(killed)。不守门会把历史终态改写（Code machine_offline→killed、
		// EndedAt 重置 now）、向 web 重播早已结束会话的 session.done、双计 opsEventSessionEnd。
		if sess.EndedAt != nil {
			a.tidyNoteDaemonDone(ev.SessionID) // 结束行动延后收起：补发 kill 的回执到了，进程确已结束
			a.log.Debug("忽略已结束会话的 done 回执（幂等，多半是孤儿 kill 回响）",
				zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.String("code", ev.Code))
			return
		}
		// Save the lifecycle transition before every external/internal side effect.
		// A failed sessions write must leave the hot row running so reconciliation can
		// retry one incarnation instead of finalizing a phantom EndedAt/key.
		transitioned, _, endErr := a.sessions.DoneDurable(ev.SessionID, ev.Code, ev.Resumable)
		if endErr != nil {
			a.log.Error("relay: session.done 持久化失败，保留运行态等待重试",
				zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(endErr))
			return
		}
		if !transitioned {
			return
		}
		if err := a.fenceFailedMemberStart(frameCtx, machineID, ev.SessionID); err != nil {
			a.log.Warn("relay: 会话结束后未能释放启动占位", zap.String("session", ev.SessionID), zap.Error(err))
		}
		_ = a.publishCurrentPhase(ev.SessionID)
		ended, exists := a.sessions.Get(ev.SessionID)
		if !exists || ended.EndedAt == nil {
			a.log.Error("relay: session.done durable transition 后会话终态缺失",
				zap.String("machine", machineID), zap.String("session", ev.SessionID))
			return
		}
		a.settleLegacyInitial(ev.SessionID, true)
		a.sessionQuestions.Delete(ev.SessionID)
		a.nativeQuestionWaits.Delete(ev.SessionID)
		if a.isPermissionSwitching(ev.SessionID) {
			if err := a.convergeEndedSession(ended, ev.Message); err != nil {
				a.log.Warn("会话换档时保存旧进程结束记录失败", zap.Error(err))
			}
			a.broadcastFleet()
			return
		}
		a.stagedSessionEnded(ev.SessionID) // 暂存里留着的标「没送到」，不再接受改动
		a.handleActionSessionEnded(ended)
		a.hnRecipientEnded(ended.ID)
		a.observeSessionEnded(ended)
		a.noteLoopSessionEnded(ended)
		ctx, cancel := context.WithTimeout(frameCtx, 10*time.Second)
		finalizeErr := a.ensureSessionFinalization(ctx, ended, ev.Code, notifySessionOwner)
		cancel()
		if finalizeErr != nil {
			a.log.Error("relay: session.done finalization intent 未落库，等待对账重试",
				zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(finalizeErr))
			return
		}
		if convergeErr := a.convergeEndedSession(ended, ev.Message); convergeErr != nil {
			a.log.Error("relay: session.done 历史/清理收敛失败，等待对账重试",
				zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.Error(convergeErr))
			return
		}
		triggerUpgrade = true
		// session_end 运营上报与尾流量已经交给 durable finalization outbox；外部
		// ops/计费故障不会阻塞 daemon lifecycle，也不会在 relay crash 后漏/重记。
		// convergeEndedSession 已把确定性 session.done 历史 durable 后再发布，并收口
		// review/attach/delegation/viewer；agent 空闲态由该次 fleet 广播派生。

	case wire.TypeUsageDelta:
		// turn 进行中的增量用量：富 live status 的实时 ↓token。
		// **只直播、不落会话流**——它是高频过场态（每段 message_delta 一条），落库会膨胀 transcript
		// 且回放时显陈旧的中途数字（收尾总量由 turn.done.usage 落库回放，已足够）。
		var ev wire.UsageDelta
		if f.Decode(&ev) != nil {
			return
		}
		if df, e := wire.NewFrame(wire.TypeUsageDelta, ev); e == nil {
			a.broadcastSessionEvent(ev.SessionID, df)
		}

	case wire.TypeTermOutput:
		// 真 TUI 镜像的终端字节：**只直播、不落库**（对标 usage.delta）——终端是有状态
		// 序列，半路回放=花屏；按会话 owner 定向直播实时流，重连补屏走 daemon 终端回滚缓冲（M1 的 term.snapshot）。
		var ev wire.TermOutput
		if f.Decode(&ev) != nil {
			return
		}
		sess, allowed := a.daemonSessionForLateFrame(machineID, ev.SessionID, wire.TypeTermOutput)
		if !allowed {
			return
		}
		// 流量计量（计价底座）：base64 下行路（旧 daemon / 未协商二进制）。len*3/4 ≈ base64 解码后的原始终端
		// 字节（口径与二进制路的 payload 一致）；padding 误差 0-2 字节，对计价无意义。
		//
		// JSON 回落也必须走 BroadcastPTYOutput：它同时实施 owner/scope、term.watch
		// 与端到端在途上限。旧实现走 broadcastSessionEvent，未打开会话的 base64
		// term.output 仍会灌入 64 槽可靠队列，使本次「建连空 watch」止血在回落路失效。
		if sess.Running && a.hub.SessionHasViewer(ev.SessionID, func(actor string) bool {
			return a.sessionAccessibleTo(actor, ev.SessionID)
		}) {
			a.traffic.AddDown(ev.SessionID, machineID, len(ev.DataB64)*3/4)
		}
		raw, err := base64.StdEncoding.DecodeString(ev.DataB64)
		if err != nil {
			return
		}
		binEnc := wire.EncodeTermOutputBinary(ev.SessionID, ev.Seq, raw)
		a.hub.BroadcastPTYOutput(ev.SessionID, ev.Seq, binEnc, func() (wire.Frame, bool) {
			df, err := wire.NewFrame(wire.TypeTermOutput, ev)
			return df, err == nil
		}, func(actor string) bool { return a.sessionAccessibleTo(actor, ev.SessionID) })

	case wire.TypeTermSnapshotResp:
		// 真 TUI 重连补屏回包：同 term.output **只直播不落库**，按会话 owner 定向给请求的 web。
		var ev wire.TermSnapshotResponse
		if f.Decode(&ev) != nil {
			return
		}
		// 旧版 daemon 回的还是原样屏幕：进云鸢之后、转发给网页和读屏工具之前统一脱敏（牵线 KR-SNAP）。
		if ev.DataB64 != "" {
			if ev.DataB64 = redactSnapshotB64(ev.DataB64); ev.DataB64 == "" {
				return
			}
		}
		if a.finishSessionToolSnapshot(machineID, ev) {
			return // 只是云鸢自己读输出序号（补报），不往网页重放快照，免得正在看的人屏幕闪一下
		}
		if df, e := wire.NewFrame(wire.TypeTermSnapshotResp, ev); e == nil {
			a.broadcastSessionEvent(ev.SessionID, df)
		}

	case wire.TypeTermQuestions:
		var ev wire.TermQuestions
		if f.Decode(&ev) != nil {
			return
		}
		s, found := a.sessions.Get(ev.SessionID)
		if !found || s.MachineID != machineID || !s.Running || !s.TUI || ev.Count < 0 || ev.Count > 64 || len(ev.Questions) > ev.Count || (ev.Count > 0) != (ev.BatchID != "") {
			return
		}
		if len(ev.BatchID) > 160 || len(ev.OpenKeys) > 1 || !validSessionQuestionText(ev) || (ev.Card != nil && (len(ev.Card.WaitID) > 160 || len(ev.Card.Phase) > 32)) {
			return
		}
		if len(ev.OpenKeys) == 1 && ev.OpenKeys[0] != "shift_left" {
			return
		}
		if a.dshEndedGateDrops(machineID, ev.SessionID, wire.TypeTermQuestions) {
			return
		}
		if err := a.noteSessionQuestions(ev); err != nil {
			a.reportSessionPersistenceFailure(machineID, ev.SessionID, err)
		}

	case wire.TypeSessionWaits:
		a.acceptWaitSnapshot(machineID, f)

	case wire.TypeConvEvent, wire.TypeConvSnapshot:
		a.forwardConversation(machineID, f)

	case wire.TypeConvEdit:
		a.replyConversationEdit(machineID, f)

	case wire.TypeConvSubtaskProcess:
		a.replyConversationSubtask(machineID, f)

	case wire.TypeSessionResumeCheckResult:
		// 「还能不能接上」的现查结果：只还给发起请求的那次打开。
		a.replySessionResumeCheck(f)

	case wire.TypeSessionShells:
		var ev wire.SessionShells
		if f.Decode(&ev) != nil {
			return
		}
		conn, connected := a.hub.DaemonConn(machineID)
		if !connected || !conn.sessionShellsCap {
			return
		}
		sess, allowed := a.daemonSessionForLateFrame(machineID, ev.SessionID, wire.TypeSessionShells)
		if !allowed || wire.VendorOf(sess.Vendor) != "claude-code" {
			return
		}
		if !a.phaseFrameAllowed(machineID, ev.SessionID, ev.RunID, wire.TypeSessionShells) {
			return
		}
		if a.sessions.SetBackgroundShells(ev.SessionID, ev.Shells) {
			_ = a.publishCurrentPhase(ev.SessionID)
			if ev.Shells == 0 {
				a.maybeDispatchDeferredUpgrade(machineID)
			}
		}
	case wire.TypeConvSubtasks:
		var summary wire.ConvSubtaskSummary
		if f.Decode(&summary) != nil {
			return
		}
		conn, connected := a.hub.DaemonConn(machineID)
		if !connected || !conn.convSubtaskCap {
			return
		}
		if _, allowed := a.daemonSessionForLateFrame(machineID, summary.SessionID, wire.TypeConvSubtasks); !allowed {
			return
		}
		a.sessions.SetSubtaskSummary(summary)
	case wire.TypeConvTurn:
		// 一轮的边界（不论有没有网页在看都会报）：只认会话所属机器报的。
		var ev wire.ConvTurn
		if f.Decode(&ev) != nil || ev.TurnKey == "" {
			return
		}
		if owner, ok := a.sessions.MachineOf(ev.SessionID); !ok || owner != machineID {
			return
		}
		if a.dshEndedGateDrops(machineID, ev.SessionID, wire.TypeConvTurn) {
			return // 已结束的 DSH 会话：旧对象迟到的轮边界不再处理
		}
		a.log.Debug("relay: 对话一轮边界", zap.String("session", ev.SessionID), zap.String("turn", ev.TurnID), zap.String("state", ev.State))
		if ev.State == wire.ConvTurnRunning {
			a.settleLegacyInitial(ev.SessionID, false)
		}
		if ev.State == wire.ConvTurnDone || ev.State == wire.ConvTurnInterrupted || ev.State == wire.ConvTurnEnded {
			a.interruptEndedAt.Store(ev.SessionID, time.Now())
			a.sessions.turnWatch.signal(ev.SessionID)
			a.resolveUnconfirmedOnIdle(machineID, ev.SessionID)
		}
		if ev.State == wire.ConvTurnInterrupted {
			// 这一轮被停下了：已经并进去、还没被读到的项落终态；等这一轮结束的项不动。
			a.failInterruptedJoins(ev.SessionID)
		}
		// 排队条出队不在这里：它只跟会话阶段的一轮结束走（phaseTurnDone → stagedOnTurnDone，I2）。
		if a.refreshMachineUpdateSnapshot(machineID, time.Now()) {
			a.broadcastFleet()
		}

	case wire.TypeConvShape:
		// 按会话所属机器核对诊断来源。
		var ev wire.ConvShape
		if f.Decode(&ev) != nil {
			return
		}
		if owner, ok := a.sessions.MachineOf(ev.SessionID); !ok || owner != machineID {
			return
		}
		a.sessions.NoteConvShape(ev.SessionID, ev)
		a.log.Warn("relay: 对话记录形态不符", zap.String("session", ev.SessionID), zap.String("vendor", ev.Vendor), zap.String("version", ev.Version),
			zap.String("recordType", ev.RecordType), zap.String("field", ev.Field), zap.Bool("fatal", ev.Fatal), zap.Int("count", ev.Count))

	case wire.TypeTermMenu:
		// CLI 选项菜单旁路探测帧：同 term.output **只直播不落库**，按会话 owner / scope
		// 定向给 web（broadcastSessionEvent 内置 sessionAccessibleTo 过滤，grantee 收不到 grant 外会话菜单）。
		var ev wire.TermMenu
		if f.Decode(&ev) != nil {
			return
		}
		if owner, ok := a.sessions.MachineOf(ev.SessionID); !ok || owner != machineID {
			return // 只认会话所属机器报的菜单（与 turn.done 等同一条来源守门）
		}
		a.noteSessionMenu(ev)
		if df, e := wire.NewFrame(wire.TypeTermMenu, ev); e == nil {
			a.broadcastSessionEvent(ev.SessionID, df)
		}

	case wire.TypeTermSnapshotPersist:
		// TUI 会话结束时的最终屏快照：daemon 在 emitDone 前发，relay **持久化到会话
		// 记录**（Session.TermSnapshot 列，跨 relay 重启幸存）。会话即将结束、daemon 即将退——web 之后
		// 点开这条 ended TUI 会话无人可再请求 snapshot，relay 把这帧随 session.history 回灌成
		// term.snapshot.response 给 web 渲染最终画面（取代空白）。不直播实时流（结束态才有意义）。
		var ev wire.TermSnapshotPersist
		if f.Decode(&ev) != nil {
			return
		}
		if _, allowed := a.daemonSessionForLateFrame(machineID, ev.SessionID, wire.TypeTermSnapshotPersist); !allowed {
			return
		}
		if err := a.sessions.SetTermSnapshot(ev.SessionID, ev.DataB64, ev.LastSeq); err != nil {
			a.reportSessionPersistenceFailure(machineID, ev.SessionID, err)
		}

	case wire.TypeSessionLastCommand:
		var ev wire.SessionLastCommand
		if f.Decode(&ev) == nil && a.sessions.applyDaemonLastCommand(machineID, ev.SessionID, ev.LastCommand) {
			a.broadcastFleet()
		}

	case wire.TypeSessionUsage, wire.TypeSessionContext, wire.TypeSessionRuntimeOptions,
		wire.TypeSessionEffortState, wire.TypeSessionMCPState, wire.TypeSessionSyncState:
		a.handleSessionTelemetry(machineID, f)

	case wire.TypeSessionSwitchResult:
		a.handleSwitchResult(machineID, f)

	case wire.TypeTodoUpdate:
		// agent 结构化任务清单更新：每次全量当前清单。落会话流 + 直播
		// （清单是有意义的会话态，值得回放——已结束会话回看仍见最终清单）。web 收到即整张替换渲染。
		var ev wire.TodoUpdate
		if f.Decode(&ev) != nil {
			return
		}
		a.streamToWeb(ev.SessionID, wire.TypeTodoUpdate, ev)

	case wire.TypeError:
		var ev wire.ErrorEvent
		if f.Decode(&ev) != nil {
			return
		}
		a.streamToWeb(ev.SessionID, wire.TypeError, ev)

	case wire.TypeSessionError:
		// 子进程「会话没起来 / 异常退出」上行。补全 machineId（关联发起动作），
		// 按 machineId 路由广播给 web（起会话失败时 sessionId 可能为空，不进会话流缓存）。
		var ev wire.SessionError
		if f.Decode(&ev) != nil {
			return
		}
		if a.notePermissionSwitchKillFailure(machineID, ev.SessionID, ev.RequestID, ev.Code) {
			return
		}
		// 旧版本 daemon 对「输入没送到」仍会推 session.error：这不是会话级错误，既不写进会话历史也不广播
		// （新版本 daemon 已改成只回一条不落库的失败回执，由 forwardUnsolicitedTermInputFailure 送给敲键的那一页）。
		if ev.Code == "input_unavailable" || ev.Code == "input_queue_full" {
			return
		}
		a.botACPStartFailed(machineID, ev.RequestID)
		if ev.Code == "conversation_detached" {
			if _, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionError); !ok {
				return
			}
			ev.MachineID = machineID
			if frame, err := wire.NewFrame(wire.TypeSessionError, ev); err == nil {
				a.broadcastSessionEvent(ev.SessionID, frame)
			}
			return
		}
		if ev.SessionID != "" {
			if current, found := a.sessions.Get(ev.SessionID); found && (current.MachineID != machineID || current.Phase == wire.PhasePreparing && current.PendingResumeRequestID != "" && current.PendingResumeRequestID != ev.RequestID) {
				phaseRejectedEvents.WithLabelValues("resume_request_mismatch").Inc()
				return
			}
		}

		if ev.SessionID != "" {
			unlock := a.lockSessionLifecycle(ev.SessionID)
			current, found := a.sessions.Get(ev.SessionID)
			if ev.RunID != "" && (!found || current.RunID != ev.RunID || current.MachineID != machineID) {
				unlock()
				a.log.Debug("忽略非当前运行的 session.error", zap.String("session", ev.SessionID), zap.String("run", ev.RunID))
				return
			}
			entry := a.resumeRuns.get(ev.SessionID, current.RunID)
			runCancelCap := entry.runCancelCap
			if conn, connected := a.hub.DaemonConn(machineID); connected {
				runCancelCap = conn.runCancelCap
			}
			if entry.state != resumeRunUnknown && runCancelCap {
				show := current.Phase == wire.PhasePreparing && current.EndedAt == nil
				if show {
					a.sessions.SetResumeFailure(ev.SessionID, ev.Code)
				}
				unlock()
				if show {
					ev.MachineID = machineID
					if frame, err := wire.NewFrame(wire.TypeSessionError, ev); err == nil {
						frame.MachineID = machineID
						frame.Seq = a.sessions.Append(ev.SessionID, frame)
						a.broadcastSessionEvent(ev.SessionID, frame)
					}
					a.broadcastFleet()
				}
				return
			}
			unlock()
		}
		ev.MachineID = machineID
		if ev.SessionID != "" && sessionErrorIsNotice(ev.Code) {
			// 应用工具降级只是提示：对话照常在跑。daemon 在 session.ready 之后紧跟着发它，而 ready 走持久化收件箱、
			// 这一帧同步处理，常常先到——此时对话仍是「准备中」，若照起会话失败收口，就会把首条判成失败，
			// 不把首条放在启动参数里的智能体（codex）便永远收不到首条任务。
			if ef, e := wire.NewFrame(wire.TypeSessionError, ev); e == nil {
				ef.MachineID = machineID
				ef.Seq = a.sessions.Append(ev.SessionID, ef)
				a.broadcastSessionEvent(ev.SessionID, ef)
			}
			return
		}
		if current, found := a.sessions.Get(ev.SessionID); ev.RunID == "" && found && current.Phase == wire.PhasePreparing {
			a.sessions.SetResumeFailure(ev.SessionID, ev.Code)
		}
		if ev.RequestID != "" {
			a.failPhaseStart(machineID, ev.RequestID, ev.Code)
			a.notifyDeviceShellStart(machineID, ev.RequestID, "", orDefault(ev.Code, "start_failed"))
			a.failInitialStarts(context.Background(), machineID, ev.RequestID, startDeliveryReason(ev.Code))
			if sid, ok := plannedSessionIDOfStartRequest(ev.RequestID); ok && (ev.SessionID == "" || ev.SessionID == sid) {
				ctx, cancel := context.WithTimeout(frameCtx, 10*time.Second)
				err := a.fenceFailedMemberStart(ctx, machineID, sid)
				cancel()
				if err != nil {
					a.log.Warn("relay: 启动失败后未能释放成员占位", zap.String("session", sid), zap.Error(err))
				}
			}
		}
		if a.actionStarts != nil {
			if pending, found := a.actionStarts.take(ev.RequestID); found {
				a.failActionStart(pending)
			}
		}
		if ev.Code == "initial_prompt_failed" && ev.SessionID != "" {
			if session, found := a.sessions.Get(ev.SessionID); found {
				a.failActionInitialPrompt(session)
			}
		}
		if ev.SessionID == "" {
			// A routed session.start has reached a terminal spawn failure without ever
			// creating a session ID. Release its reservation and re-evaluate a deferred
			// upgrade; otherwise one failed start could pin this machine indefinitely.
			a.upgradeScheduler.completeStart(machineID)
			a.maybeDispatchDeferredUpgrade(machineID)
		}
		// resume 在途标记随该会话的错误回流即清（resume 失败诚实报因 / 会话异常——
		// 不该继续压制重连对账的孤儿 kill 收口）。非 resume 场景的 session.error 清标记无副作用（标记不存在）。
		if ev.SessionID != "" {
			// 结束态、在途标记与 pending 续接号在同一把 lifecycle 锁内一起收口：等结束态醒来的换档编排
			// 接着调 reopenSessionAs 时要先拿这把锁，不会看到「已结束但仍在续接」的半截状态。
			unlockLifecycle := a.lockSessionLifecycle(ev.SessionID)
			current, found := a.sessions.Get(ev.SessionID)
			if found && (current.MachineID != machineID || ev.RunID != "" && current.RunID != ev.RunID) {
				unlockLifecycle()
				return
			}
			failStarting := a.closeFailedResumeLocked(machineID, ev.SessionID, ev.RequestID, ev.Code, false)
			if ended, ok := a.sessions.Get(ev.SessionID); ok && ended.EndedAt != nil {
				a.resumeRuns.closeWithoutDone(ended.ID, ended.RunID)
			}
			unlockLifecycle()
			if failStarting {
				a.failStartingDeliveries(ev.SessionID, "resume_not_started")
			}
		}
		// 起会话结果闩：同一 requestId 已经广播过成功证据，后来这条起会话类错误
		// 不再广播给网页（状态收口照旧），只记日志与指标。先失败后成功不受影响（成功那条在 started 分支）。
		suppressWeb := a.startOutcomes.sawStarted(ev.RequestID)
		if previous := a.startOutcomes.note(ev.RequestID, startOutcomeError); previous == startOutcomeStarted {
			suppressWeb = true
			if a.metrics != nil {
				a.metrics.startOutcomeFlip.WithLabelValues("started_then_error").Inc()
			}
			a.log.Warn("relay: 同一 requestId 已广播过成功，后来的起会话错误不再广播",
				zap.String("machine", machineID), zap.String("session", ev.SessionID),
				zap.String("request", ev.RequestID), zap.String("code", ev.Code))
		}
		if ef, e := wire.NewFrame(wire.TypeSessionError, ev); e == nil {
			ef.MachineID = machineID
			if ev.SessionID != "" {
				// 已诞生会话的异常退出：缓存进会话流便于回看 + 走**会话级**收口广播
				// （session.error 带 SessionID/Code/Message/StderrTail——StderrTail
				// 可能含密钥；按机器级 ownsMachine 广播会让收窄 grantee 被动收到 owner 的 scope 外会话崩溃
				// stderr，绕过 sessionAccessibleTo。owner/dev/无主仍经收口的 owner 豁免放行）。
				ef.Seq = a.sessions.Append(ev.SessionID, ef)
				if !suppressWeb {
					a.broadcastSessionEvent(ev.SessionID, ef)
				}
			} else if !suppressWeb {
				// 起会话失败（无 sessionId，会话未诞生）：按机器 owner 定向。
				a.hub.BroadcastFiltered(ef, func(actor string) bool {
					return a.ownsMachine(actor, machineID)
				})
			}
		}

	case wire.TypeSessionKillResult:
		var result wire.SessionKillResult
		if f.Decode(&result) != nil || result.SessionID == "" {
			return
		}
		if result.Status == wire.SessionKillFailed &&
			a.notePermissionSwitchKillFailure(machineID, result.SessionID, result.RequestID, result.Code) {
			return
		}
		if strings.HasPrefix(result.RequestID, resumeCancelRequestPrefix) {
			// A legacy daemon may return not-found before the admitted child is
			// registered. Only a reliable done can confirm this run ended.
			return
		}
		// 对账发出的取消（占位到期后问 daemon 这个派发号的下落）：不论它说有（accepted）还是没有（failed），都围栏占位。
		if a.noteReservationCancelAck(machineID, result) {
			return
		}
		if sess, ok := a.sessions.Get(result.SessionID); !ok || sess.MachineID != machineID {
			a.log.Warn("忽略来源机器不匹配的 session.kill.result",
				zap.String("machine", machineID), zap.String("session", result.SessionID))
			return
		}
		if result.Status != wire.SessionKillAccepted && result.Status != wire.SessionKillFailed {
			return
		}
		if result.Status == wire.SessionKillFailed && result.Code == wire.SessionKillCodeNotFound {
			// daemon 的登记表里已经没有它：不用等时限，立即由 relay 记成结束。
			if cur, ok := a.sessions.Get(result.SessionID); ok && cur.EndedAt == nil {
				a.settleClose(result.SessionID, "absent")
			}
		}
		if rf, err := wire.NewFrame(wire.TypeSessionKillResult, result); err == nil {
			a.broadcastSessionEvent(result.SessionID, rf)
		}

	case wire.TypeDirListResponse:
		// 工作区目录浏览器响应：补 machineId，按 owner 定向回推（web 按 reqId 关联）。
		var ev wire.DirListResponse
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID
		// relay 自己要的那份（list_workspaces 现场扫）交给等着它的调用方，
		// **不广播给 web**——那不是任何一个网页发起的请求，推过去只会让前端收到一份
		// 对不上 reqId 的目录列表。不是内部请求就落回下面既有的回推路径（零回归）。
		if a.internalDirLists.deliver(machineID, ev) {
			return
		}
		if ef, e := wire.NewFrame(wire.TypeDirListResponse, ev); e == nil {
			// 响应侧路径级收窄：DirListResponse 带 ev.Path（绝对目录），按机器级广播会让
			// 收窄 grantee 被动收到 owner 浏览的 scope 外目录列表（Entries 含目录项名）。owner/整机分享放行=零回归。
			a.hub.BroadcastFiltered(ef, func(actor string) bool {
				return a.filePathVisibleTo(actor, machineID, ev.Path)
			})
		}

	case wire.TypeGitStatusResponse:
		// 会话工作区 git 状态回投：补 machineId，按 workspace 路径可见性收窄
		//（同 DirListResponse：分支名/脏态/最近提交主题属工作区敏感信息，机器级广播会让收窄
		// grantee 被动收到 scope 外仓库内情）。owner/整机分享经 filePathVisibleTo 豁免放行=零回归。
		var ev wire.GitStatusResponse
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID
		if ef, e := wire.NewFrame(wire.TypeGitStatusResponse, ev); e == nil {
			// 双重收窄：路径级（同 DirListResponse）+ **会话级**（比 dir.list 多一道——本响应
			// 挂在具体会话上、带分支/最近提交主题，grantee 的 grant 若按 agent 收窄，
			// workspace 前缀内但 agent 外的会话内情也不该被动可见）。owner/dev 经两函数
			// 内的 machineOwnerExempt 豁免，整机分享空 scope 放行=零回归。
			a.hub.BroadcastFiltered(ef, func(actor string) bool {
				return a.filePathVisibleTo(actor, machineID, ev.Workspace) &&
					(ev.SessionID == "" || a.sessionAccessibleTo(actor, ev.SessionID))
			})
		}

	case wire.TypeAgentQuotaResponse:
		// 智能体账户额度响应：严格 machine-owner-only，且不落 session
		// history/replay。来源/session/状态白名单与身份覆写集中在专用 handler。
		a.handleAgentQuotaResponse(machineID, f)

	case wire.TypeDebugTunnelRequest:
		// agent 请用户看一眼某个调试页：relay 只转告，不开任何东西。
		a.handleDebugTunnelRequest(machineID, f)

	case wire.TypeDebugPortsResponse:
		// 本机端口列表：owner 私有，不广播、不落会话历史，按 reqId 回给等它的请求。
		a.handleDebugPortsResponse(machineID, f)

	case wire.TypeAgentSayHiResponse:
		// 定时问候结果只更新 owner 私有运行账本与审计，不广播、不落会话历史。
		a.handleAgentSayHiResponse(machineID, f)

	case wire.TypeGitExecResponse:
		// 受控 git 写命令执行结果回投：补 machineId，按 workspace 路径可见性 +
		// 会话可达收窄（同 git.status.response——ahead/behind 属工作区敏感态）。发起审计锚补记结果。
		var ev wire.GitExecResponse
		if f.Decode(&ev) != nil {
			return
		}
		ev.MachineID = machineID
		// 补记结果审计（谁 对哪个 workspace 执行了什么写命令、结果如何）——响应帧不带 actor，靠发起锚找回。
		if ctx, ok := a.takeGitExec(ev.ReqID); ok {
			a.audit.Log(AuditEntry{
				Kind: AuditGitExec, MachineID: machineID, SessionID: ctx.sessionID, Actor: ctx.actor,
				Target: gitExecTarget(ctx.op, ctx.branch), Result: gitExecResult(ev),
				Detail: textx.TruncForAudit(ctx.workspace),
			})
		}
		if ef, e := wire.NewFrame(wire.TypeGitExecResponse, ev); e == nil {
			a.hub.BroadcastFiltered(ef, func(actor string) bool {
				return a.filePathVisibleTo(actor, machineID, ev.Workspace) &&
					(ev.SessionID == "" || a.sessionAccessibleTo(actor, ev.SessionID))
			})
		}

	case wire.TypeFileTreeResponse:
		var ev wire.FileTreeResponse
		if f.Decode(&ev) == nil {
			a.onFileTreeResponse(machineID, ev)
		}
	case wire.TypeFileTreeDelta:
		var ev wire.FileTreeDelta
		if f.Decode(&ev) == nil {
			ev.MachineID = machineID
			a.broadcastFilePathScoped(machineID, ev.Root, wire.TypeFileTreeDelta, ev)
		}

	case wire.TypeFilePutResult:
		var ev wire.FilePutResult
		if f.Decode(&ev) == nil {
			a.onFilePutResult(machineID, ev)
		}

	case wire.TypeFileGetResponse:
		var ev wire.FileGetResponse
		if f.Decode(&ev) == nil {
			a.onFileGetResponse(machineID, ev)
		}

	case wire.TypeFileOpResult:
		var ev wire.FileOpResult
		if f.Decode(&ev) == nil {
			a.onFileOpResult(machineID, ev)
		}

	case wire.TypeFileReadResponse:
		var ev wire.FileReadResponse
		if f.Decode(&ev) == nil {
			a.onFileReadResponse(machineID, ev)
		}

	case wire.TypeFileWriteResponse:
		var ev wire.FileWriteResponse
		if f.Decode(&ev) == nil {
			a.onFileWriteResponse(machineID, ev)
		}

	case wire.TypeFileStatResponse:
		var ev wire.FileStatResponse
		if f.Decode(&ev) == nil {
			a.onFileStatResponse(machineID, ev)
		}

	case wire.TypeSessionCommandResponse:
		var ev wire.SessionCommandResponse
		if f.Decode(&ev) == nil {
			a.onSessionCommandResponse(machineID, ev)
		}

	case wire.TypeSessionChangesResponse:
		var ev wire.SessionChangesResponse
		if f.Decode(&ev) == nil {
			a.onSessionChangesResponse(machineID, ev)
		}

	case wire.TypeSessionFileDiffResponse:
		var ev wire.SessionFileDiffResponse
		if f.Decode(&ev) == nil {
			a.onSessionFileDiffResponse(machineID, ev)
		}

	// ── 跨机委派（「打破孤岛」）：machineID = 认证连接机（权威 origin，不信自报）──
	case wire.TypeRemoteExecRequest:
		a.handleRemoteExecRequest(machineID, f)
	case wire.TypeRemoteAgentRequest:
		a.handleRemoteAgentRequest(machineID, f)
	case wire.TypeRemoteListRequest:
		a.handleRemoteListRequest(machineID, f)
	case wire.TypeSessionAppsRequest:
		go a.handleSessionAppsRequest(machineID, f)
	case wire.TypeActionToolRequest:
		go a.handleActionToolRequest(machineID, f)
	case wire.TypeActionWorkspaceResolveResponse:
		a.handleActionWorkspaceResolveResponse(machineID, f)
	case wire.TypeActionWorkdirResponse:
		a.handleActionWorkdirResponse(machineID, f)
	case wire.TypeAgentRunOptionsResponse:
		a.handleAgentRunOptionsResponse(machineID, f)
	case wire.TypeAgentReadiness:
		a.handleReadinessResponse(machineID, f)
	case wire.TypeRemoteAgentProgress:
		// 一次性委派跑到一半报上来的一句「正在做什么」。
		//
		// 🔴 只认领队自己那条通道上的进度：reqID 不是 relay 铸的就直接丢。
		// 它是纯只读的过程信息，不改变任何状态，也**不转发**给别的机器——
		// 机器到机器的委派此刻还没有进度这回事，不要在这里悄悄造一条新的跨机通道。
		var progress wire.RemoteAgentProgress
		if f.Decode(&progress) == nil && isHeadlessLeadReqID(progress.ReqID) {
			at := time.Now().UTC()
			if progress.At > 0 {
				at = time.Unix(progress.At, 0).UTC()
			}
			// 供网页读取领队进度的内存快照。
			a.headlessLeadReqs.note(
				progress.ReqID, progress.Code, progress.Action, progress.Text, at,
			)
		}
	case wire.TypeRemoteAgentResponse:
		// headless 领队调用走同一条一次性通道，但结果要同步交回给等着它的 harness
		// 不属于领队调用的回投原样落回既有的跨机委派分支（零回归）。
		var response wire.RemoteAgentResponse
		if f.Decode(&response) == nil && a.observeHostedResponse(frameCtx, machineID, response) {
			return
		}
		if call, ok := a.headlessLeadReqs.activeCall(response.ReqID); ok && call.Kind == HeadlessKindBot && call.MachineID != machineID {
			return
		}
		if f.Decode(&response) == nil && isHeadlessLeadReqID(response.ReqID) &&
			a.headlessLeadReqs.deliver(response) {
			return
		}
		a.handleRemoteResponse(machineID, f)
	case wire.TypeRemoteExecResponse,
		wire.TypeRemoteFilePutResponse, wire.TypeRemoteFileReadResponse:
		// 目标机回投的执行结果：machineID = 回投者（须 = 当初被路由的目标机，handleRemoteResponse 内复核）。
		a.handleRemoteResponse(machineID, f)

	// ── 跨机文件传输：大字节走 OSS 会话作用域直连，relay 只管小控制帧 ──
	case wire.TypeRemoteFileXferSlotRequest:
		// 会话作用域上传/下载槽（relay 本地铸，不路由；owner 命名空间内自助，不过授权门）。
		a.handleRemoteFileSlotRequest(machineID, f)
	case wire.TypeRemoteFilePutRequest:
		// 跨机写文件：ossKey 命名空间强校验 + 铸 GET → dispatchRemoteWrite 同一套授权闸 → 路由目标机。
		a.handleRemoteFilePutRequest(machineID, f)
	case wire.TypeRemoteFileReadRequest:
		// 跨机读文件：铸会话作用域上传槽 → 同一套授权闸 → 路由目标机。
		a.handleRemoteFileReadRequest(machineID, f)
	case wire.TypeSessionFileEvent:
		// 会话临时文件面板事件（数据源）：同 owner 校验 + 补 machineId 后落会话流并广播。
		var ev wire.SessionFileEvent
		if f.Decode(&ev) == nil {
			a.onSessionFileEvent(machineID, ev)
		}
	case wire.TypeSessionFilesPurge:
		// 会话结束清会话作用域 OSS 临时文件（归档自动清；sweep 另兜底）。
		a.handleSessionFilesPurge(machineID, f)

	// ── 接管其他机：agent 主动请求接入某自有机 → 生成待审批请求（不自动放行）──
	case wire.TypeAttachRequest:
		a.handleAttachRequest(machineID, f)

	default:
		// 核心没有 case 的帧再查插件登记的帧表（host_mounts.go）；核心优先，重名由帧处理表快照拦下。
		if handle := a.pluginFrameHandler(f.Type); handle != nil {
			handle(frameCtx, machineID, f)
			return
		}
		a.log.Debug("relay: 忽略未知上行帧", zap.String("type", string(f.Type)))
	}
}

// streamToWeb 把一条 agent 事件缓存进会话流并**按 owner 定向**广播给 web：
// 只推给「拥有该会话所属机器」的 web 连接，他人不收到其会话流。
func (a *App) streamToWeb(sessionID string, t wire.Type, payload any) {
	f, err := wire.NewFrame(t, payload)
	if err != nil {
		return
	}
	f.Seq = a.sessions.Append(sessionID, f)
	a.broadcastSessionEvent(sessionID, f)
}

// daemonSessionForEvent 把 daemon 上行生命周期事件绑定到该连接登记的机器。sessionId 是
// daemon payload，不能据它跨机写历史、翻状态或触发通知；未知会话也不接受。这里刻意不检查
// Running：turn.done / session.done 可在终态边界之后合法迟到。
func (a *App) daemonSessionForEvent(machineID, sessionID string, eventType wire.Type) (Session, bool) {
	// daemon payload 中的 sessionId 必须是规范原值；不能在这里只 TrimSpace 后通过守门，
	// 再让调用方继续拿未归一的原值写历史/终态/通知。否则 " s1 " 可以借到 s1 的
	// owner 身份，却把副作用落到另一个 key。会话创建路径已经使用规范 ID，非规范上报直接拒绝。
	canonicalSessionID := strings.TrimSpace(sessionID)
	if canonicalSessionID == "" || canonicalSessionID != sessionID {
		a.log.Warn("忽略非规范 sessionId 的 daemon 生命周期事件",
			zap.String("event", string(eventType)), zap.String("machine", machineID))
		return Session{}, false
	}
	sess, ok := a.sessions.Get(sessionID)
	if ok && sess.MachineID == machineID {
		return sess, true
	}
	a.log.Warn("忽略来源机器与会话不匹配的 daemon 生命周期事件",
		zap.String("event", string(eventType)), zap.String("machine", machineID),
		zap.String("session", sessionID))
	return Session{}, false
}

const terminalLateFrameGrace = 30 * time.Second

// daemonSessionForLateFrame is a narrow causal-order safety net.  A reliable done should
// follow final output/snapshot at the daemon, but queue pressure or an older
// daemon can still deliver those just after done.  Accept same-machine final-view frames
// for a short window, while callers must not reopen traffic billing for an ended session.
func (a *App) daemonSessionForLateFrame(machineID, sessionID string, eventType wire.Type) (Session, bool) {
	sess, ok := a.daemonSessionForEvent(machineID, sessionID, eventType)
	if !ok {
		return Session{}, false
	}
	// 契约 J10：挂起不再靠 Running=false 表达（Running 只由 phase 推出），挂起中的会话不收晚到帧，要看 SuspendedAt。
	if sess.Running && sess.SuspendedAt == nil {
		return sess, true
	}
	if sess.EndedAt != nil {
		age := time.Since(*sess.EndedAt)
		if age >= 0 && age <= terminalLateFrameGrace {
			return sess, true
		}
	}
	return Session{}, false
}

const maxRememberedTurnGenerations = 128

func (a *App) rememberTurnGeneration(sessionID, generation string, consumed bool) {
	if sessionID == "" || generation == "" {
		return
	}
	a.turnGenerationMu.Lock()
	if a.issuedTurnGenerations == nil {
		a.issuedTurnGenerations = make(map[string]map[string]bool)
	}
	if a.turnGenerationOrder == nil {
		a.turnGenerationOrder = make(map[string][]string)
	}
	known := a.issuedTurnGenerations[sessionID]
	if known == nil {
		known = make(map[string]bool)
		a.issuedTurnGenerations[sessionID] = known
	}
	if _, exists := known[generation]; !exists {
		a.turnGenerationOrder[sessionID] = append(a.turnGenerationOrder[sessionID], generation)
	}
	known[generation] = consumed
	order := a.turnGenerationOrder[sessionID]
	if len(order) > maxRememberedTurnGenerations {
		drop := order[0]
		delete(known, drop)
		a.turnGenerationOrder[sessionID] = order[1:]
	}
	a.turnGenerationMu.Unlock()
}

func (a *App) forgetSessionTurnGenerations(sessionID string) {
	a.turnGenerationMu.Lock()
	delete(a.issuedTurnGenerations, sessionID)
	delete(a.turnGenerationOrder, sessionID)
	a.turnGenerationMu.Unlock()
}

func (a *App) consumeTurnGeneration(sessionID, generation string) bool {
	if !a.validateTurnGeneration(sessionID, generation) {
		return false
	}
	return a.markTurnGenerationConsumed(sessionID, generation)
}

// validateTurnGeneration 只验证、不消费。可靠 inbox 必须先把 turn.done 写入历史，再标记
// generation 已消费；若在持久化前改内存，DB 失败重试会被自己当成重复而永久丢通知。
func (a *App) validateTurnGeneration(sessionID, generation string) bool {
	if generation == "" {
		return true // 旧 daemon / 旧历史兼容
	}
	a.turnGenerationMu.Lock()
	if consumed, ok := a.issuedTurnGenerations[sessionID][generation]; ok {
		a.turnGenerationMu.Unlock()
		return !consumed
	}
	a.turnGenerationMu.Unlock()

	// relay 重启会丢内存索引，但 turn.started 已在输入下发前写穿会话历史。只接受该 session
	// 历史中确实存在的 generation；任意 daemon 自造值仍 fail-closed。
	if !a.sessions.HasUnconsumedTurnGeneration(sessionID, generation) {
		return false
	}
	return true
}

// markTurnGenerationConsumed 是 validate 成功且 turn.done 已持久化后的内存提交点。
// 返回 false 表示另一条并发路径已先消费；可靠重试若已由同 deliveryId 落历史会绕过此返回值。
func (a *App) markTurnGenerationConsumed(sessionID, generation string) bool {
	if generation == "" {
		return true
	}
	a.turnGenerationMu.Lock()
	if known := a.issuedTurnGenerations[sessionID]; known != nil {
		if consumed, ok := known[generation]; ok {
			if !consumed {
				known[generation] = true
			}
			a.turnGenerationMu.Unlock()
			return !consumed
		}
	}
	if a.issuedTurnGenerations == nil {
		a.issuedTurnGenerations = make(map[string]map[string]bool)
	}
	if a.turnGenerationOrder == nil {
		a.turnGenerationOrder = make(map[string][]string)
	}
	known := a.issuedTurnGenerations[sessionID]
	if known == nil {
		known = make(map[string]bool)
		a.issuedTurnGenerations[sessionID] = known
	}
	known[generation] = true
	a.turnGenerationOrder[sessionID] = append(a.turnGenerationOrder[sessionID], generation)
	if order := a.turnGenerationOrder[sessionID]; len(order) > maxRememberedTurnGenerations {
		delete(known, order[0])
		a.turnGenerationOrder[sessionID] = order[1:]
	}
	a.turnGenerationMu.Unlock()
	return true
}

const turnInputNotDeliveredCode = "relay_input_not_delivered"

type turnStartBoundary struct {
	SessionID  string
	MachineID  string
	Generation string
	Frame      wire.Frame
	Seq        int64
}

// prepareTurnStarted 把已通过输入守门的用户提交变成 durable generation 边界并广播。
// generation 不再另发一帧给 daemon；调用方必须把它嵌进同一条 SessionPrompt/TermInput，
// 从而不存在“daemon 收到 generation、第二帧输入却因 64 槽队列满而丢失”的分裂状态。
func (a *App) prepareTurnStarted(sessionID string) (turnStartBoundary, bool) {
	a.modelStopRuntime.policy.Lock()
	defer a.modelStopRuntime.policy.Unlock()
	return a.prepareTurnStartedWithSource(sessionID, false)
}

// termEnterJoinsRunningTurn：终端会话这一轮还在跑时，用户在终端里亲手敲的回车直接交给原生 TUI，
// 由智能体自己排队（Claude / Codex 原生支持边跑边输入，与本地用法一致），账本不开新一轮、也不拒绝
// （拍板；曾一律拒绝并提示「暂时无法安全提交本轮」）。等智能体真正处理这条
// 输入时，daemon 仲裁者按原生开轮上报，账本照常跟上。legacy 会话维持契约的「回车顶替」；DSH 没有终端。
// 网页对话模式的送达（忙时排队 / 立即发送）不走这里。
func (a *App) termEnterJoinsRunningTurn(sessionID string) bool {
	sess, ok := a.sessions.Get(sessionID)
	return ok && sess.Running && sess.Transport != wire.SessionTransportACP && !sess.PhaseLegacy &&
		sess.Phase == wire.PhaseTurnRunning
}

// prepareUserTurnStartedReason 同 prepareUserTurnStarted，多回一个失败原因（turnStartBlocked*）。
// 调用方据此回一个说真话的码，不再一律说「暂时无法安全提交本轮」。
func (a *App) prepareUserTurnStartedReason(sessionID string) (turnStartBoundary, string, bool) {
	a.modelStopRuntime.policy.Lock()
	defer a.modelStopRuntime.policy.Unlock()
	return a.prepareTurnStartedReason(sessionID, false, true, "")
}

func (a *App) prepareTurnStartedWithSource(sessionID string, auto bool) (turnStartBoundary, bool) {
	boundary, _, started := a.prepareTurnStartedReason(sessionID, auto, false, "")
	return boundary, started
}

// turnStartBlocked* 是「这一轮为什么起不来」的闭词表。送达路径据此给出明确去向，
// 不再静默返回：等待（排队 / 不能插话）与失败（会话结束 / 轮次标记落不了库）是两种结局，用户都要看得到。
const (
	turnStartOK             = ""
	turnStartBlockedRunning = "running"          // 这一轮还在跑
	turnStartBlockedEnded   = "not_running"      // 会话不在跑 / 已结束
	turnStartBlockedMark    = "mark_unavailable" // 阶段允许开轮，但轮次标记落不了库（或清模型停机输入失败）
)

// turnStartBlockedReason 只判「能不能起新一轮」，不写任何状态。phaseCanSupersedeTurn 只给用户亲手回车用。
func turnStartBlockedReason(sess Session, userEnter bool) string {
	if !sess.Running || sess.EndedAt != nil {
		return turnStartBlockedEnded
	}
	if phaseCanStartTurn(sess) || (userEnter && phaseCanSupersedeTurn(sess)) {
		return turnStartOK
	}
	if sess.Phase == wire.PhaseTurnRunning {
		return turnStartBlockedRunning
	}
	return turnStartBlockedEnded
}

// prepareTurnStartedReason 与 prepareTurnStarted 同义，多回一个失败原因（turnStartBlocked*）。
func (a *App) prepareTurnStartedReason(sessionID string, auto, userEnter bool, openedBy string) (turnStartBoundary, string, bool) {
	sess, ok := a.sessions.Get(sessionID)
	if !ok {
		return turnStartBoundary{}, turnStartBlockedEnded, false
	}
	switch turnStartBlockedReason(sess, userEnter) {
	case turnStartBlockedRunning:
		return turnStartBoundary{}, turnStartBlockedRunning, false
	case turnStartBlockedEnded:
		return turnStartBoundary{}, turnStartBlockedEnded, false
	}
	if !auto {
		if err := a.clearModelStopInput(context.Background(), sess); err != nil {
			return turnStartBoundary{}, turnStartBlockedMark, false
		}
	}
	generation := uuid.NewString()
	started := wire.TurnStarted{SessionID: sessionID, Generation: generation, OpenedBy: openedBy}
	f, err := wire.NewFrame(wire.TypeTurnStarted, started)
	if err != nil {
		return turnStartBoundary{}, turnStartBlockedMark, false
	}
	f.MachineID = sess.MachineID
	// 先落权威历史，再下发携 generation 的单帧输入。DB 失败时调用方停止发送，
	// 避免产生一个永远无法验证、因而无法可靠通知的真实 turn。
	seq, err := a.sessions.AppendRequired(sessionID, f)
	if err != nil {
		a.log.Warn("relay: turn.started 落库失败，拒绝下发本次输入",
			zap.String("machine", sess.MachineID), zap.String("session", sessionID), zap.Error(err))
		return turnStartBoundary{}, turnStartBlockedMark, false
	}
	if err := a.transitionAndPublish(sessionID, phaseTurnStarted, "", generation, nil); err != nil {
		a.log.Warn("relay: 保存对话状态失败", zap.Error(err))
		return turnStartBoundary{}, turnStartBlockedMark, false
	}
	a.rememberTurnGeneration(sessionID, generation, false)
	a.declared.noteInput(sessionID, generation) // 新一轮开始：成员之前的「已交报告」作废（牵线 H-3）
	f.Seq = seq
	a.broadcastSessionEvent(sessionID, f)
	return turnStartBoundary{
		SessionID: sessionID, MachineID: sess.MachineID, Generation: generation, Frame: f, Seq: seq,
	}, turnStartOK, true
}

// cancelTurnStarted 在单帧输入未能进入 daemon 控制队列时写一个 durable 终止标记。
// relay 重启后的 HasUnconsumedTurnGeneration 因而不会把未签发输入的 generation 当在途轮次。
func (a *App) cancelTurnStarted(boundary turnStartBoundary) bool {
	return a.cancelTurnStartedWith(boundary, turnInputNotDeliveredCode, "输入未送达智能体，请重试")
}

// turnInputUnconfirmedCode：输入已经写进终端，但没能确认对方接住了（提交后输入框里仍是这段话 / 一直没见到回显）。
// 和「没送达」是两回事：文字多半还在对方的输入框里，不能说「请重试」，重发会把同一条指令发两遍。
const turnInputUnconfirmedCode = "relay_input_unconfirmed"

const turnInputAlreadyDeliveredCode = "relay_input_already_delivered"

func (a *App) cancelTurnStartedWith(boundary turnStartBoundary, code, message string) bool {
	if boundary.SessionID == "" || boundary.Generation == "" {
		return false
	}
	done := wire.TurnDone{
		SessionID: boundary.SessionID, Generation: boundary.Generation,
		Code: code, Message: message,
	}
	f, err := wire.NewFrame(wire.TypeTurnDone, done)
	if err != nil {
		return false
	}
	f.MachineID = boundary.MachineID
	seq, err := a.sessions.AppendRequired(boundary.SessionID, f)
	if err != nil {
		// 初始边界已成功写库而取消标记失败是数据安全故障：内存仍立即消费，且打
		// ERROR 供告警；连接已由 enqueue 失败关闭，不会继续接受该机输入。
		a.markTurnGenerationConsumed(boundary.SessionID, boundary.Generation)
		a.log.Error("relay: 未送达 generation 的取消标记落库失败",
			zap.String("machine", boundary.MachineID), zap.String("session", boundary.SessionID),
			zap.String("generation", boundary.Generation), zap.Error(err))
		return false
	}
	a.markTurnGenerationConsumed(boundary.SessionID, boundary.Generation)
	event, phaseCode := phaseTurnSucceeded, ""
	if _, registered := phaseErrorCodes[code]; registered {
		event, phaseCode = phaseTurnFailed, code
	}
	if err := a.transitionAndPublish(boundary.SessionID, event, phaseCode, boundary.Generation, nil); err != nil {
		a.log.Warn("relay: 保存对话状态失败", zap.Error(err))
		return false
	}
	f.Seq = seq
	a.broadcastSessionEvent(boundary.SessionID, f)
	return true
}

// suspendRunningSessions 把某机在跑会话标「挂起·可重连」而非 Done（[修 #13]）：daemon 离线超 grace 时调，
// 会话槽保活（Running=false 但 EndedAt=nil）、web 显「离线·重连中」而非「已结束」，DELETE 不 409。daemon 回来经
// reconcile / 重挂 session.started 复活；超 SuspendTTL 仍不回才由 reapSuspendedStale 真 Done。返回是否有改动。
func (a *App) suspendRunningSessions(machineID, code, message string) bool {
	changed := false
	for _, sid := range a.sessions.RunningByMachine(machineID) {
		unlockLifecycle := a.lockSessionLifecycle(sid)
		if a.sessions.Suspend(sid, code) {
			a.streamToWeb(sid, wire.TypeSessionSuspended, wire.SessionSuspended{
				SessionID: sid, MachineID: machineID, Code: code, Message: message,
			})
			changed = true
		}
		unlockLifecycle()
	}
	return changed
}

// reapSuspendedStale 把挂起超过 SuspendTTL 仍未复活的会话真 Done(machine_offline)（[修 #13]）：daemon 很久
// 回不来则收尸，避免挂起会话无限堆积。返回是否有改动。
func (a *App) reapSuspendedStale() bool {
	changed := false
	for _, sid := range a.sessions.SuspendedStale(a.cfg.SuspendTTL) {
		unlockLifecycle := a.lockSessionLifecycle(sid)
		// CAS 收尸：列表算出到逐个收尸之间 daemon 可能恰好重连 Resume 了它——
		// DoneIfSuspended 在一把锁内验「此刻仍挂起」才落 Done，刚复活的绝不误杀（否则 web 会 started→done 闪断）。
		ended, err := a.sessions.DoneIfSuspendedDurable(sid, "machine_offline")
		if err != nil {
			unlockLifecycle()
			a.log.Error("relay: 挂起会话收尸持久化失败，保留挂起态等待重试",
				zap.String("session", sid), zap.Error(err))
			continue
		}
		if !ended {
			unlockLifecycle()
			continue
		}
		if !a.ensureSessionFinalizationBestEffort(sid, "machine_offline") {
			unlockLifecycle()
			continue
		}
		endedSession, exists := a.sessions.Get(sid)
		if exists && endedSession.EndedAt != nil {
			if err := a.convergeEndedSession(endedSession, "客户机长时间离线，会话已结束"); err != nil {
				a.log.Error("relay: 挂起会话终态历史/清理收敛失败，等待对账重试",
					zap.String("session", sid), zap.Error(err))
			} else {
				changed = true
			}
		}
		unlockLifecycle()
	}
	return changed
}

// reconcileDaemonSessions 据 daemon (重)连 hello 上报的现存会话集对账该机会话。
//
// 场景：daemon 进程重启 / 客户机重启后回来——它持有的 ptmx 关了、TUI 子进程已死，但这些会话在 relay
// 库里还标 Running（grace 收尸尚未触发 / 或 daemon 在 grace 窗口内就重连了，没走 machine_offline 收尸）。
// daemon 重连时如实上报「此刻还活着 / 已重挂」的 sessionId，relay 把库里仍 Running 却不在该集里的会话
// 落 Done(daemon_restart)：消灭「删不掉的僵尸 running」、RunningCount 不虚高、web 视其已结束置只读。
//
// 三态守门（防误杀，红线）：
//   - hello.HasRunningSessions==false（旧 daemon 不上报）→ **跳过 reconcile**：无信息不敢杀，维持现状
//     （旧 daemon 的会话仍靠 grace 收尸兜底，不回退既有行为）。
//   - HasRunningSessions==true + 上报集（可空）→ 对账：库里 Running 但不在上报集的差集落 Done。
//
// 与 grace 收尸（machine_offline）/Hydrate（relay_restart）一致：都只动「该机 && Running」会话、
// 经 streamToWeb 广播 session.done，绝不碰已 Done 的。这里的 daemon_restart 是「机器回来了但会话没续上」，
// 比 machine_offline（机器还没回来）更精确——daemon 回来即对账，不必等 grace 超时。
//
// ghostFlapWindow：真 daemon 闪断后幽灵抢入的嫌疑窗。幽灵 link 重试在数秒级、
// OS 重启回归至少数十秒；窗内「离线又回来 + hello 缺报在跑会话」按幽灵嫌疑降级挂起（TUI_RESUME 默认开，
// 真 daemon 崩溃快速拉起会重挂并上报活集、不受影响）。
const ghostFlapWindow = 30 * time.Second

// ghostSuspectOnConnect 判定本次 daemon 连接是否幽灵嫌疑：
//   - replacedLive：顶掉了一条活连接——真重启旧进程先死、旧 socket 必已断（prev==nil），新旧并存 = 嫌疑。
//   - 闪断窄窗：机器转离线未满 ghostFlapWindow 又连入——真 daemon 断开数秒内幽灵抢入的形态（收口③）。
//     offlineSince 零值（在线中/首见/relay 重启丢内存态）→ 不计嫌疑，回退 行为、不更差。
func ghostSuspectOnConnect(replacedLive bool, offlineSince, now time.Time) bool {
	if replacedLive {
		return true
	}
	return !offlineSince.IsZero() && now.Sub(offlineSince) < ghostFlapWindow
}

// replacedLive（幽灵嫌疑守门）：本次 hello 的连接命中幽灵嫌疑判据（顶掉活连接
// ‖ 闪断窄窗内连入，见 ghostSuspectOnConnect）。此时对「未上报的在跑会话」**降级挂起（daemon_replaced）
// 而非判死**：真 daemon 被顶后 link 自动重连，数秒内带真实活集回来经 ② Resume 复活，会话全程不丢。
// 误判边界（真 daemon 快速重启且显式关了 TUI_RESUME 致报零）：会话显「挂起」而非立即「已结束」，由
// reapSuspendedStale（SuspendTTL）兜底收尸——晚判死换不误杀。
// applyHelloSessionStates 应用 daemon 重连时重报的存活会话插件读回事实（relay 重启后内存态丢失时收敛）。
func (a *App) applyHelloSessionStates(machineID string, states []wire.SessionLiveState) bool {
	changed := false
	for _, state := range states {
		sess, ok := a.sessions.Get(state.SessionID)
		if !ok || sess.MachineID != machineID {
			continue
		}
		if state.LastCommand != nil && a.sessions.applyDaemonLastCommand(machineID, state.SessionID, *state.LastCommand) {
			changed = true
		}
		if a.sessions.SetSyncState(state.SessionID, state.SyncState, state.SyncObservedAtMs) {
			changed = true
		}
		switch strings.TrimSpace(state.EffortState) {
		case "requested", "confirmed", "rejected":
			if a.sessions.SetEffortState(state.SessionID, strings.TrimSpace(state.EffortState), "") {
				changed = true
			}
		}
		if state.ToolsAttached != nil || len(state.MCPState) > 0 {
			if a.applyMCPState(state.SessionID, state.ToolsAttached, sanitizeMCPState(state.MCPState)) {
				changed = true
			}
		}
		for _, c := range state.ConvShapes {
			if a.sessions.NoteConvShape(state.SessionID, c) {
				changed = true
			}
		}
	}
	return changed
}

// starting comes from helloStartingFor, read before the inbound gate.
func (a *App) reconcileDaemonSessions(machineID string, hello wire.Hello, starting helloStarting, replacedLive bool, helloGen uint64) bool {
	return a.reconcileDaemonSessionReport(machineID, hello, starting, replacedLive, true, helloGen)
}

func (a *App) reconcileDaemonSessionReport(machineID string, hello wire.Hello, starting helloStarting, replacedLive, updateResumable bool, helloGen uint64) bool {
	if !hello.HasRunningSessions {
		return true // 旧 daemon：无上报信息，跳过（不误杀、不回退既有 grace 收尸兜底）
	}
	unlockMachine := a.lockMachineLifecycle(machineID)
	defer unlockMachine()
	return a.reconcileDaemonSessionReportLocked(machineID, hello, starting, replacedLive, updateResumable, helloGen)
}

// Caller holds the machine lifecycle lock, including any preparation of a
// deferred absence report. Reliable session.started uses the same lock.
func (a *App) reconcileDaemonSessionReportLocked(machineID string, hello wire.Hello, starting helloStarting, replacedLive, updateResumable bool, helloGen uint64) bool {
	if helloGen > 0 {
		a.sessions.PruneLifecycleDispatch(machineID, helloGen)
	}
	skipped := 0
	// 结束行动时因机器离线延后收起的会话：机器回来、对账做完之后再推进（只起协程，推进里查库不占着机器锁）。
	defer func() { go a.advanceDeferredTidiesOnMachine(machineID) }()
	live := make(map[string]struct{}, len(hello.RunningSessions))
	for _, id := range hello.RunningSessions {
		if id != "" {
			live[id] = struct{}{}
		}
	}
	changed := false
	reconciled := true
	for sid := range live {
		if sess, ok := a.sessions.Get(sid); ok && sess.MachineID == machineID {
			a.reconcileDSHOrphanTurn(sid)
		}
	}
	// ⓪ daemon 权威结束信号：hello.EndedSessions = daemon 重启 RestoreTUISessions 里
	//    「诚实标结束、不重挂」的会话（claude/opencode 等 resume 不恢复上下文）。它们已死、daemon 永不再报活，
	//    却因不在存活集、秒级重连 replacedLive=true 下被分支①/② 当「可能还活的幽灵」保护成 Suspended、卡
	//    SuspendTTL(30min) 显「重连中」。这里凭 daemon 的**权威结束信号**先落终态 Done(ended_no_resume)、
	//    **绕过 replacedLive 保守守门**（非推断、是 daemon 明说）。先 Done → 后续分支①/② 的 GhostRunning /
	//    SuspendedByMachine 谓词自然不再选中它们（Running=false / SuspendedAt 已清）。按 machineID 校验防伪报；
	//    已 Ended 幂等跳过（每次重连重发同集，不改写历史终态 / 不双计 ops）。
	for _, sid := range hello.EndedSessions {
		// Older daemons retain restore-time ended reports after explicit resume.
		// The current live set supersedes that earlier child, but cannot reopen a
		// relay-ended session here: the normal resume-inflight gate still applies.
		if _, running := live[sid]; running {
			continue
		}
		if sid == "" {
			continue
		}
		unlockLifecycle := a.lockSessionLifecycle(sid)
		s, ok := a.sessions.Get(sid)
		if !ok {
			// 会话清点不完整（启动回填失败、还没补齐）时"缓存里没有"只是不知道：记下这条权威结束报告，
			// 补回填把库里的旧快照放回来时按机器归属核验后落终态，不让旧 running 盖掉它（-2）。
			// 清点完整时缓存里没有就是真没有，照旧跳过。
			if a.sessions.NoteDaemonEndedWhileUnready(sid, machineID) {
				a.log.Info("relay: 会话清点未完整，暂存 daemon 报告的结束事实，待补回填后落终态",
					zap.String("machine", machineID), zap.String("session", sid))
			}
			unlockLifecycle()
			continue
		}
		if s.EndedAt != nil || s.MachineID != machineID {
			unlockLifecycle()
			continue
		}
		if !a.sessions.HelloMayJudge(sid, helloGen) {
			skipped++
			unlockLifecycle()
			continue
		}
		code, message, resumable := "ended_no_resume", "会话已结束（接入端无法续接上下文）", false
		for _, recoverable := range hello.ResumableSessions {
			if recoverable == sid {
				code, message, resumable = "daemon_restart", "接入程序重启，会话已停止，可以恢复", true
				break
			}
		}
		transitioned, _, err := a.sessions.DoneDurable(sid, code, resumable)
		if err != nil {
			unlockLifecycle()
			a.log.Error("relay: ended_no_resume 终态持久化失败，保留等待重试",
				zap.String("machine", machineID), zap.String("session", sid), zap.Error(err))
			reconciled = false
			continue
		}
		if !transitioned {
			unlockLifecycle()
			continue
		}
		a.noteResumeReconciled(sid)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		finalizeErr := a.finalizeAndConvergeEndedSessionLocked(ctx, sid, code, message, notifySessionOwner)
		cancel()
		if finalizeErr != nil {
			unlockLifecycle()
			a.log.Error("relay: ended_no_resume 终态收敛失败，保留等待重试",
				zap.String("machine", machineID), zap.String("session", sid), zap.Error(finalizeErr))
			reconciled = false
			continue
		}
		unlockLifecycle()
		changed = true
	}
	// ① 库里 Running 但 daemon 未上报存活 → 僵尸，落 Done(daemon_restart)；
	//    幽灵嫌疑（replacedLive）→ 降级 Suspend(daemon_replaced)，等真 daemon 重连复活。
	for _, sid := range a.sessions.GhostRunningByMachine(machineID, live) {
		unlockLifecycle := a.lockSessionLifecycle(sid)
		s, ok := a.sessions.Get(sid)
		if _, alive := live[sid]; !ok || s.MachineID != machineID || !s.Running || s.SuspendedAt != nil || alive || a.helloReportsStarting(s, starting) {
			unlockLifecycle()
			continue
		}
		if !a.sessions.HelloMayJudge(sid, helloGen) {
			skipped++
			unlockLifecycle()
			continue
		}
		if replacedLive {
			if a.sessions.Suspend(sid, "daemon_replaced") {
				a.streamToWeb(sid, wire.TypeSessionSuspended, wire.SessionSuspended{
					SessionID: sid, MachineID: machineID, Code: "daemon_replaced",
					Message: "接入连接被同机另一实例顶替，会话挂起等待原实例重连",
				})
				changed = true
			}
			unlockLifecycle()
			continue
		}
		transitioned, _, err := a.sessions.DoneDurable(sid, reconcileAbsentCode, false)
		if err != nil {
			unlockLifecycle()
			a.log.Error("relay: daemon_restart 终态持久化失败，保留等待重试",
				zap.String("machine", machineID), zap.String("session", sid), zap.Error(err))
			reconciled = false
			continue
		}
		if !transitioned {
			unlockLifecycle()
			continue
		}
		a.noteResumeReconciled(sid)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		finalizeErr := a.finalizeAndConvergeEndedSessionLocked(ctx, sid, reconcileAbsentCode,
			"接入程序重启，未续上的会话已结束", notifySessionOwner)
		cancel()
		if finalizeErr != nil {
			unlockLifecycle()
			a.log.Error("relay: daemon_restart 终态收敛失败，保留等待重试",
				zap.String("machine", machineID), zap.String("session", sid), zap.Error(finalizeErr))
			reconciled = false
			continue
		}
		unlockLifecycle()
		changed = true
	}
	// ② 挂起·可重连会话（[修 #13]）：daemon 回来且上报它还活（网络抖动 PTY 没死 / 重启重挂）→ 复活，重广播
	//    session.started 让 web 重接终端；上报里没有它（daemon 没把它带回）→ 真 Done(daemon_restart)。
	for _, sid := range a.sessions.SuspendedByMachine(machineID) {
		unlockLifecycle := a.lockSessionLifecycle(sid)
		if _, alive := live[sid]; alive {
			if sess, ok := a.sessions.Resume(sid); ok {
				a.streamToWeb(sid, wire.TypeSessionStarted, wire.SessionStarted{
					SessionID: sid, MachineID: machineID, Agent: sess.Agent, Vendor: sess.Vendor,
					Workspace: sess.Workspace, Effort: sess.Effort, TUI: sess.TUI, Kind: sess.Kind, Transport: sess.Transport,
				})
				changed = true
			}
			unlockLifecycle()
		} else {
			// 幽灵嫌疑（replacedLive）：已挂起且未被上报 → 保持挂起（不判死），
			// 等真 daemon 重连带回；超 SuspendTTL 仍不回由 reapSuspendedStale 兜底。
			s, ok := a.sessions.Get(sid)
			if !ok || replacedLive || a.helloReportsStarting(s, starting) {
				unlockLifecycle()
				continue
			}
			if !a.sessions.HelloMayJudge(sid, helloGen) {
				skipped++
				unlockLifecycle()
				continue
			}
			ended, err := a.sessions.DoneIfSuspendedDurable(sid, reconcileAbsentCode)
			if err != nil {
				unlockLifecycle()
				a.log.Error("relay: 挂起会话 daemon_restart 终态持久化失败，保留等待重试",
					zap.String("machine", machineID), zap.String("session", sid), zap.Error(err))
				reconciled = false
				continue
			}
			if !ended {
				unlockLifecycle()
				continue
			}
			a.noteResumeReconciled(sid)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			finalizeErr := a.finalizeAndConvergeEndedSessionLocked(ctx, sid, reconcileAbsentCode,
				"接入程序重启，未续上的会话已结束", notifySessionOwner)
			cancel()
			if finalizeErr != nil {
				unlockLifecycle()
				a.log.Error("relay: 挂起会话 daemon_restart 终态收敛失败，保留等待重试",
					zap.String("machine", machineID), zap.String("session", sid), zap.Error(finalizeErr))
				reconciled = false
				continue
			}
			unlockLifecycle()
			changed = true
		}
	}
	// ③ 纵深：daemon 上报**仍存活** ∩ relay 侧该会话**已 Ended** = daemon 侧孤儿 PTY。
	// relay 曾单方面判死（如网络分区超 SuspendTTL 被 machine_offline 收尸、或历史 relay_restart 一刀切）却从没
	// 给 daemon 下发过终止指令 → daemon 子进程/PTY 永不退，还会因 await-input 判活钉死自更新。这里对账时补下发
	// TypeSessionKill 真终结（daemon 侧 relaylink→Kill→PTY 组杀）。只动「该机 && 已 Ended && 仍被上报存活」，
	// 不碰 live 里正常 Running/刚 Resume（EndedAt==nil）的会话；daemon 回的 session.done(killed) 由已 Ended
	// 幂等守门吞掉，不会改写历史终态。若 kill 丢帧，下次重连对账会再补发（幂等，无副作用放大）。
	//
	// resume in-flight 例外：reopenSession 刚下发 session.resume、daemon 重挂成功但
	// `session.started` 丢帧（链路断/队列满）时，正好落进「relay 已 Ended + daemon 报活」判据——旧逻辑会把
	// 刚恢复的会话 kill 误杀（且 killed→非 clean 连带记录转不可恢复）。窗口内（resumeInflightTTL）改走复活路：
	// 复活保留 daemon 上已有的运行号，并重广播 started（web 接终端）；窗口外维持孤儿 kill。
	runs := a.helloRunIndex(hello, live)
	var conflictingResumable map[string]bool
	for _, sid := range a.sessions.EndedReportedAlive(machineID, hello.RunningSessions) {
		unlockLifecycle := a.lockSessionLifecycle(sid)
		old, exists := a.sessions.Get(sid)
		if exists && a.resumeRuns.get(sid, old.RunID).state == resumeRunUnconfirmed {
			a.killDaemonRun(machineID, sid, old.RunID)
			unlockLifecycle()
			continue
		}
		absent := exists && reconcileAbsentRecoverable(old, a.sessions.now())
		if !absent && !a.resumeInflight.active(sid) {
			Metrics().reconcileOrphanKilled.Inc()
			a.killDaemonSession(machineID, sid)
			a.log.Info("kite-relay: 重连对账下发 kill 清 daemon 侧孤儿会话（relay 已 Ended 但 daemon 报活，[plan01 B]）",
				zap.String("machine", machineID), zap.String("session", sid))
			unlockLifecycle()
			continue
		}
		run, reported := runs[sid]
		runID, ready, conflict := a.reviveTarget(old, run, reported)
		if conflict {
			a.killDaemonRun(machineID, sid, runID)
			Metrics().reconcileRunConflict.Inc()
			a.log.Warn("daemon reconcile reported a different live run", zap.String("machine", machineID),
				zap.String("session", sid), zap.String("storedRun", old.RunID), zap.String("reportedRun", runID))
			if conflictingResumable == nil {
				conflictingResumable = make(map[string]bool)
			}
			conflictingResumable[sid] = old.Resumable
			unlockLifecycle()
			continue
		}
		revive := func() (Session, bool) {
			legacy := !a.resumeEchoesRunID(machineID)
			if runID == "" {
				return a.sessions.Reopen(sid, legacy)
			}
			return a.sessions.Revive(sid, runID, ready, legacy)
		}
		if absent {
			if sess, ok := revive(); ok {
				a.streamToWeb(sid, wire.TypeSessionStarted, wire.SessionStarted{
					SessionID: sid, MachineID: machineID, Agent: sess.Agent, Vendor: sess.Vendor,
					Workspace: sess.Workspace, Effort: sess.Effort, TUI: sess.TUI, Kind: sess.Kind, Transport: sess.Transport,
				})
				a.reconcileTaskOfSession(sess)
				Metrics().reconcileRevived.Inc()
				a.log.Info("daemon reconcile recovered absent session", zap.String("machine", machineID),
					zap.String("session", sid), zap.String("reason", reconcileAbsentCode))
				changed = true
			} else {
				// Persistence failure is retryable; never fall through to orphan kill.
				reconciled = false
			}
			unlockLifecycle()
			continue
		}
		if old, ok := a.sessions.Get(sid); ok && old.EndedAt != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := a.finalizeAndConvergeEndedSessionLocked(ctx, sid, old.Code, "", notifySessionOwner)
			cancel()
			if err != nil {
				unlockLifecycle()
				reconciled = false
				a.log.Error("relay: 对账复活前旧 lifecycle 未完整收敛",
					zap.String("machine", machineID), zap.String("session", sid), zap.Error(err))
				continue
			}
		}
		if sess, ok := revive(); ok {
			a.resumeInflight.clear(sid)
			_, _ = a.sessions.ClearPendingResume(sid, "")
			a.streamToWeb(sid, wire.TypeSessionStarted, wire.SessionStarted{
				SessionID: sid, MachineID: machineID, Agent: sess.Agent, Vendor: sess.Vendor,
				Workspace: sess.Workspace, Effort: sess.Effort, TUI: sess.TUI, Kind: sess.Kind, Transport: sess.Transport,
			})
			changed = true
			a.log.Info("kite-relay: 重连对账复活 resume 在途会话（daemon 报活 + started 丢帧补投，[v0.6.3 plan14 Y2]）",
				zap.String("machine", machineID), zap.String("session", sid))
		}
		unlockLifecycle()
	}
	// 结束行动延后收起要的证据：relay 单方面判死的会话（机器离线被收尸等），daemon 此刻没报活 = 进程确已结束；
	// 报活的上面已补发 kill，等它的 session.done 回执才算确认。
	a.tidyConfirmAfterHello(machineID, live)
	for sid := range live {
		if session, ok := a.sessions.Get(sid); ok && session.MachineID == machineID {
			a.stagedKick(sid, "reconnect:"+session.RunID, true)
		}
	}
	// 按 daemon 权威的可恢复集重置该机**已结束**会话的 Resumable 标注（重连回填 + 清残留）：
	// daemon 重连 hello.ResumableSessions = 本机已终结但可 resume 的会话集。旧 daemon 不报（nil）+ report=
	// HasRunningSessions（此处已为 true）→ 集内亮、其余灭；relay 重启空窗后经此回填，web 重新知哪些可恢复。
	// 必须放在 ⓪①②③ 终态化**之后**：「会话在 daemon 离线期间终结、session.done(Resumable)
	// 丢帧」场景下，hello 到达时该 sid 在 relay 侧还是 Suspended（EndedAt==nil），先标会被「未结束」守门跳过、
	// 之后分支①/② 才落 Done → 可恢复标注永久丢失（直到下次重连）。终态化后再标，重连即正确亮灯。
	if updateResumable {
		resumable := hello.ResumableSessions
		if len(conflictingResumable) != 0 {
			// The conflicting process cannot reset the stored run's resumability.
			resumable = slices.DeleteFunc(slices.Clone(resumable), func(sid string) bool {
				_, conflict := conflictingResumable[sid]
				return conflict
			})
			for sid, wasResumable := range conflictingResumable {
				if wasResumable {
					resumable = append(resumable, sid)
				}
			}
		}
		if a.sessions.ReconcileResumable(machineID, resumable, hello.HasRunningSessions) {
			changed = true
		}
	}
	if changed {
		a.broadcastFleet()
		a.log.Info("daemon 重连 reconcile：僵尸会话落 Done、挂起会话据上报复活或收尸（[修 #13]）",
			zap.String("machine", machineID), zap.Int("daemon_reported_live", len(live)))
	}
	if skipped > 0 {
		Metrics().reconcileAfterHelloSkipped.Add(float64(skipped))
		a.log.Info("hello 对账跳过其后派出的对话", zap.String("machine", machineID),
			zap.Int("skipped", skipped), zap.Uint64("helloGen", helloGen))
	}
	return reconciled
}

func (a *App) helloRunIndex(hello wire.Hello, live map[string]struct{}) map[string]wire.RunningRun {
	runs := make(map[string]wire.RunningRun, len(hello.RunningRuns))
	seen := make(map[string]struct{}, len(hello.RunningRuns))
	invalid := false
	for _, run := range hello.RunningRuns {
		if _, found := live[run.SessionID]; !found {
			invalid = true
			continue
		}
		_, duplicate := seen[run.SessionID]
		seen[run.SessionID] = struct{}{}
		if duplicate || run.RunID == "" {
			delete(runs, run.SessionID)
			invalid = true
			continue
		}
		runs[run.SessionID] = run
	}
	if invalid {
		a.log.Warn("daemon hello contains invalid running runs", zap.String("machine", hello.MachineID))
	}
	return runs
}

func (a *App) reviveTarget(old Session, run wire.RunningRun, reported bool) (runID string, ready bool, conflict bool) {
	if !reported {
		return old.RunID, true, false
	}
	return run.RunID, run.Ready, old.RunID != "" && old.RunID != run.RunID
}

// killDaemonSession 给某机 daemon 下发一帧 session.kill（daemon 侧 relaylink→Kill→PTY 组杀）。
// 构帧失败必须出声——kill 无声丢掉 = daemon 侧孤儿 PTY 存活、自更新继续被钉死。
func (a *App) killDaemonSession(machineID, sessionID string) {
	kf, err := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{SessionID: sessionID})
	if err != nil {
		a.log.Warn("构造 session.kill 帧失败，本次未下发（待下次对账补发）",
			zap.String("machine", machineID), zap.String("session", sessionID), zap.Error(err))
		return
	}
	a.routeToDaemon(machineID, kf)
}

const resumeCancelRequestPrefix = "resume-cancel:"

func (a *App) killDaemonRun(machineID, sid, runID string) {
	conn, connected := a.hub.DaemonConn(machineID)
	if !connected || runID == "" {
		return
	}
	cmd := wire.SessionKill{SessionID: sid, RunID: runID, RequestID: resumeCancelRequestPrefix + runID}
	if !conn.runCancelCap {
		s, found := a.sessions.Get(sid)
		if !found || s.MachineID != machineID || s.RunID != runID {
			a.log.Debug("旧接入程序的迟到运行无法按运行关闭", zap.String("session", sid), zap.String("run", runID))
			return
		}
		cmd.RunID = ""
	}
	if frame, err := wire.NewFrame(wire.TypeSessionKill, cmd); err == nil {
		a.hub.sendToDaemonConn(conn, frame)
	}
}

func (a *App) noteResumeReconciled(sid string) {
	s, found := a.sessions.Get(sid)
	if !found || a.resumeRuns.get(sid, s.RunID).state == resumeRunUnknown {
		return
	}
	a.resumeInflight.clear(sid)
	if _, err := a.sessions.ClearPendingResume(sid, s.PendingResumeRequestID); err != nil {
		a.log.Warn("relay: 对账收口续接号失败", zap.String("session", sid), zap.Error(err))
	}
	a.resumeRuns.closeWithoutDone(sid, s.RunID)
}

// ensureShellCloseAudit replays the stable actor/time/detail captured in the durable
// 0044 intent.  The generated UNIQUE audit key is the final concurrency guard; checked
// pre/post reads make an infrastructure error retryable instead of treating it as an
// absent row.  No direct post-Done audit call exists, eliminating the commit→crash gap.
func (a *App) ensureShellCloseAudit(intent terminalFinalizationIntent) error {
	if intent.ShellAudit == nil {
		return nil
	}
	if intent.Key == "" || intent.SessionID == "" || intent.MachineID == "" {
		return errors.New("shell.close durable identity is incomplete")
	}
	expected := AuditEntry{
		At: intent.ShellAudit.At.UTC().Truncate(time.Microsecond), Kind: AuditShellClose,
		MachineID: intent.MachineID, SessionID: intent.SessionID, Actor: intent.ShellAudit.Actor,
		Target: intent.Key, Result: "ok", Detail: intent.ShellAudit.Detail,
	}
	query := AuditQuery{Kind: AuditShellClose, Target: intent.Key, Limit: 2}
	stableReportID := "kite-audit-shell-close-" + strings.TrimPrefix(intent.Key, "kite:finalize:")
	forwardConfirmed := func() {
		if forwarder, ok := a.audit.(interface {
			ForwardConfirmed(AuditEntry, string)
		}); ok {
			forwarder.ForwardConfirmed(expected, stableReportID)
		}
	}
	stableEntryState := func(rows []AuditEntry) (bool, error) {
		for _, entry := range rows {
			if entry.Target != intent.Key {
				continue
			}
			if !samePersistedAuditEntry(entry, expected) {
				return false, errors.New("shell.close audit dedupe key payload conflict")
			}
			return true, nil
		}
		return false, nil
	}
	rows, err := queryAuditChecked(a.audit, query)
	if err != nil {
		return err // query outage is not confirmed absence; never append speculatively.
	}
	found, err := stableEntryState(rows)
	if err != nil {
		return err
	}
	if found {
		forwardConfirmed()
		return nil
	}
	if local, ok := a.audit.(interface{ LogLocalConfirmed(AuditEntry) error }); ok {
		if err := local.LogLocalConfirmed(expected); err != nil {
			return err
		}
	} else if local, ok := a.audit.(interface{ LogConfirmed(AuditEntry) error }); ok {
		if err := local.LogConfirmed(expected); err != nil {
			return err
		}
	} else {
		a.audit.Log(expected)
	}
	rows, err = queryAuditChecked(a.audit, query)
	if err != nil {
		return err
	}
	found, err = stableEntryState(rows)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("shell.close audit append was not confirmed")
	}
	forwardConfirmed()
	return nil
}

// broadcastSessionEvent 按会话所属机器的 owner 定向推一帧会话事件。
// 会话级 scope：grantee 只收 grant 内会话的 JSON 直播（term.output/turn.delta/usage 等）；
// per-frame 校验 → owner 中途撤 grant，grantee 当帧即断流（撤销即断流）。
func (a *App) broadcastSessionEvent(sessionID string, f wire.Frame) {
	a.hub.BroadcastFiltered(f, func(actor string) bool {
		return a.sessionAccessibleTo(actor, sessionID)
	})
}

// ===================== 下行：web 命令 =====================

// activeSessionExecutionAllowed is the active-credential barrier for commands that
// can make an existing daemon/session execute or resume work.  Visibility is kept
// separate on purpose: an owner may still inspect retained history after revoke or
// while the scope backend is unavailable, but that retained projection must never
// become an executable capability.
func (a *App) activeSessionExecutionAllowed(actor, sessionID, operation string) bool {
	sess, ok := a.sessions.Get(sessionID)
	if !ok || sessionRequiresMachineOwner(sess) && !a.sessionVisibleToActor(actor, sess) {
		return false
	}
	allowed, err := a.sessionWithinEffectiveScope(actor, sess)
	if err != nil || !allowed {
		a.log.Warn("relay: existing-session execution scope unavailable or inactive, fail-close",
			zap.String("operation", operation), zap.String("actor", actor),
			zap.String("machine", sess.MachineID), zap.String("session", sessionID), zap.Error(err))
		return false
	}
	return true
}

// activeMachineExecutionAllowed is the sessionless form used by approval/review
// requests that are anchored only to a machine.  A confirmed active scope is still
// required before an allow/answer can reach the daemon.
func (a *App) activeMachineExecutionAllowed(actor, machineID, operation string) bool {
	_, active, err := a.effectiveScope(actor, machineID)
	if err != nil || !active {
		a.log.Warn("relay: machine execution scope unavailable or inactive, fail-close",
			zap.String("operation", operation), zap.String("actor", actor),
			zap.String("machine", machineID), zap.Error(err))
		return false
	}
	return true
}

// handleWebCommandCtx 处理 web 下行的一条命令：审计（含 source_ip/ua）+ 路由到对应 daemon。
// srcIP/ua 由 ws_web.go 从连接捕获透传（浏览器 WS 单一调用点）；空表示无来源上下文（单测 / 内部调用）。
// origin 是发起的 web 连接：文件请求据此登记 reqId→连接，使文件内容响应定向回发起方；
// 内部 / 单测调用传 nil（其文件响应据此被诚实丢弃，不回退机器级广播）。
func (a *App) handleWebCommandCtx(actor, srcIP, ua string, origin *wsConn, f wire.Frame, resolvedFlags ...bool) {
	resolvedContainer := len(resolvedFlags) > 0 && resolvedFlags[0]
	frameCtx := schedule.WithSource(context.Background(), frameSource(f.Type))
	_, finish, admissionErr := a.webOpGate().Admit(frameCtx, actor)
	if admissionErr != nil {
		var start wire.SessionStart
		if f.Type == wire.TypeSessionStart && f.Decode(&start) == nil && start.ContainerID != "" {
			if a.containerSessions == nil {
				recordSessionTargetFailure(a, nil, actor, srcIP, ua, start, "web.account_admission", admissionErr)
				return
			}
			a.containerSessions.RecordContainerStartFailure(actor, srcIP, ua, start, "web.account_admission", admissionErr)
		}
		return
	}
	defer finish()

	// 网页命令拦截器（云服务器终端等）：在账号闸之后、核心分派之前，有一个认领就不再往下走。
	if a.interceptWebCommand(ext.BeforeWebCommand, actor, srcIP, ua, origin, f) {
		return
	}
	switch f.Type {
	case wire.TypeSessionStart:
		var request webSessionStart
		if f.Decode(&request) != nil {
			return
		}
		if a.containerSessions == nil && request.ContainerID != "" {
			denySessionTargetStart(a, nil, actor, srcIP, ua, request.SessionStart, containerStartFailure("resolve.availability", errors.New(ext.FeatureUnavailable)))
			return
		}
		if !resolvedContainer {
			pending, err := a.prepareWebContainerStart(actor, srcIP, ua, origin, &request)
			if err != nil {
				a.containerSessions.DenyWebContainerStart(actor, srcIP, ua, request.SessionStart, err)
				return
			}
			if pending {
				return
			}
		}
		cmd := request.SessionStart
		// 容器准备之后再问一次拦截器（ssh 会话由云服务器终端接走），帧按准备好的命令重建。
		if prepared, err := wire.NewFrame(wire.TypeSessionStart, cmd); err == nil &&
			a.interceptWebCommand(ext.AfterContainerPrepare, actor, srcIP, ua, origin, prepared) {
			return
		}
		journeyStatus, journeyReason := "denied", "unknown"
		defer func() {
			a.observeJourney("start_attempt", actor, cmd.MachineID, "", cmd.RequestID, journeyStatus, journeyReason)
		}()
		startFailureStage := "web.dispatch"
		denyStart := func(machine, code, message string, ids ...string) {
			journeyReason = a.journeyFailureReason(code)
			if cmd.ContainerID != "" && code == "request_unavailable" {
				a.containerSessions.RecordContainerStartFailure(actor, srcIP, ua, cmd, startFailureStage, errors.New(code))
			}
			a.emitStartDenied(machine, code, message, ids...)
		}
		cmd.RequestID = strings.TrimSpace(cmd.RequestID)
		if len(cmd.RequestID) > 160 {
			denyStart(cmd.MachineID, "invalid_request_id", "", cmd.RequestID)
			return
		}
		if cmd.MachineID == "" && cmd.ServerID != "" {
			a.startHostedTerminal(frameCtx, actor, srcIP, ua, origin, cmd)
			return
		}
		// 子进程密钥只能由 relay 内部链路填写。普通 web 客户端绝不能借 session.start 注入任意环境变量。
		cmd.EphemeralEnv = nil
		// 同理：生态互联的工具面与凭据一律由 relay 现查现填（见下方 appMCPForSession），
		// web 传上来的一概丢弃——否则任何登录用户都能给自己的会话塞任意 MCP 端点与环境变量。
		cmd.AppMCP = nil
		cmd.AppEnv = nil
		cmd.AppMCPUnavailable = false
		// 行动身份只能由 relay 内部协调器签发。浏览器提交的 project / role / attempt
		// 无条件清空，避免普通会话伪装领队或抢占 WorkOrder。
		cmd.ActionProjectID = ""
		cmd.ActionWorkOrderID = ""
		cmd.ActionRole = ""
		cmd.ActionAttempt = 0
		// 会话用途：web 自报的先原样留着，等下面 agent 解析完
		// 再由 relay 核一遍——**判定必须在 agent 回落之后**，否则「用该机默认 agent 起会话」
		// 这条路上 agent 还是空的，核出来永远不匹配。
		isShell := cmd.Kind == wire.SessionKindShell
		if !isShell {
			// 浏览器不能把 shell 专属字段夹带进 agent 启动；保持协议面最小。
			cmd.ShellProfile = ""
		} else if !cmd.ShellProfile.Valid() {
			denyStart(cmd.MachineID, "shell_profile_invalid", "不支持的 Windows Shell 类型", cmd.RequestID)
			return
		}
		// 已合并掉的旧电脑编号先换成新电脑：别名解析在默认目录与其它校验之前。
		cmd.MachineID, _ = a.resolveTargetAlias(actor, cmd.MachineID)
		// 没说在哪个目录 → 补该机生效的默认目录（用户设的优先，否则机器上报的）；显式给了就不动。
		cmd.Workspace = a.withDefaultWorkspace(cmd.MachineID, cmd.Workspace)
		// [B9] agent 会话未指定 agent → 回落该机默认 agent（机器设置持久化的 scope.DefaultAgent）；
		// 仍空则由 daemon 兜底 claude。在 scope 校验前解析，使后续 scope/审计用解析后的真 agent。
		if !isShell && cmd.Agent == "" {
			if da := a.defaultAgentFor(cmd.MachineID); da != "" {
				cmd.Agent = da
			}
		}
		// 现在 agent 定下来了，才核得准「这次起的是不是那台记忆智能体」。
		// 🔴 自报的身份一律不作数：核不过就清空，会话照起，只是没有这个身份。
		cmd.Purpose = a.authoritativeSessionPurpose(actor, cmd.Purpose, isShell, cmd.MachineID, cmd.Agent)
		cmd.ToolProfile = ""
		var shellScope MachineScope
		var shellPolicy *wire.WorkspacePolicy
		if isShell {
			var code, message string
			shellScope, shellPolicy, code, message = a.startShellGate(actor, srcIP, ua, cmd)
			if code == "demo_denied" || code == "not_found" {
				return // Existing web behavior: audit and silently refuse these two cases.
			}
			if code != "" {
				denyStart(cmd.MachineID, code, message, cmd.RequestID)
				return
			}
		} else if !a.ownsMachine(actor, cmd.MachineID) {
			a.denyCrossTenant(actor, cmd.MachineID, "", "session.start")
			return
		}
		mentionText := ""
		if !isShell && wire.HasMentionToken(cmd.InitialPrompt) {
			if a.checkMentionTokens(actor, cmd.InitialPrompt) != nil {
				denyStart(cmd.MachineID, "invalid_input", "", cmd.RequestID)
				return
			}
			mentionText, cmd.InitialPrompt = cmd.InitialPrompt, expandMentionTokens(cmd.InitialPrompt)
		}
		if !isShell {
			if replayed, replayErr := a.replayWebInitialStart(context.Background(), actor, origin, cmd); replayed {
				if replayErr != nil {
					code := "request_unavailable"
					if errors.Is(replayErr, errDeliveryConflict) {
						code = "delivery_conflict"
					}
					startFailureStage = "web.initial.replay"
					denyStart(cmd.MachineID, code, "", cmd.RequestID)
				}
				return
			}
		}
		// 会员 entitlement 闸：expired / 机器超额 / 并发超 MaxConcurrent / 流量达上限 →
		// 拦**新建**会话（含 shell），复用 emitStartDenied 回 session.error；已在跑会话不走此路径、不受影响。
		// 设备类型闸（· S2-14）：环境机 / 生产机不用来开智能体会话；用户自己开的 shell 终端不受限。
		if !isShell {
			if code, msg := a.machinePurposeGate(cmd.MachineID); code != "" {
				a.audit.Log(AuditEntry{Kind: a.gateAuditText().DeniedKind, MachineID: cmd.MachineID, Actor: actor, SourceIP: srcIP, UA: ua, Detail: "denied: " + code})
				denyStart(cmd.MachineID, code, msg, cmd.RequestID)
				return
			}
		}
		if !isShell {
			if !a.guardSessionStart(actor, cmd.MachineID, cmd.RequestID) {
				return
			}
			if !a.hub.DaemonOnline(cmd.MachineID) {
				a.log.Warn("relay: 起会话目标机器不在线", zap.String("machine", cmd.MachineID))
				denyStart(cmd.MachineID, "machine_offline", "目标机器当前不在线", cmd.RequestID)
				return
			}
			if code := a.readinessStartCode(frameCtx, cmd.MachineID, cmd.Agent); code != "" {
				denyStart(cmd.MachineID, code, "当前还不能开始，请先检查这台电脑的准备情况。", cmd.RequestID)
				return
			}
		}
		// Check the carrier before model options so an older daemon can return its upgrade message.
		transportProbe := cmd
		transportProbe.Model, transportProbe.Effort = strings.TrimSpace(cmd.Model), strings.TrimSpace(cmd.Effort)
		transport, transportCode := a.acpStartTransport(transportProbe)
		if transportCode != "" {
			message := transportCode
			if transportCode == wire.DSHUpdateRequired {
				message = dshUpdateRequiredMessage
			}
			denyStart(cmd.MachineID, transportCode, message, cmd.RequestID)
			return
		}
		// 深度只放行那台机器上那一家此刻可选的档位（自报清单 ∩ 交互启动已核实 ∩ daemon 声明能力位）。
		// 不在清单里 → **拒绝**（与模型、MCP 起会话同一口径，不悄悄降级）：用户明确选了一档，起出来却是别的，
		// 是「以为换了、其实没换」。界面只给清单内的值，走到这里的是过期清单或老客户端；不带深度的请求不受影响。
		if !isShell {
			if cmd.Effort = strings.TrimSpace(cmd.Effort); cmd.Effort != "" {
				effortCtx, cancelEffort := context.WithTimeout(frameCtx, 2*time.Second)
				err := a.checkSessionEffort(effortCtx, cmd.MachineID, cmd.Agent, cmd.Model, cmd.Effort)
				cancelEffort()
				if err != nil {
					code, message := errEffortUnsupported, "这个智能体在这台机器上不能选这一档思考深度，请换一个或使用默认"
					if e, ok := err.(hintedError); ok {
						code = e.code
					}
					if code == errEffortRequiresModel {
						message = "OpenCode 的思考深度要连同模型一起选，请先选模型"
					}
					denyStart(cmd.MachineID, code, message, cmd.RequestID)
					return
				}
			}
		} else {
			cmd.Effort = ""
		}
		// 模型：与深度不同，这里**拒绝**而不是静默清空——用户明确选了一个模型，起出来却是别的，
		// 是最坏的形态（以为换了、其实没换）。shell 会话没有模型这回事，带了直接丢弃。
		if isShell {
			cmd.Model = ""
		} else if cmd.Model = strings.TrimSpace(cmd.Model); cmd.Model != "" {
			modelCtx, cancelModel := context.WithTimeout(frameCtx, 2*time.Second)
			code := a.checkSessionModel(modelCtx, cmd.MachineID, cmd.Agent, cmd.Model)
			cancelModel()
			switch code {
			case errModelUpgradeRequired:
				denyStart(cmd.MachineID, code, "这台机器上的云鸢需要更新后才能选择模型", cmd.RequestID)
				return
			case errModelInvalid:
				denyStart(cmd.MachineID, code, "这个智能体在这台机器上不能选这个模型，请换一个或使用默认", cmd.RequestID)
				return
			}
		}
		// Token scope 限定常规智能体与工作区前缀，自定义智能体只允许机主启动。
		// 走 effectiveScope 单一收口——grantee 起会话用 grant∩token（收窄根随 cmd.Workspace
		// 传 daemon 形成真双重）；owner 仍 token.Scope。绝不直读 ScopeOf（CI 红线守护）。
		scope, workspacePolicy := shellScope, shellPolicy
		if !isShell {
			var scopeOK, validPolicy bool
			var scopeErr error
			scope, scopeOK, scopeErr = a.effectiveScope(actor, cmd.MachineID)
			if scopeErr != nil || !scopeOK {
				a.log.Warn("relay: 起会话 scope 暂不可用或机器凭证已失效，fail-close",
					zap.String("machine", cmd.MachineID), zap.Error(scopeErr))
				denyStart(cmd.MachineID, "machine_scope_unavailable", "机器权限状态暂不可用，请稍后重试", cmd.RequestID)
				return
			}
			workspacePolicy, validPolicy = workspacePolicyFromScope(scope)
			if !validPolicy || !a.daemonCanEnforceWorkspacePolicy(cmd.MachineID, workspacePolicy) {
				a.log.Warn("relay: 起会话无法建立 canonical workspace jail，fail-close",
					zap.String("machine", cmd.MachineID))
				denyStart(cmd.MachineID, "workspace_jail_required", "目标接入程序需升级后才能执行受限工作区动作", cmd.RequestID)
				return
			}
			if strings.HasPrefix(strings.TrimSpace(cmd.Agent), "custom:") {
				owner, err := a.ownsMachineStrictChecked(actor, cmd.MachineID)
				if err != nil {
					denyStart(cmd.MachineID, "machine_scope_unavailable", agenttext.T(agenttext.ZH, "relay.shell.scope_unavailable", nil), cmd.RequestID)
					return
				}
				if !owner || isDevEscapeActor(actor) {
					denyStart(cmd.MachineID, "shell_owner_only", agenttext.T(agenttext.ZH, "relay.shell.owner_only", nil), cmd.RequestID)
					return
				}
			}
			if !scope.AllowsAgent(cmd.Agent) {
				a.log.Warn("relay: 起会话被 scope 拒绝（agent/shell）",
					zap.String("machine", cmd.MachineID), zap.String("scopeKey", cmd.Agent), zap.Bool("shell", false))
				denyStart(cmd.MachineID, "agent_not_granted", "该机未授予所选智能体权限", cmd.RequestID)
				return
			}
			if !scope.AllowsWorkspace(cmd.Workspace) {
				a.log.Warn("relay: 起会话被 scope 拒绝（workspace）",
					zap.String("machine", cmd.MachineID), zap.String("workspace", cmd.Workspace))
				denyStart(cmd.MachineID, "workspace_not_granted",
					"该机未授予该工作区权限："+cmd.Workspace, cmd.RequestID)
				return
			}
		}
		// 权威填入发起 actor（覆盖任何 web 传值，防伪造）：daemon 原样回流 SessionStarted.StartedBy，
		// relay 据此落 Session.StartedBy 贯穿创建→归档（grantee 起的会话归 grantee、owner 仍能看自己机器上 grantee 会话）。
		// [should-fix STB-3] 重建帧失败 **fail-closed**：不回退 web 原传帧（其 StartedBy 可被 web 伪造），直接拒起会话
		// （marshal 简单结构体几乎不可能失败；宁拒一次也不路由带伪造 StartedBy 的帧）。
		authority := authorityGranteeWeb
		if !isShell && origin != nil && origin.userWeb {
			if owns, err := a.ownsMachineStrictChecked(actor, cmd.MachineID); err == nil && owns {
				authority = authorityOwnerWeb
			}
		}
		mode, modeCode := requestedPermissionMode(scope, a.reportedDispatchCaps(cmd.MachineID, cmd.Agent), cmd.Agent, cmd.PermissionMode, authority)
		if modeCode != "" {
			denyStart(cmd.MachineID, modeCode, "", cmd.RequestID)
			return
		}
		cmd.PermissionMode = mode
		cmd.StartedBy = actor
		cmd.WorkspacePolicy = workspacePolicy
		cmd.Transport = transport
		// 生态互联注入：relay 权威填入本 owner 已连接应用的
		// 工具面与凭据。放在最后一步、覆盖 web 传值——上面已把 AppMCP/AppEnv 与 EphemeralEnv 一并清过，
		// 客户端无从伪造。agent 会话拿工具 + 环境变量，shell 会话只拿环境变量（裸 shell 没有工具面，
		// 但用户在里面手跑 agent 要能直接取到 token）。
		kindForInject := ""
		if isShell {
			kindForInject = "shell"
		}
		if p, ok := installedOperation[ext.SessionAppProvider](a.plugins); ok {
			cmd.AppMCP, cmd.AppEnv, cmd.AppMCPUnavailable = p.SessionApps(frameCtx, actor, kindForInject)
		}
		rf, e := wire.NewFrame(wire.TypeSessionStart, cmd)
		if e != nil {
			a.log.Warn("relay: 重建 session.start 帧失败，拒起会话（fail-closed 防 StartedBy 伪造）",
				zap.String("machine", cmd.MachineID), zap.Error(e))
			denyStart(cmd.MachineID, "start_encode_failed", "启动请求无法发送", cmd.RequestID)
			return
		}
		// 与最后一个 session.done 的升级判定共用 machine lifecycle stripe。reservation
		// 在 daemon 回 session.started / 无 sessionId 的 session.error 前一直计作活跃工作；
		// upgrade drain 一旦建立则拒绝新请求，消除“刚判空闲又抢入会话”的竞态。
		// 账号级起会话频率限制（见 session_start_rate.go）：所有前置检查（归属 / 权益 / 操作密码 / 在线 / scope / 模型）
		// 都过了才占名额，路由没成功再退还——被别的原因拒掉的请求不吃名额。
		if ok, code, msg := a.takeSessionStartSlot(actor); !ok {
			a.audit.Log(AuditEntry{Kind: a.gateAuditText().DeniedKind, MachineID: cmd.MachineID, Actor: actor, Detail: "denied: " + code})
			denyStart(cmd.MachineID, code, msg, cmd.RequestID)
			return
		}
		if !atValidIDs(cmd.Attachments) || (len(cmd.Attachments) > 0 && (isShell || len(cmd.InitialAttachments) > 0)) {
			a.refundSessionStartSlot(actor)
			denyStart(cmd.MachineID, "invalid_input", "", cmd.RequestID)
			return
		}
		var initial *sessionDelivery
		if !isShell && (cmd.InitialPrompt != "" || len(cmd.InitialAttachments) > 0 || len(cmd.Attachments) > 0) {
			if cmd.RequestID == "" {
				cmd.RequestID = uuid.NewString()
			}
			if cmd.RequestedSessionID == "" {
				if cmd.InitialDeliveryID != "" {
					cmd.RequestedSessionID = sessionCommandSessionID(actor, "web-initial:"+cmd.InitialDeliveryID)
				} else {
					cmd.RequestedSessionID = "s_" + uuid.NewString()
				}
			}
			parsed, parseErr := uuid.Parse(strings.TrimPrefix(cmd.RequestedSessionID, "s_"))
			if !strings.HasPrefix(cmd.RequestedSessionID, "s_") || parseErr != nil || cmd.RequestedSessionID != "s_"+parsed.String() {
				a.refundSessionStartSlot(actor)
				denyStart(cmd.MachineID, "invalid_request_id", "", cmd.RequestID)
				return
			}
			if cmd.InitialDeliveryID != "" {
				unlock, lockErr := a.deliveryLanes.LockCtx(context.Background(), cmd.RequestedSessionID)
				if lockErr != nil {
					startFailureStage = "web.initial.lock"
					a.refundSessionStartSlot(actor)
					denyStart(cmd.MachineID, "request_unavailable", "", cmd.RequestID)
					return
				}
				defer unlock()
				old, lookupErr := a.deliveries.lookup(context.Background(), actor, cmd.RequestedSessionID, cmd.InitialDeliveryID)
				if lookupErr == nil {
					a.refundSessionStartSlot(actor)
					if old.InitialMachineID != cmd.MachineID || old.TextHash != deliveryHash(cmd.InitialPrompt) || (len(cmd.Attachments) == 0 && !sameAttachments(old.Attachments, cmd.InitialAttachments)) || !atSameIDs(old.StagedAttachmentIDs, cmd.Attachments) {
						denyStart(cmd.MachineID, "delivery_conflict", "", cmd.RequestID)
						return
					}
					if existing, ok := a.sessions.Get(cmd.RequestedSessionID); ok && origin != nil {
						ack, err := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{RequestID: cmd.RequestID, InitialDeliveryID: old.DeliveryID, SessionID: existing.ID, MachineID: existing.MachineID, Agent: existing.Agent, Vendor: existing.Vendor, Workspace: existing.Workspace, TUI: existing.TUI, Kind: existing.Kind, Transport: existing.Transport, Model: existing.Model, Effort: existing.Effort})
						if err == nil {
							origin.enqueue(ack)
						}
					} else if old.State == "failed" {
						_, _ = a.replayWebInitialStart(context.Background(), actor, origin, cmd)
					}
					return
				}
				if !errors.Is(lookupErr, sql.ErrNoRows) {
					startFailureStage = "web.initial.lookup"
					a.refundSessionStartSlot(actor)
					denyStart(cmd.MachineID, "request_unavailable", "", cmd.RequestID)
					return
				}
			}
			if _, exists := a.sessions.Get(cmd.RequestedSessionID); exists {
				a.refundSessionStartSlot(actor)
				denyStart(cmd.MachineID, "invalid_request_id", "启动请求标识无效", cmd.RequestID)
				return
			}
			legacy := !a.hub.DaemonSupportsInitialDelivery(cmd.MachineID) && len(cmd.Attachments) == 0
			id := cmd.InitialDeliveryID
			if id == "" {
				id = "initial:" + cmd.RequestedSessionID
			}
			d, err := a.acceptInitialDelivery(context.Background(), actor, cmd.MachineID, cmd.RequestedSessionID, id, cmd.InitialPrompt, mentionText, "web", cmd.RequestID, cmd.InitialAttachments, &wire.DeliveryOrigin{Kind: wire.OriginPage, RequestID: cmd.RequestID}, legacy, cmd.Attachments...)
			if err != nil {
				a.refundSessionStartSlot(actor)
				denyStart(cmd.MachineID, "invalid_input", "", cmd.RequestID)
				return
			}
			initial = &d
			claimed, claimErr := a.deliveries.claimInitialStart(context.Background(), d)
			if claimErr != nil {
				startFailureStage = "web.initial.claim"
				a.refundSessionStartSlot(actor)
				denyStart(cmd.MachineID, "request_unavailable", "", cmd.RequestID)
				return
			}
			if !claimed {
				a.refundSessionStartSlot(actor)
				return
			}
			if legacy {
				cmd.InitialPrompt = legacyInitialPrompt(cmd.InitialPrompt, cmd.InitialAttachments)
			}
			cmd.InitialDeliveryID = id
			if len(cmd.Attachments) > 0 {
				cmd.InitialPrompt = ""
				cmd.InitialAttachments = nil
				cmd.InitialDeliveryID = ""
				cmd.Attachments = nil
			}
			rf, e = wire.NewFrame(wire.TypeSessionStart, cmd)
			if e != nil {
				initial.State, initial.Outcome, initial.Reason = "failed", "failed", "session_ended"
				_ = a.deliveries.update(context.Background(), *initial)
				a.refundSessionStartSlot(actor)
				denyStart(cmd.MachineID, "start_encode_failed", "启动请求无法发送", cmd.RequestID)
				return
			}
		}
		route := a.routeSessionStart(cmd.MachineID, rf)
		routed, upgradeDraining := route.Routed, route.UpgradeDraining
		if !routed {
			if initial != nil {
				initial.State, initial.Outcome, initial.Reason = "failed", "failed", "session_ended"
				_ = a.deliveries.update(context.Background(), *initial)
			}
			a.refundSessionStartSlot(actor)
		}
		if route.KindCode != "" {
			denyStart(cmd.MachineID, route.KindCode, route.KindMessage, cmd.RequestID)
			return
		}
		if upgradeDraining {
			denyStart(cmd.MachineID, "machine_upgrading", "接入程序正在自动升级，重连后即可新建会话", cmd.RequestID)
			return
		}
		if !routed {
			denyStart(cmd.MachineID, "route_unavailable", "启动请求未能送达目标机器", cmd.RequestID)
			return
		}

		journeyStatus, journeyReason = "accepted", ""
		a.observeJourney("start_received", actor, cmd.MachineID, "", cmd.RequestID, "accepted", "")
		// 只有命令真实入 daemon 队列后才记成功审计；升级 drain 拒绝或离线竞态不得冒充已起。
		promptNote := ""
		if cmd.InitialPrompt != "" {
			promptNote = " · initialPrompt: " + textx.TruncForAudit(cmd.InitialPrompt)
		}
		if cmd.PermissionMode != "" {
			promptNote += " · permissionMode: " + textx.TruncForAudit(string(cmd.PermissionMode))
		}
		if cmd.Model != "" {
			promptNote += " · model: " + textx.TruncForAudit(cmd.Model)
		}
		if isShell {
			a.audit.Log(AuditEntry{
				Kind: AuditShellOpen, MachineID: cmd.MachineID, Actor: actor, SourceIP: srcIP, UA: ua,
				Target: cmd.Workspace, Result: "dispatched", Detail: "shell @ " + cmd.Workspace + promptNote,
				PermissionMode: textx.TruncForAudit(string(cmd.PermissionMode)), Model: textx.TruncForAudit(cmd.Model),
			})
		} else {
			a.audit.Log(AuditEntry{
				Kind: AuditSessionStart, MachineID: cmd.MachineID, Actor: actor, SourceIP: srcIP, UA: ua,
				Target: cmd.Agent + " @ " + cmd.Workspace, Result: "dispatched", Detail: cmd.Agent + " @ " + cmd.Workspace + promptNote,
				PermissionMode: textx.TruncForAudit(string(cmd.PermissionMode)), Model: textx.TruncForAudit(cmd.Model),
			})
		}

	case wire.TypeSessionPrompt:
		var cmd wire.SessionPrompt
		if f.Decode(&cmd) != nil {
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok {
			a.log.Warn("relay: prompt 找不到会话所属机器", zap.String("session", cmd.SessionID))
			return
		}
		// 多租守门：非 owner 不得对他人会话发 prompt。
		if !a.ownsMachine(actor, machineID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "session.prompt")
			return
		}
		// 会话级 scope：grantee 不得对 grant 外会话发 prompt（owner 豁免内建）。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "session.prompt")
			return
		}
		// Every web carrier must use persistent delivery. Internal PTY leader
		// messages retain session.prompt; web input never opens a turn here.
		if reply, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{SessionID: cmd.SessionID, MachineID: machineID, Code: "delivery_required"}); err == nil {
			a.broadcastSessionEvent(cmd.SessionID, reply)
		}

	case wire.TypeSessionStop:
		var cmd wire.SessionStop
		if f.Decode(&cmd) != nil {
			return
		}
		a.stopSessionAs(actor, srcIP, ua, cmd.SessionID, "")

	case wire.TypeSessionKill:
		var cmd wire.SessionKill
		if f.Decode(&cmd) != nil {
			return
		}
		a.closeIntents.note(cmd.SessionID, "", "")
		a.killSessionAs(actor, origin, srcIP, ua, cmd, "")

	case wire.TypeTermInput:
		// 真 TUI 镜像按键：按 sessionId 反查机器、多租守门后路由给 daemon 写进 PTY。
		// **不落 audit**——裸按键流逐字落审计无意义且膨胀（操作审计在 session.start/kill 已覆盖「谁开了哪个 TUI」）。
		// 守门与路由收在 relayTermInput，与 MCP 的 send_session_input 同一处判定；
		// 拒绝时就地告知网页；不把控制队列接纳当作已写进PTY。
		var cmd wire.TermInput
		if f.Decode(&cmd) != nil {
			return
		}
		// 拒收只告诉发起这条输入的连接：带 requestId 的已在 routeWebTermInput 里回了回执；
		// 不带的（单键）只有「机器不在线」值得告诉用户，其余原因网页本地已拦（会话已结束等）。
		// 不再向账号的所有连接广播 session.error——那会写进会话历史、亮全局红横幅。
		if code := a.routeWebTermInput(actor, origin, cmd); (code == "machine_offline" || code == "input_queue_full") && cmd.RequestID == "" {
			a.replyLimitedTermInput(origin, cmd.SessionID, code)
		}

	case wire.TypeTermResize:
		// 真 TUI 镜像尺寸变化：同 term.input 路由（守门 + 反查），daemon pty.Setsize。内部协议、不落 audit。
		var cmd wire.TermResize
		if f.Decode(&cmd) != nil {
			return
		}
		if a.isHostedTerminal(cmd.SessionID) {
			a.resizeHostedTerminal(actor, cmd)
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok {
			return
		}
		if !a.ownsMachine(actor, machineID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.resize")
			return
		}
		// 会话级 scope：grantee 不得 resize grant 外会话终端。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.resize")
			return
		}
		if !a.activeSessionExecutionAllowed(actor, cmd.SessionID, "term.resize") {
			return
		}
		a.routeToDaemon(machineID, f)
		// 把 PTY 权威尺寸抄送给同会话**除发送者外**的其他 web 连接：
		// follower 端据此钉行列（CSS 缩放适配），不再各自 fit-上报打 SIGWINCH 乒乓（残影触发器）。
		// 可见性守门与 term.output 直播同用 sessionAccessibleTo per-frame 过滤（不叠 watch 门——本帧是
		// 低频控制面单帧，且给未观看端预置权威行列反而有益）；旧 web 未知帧安全忽略。
		// 瞬态抖动帧（「重绘」rows∓1 jiggle）不抄送——不是权威尺寸变更（[评审修]，否则一端点重绘、
		// 其他 follower 全跟着抖一轮且 controller 被误降级）。
		if cmd.Transient {
			return
		}
		if sf, e := wire.NewFrame(wire.TypeTermSize, wire.TermSize{
			SessionID: cmd.SessionID, Cols: cmd.Cols, Rows: cmd.Rows,
		}); e == nil {
			a.hub.BroadcastFilteredExcept(sf, origin, func(who string) bool {
				return a.sessionAccessibleTo(who, cmd.SessionID)
			})
		}

	case wire.TypeTermAttach:
		// 真 TUI 图片/文件上传：同路由守门，daemon 落 workspace + 注入路径。
		// 落 audit（写文件到用户机器是有意义动作，记「谁在哪会话传了什么名」，原文不进 audit）。
		var cmd wire.TermAttach
		if f.Decode(&cmd) != nil {
			return
		}
		sess, ok := a.sessions.Get(cmd.SessionID)
		if !ok {
			return
		}
		machineID := sess.MachineID
		if !a.ownsMachine(actor, machineID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.attach")
			return
		}
		// 会话级 scope：grantee 不得向 grant 外会话上传文件/图片。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.attach")
			return
		}
		policy, allowed, scopeErr := a.sessionWorkspacePolicy(actor, sess)
		if scopeErr != nil || !allowed {
			a.log.Warn("relay: 终端附件 scope 暂不可用或凭证已失效，fail-close",
				zap.String("machine", machineID), zap.String("session", cmd.SessionID), zap.Error(scopeErr))
			return
		}
		_ = policy
		// Legacy byte-carrying attachment frames are retired, including small files.
		if ef, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{
			SessionID: cmd.SessionID, MachineID: machineID,
			Code: "file_transfer_unavailable", Message: "file_transfer_unavailable",
		}); err == nil {
			a.hub.sendToWebConn(origin, ef)
		}

	case wire.TypeTermAttachPath:
		// 拖 workspace 内已存在文件/目录进终端 = 注入文件引用：
		// 按 sessionId 反查机器 → owner 守门 → scope.AllowsWorkspace(Root) → 审计 → 路由。
		// 沙箱解析在 daemon 侧（防穿越/逃逸）。复用 fileGuard 的 scope 闸（同文件操作口径）。
		var cmd wire.TermAttachPath
		if f.Decode(&cmd) != nil {
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok {
			return
		}
		if !a.ownsMachine(actor, machineID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.attach-path")
			return
		}
		// 会话级 scope：校验**会话本身**在 grant 内（与下方被引用文件根的 AllowsWorkspace
		// 闸正交——一管会话归属、一管引用文件路径）。grantee 不得对 grant 外会话注入文件引用。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.attach-path")
			return
		}
		if !a.activeSessionExecutionAllowed(actor, cmd.SessionID, "term.attach-path") {
			return
		}
		// scope 闸：受限 token / grantee 只能引用允许 workspace 内的文件（与 file.* 同口径）。
		// 走 effectiveScope 单一收口（绝不直读 ScopeOf，CI 红线守护）。
		scope, scopeOK, scopeErr := a.effectiveScope(actor, machineID)
		if scopeErr != nil || !scopeOK {
			a.log.Warn("relay: 终端文件引用 scope 暂不可用或凭证已失效，fail-close",
				zap.String("machine", machineID), zap.String("root", cmd.Root), zap.Error(scopeErr))
			return
		}
		policy, validPolicy := workspacePolicyFromScope(scope)
		if !validPolicy || !a.daemonCanEnforceWorkspacePolicy(machineID, policy) {
			a.log.Warn("relay: 终端文件引用无法建立 canonical workspace jail，fail-close",
				zap.String("machine", machineID))
			return
		}
		if len(scope.Workspaces) > 0 && !scope.AllowsWorkspace(cmd.Root) {
			a.log.Warn("relay: 终端文件引用被 scope 拒绝",
				zap.String("machine", machineID), zap.String("root", cmd.Root))
			return
		}
		cmd.WorkspacePolicy = policy
		routed, routeErr := wire.NewFrame(wire.TypeTermAttachPath, cmd)
		if routeErr != nil {
			return
		}
		a.audit.Log(AuditEntry{
			Kind: AuditFileRead, MachineID: machineID, SessionID: cmd.SessionID,
			Actor: actor, Detail: "term.attach-path: " + textx.TruncForAudit(cmd.RelPath),
		})
		a.routeToDaemon(machineID, routed)

	case wire.TypeConvSnapshotRequest:
		var cmd wire.ConvSnapshotRequest
		if f.Decode(&cmd) != nil || len(cmd.RequestID) > 128 {
			return
		}
		if origin == nil {
			return
		}
		if !origin.admitConvSnapshot(cmd.SessionID, time.Now()) {
			a.denyConversationSnapshot("", origin, cmd, wire.ConvSnapshotDeniedConnectionRateLimit)
			return
		}
		if cmd.Record {
			go a.serveRecordSnapshot(origin, cmd)
			return
		}
		if a.convStore != nil && !cmd.Tail {
			go a.serveStoredSnapshot(origin, cmd)
			return
		}
		a.requestLiveConversationSnapshot(origin, cmd)

	case wire.TypeConvEditRequest:
		var cmd wire.ConvEditRequest
		if f.Decode(&cmd) != nil || len(cmd.RequestID) > 128 || len(cmd.ActionID) > 256 {
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok || !a.ownsMachine(actor, machineID) || !a.sessionAccessibleTo(actor, cmd.SessionID) {
			return
		}
		a.requestConversationEdit(machineID, origin, cmd)

	case wire.TypeConvSubtaskRequest:
		var cmd wire.ConvSubtaskRequest
		if f.Decode(&cmd) != nil || len(cmd.RequestID) > 128 || len(cmd.ActionID) > 256 || len(cmd.Epoch) > 128 || cmd.BeforeSeq < 0 || cmd.SinceRev < 0 || cmd.Limit < 0 || cmd.BeforeSeq > 0 && cmd.SinceRev > 0 {
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok || !a.ownsMachine(actor, machineID) || !a.sessionAccessibleTo(actor, cmd.SessionID) {
			return
		}
		a.requestConversationSubtask(actor, origin, cmd)

	case wire.TypeTermSnapshotReq:
		// 真 TUI 重连补屏：同路由守门，daemon 回 term.snapshot.response。内部协议、不落 audit。
		var cmd wire.TermSnapshotRequest
		if f.Decode(&cmd) != nil {
			return
		}
		if a.isHostedTerminal(cmd.SessionID) {
			a.sendHostedSnapshot(actor, origin, cmd.SessionID)
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok {
			return
		}
		if !a.ownsMachine(actor, machineID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.snapshot.request")
			return
		}
		// 会话级 scope：grantee 不得请求 grant 外会话的补屏快照（越权读屏）。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.snapshot.request")
			return
		}
		a.routeToDaemon(machineID, f)

	case wire.TypeTermMenuSelect:
		// CLI 选项点选回流：守门与路由收在 selectTermMenuAs，与 MCP 的 answer_session_menu
		// 同一处判定。带 requestId 的点选一定有结局回给发起的那条连接（term.menu.result），不再静默丢弃。
		var cmd wire.TermMenuSelect
		if f.Decode(&cmd) != nil {
			return
		}
		a.routeWebTermMenuSelect(actor, origin, cmd)

	case wire.TypeConvAnswer:
		// 提问卡作答（web → relay → daemon）：via 由 relay 按入口填，不信网页自报；结局回给发起的那条连接。
		var cmd wire.ConvAnswer
		if f.Decode(&cmd) != nil {
			return
		}
		a.routeWebConvAnswer(actor, origin, cmd)

	case wire.TypePermissionResp:
		if _, err := a.resolveSessionPermission(actor, f); err != nil {
			a.log.Warn("permission resolution persistence failed", zap.Error(err))
		}

	case wire.TypeQuestionAnswer:
		// AskUserQuestion 回答：按 sessionId 反查所属机器 → owner 守门 → 路由给
		// daemon（daemon 经 control_response 把答案喂回 claude）。不进审批 Inbox、无审批计数变化。
		var cmd wire.QuestionAnswer
		if f.Decode(&cmd) != nil {
			return
		}
		machineID, ok := a.sessions.MachineOf(cmd.SessionID)
		if !ok {
			a.log.Warn("relay: question.answer 找不到会话所属机器", zap.String("session", cmd.SessionID))
			return
		}
		// 多租守门：非 owner 不得替他人会话回答交互提问。
		if !a.ownsMachine(actor, machineID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "question.answer")
			return
		}
		// 会话级 scope：grantee 不得替 grant 外会话回答交互提问。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, machineID, cmd.SessionID, "question.answer")
			return
		}
		if !a.activeSessionExecutionAllowed(actor, cmd.SessionID, "question.answer") {
			return
		}
		a.routeToDaemon(machineID, f)
		a.observePromptEpisode(cmd.SessionID, false)
		if changed, _ := a.sessions.SetBlockedTransition(cmd.SessionID, false, ""); changed {
			_ = a.publishCurrentPhase(cmd.SessionID)
			a.broadcastFleet()
		}

	case wire.TypeReviewResponse:
		var ans wire.ReviewAnswer
		if f.Decode(&ans) == nil && isProposalRef(ans.ReqID) {
			// 改条件的申请：只有用户本人的网页登录能同意 / 不同意（握手时定下的 userWeb，与 REST 同一判据）；
			// 委托短票、daemon 票（不带 Origin 头也能连 /v1/web/connect）连这一步都不通。
			if origin != nil && origin.userWeb {
				ctx, cancel := context.WithTimeout(frameCtx, 10*time.Second)
				_, _ = a.answerCriteriaProposal(ctx, actor, ans.ReqID, ans.Answer, decisionViaOfConn(origin))
				cancel()
			}
			return
		}
		a.resolveSessionReview(actor, f, decisionViaOfConn(origin))

	case wire.TypeDirListRequest:
		// 工作区目录浏览器：owner 守门 + scope.AllowsWorkspace 约束后路由给 daemon。
		var cmd wire.DirListRequest
		if f.Decode(&cmd) != nil {
			return
		}
		if !a.ownsMachine(actor, cmd.MachineID) {
			a.denyCrossTenant(actor, cmd.MachineID, "", "dir.list")
			return
		}
		if !a.hub.DaemonOnline(cmd.MachineID) {
			return
		}
		scope, scopeOK, scopeErr := a.effectiveScope(actor, cmd.MachineID)
		if scopeErr != nil || !scopeOK {
			a.log.Warn("relay: 目录浏览 scope 暂不可用或凭证已失效，fail-close",
				zap.String("machine", cmd.MachineID), zap.Error(scopeErr))
			return
		}
		policy, validPolicy := workspacePolicyFromScope(scope)
		if !validPolicy || !a.daemonCanEnforceWorkspacePolicy(cmd.MachineID, policy) {
			a.log.Warn("relay: 目录浏览无法建立 canonical workspace jail，fail-close",
				zap.String("machine", cmd.MachineID))
			return
		}
		cmd.WorkspacePolicy = policy
		// git 仓库扫描模式：Prefixes 一律 **relay 权威覆写**（客户端自报不被信任）——
		// 受限 scope 只在安全工作区前缀内扫（与 AllowsWorkspace 同口径）；不受限 = 清空（daemon 扫家目录）。
		if cmd.Mode == wire.DirListModeGit {
			cmd.Prefixes = nil
			if len(scope.Workspaces) > 0 {
				cmd.Prefixes = scope.Workspaces
			}
			if rf, e := wire.NewFrame(wire.TypeDirListRequest, cmd); e == nil {
				f = rf
			}
			a.routeToDaemon(cmd.MachineID, f)
			return
		}
		// scope.Workspaces 约束：受限 token / grantee 只能浏览允许前缀内的目录（防越权 ls 整机）。
		// 空 scope（默认 onboard）不限制；空 Path（家目录起点）在受限 scope 下改从首个允许前缀起。
		// 走 effectiveScope 单一收口——否则 grantee 用 owner 完整 scope `ls` 整机
		// 目录树（文件 API 过了、dirlist 仍漏）。AC-8 守卫测试断言 dirlist 路径也被收口拦。绝不直读 ScopeOf。
		if len(scope.Workspaces) > 0 {
			if cmd.Path == "" {
				cmd.Path = scope.Workspaces[0]
				if rf, e := wire.NewFrame(wire.TypeDirListRequest, cmd); e == nil {
					f = rf
				}
			} else if !scope.AllowsWorkspace(cmd.Path) {
				a.log.Warn("relay: 目录浏览被 scope 拒绝",
					zap.String("machine", cmd.MachineID), zap.String("path", cmd.Path))
				return
			}
		}
		if routed, err := wire.NewFrame(wire.TypeDirListRequest, cmd); err == nil {
			a.routeToDaemon(cmd.MachineID, routed)
		}

	case wire.TypeGitStatusRequest:
		// 会话工作区 git 状态卡：sessionId 反查会话登记的机器与 workspace
		// **权威覆写**（客户端自报 machineId/workspace 一律不信，与 dir.list git 模式 Prefixes
		// 同一信任口径），owner / 会话可见性 / workspace scope 三重守门后路由。找不到会话 /
		// daemon 离线 / 无 workspace → 静默丢（web 8s 超时诚实缺省，与 dir.list 黑洞语义一致）。
		var cmd wire.GitStatusRequest
		if f.Decode(&cmd) != nil {
			return
		}
		sess, ok := a.sessions.Get(cmd.SessionID)
		if !ok {
			return
		}
		if !a.ownsMachine(actor, sess.MachineID) {
			a.denyCrossTenant(actor, sess.MachineID, cmd.SessionID, "git.status")
			return
		}
		// 会话级 scope 收口：grantee 不得探 grant 外会话的工作区 git 态。
		// sessionAccessibleTo 内部已含 workspace 前缀 + agent 双收窄与 owner/dev 豁免
		// （authz.go ②③）——不再另写内联 effectiveScope 判定（避免与收口函数漂移，
		// 且内联版无 owner 豁免会对「owner 带受限 token」误拒、与响应侧口径分叉）。
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, sess.MachineID, cmd.SessionID, "git.status")
			return
		}
		policy, allowed, scopeErr := a.sessionWorkspacePolicy(actor, sess)
		if scopeErr != nil || !allowed {
			a.log.Warn("relay: git 状态 scope 暂不可用或凭证已失效，fail-close",
				zap.String("machine", sess.MachineID), zap.String("session", cmd.SessionID), zap.Error(scopeErr))
			return
		}
		if sess.Workspace == "" || !a.hub.DaemonOnline(sess.MachineID) {
			return
		}
		cmd.MachineID = sess.MachineID
		cmd.Workspace = sess.Workspace
		cmd.WorkspacePolicy = policy
		if rf, e := wire.NewFrame(wire.TypeGitStatusRequest, cmd); e == nil {
			a.routeToDaemon(sess.MachineID, rf)
		}

	case wire.TypeAgentQuotaRequest:
		// 账户级额度只接受 sessionId 作权威寻址；专用 handler 反查并覆写机器/agent/vendor，
		// 且要求严格机器 owner（分享 grantee 即便会话可见也不得读取）。
		a.handleAgentQuotaRequest(actor, origin, f)

	case wire.TypeGitExecRequest:
		// 会话工作区受控 git 写命令直执行：跨 「零 daemon git 写命令面」
		// 红线的受控面（经用户确认走路 α）。守门在读侧 git.status 三重之上再叠两道——
		// **grantee 禁写**（写权限 ≥ shell）+ op 白名单防御纵深（daemon 侧仍终判）——并每条落 audit。
		var cmd wire.GitExecRequest
		if f.Decode(&cmd) != nil {
			return
		}
		sess, ok := a.sessions.Get(cmd.SessionID)
		if !ok {
			return
		}
		if !a.ownsMachine(actor, sess.MachineID) {
			a.denyCrossTenant(actor, sess.MachineID, cmd.SessionID, "git.exec")
			return
		}
		if !a.sessionAccessibleTo(actor, cmd.SessionID) {
			a.denyCrossTenant(actor, sess.MachineID, cmd.SessionID, "git.exec")
			return
		}
		policy, allowed, scopeErr := a.sessionWorkspacePolicy(actor, sess)
		if scopeErr != nil || !allowed {
			a.log.Warn("relay: git 操作 scope 暂不可用或凭证已失效，fail-close",
				zap.String("machine", sess.MachineID), zap.String("session", cmd.SessionID), zap.Error(scopeErr))
			return
		}
		// grantee 禁写：git 写命令权限 ≥ shell（沿 R3「分享机禁裸 shell」同哲学），
		// 只有 owner / dev / 无主 可直执行；分享机（经 share 白名单接入的 grantee）一律拒——**定向回投
		// refused=scope 让 web 快速回退注入路**（交 agent 在其原生审批流执行，不等 8s 超时）。
		if !a.machineOwnerExempt(actor, sess.MachineID) {
			a.audit.Log(AuditEntry{
				Kind: AuditGitExec, MachineID: sess.MachineID, SessionID: cmd.SessionID, Actor: actor,
				Target: gitExecTarget(cmd.Op, cmd.Branch), Result: "denied: grantee write",
			})
			a.refuseGitExec(origin, cmd, wire.GitExecRefusedScope)
			return
		}
		// op 白名单防御纵深（与 daemon 共用 wire.IsAllowedGitOp）：非白名单不路由、定向拒、落 audit。
		if !wire.IsAllowedGitOp(cmd.Op) {
			a.audit.Log(AuditEntry{
				Kind: AuditGitExec, MachineID: sess.MachineID, SessionID: cmd.SessionID, Actor: actor,
				Target: gitExecTarget(cmd.Op, cmd.Branch), Result: "denied: whitelist",
			})
			a.refuseGitExec(origin, cmd, wire.GitExecRefusedWhitelist)
			return
		}
		if sess.Workspace == "" || !a.hub.DaemonOnline(sess.MachineID) {
			return
		}
		cmd.MachineID = sess.MachineID
		cmd.Workspace = sess.Workspace
		cmd.WorkspacePolicy = policy
		// 记发起审计锚：daemon 回响应帧不带 actor，靠 reqId 找回发起主体补记结果审计（ok/refused/error）。
		a.rememberGitExec(cmd.ReqID, gitExecAudit{
			actor: actor, machineID: sess.MachineID, sessionID: cmd.SessionID,
			op: cmd.Op, branch: cmd.Branch, workspace: sess.Workspace, at: time.Now(),
		})
		if rf, e := wire.NewFrame(wire.TypeGitExecRequest, cmd); e == nil {
			a.routeToDaemon(sess.MachineID, rf)
		}

	case wire.TypeFileTreeRequest:
		// 远程文件中转列树：owner+scope 守门后路由（沙箱在 daemon 侧）。
		var cmd wire.FileTreeRequest
		if f.Decode(&cmd) != nil {
			return
		}
		fail := func(reason string) {
			if origin != nil {
				frame, _ := wire.NewFrame(wire.TypeFileTreeResponse, wire.FileTreeResponse{ReqID: cmd.ReqID,
					MachineID: cmd.MachineID, Root: cmd.Root, RelPath: cmd.RelPath, Entries: []wire.FileEntry{}, Error: reason})
				origin.enqueue(frame)
			}
		}
		policy, allowed := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.tree")
		if !allowed {
			fail("无权限或机器离线")
			return
		}
		cmd.WorkspacePolicy = policy
		id := cmd.WatchID
		var watch wire.FileTreeUnwatch
		if cmd.Watch {
			if id == "" || origin == nil {
				fail("无效的监听编号")
				return
			}
			if origin.fileTreeWatches == nil {
				origin.fileTreeWatches = make(map[string]wire.FileTreeUnwatch)
				origin.fileWatchNamespace = uuid.NewString()
			}
			cmd.WatchID = origin.fileWatchNamespace + ":" + id
			watch = wire.FileTreeUnwatch{MachineID: cmd.MachineID, Root: cmd.Root, RelPath: cmd.RelPath, WatchID: cmd.WatchID}
			if prev, found := origin.fileTreeWatches[id]; found && prev != watch {
				fail("监听编号已用于另一个目录")
				return
			}
		}
		routed, err := wire.NewFrame(wire.TypeFileTreeRequest, cmd)
		if err != nil || !a.routeToDaemon(cmd.MachineID, routed) {
			fail("无权限或机器离线")
			return
		}
		if cmd.Watch {
			origin.fileTreeWatches[id] = watch
		}

	case wire.TypeFileTreeUnwatch:
		var cmd wire.FileTreeUnwatch
		if origin == nil || f.Decode(&cmd) != nil {
			return
		}
		if _, allowed := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.tree"); !allowed {
			return
		}
		if watch, found := origin.fileTreeWatches[cmd.WatchID]; found && watch.MachineID == cmd.MachineID && watch.Root == cmd.Root && watch.RelPath == cmd.RelPath {
			delete(origin.fileTreeWatches, cmd.WatchID)
			a.unwatchFileTree(watch)
		}

	case wire.TypeFilePutInit:
		var cmd wire.FilePutInit
		if f.Decode(&cmd) == nil {
			// 登记 reqId→发起连接 + Root，使文件内容响应定向回发起方（不机器级广播）。
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFilePutInit(actor, cmd)
		}

	case wire.TypeFilePutCommit:
		var cmd wire.FilePutCommit
		if f.Decode(&cmd) == nil {
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFilePutCommit(actor, cmd)
		}

	case wire.TypeFileGetRequest:
		var cmd wire.FileGetRequest
		if f.Decode(&cmd) == nil {
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFileGetRequest(actor, cmd)
		}

	case wire.TypeFileOpRequest:
		var cmd wire.FileOpRequest
		if f.Decode(&cmd) == nil {
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFileOpRequest(actor, cmd)
		}

	case wire.TypeFileReadRequest:
		var cmd wire.FileReadRequest
		if f.Decode(&cmd) == nil {
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFileReadRequest(actor, cmd)
		}

	case wire.TypeFileWriteRequest:
		var cmd wire.FileWriteRequest
		if f.Decode(&cmd) == nil {
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFileWriteRequest(actor, cmd)
		}

	case wire.TypeFileStatRequest:
		var cmd wire.FileStatRequest
		if f.Decode(&cmd) == nil {
			a.fileReqs.record(cmd.ReqID, origin, actor, cmd.MachineID, cmd.Root)
			a.onFileStatRequest(actor, cmd)
		}

	case wire.TypeSessionCommandRequest:
		var cmd wire.SessionCommandRequest
		if f.Decode(&cmd) == nil {
			a.onSessionCommandWeb(actor, origin, cmd)
		}

	case wire.TypeSessionChangesRequest:
		var cmd wire.SessionChangesRequest
		if f.Decode(&cmd) == nil {
			a.onSessionChangesWeb(actor, origin, cmd)
		}

	case wire.TypeSessionFileDiffRequest:
		var cmd wire.SessionFileDiffRequest
		if f.Decode(&cmd) == nil {
			a.onSessionFileDiffWeb(actor, origin, cmd)
		}

	default:
		a.log.Debug("relay: 忽略未知下行命令", zap.String("type", string(f.Type)))
	}
}

// denyCrossTenant 处理一次跨租越权操控：不路由、不广播，warn + 落审计。
// WS 协议无 HTTP 码，按 plan 走「静默拒绝 + 审计」——绝不假装放行（红线 G1）。
func (a *App) denyCrossTenant(actor, machineID, sessionID, op string) {
	a.log.Warn("relay: 拒绝跨租操控他人机器",
		zap.String("actor", actor), zap.String("machine", machineID),
		zap.String("session", sessionID), zap.String("op", op))
	// 跨租拒绝计数器自增（与 warn / 审计同处），运维据此告警跨租攻击势头。
	if a.metrics != nil {
		a.metrics.crossTenantDenied.Inc()
	}
	// 按 op 映射到对应 AuditKind，使 getAudit?kind=session.start 等能查到
	// 被拒的越权动作（修前一律记 permission.decision、按 kind 统计跨租攻击会漏）。Detail 保留
	// "denied: cross-tenant <op>" 前缀，与正常 allow 同 kind 区分。
	a.audit.Log(AuditEntry{
		Kind: crossTenantAuditKind(op), MachineID: machineID, SessionID: sessionID,
		Actor: actor, Detail: "denied: cross-tenant " + op,
	})
	// 安全通知：审计旁路 Emit——给被越权机器的 owner 投一条安全 tab 条目（每机每日去重，
	// 防攻击者反复尝试灌爆受害者）。审计写已落库在上（红线：审计始终落库、通知是旁路），Emit 失败不影响主流程。
	a.emitSecurityCrossTenant(machineID, op)
}

// crossTenantAuditKind 把越权操作类型映射到审计 kind（未知 op 回落 permission.decision）。
func crossTenantAuditKind(op string) AuditKind {
	switch op {
	case "session.start":
		return AuditSessionStart
	case "session.prompt":
		return AuditSessionPrompt
	case "session.stop":
		return AuditSessionStop
	case "session.kill":
		return AuditSessionKill
	case "shell.open":
		// 跨租开 shell 是最严重越权（他人机器任意 RCE）——按 shell.open 落审计，可按 kind 查攻击势头。
		return AuditShellOpen
	case "remote.exec":
		// 跨机 shell 越权（origin/target owner 不一致）——比照跨租开 shell 最严重级。
		return AuditRemoteExec
	case "remote.agent":
		// 跨机 agent 委派越权——同级可查。
		return AuditRemoteAgent
	case "git.exec":
		// 跨租对他人机器会话发 git 写命令越权——归 git.exec kind，可按 kind 查攻击势头。
		return AuditGitExec
	default:
		// permission.response / dir.list 等无专属 kind 的越权，归 permission.decision。
		return AuditPermissionDecision
	}
}

// ── 受控 git 写命令（git.exec）relay 侧内务──────────────────────

// gitExecAudit 是一条 git.exec 发起的审计锚：daemon 回响应帧不带 actor，靠 reqId 找回发起主体补记结果。
type gitExecAudit struct {
	actor     string
	machineID string
	sessionID string
	op        string
	branch    string
	workspace string
	at        time.Time
}

// gitExecTarget 把 op(+branch) 拼成审计 Target（switch 带目标分支名，其余仅 op）。走 textx.TruncForAudit 收窄。
func gitExecTarget(op, branch string) string {
	if strings.TrimSpace(branch) != "" {
		return textx.TruncForAudit(op + " " + branch)
	}
	return textx.TruncForAudit(op)
}

// gitExecResult 把 daemon 响应折算成审计 Result 稳定串（ok / refused:<reason> / error / unknown）。
func gitExecResult(ev wire.GitExecResponse) string {
	switch {
	case ev.Ok:
		return "ok"
	case ev.Refused != "":
		return "refused: " + ev.Refused
	case ev.Error != "":
		return "error"
	default:
		return "unknown"
	}
}

// refuseGitExec 把一条 relay 侧拒绝的 git.exec 直接回投发起 web 连接（refused 已知，无需等 web 超时），
// 让 web 快速回退注入路。origin 为 nil（内部 handleWebCommand / 测试路径）时静默跳过（web 侧超时兜底）。
func (a *App) refuseGitExec(origin *wsConn, cmd wire.GitExecRequest, refused string) {
	if origin == nil {
		return
	}
	resp := wire.GitExecResponse{ReqID: cmd.ReqID, SessionID: cmd.SessionID, Op: cmd.Op, Refused: refused}
	if rf, e := wire.NewFrame(wire.TypeGitExecResponse, resp); e == nil {
		a.hub.sendToWebConn(origin, rf)
	}
}

// rememberGitExec 记一条 git.exec 发起审计锚（reqId → 上下文）。有界防泄漏：超阈时先扫除超 60s 陈旧锚
// （daemon 未回响应的泄漏；正常 30s 内到、消费即删），仍超硬顶则整体重置（owner 自 DoS 兜底）。
func (a *App) rememberGitExec(reqID string, e gitExecAudit) {
	a.gitExecMu.Lock()
	defer a.gitExecMu.Unlock()
	if a.gitExecPending == nil {
		a.gitExecPending = make(map[string]gitExecAudit)
	}
	if len(a.gitExecPending) >= 256 {
		cutoff := time.Now().Add(-60 * time.Second)
		for k, v := range a.gitExecPending {
			if v.at.Before(cutoff) {
				delete(a.gitExecPending, k)
			}
		}
		if len(a.gitExecPending) >= 1024 {
			a.gitExecPending = make(map[string]gitExecAudit)
		}
	}
	a.gitExecPending[reqID] = e
}

// takeGitExec 取出并删除一条发起审计锚（daemon 响应回来时消费；找不到=已被扫除/超时，调用方跳过补记）。
func (a *App) takeGitExec(reqID string) (gitExecAudit, bool) {
	a.gitExecMu.Lock()
	defer a.gitExecMu.Unlock()
	e, ok := a.gitExecPending[reqID]
	if ok {
		delete(a.gitExecPending, reqID)
	}
	return e, ok
}

// routeToDaemon 把一帧命令路由到目标机器的 daemon；机器不在线仅记日志。
func (a *App) routeToDaemon(machineID string, f wire.Frame) bool {
	f.MachineID = machineID
	// delivery/sessionSeq 仅允许 daemon→relay 可靠终态使用，web 下行永不透传。
	f.DeliveryID = ""
	f.SessionSeq = 0
	if !a.hub.SendToDaemon(machineID, f) {
		a.log.Warn("relay: 目标机器不在线，命令未送达", zap.String("machine", machineID))
		return false
	}
	return true
}

// routeSessionStart linearizes every relay-originated session.start (web and
// attended delegation) with the per-machine upgrade drain.  The reservation remains
// until session.started or a spawn session.error returns.
func (a *App) routeSessionStart(machineID string, f wire.Frame) sessionRoute {
	if route := a.readinessDispatchGate(machineID, f); !route.Routed {
		return route
	}
	// 会话语言在拿机器锁之前读，并且有截止时间：账号设置读得慢不能挡住这台机器的准入。
	var locale agenttext.Locale
	if f.Type == wire.TypeSessionStart {
		var start wire.SessionStart
		if f.Decode(&start) == nil && start.Kind != wire.SessionKindShell && start.AgentLocale == "" && start.StartedBy != "" {
			ctx, cancel := context.WithTimeout(context.Background(), sessionStartLocaleTimeout)
			locale = a.accountAgentLocaleCtx(ctx, start.StartedBy)
			cancel()
		}
	}
	unlockMachine := a.lockMachineForAdmission(machineID)
	defer unlockMachine()
	return a.routeSessionStartLocked(machineID, f, locale)
}

// sessionStartLocaleTimeout 是起会话时读账号语言的上限；超时按部署的默认语言。
const sessionStartLocaleTimeout = time.Second

// sessionRoute 是一次 session.start 路由的结果。
type sessionRoute struct {
	Routed          bool
	UpgradeDraining bool
	// KindCode 非空：最终准入时这台电脑被标成环境机 / 生产机（或用途读不到），帧没有下发。
	KindCode, KindMessage string
}

// routeSessionStartLocked 在持有这台机器 lifecycle 锁时下发 session.start。
// 设备用途也在这里、同一把锁里做最终复核：保存用途（machine_ops）持同一把锁，
// 所以「过闸之后、下发之前用途被收紧」这个交错不可能发生——要么保存先完成、这里看到新用途并拒绝，
// 要么这里先下发、保存随后才生效。用户自己开的 shell 终端不看用途。
func (a *App) routeSessionStartLocked(machineID string, f wire.Frame, locale agenttext.Locale) sessionRoute {
	if f.Type == wire.TypeSessionStart {
		var start wire.SessionStart
		isShell := f.Decode(&start) == nil && start.Kind == wire.SessionKindShell
		if !isShell {
			dispatch := start.ActionRole != "" || start.ActionProjectID != "" || start.ActionWorkOrderID != "" ||
				start.InitialPromptClass == wire.ConvClassDispatch
			if code := a.checkAgentLaunch(start.StartedBy, machineID, start.Agent, dispatch, false); code != "" {
				return sessionRoute{KindCode: code}
			}
			if code, msg := a.denyMachinePurpose(start.StartedBy, machineID); code != "" {
				return sessionRoute{KindCode: code, KindMessage: msg}
			}
			start.MachineID = machineID
			// 会话语言随起会话带下去：daemon 回答 MCP 握手时不再为它问一次 relay。
			localeFilled := start.AgentLocale == "" && start.StartedBy != "" && locale != ""
			if localeFilled {
				start.AgentLocale = string(locale)
			}
			transport, code := start.Transport, ""
			if !isDSHVendor(start.Agent) || a.machineDeclaresDSHACP(machineID) || a.machineAgentUsesACP(machineID, start.Agent) {
				transport, code = a.acpStartTransport(start)
			}
			if code != "" {
				message := code
				if code == wire.DSHUpdateRequired {
					message = dshUpdateRequiredMessage
				}
				return sessionRoute{KindCode: code, KindMessage: message}
			}
			if start.Transport != transport || localeFilled {
				start.Transport = transport
				if nf, err := wire.NewFrame(f.Type, start); err == nil {
					nf.MachineID = f.MachineID
					f = nf
				}
			}
		}
	}
	if !a.upgradeScheduler.reserveStart(machineID) {
		return sessionRoute{UpgradeDraining: true}
	}
	prepared, phaseRequestID, pending, err := a.preparePhaseStart(machineID, f)
	if err != nil {
		a.upgradeScheduler.completeStart(machineID)
		return sessionRoute{KindCode: "start_failed"}
	}
	f = prepared
	f.MachineID = machineID
	f.DeliveryID = ""
	f.SessionSeq = 0
	gen, err := a.hub.SendToDaemonCheckedGen(machineID, f)
	if err != nil {
		a.failPhaseStart(machineID, phaseRequestID)
		a.upgradeScheduler.completeStart(machineID)
		if err.Error() != "machine_offline" {
			return sessionRoute{KindCode: err.Error()}
		}
		return sessionRoute{}
	}
	if pending.sessionID != "" {
		a.sessions.MarkLifecycleDispatched(pending.sessionID, pending.runID, gen)
	}
	return sessionRoute{Routed: true}
}

// autoDecisionDetail 拼「记住，同类不再问」自动决断的审计 detail：
// `auto-approved`/`auto-denied` 前缀 + 命中类指纹 + 命令原文（截断防超长），让审计一眼看清
// 「按哪条记忆自动放了/拒了什么命令」。命令是审批审计依据，仅展示层截断、保 200 rune 上限。
func autoDecisionDetail(ev wire.PermissionAuto) string {
	verb := "auto-approved"
	if !ev.Decision.Allowed() {
		verb = "auto-denied"
	}
	detail := verb + " [" + string(ev.Decision) + "]"
	if ev.ClassKey != "" {
		detail += " class=" + ev.ClassKey
	}
	if ev.Command != "" {
		detail += " cmd=" + ev.Command
	}
	return textx.TruncForAudit(detail)
}

// defaultSessionTitle 为真 TUI 会话拼一个可辨识的默认标题（修 #5）：TUI 裸字节镜像无法从对话内容自动起名
// 给「<agent|shell> · <工作区名>」让默认名不只是
// 一串 id。仅在 SetTitleIfEmpty 下用（不覆盖手动改名）。工作区为空时只回 agent/vendor 名。
func defaultSessionTitle(agent, vendor, workspace, kind string) string {
	name := agent
	if kind == wire.SessionKindShell {
		name = "shell"
	}
	if name == "" {
		name = vendor
	}
	if name == "" {
		name = "session"
	}
	ws := strings.TrimRight(workspace, `/\`)
	if i := strings.LastIndexAny(ws, `/\`); i >= 0 {
		ws = ws[i+1:]
	}
	if ws == "" {
		return name
	}
	return name + " · " + ws
}

// emitStartDenied 在起会话被本地闸（scope/workspace）拒时回一条 session.error 给机器 owner（修 #4A）：原先
// shell 被拒是静默 return、web 新建弹窗已关 → 用户「无效且无提示」。无 sessionId（会话未诞生），web 落 globalError
// 横幅。按机器 owner 定向（多租定界，与其它 session.error 广播一致；含发起的 actor 自己）。
func (a *App) emitStartDenied(machineID, code, message string, requestID ...string) {
	reqID := ""
	if len(requestID) > 0 {
		reqID = requestID[0]
	}
	ef, e := wire.NewFrame(wire.TypeSessionError, wire.SessionError{
		RequestID: reqID, MachineID: machineID, Code: code, Message: message,
	})
	if e != nil {
		return
	}
	a.hub.BroadcastFiltered(ef, func(act string) bool {
		return a.ownsMachine(act, machineID)
	})
}

func (a *App) emitKillResult(origin *wsConn, actor string, result wire.SessionKillResult) {
	f, err := wire.NewFrame(wire.TypeSessionKillResult, result)
	if err != nil {
		return
	}
	if origin != nil {
		origin.enqueue(f)
		return
	}
	a.hub.BroadcastFiltered(f, func(candidate string) bool { return candidate == actor })
}

// deriveTunnelKey 从审计 HMAC 钥派生隧道 cookie 的签名钥。
//
// 不新增一个独立密钥是有意的：多一个「忘了配就默默不安全」的旋钮，就多一种在生产上
// 静默失效的方式。派生保证它与审计钥不是同一个值，泄露一个不等于泄露另一个。
// 审计钥为空时（本地开发）回落到一把进程内随机钥——重启后旧 cookie 失效，符合隧道的短期语义。
func deriveTunnelKey(auditKey string) []byte {
	if strings.TrimSpace(auditKey) == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err == nil {
			return buf
		}
	}
	sum := sha256.Sum256([]byte("kite-debug-tunnel-cookie|" + auditKey))
	return sum[:]
}

// relayTermInput 是网页按键与 MCP 输入共用的那一道门（抽自 term.input 分支，逐行保持原判定顺序）：
// 反查机器 → owner → 会话级 scope → 执行态 → 到期锁输入 → 跨机观察镜像的只读期 → 提交边界 → 路由 daemon。
// 返回空串表示已交给 daemon；否则是稳定拒绝码（网页忽略、MCP 原样回给调用方）。origin 可为 nil。
// guardTermInput 是往终端写字节之前的全部守门（多租 owner、会话级 scope、执行态、到期锁输入、只读镜像）。
// 网页按键（relayTermInput）与 MCP 提交（relayTermSubmit）共用这一处。返回会话所在机器与拒绝码（空串 = 放行）。
func (a *App) guardTermInput(actor, sessionID string) (string, string) {
	machineID, ok := a.sessions.MachineOf(sessionID)
	if !ok {
		return "", "not_found"
	}
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, sessionID, "term.input")
		return "", "not_found"
	}
	// 会话级 scope：grantee 不得对 grant 外会话写 PTY 按键（越权写主漏点之一）。
	if !a.sessionAccessibleTo(actor, sessionID) {
		a.denyCrossTenant(actor, machineID, sessionID, "term.input")
		return "", "not_found"
	}
	if !a.activeSessionExecutionAllowed(actor, sessionID, "term.input") {
		return "", "execution_denied"
	}
	// 到期锁输入：owner 订阅 expired → 丢弃按键（防保活会话 + /clear 白嫖），节流回 session.error 引导续费。
	if !a.allowSessionInput(actor, machineID, sessionID) {
		return "", "execution_denied"
	}
	// 接管观察镜像会话的 input 门控（服务器侧权威，非仅客户端只读遮罩）：只读期（inputOwner=agent）
	// 一律丢弃 web 按键，防用户插手打乱 agent 计划；接手期（inputOwner=user，经 attach/control takeover）才放行。
	if owner, isMirror := a.attaches.mirrorInputOwner(sessionID); isMirror && owner != attachInputUser {
		return "", "observe_only"
	}
	return machineID, ""
}

func (a *App) relayTermInput(actor string, origin *wsConn, cmd wire.TermInput) (result string) {
	if len(cmd.RequestID) > 96 {
		cmd.RequestID = ""
	}
	if cmd.RequestID != "" {
		defer func() {
			state := "queued"
			if result != "" {
				state = "rejected"
			}
			a.log.Info("term.input.route", zap.String("session", cmd.SessionID), zap.String("request", cmd.RequestID), zap.String("result", state), zap.String("reason", result))
		}()
	}
	cmd.Generation = "" // 仅 relay 可签发；普通按键/离线竞态也不得透传 web 自报值。
	if origin != nil {
		cmd.Via, cmd.WaitID = "", "" // 作答来源只由 relay 的工具通道填，网页自报的不认
		cmd.Intent = ""              // 强制送达的意图只由 relay 填
		cmd.Submit = false           // 网页 term.input 只允许填入或按键。
	}
	machineID, code := a.guardTermInput(actor, cmd.SessionID)
	if code != "" {
		return code
	}
	startsTurn := cmd.Paste && cmd.Submit || !cmd.Paste && termInputStartsTurnB64(cmd.DataB64)
	var pasteConn *wsConn
	if cmd.Paste {
		conn, ok := a.hub.DaemonConn(machineID)
		if !ok {
			return "machine_offline"
		}
		pasteConn = conn
		if !conn.termPasteCap {
			if origin == nil {
				return "machine_offline" // The tool's negotiated connection was replaced.
			}
			data, err := base64.StdEncoding.DecodeString(cmd.DataB64)
			if err != nil {
				return "invalid_input"
			}
			session, _ := a.sessions.Get(cmd.SessionID)
			cmd.DataB64 = base64.StdEncoding.EncodeToString([]byte(legacyTerminalPaste(session, string(data))))
			cmd.Paste = false
		}
	}
	f, cleanErr := wire.NewFrame(wire.TypeTermInput, cmd)
	if cleanErr != nil {
		return "invalid_input"
	}
	// 鉴权、执行态与只读镜像检查都过了：这是用户真的在输入（终端自己发的自动应答不算）。
	if payload, decErr := base64.StdEncoding.DecodeString(cmd.DataB64); decErr == nil {
		a.noteUserInput(cmd.SessionID, payload)
	} else {
		a.noteUserTouchedSession(cmd.SessionID)
	}
	if startsTurn && a.hub.DaemonOnline(machineID) && !a.termEnterJoinsRunningTurn(cmd.SessionID) {
		boundary, blocked, started := a.prepareUserTurnStartedReason(cmd.SessionID)
		if !started {
			code := turnStartErrorCode(blocked)
			a.emitTurnStartError(origin, cmd.SessionID, machineID, code)
			return code
		}
		cmd.Generation = boundary.Generation
		a.bindWebTermInputBoundary(cmd.RequestID, boundary)
		inputFrame, err := wire.NewFrame(wire.TypeTermInput, cmd)
		if err != nil {
			a.cancelTurnStarted(boundary)
			a.emitTurnStartError(origin, cmd.SessionID, machineID, "input_encode_failed")
			return "input_encode_failed"
		}
		inputFrame.MachineID = machineID
		switch res := a.hub.sendInputJSONToConnection(machineID, inputFrame, pasteConn); res {
		case inputQueued:
		case inputFull:
			// 队列满被拒：本轮没提交，和「机器不在线」分开报，让用户知道是输入太快而不是连接断了。
			a.cancelTurnStarted(boundary)
			return res.code()
		default:
			a.cancelTurnStarted(boundary)
			a.emitTurnStartError(origin, cmd.SessionID, machineID, "machine_offline")
			return res.code()
		}
		return ""
	}
	if pasteConn != nil {
		f.MachineID = machineID
		return a.hub.sendInputJSONToConnection(machineID, f, pasteConn).code()
	}
	return a.routeInputToDaemon(machineID, f).code()
}

// routeInputToDaemon 是 routeToDaemon 的用户输入版：走 enqueueInputJSON（给控制帧预留格子），
// 队列满与机器不在线分开报。
func (a *App) routeInputToDaemon(machineID string, f wire.Frame) inputResult {
	f.MachineID = machineID
	f.DeliveryID = ""
	f.SessionSeq = 0
	res := a.hub.SendInputJSONToDaemon(machineID, f)
	if res == inputOffline {
		a.log.Warn("relay: 目标机器不在线，命令未送达", zap.String("machine", machineID))
	}
	return res
}

// stopSessionAs 中断当前这一轮（进程存活、可续）：daemon 按该智能体原生中断键注入。
// 网页 session.stop 与 MCP interrupt_session 同一处判定。返回空串 = 已下发。
func (a *App) stopSessionAs(actor, srcIP, ua, sessionID, auditExtra string) string {
	if a.isHostedTerminal(sessionID) && auditExtra == "" {
		return a.closeHostedSessionAs(actor, sessionID)
	}
	machineID, ok := a.sessions.MachineOf(sessionID)
	if !ok {
		return "not_found"
	}
	// 演示凭证禁停会话（R6：脚本演示会话是共享资源）。
	if a.denyDemoWS(actor, machineID, sessionID, "session.stop") {
		return "execution_denied"
	}
	// 多租守门：非 owner 不得停他人会话。
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, sessionID, "session.stop")
		return "not_found"
	}
	// 会话级 scope：grantee 不得停 grant 外会话。
	if !a.sessionAccessibleTo(actor, sessionID) {
		a.denyCrossTenant(actor, machineID, sessionID, "session.stop")
		return "not_found"
	}
	f, err := wire.NewFrame(wire.TypeSessionStop, wire.SessionStop{SessionID: sessionID})
	if err != nil {
		return "internal"
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSessionStop, MachineID: machineID, SessionID: sessionID, Actor: actor,
		SourceIP: srcIP, UA: ua, Result: "ok", Detail: strings.TrimSpace(auditExtra),
	})
	if !a.routeToDaemon(machineID, f) {
		return "machine_offline"
	}
	return ""
}

// killSessionAs 关闭（结束进程）一个会话。网页 session.kill 与 MCP close_session 同一处判定
// 结果帧照旧回给发起连接（origin 为 nil 时按 actor 广播），返回稳定码供 MCP 使用。
func (a *App) killSessionAs(actor string, origin *wsConn, srcIP, ua string, cmd wire.SessionKill, auditExtra string) string {
	cmd.RequestID = strings.TrimSpace(cmd.RequestID)
	if len(cmd.RequestID) > 160 {
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillFailed, Code: "invalid_request_id", Message: "关闭请求标识无效"})
		return "invalid_arguments"
	}
	machineID, ok := a.sessions.MachineOf(cmd.SessionID)
	if !ok {
		a.log.Warn("relay: kill 找不到会话所属机器", zap.String("session", cmd.SessionID))
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillFailed, Code: "session_not_found", Message: "会话不存在或已结束"})
		return "not_found"
	}
	if a.isHostedTerminal(cmd.SessionID) && auditExtra == "" {
		code := a.closeHostedSessionAs(actor, cmd.SessionID)
		reply := wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID,
			Status: wire.SessionKillAccepted}
		if code != "" {
			reply.Status, reply.Code = wire.SessionKillFailed, code
		}
		a.emitKillResult(origin, actor, reply)
		return code
	}
	// 演示凭证禁 kill 会话（R6）。
	if a.denyDemoWS(actor, machineID, cmd.SessionID, "session.kill") {
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillFailed, Code: "denied", Message: "当前账号不能关闭该会话"})
		return "execution_denied"
	}
	// 多租守门：非 owner 不得 kill 他人会话。
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "session.kill")
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillFailed, Code: "denied", Message: "没有关闭该会话的权限"})
		return "not_found"
	}
	// 会话级 scope：grantee 不得 kill grant 外会话。
	if !a.sessionAccessibleTo(actor, cmd.SessionID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "session.kill")
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillFailed, Code: "denied", Message: "没有关闭该会话的权限"})
		return "not_found"
	}
	// 结束是幂等的：会话早已结束时再结束一次，当作已受理（不再发给机器、不报错）。
	if cur, found := a.sessions.Get(cmd.SessionID); found && cur.EndedAt != nil {
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillAccepted, Code: wire.SessionKillCodeAlreadyEnded})
		return ""
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSessionKill, MachineID: machineID, SessionID: cmd.SessionID, Actor: actor,
		SourceIP: srcIP, UA: ua, Result: "ok", Detail: strings.TrimSpace(auditExtra),
	})
	if cur, found := a.sessions.Get(cmd.SessionID); found && cur.Phase == wire.PhasePreparing && !a.hub.DaemonOnline(machineID) {
		if closed, err := a.closeStartingOffline(cur); err != nil || closed {
			reply := wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillAccepted}
			if err != nil {
				a.log.Warn("could not close offline startup", zap.String("session", cmd.SessionID), zap.Error(err))
				reply.Status, reply.Code = wire.SessionKillFailed, "close_unconfirmed"
				a.emitKillResult(origin, actor, reply)
				return reply.Code
			}
			a.emitKillResult(origin, actor, reply)
			return ""
		}
	}
	routed, err := wire.NewFrame(wire.TypeSessionKill, cmd)
	if err != nil || !a.routeToDaemon(machineID, routed) {
		a.emitKillResult(origin, actor, wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillFailed, Code: "route_unavailable", Message: "关闭请求未能送达目标机器"})
		return "machine_offline"
	}
	// poll-ok: daemon 的 session.done 是主信号；这里只登记关闭的收尾时限，到点还没结束才由 relay 收尾（C2）。
	a.armCloseSettle(cmd.SessionID, cmd.RequestID)
	return ""
}

// selectTermMenuAs 应答 PTY 会话里探测到的选项菜单：路由 daemon 注入按键，daemon 注入前按
// menuId 重探防过期。网页 term.menu.select 与 MCP answer_session_menu 同一处判定。
// 补齐与 term.input 相同的两道门：到期锁输入、跨机观察镜像只读期——点选本质就是注入按键，
// 此前少这两道，等于从菜单这一侧绕过了按键那一侧的闸。
func (a *App) selectTermMenuAs(actor string, cmd wire.TermMenuSelect) string {
	if code := checkTermMenuPayload(cmd); code != "" {
		return code
	}
	machineID, ok := a.sessions.MachineOf(cmd.SessionID)
	if !ok {
		return "not_found"
	}
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.menu.select")
		return "not_found"
	}
	// 会话级 scope：term.menu.select 是会话级写（注入按键），grantee 不得对 grant 外会话点选。
	if !a.sessionAccessibleTo(actor, cmd.SessionID) {
		a.denyCrossTenant(actor, machineID, cmd.SessionID, "term.menu.select")
		return "not_found"
	}
	if !a.activeSessionExecutionAllowed(actor, cmd.SessionID, "term.menu.select") {
		return "execution_denied"
	}
	if !a.allowSessionInput(actor, machineID, cmd.SessionID) {
		return "execution_denied"
	}
	if owner, isMirror := a.attaches.mirrorInputOwner(cmd.SessionID); isMirror && owner != attachInputUser {
		return "observe_only"
	}
	a.noteUserTouchedSession(cmd.SessionID) // 鉴权都过了：用户在答菜单
	f, err := wire.NewFrame(wire.TypeTermMenuSelect, cmd)
	if err != nil {
		return "internal"
	}
	if !a.routeToDaemon(machineID, f) {
		return "machine_offline"
	}
	return ""
}

// replayWebInitialStart returns the existing creation response before applying
// new-start quota or online gates; a retry must not consume another slot.
// sessionErrorIsNotice：带这些码的 session.error 只是提示（对话照常在跑），不是起会话或运行失败。
func sessionErrorIsNotice(code string) bool {
	return code == "app_mcp_unavailable" || code == "app_mcp_partial"
}

func (a *App) replayWebInitialStart(ctx context.Context, actor string, origin *wsConn, cmd wire.SessionStart) (bool, error) {
	if cmd.InitialDeliveryID == "" || cmd.InitialPrompt == "" && len(cmd.InitialAttachments) == 0 && len(cmd.Attachments) == 0 {
		return false, nil
	}
	sid := cmd.RequestedSessionID
	if sid == "" {
		sid = sessionCommandSessionID(actor, "web-initial:"+cmd.InitialDeliveryID)
	}
	d, err := a.deliveries.lookup(ctx, actor, sid, cmd.InitialDeliveryID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if d.InitialMachineID != cmd.MachineID || d.TextHash != deliveryHash(cmd.InitialPrompt) || (len(cmd.Attachments) == 0 && !sameAttachments(d.Attachments, cmd.InitialAttachments)) || !atSameIDs(d.StagedAttachmentIDs, cmd.Attachments) {
		return true, errDeliveryConflict
	}
	if existing, ok := a.sessions.Get(sid); ok {
		if !a.sessionAccessibleTo(actor, sid) {
			return true, errors.New("not_found")
		}
		if origin != nil {
			ack, err := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{RequestID: cmd.RequestID, InitialDeliveryID: d.DeliveryID, SessionID: existing.ID, MachineID: existing.MachineID, Agent: existing.Agent, Vendor: existing.Vendor, Workspace: existing.Workspace, TUI: existing.TUI, Kind: existing.Kind, Transport: existing.Transport, Model: existing.Model, Effort: existing.Effort})
			if err != nil {
				return true, err
			}
			origin.enqueue(ack)
		}
	} else if d.State == "failed" && origin != nil {
		failure, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{RequestID: cmd.RequestID, Code: d.Reason})
		if err != nil {
			return true, err
		}
		origin.enqueue(failure)
	}
	return true, nil
}
