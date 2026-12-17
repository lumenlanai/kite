package daemon

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/tunnel"
	"github.com/lumenlanai/kite/journey"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

const (
	linkWriteWait  = 10 * time.Second
	linkPongWait   = 60 * time.Second
	linkSendBuffer = 128
	// heldFlushBatch bounds how many released start-held frames one write-pump pass sends.
	heldFlushBatch = 16
)

const (
	eventAckModeUnknown  int32 = iota // waiting for hello.ack capability negotiation
	eventAckModeReliable              // relay ACKs each stable DeliveryID
	eventAckModeLegacy                // old relay: successful socket write completes the event
)

// A permanent relay-side rejection (for example an identity conflict) must not pin a start slot
// forever. Thirty seconds spans ordinary reconnect jitter while still giving the user a bounded
// failure. The already-durable started record is followed by a durable compensating done before
// the caller is released.
const sessionStartBarrierTimeout = 30 * time.Second

var errSessionStartNotDurable = errors.New("daemon: reliable session start is unavailable")
var errSessionStartRejected = errors.New("daemon: relay rejected session start")

type sessionStartBarrierOutcome struct {
	accepted bool
	reason   string
}

type sessionStartRejectedError struct{ reason string }

func (e sessionStartRejectedError) Error() string {
	if e.reason == "" {
		return errSessionStartRejected.Error()
	}
	return errSessionStartRejected.Error() + ": " + e.reason
}

func (e sessionStartRejectedError) Unwrap() error { return errSessionStartRejected }

// errAuthRejected 表示 relay 在 WS 升级握手前以 **401** 拒绝接入（token 失效 / 已吊销 / **轮换**）。
// Run 据此与「网络错（拒连 / 超时 / 非 401）」区分：401(rotate) → 清凭证 + 重新设备授权自愈；
// 网络错 → 退避重连、**不**清凭证（避免误判网络抖动清掉有效 token）。
var errAuthRejected = errors.New("kite-daemon: relay 以 401 拒绝接入（token 失效 / 轮换）")

// errMachineRemoved 表示 relay 以 401 + reason=removed 拒绝接入——用户已从 web **永久移除**这台机器
// 与 errAuthRejected（轮换）的关键区别：**不**自动 re-enroll（不自己复活），
// daemon 清本机凭证后停掉出站循环、打印「如不再用请 service uninstall」指引退出。
var errMachineRemoved = errors.New("kite-daemon: relay 报本机已被永久移除（reason=removed）")

var errIdentityRetired = daemonext.ErrIdentityRetired

// credentialClearer 抽象凭证清除（keyring）以便注入测试；生产实现是 keyringStore。
// Clear 清除 token 和 machineId。ClearToken 只清除 token。
// 永久移除时保留机器 ID，便于启动时识别已移除的设备。
type credentialClearer interface {
	Clear() error
	ClearToken() error
}

// reauthFunc 重新走**交互式**设备授权 + relay 入册，返回新 token / machineId / refresh token
// （401 自愈的兜底路：静默续期不可行时才走，需人工在浏览器点批准）。
type reauthFunc func(ctx context.Context) (token, machineID, refreshToken string, err error)

// silentReauthFunc 凭已持久化的 refresh token **静默续期**：refresh → re-enroll 换新
// per-machine token，**不弹浏览器、无人值守**。无 refresh / 已过期 → 返回 err，healAuth 回落 reauth。
type silentReauthFunc = daemonext.SilentReauth

type linkItem struct {
	wire.Frame
	enqueuedAt time.Time
	convAhead  int64
	queuedConv *atomic.Int64
}

type emitTiming struct {
	bytes, status         int
	guard, queue, marshal time.Duration
}

type causalSendState struct {
	epoch                        uint64
	jsonAccepted, binaryAccepted uint64
	jsonWritten, binaryWritten   atomic.Uint64
	jsonCh                       chan linkItem
	binaryCh                     chan []byte
}

type causalState struct {
	send     *causalSendState
	barriers map[string]causalEventBarrier
	// startHolds lists sessions whose session.started has no relay outcome yet. Their ordinary
	// JSON frames wait in the write pump until it arrives: no successor goes out before the ACK.
	startHolds map[string]string
	// startRejected lists sessions whose session.started was rejected after holding frames. The
	// write pump drops their held frames with a diagnostic instead of sending them.
	startRejected map[string]string
}

type causalEventBarrier struct {
	epoch                    uint64
	jsonTarget, binaryTarget uint64
}

type causalLane uint8

const (
	causalLaneNone causalLane = iota
	causalLaneJSON
	causalLaneBinary
)

// RelayLink 维护 daemon → relay 的出站长连接：拨号、重连（指数退避 + jitter）、
// 连接提供心跳和双向消息泵。relay 不反向连入本机，因此本机无需入站端口。
type RelayLink struct {
	queueNow                   func() time.Time
	queuedConv                 *atomic.Int64
	convStoreAck               atomic.Bool
	convStreams                sync.Map
	convOpenRefused            atomic.Int64
	convOrphansOnce            sync.Once
	convReplayOnce             sync.Once
	convReplaySlots            chan struct{}
	mcpServices                mcpServiceState
	conversationTools          conversationToolState
	conversationToolsCap       atomic.Bool
	groupsCap                  atomic.Bool
	botsCap                    atomic.Bool
	headlessStallWindowForTest time.Duration
	teamSurface                atomic.Bool
	unavailableTools           atomic.Value // immutable map[string]bool from the latest accepted hello.ack
	skillSections              atomic.Value // immutable []string from the latest accepted hello.ack
	phaseDrainer               *phaseUpgradeDrainer
	phaseDrains                *procPhaseDrainer // R3：与 phaseDrainer 同一个对象，单飞用
	waitResyncMu               sync.Mutex
	waitResyncDirty            map[string]uint64
	waitResyncRunning          bool
	dmUsage                    *daemonUsageState
	runtimeKeys                *runtimeKeys // shared with ProcSupervisor; initialized before use
	runtimeFactsMu             sync.Mutex   // serialize snapshot and enqueue across all agents-updated senders
	termDeliveries             termDeliveryQueue
	customAgents               customAgentStore

	// releaseTools：relay 下发了 wire.CapReleaseToolsV1（这个账号接入了发布），会话内本地 MCP 才列发布工具。
	releaseTools       atomic.Bool
	debugPages         atomic.Bool
	mcpServicesOffered atomic.Bool
	fileDownloads      fileDownloadCache
	cfg                *Config
	log                *zap.Logger
	http               *http.Client
	xferHTTP           *http.Client // 大件旁路专用（见 newXferHTTPClient）：不设整体超时，靠 transport 级闸把控
	httpBase           string       // 由 RelayURL 推导（wss→https），用于回取附件 blob

	sup            *ProcSupervisor
	containerFiles *containerArchive
	admin          *adminRunner

	// Persisted-session restore may wait on the durable session.started barrier, so it runs outside
	// ConnectOnce's socket/read-pump goroutine and is admitted only once per daemon process.
	restoreOnce sync.Once

	// workspace-jail.v1 is negotiated per relay connection. Missing ACK capability/policy means
	// old relay and must fail closed for every remotely requested cwd/file action.
	workspaceJailReady atomic.Bool
	workspacePolicyMu  sync.RWMutex
	workspacePolicy    *wire.WorkspacePolicy
	// Production links always set this through NewRelayLink. The zero value exists only for
	// isolated dispatcher unit harnesses that construct RelayLink literals without a handshake.
	workspacePolicyRequired bool

	agents     []wire.AgentInfo // 启动时一次性能力探测结果
	agentProbe agentProbeFunc   // 生产=ProbeAgents；可注入以隔离测试机真实 CLI 安装态

	// ttyModels 是**起 PTY 问出来的**模型清单（vendor → 取值）。
	//
	// 它与 agents 里那份分开存，因为两者来源不同、寿命也不同：agents 每次重探都整份换新
	// （那条路只跑 `--help`），而这一份要起真进程十几秒、只在用户点刷新时才有。
	// 不单独留一层的话，用户刚刷出来的清单会被下一次常规重探悄悄抹掉。
	ttyModels map[string][]string
	// ttyModelEfforts 是随模型清单一起读到的「每个模型有哪些档位」（opencode 2.x，C49）。
	ttyModelEfforts map[string]map[string][]string
	// ttyEfforts retains flat options for non-DSH agents.
	ttyEfforts map[string][]string
	// runOptionsProbing 挡住同一家的并发探测：一次要起真 CLI 进程十几秒，
	// 用户连点两下刷新不该起两个。
	runOptionsProbing map[string]bool
	modelsQueued      map[string]bool
	sandboxScanMu     sync.Mutex
	sandboxFS         *sandboxFS
	sandboxStates     map[string]sandboxDetection
	sandboxProbes     map[string]bool
	// modelsCache / modelsRefreshing / ttyProbe：daemon 自己定期读模型清单（见 agent_models_refresh.go）。
	modelsCache        *agentModelsCache
	modelsRefreshing   bool
	modelsVersionProbe func(context.Context, string, []string) wire.AgentInfo
	ttyProbe           func(ctx context.Context, vendor, bin string, open quotaPTYFactory) ([]string, string, string) // 测试可注入

	// codexAccountOpen / codexImageOpen：插件经宿主查 Codex 账号额度、起生图 app-server 时用（见
	// daemon_plugin_agents.go）；nil 走真进程，测试可注入。
	codexAccountOpen quotaTransportFactory
	codexImageOpen   func(ctx context.Context, bin string, args []string, dir string, env []string) (quotaTransport, error)

	// 401 自愈依赖：keyring 清凭证 + 静默续期（优先）/
	// 交互式设备授权（兜底）；均可注入测试。
	keyring      credentialClearer
	reauth       reauthFunc
	silentReauth silentReauthFunc
	// refreshMu：用 refresh token 静默换凭证的两条路（这里的续期、密钥交付取本机账号 id）共用，
	// 同一枚 refresh token 不并发使用。账号服务轮换后超过宽限窗再用旧票会吊销整条链。
	refreshMu sync.Mutex

	// 轻量可观测计数：daemon 不开 /metrics 入站口（违零入站口红线），
	// 改用进程内累计计数 + 心跳帧搭车上报 relay，由 relay 汇总进 kite_relay_daemon_* gauge。
	// 用 atomic 因写者（Run / writePump）与读者（心跳 writePump）可能并发。
	reconnects         atomic.Int64 // 出站重连累计次数
	heartbeatFailures  atomic.Int64 // 心跳 / 写帧失败累计次数
	diagLink           atomic.Pointer[linkDiagState]
	blockersRefreshing atomic.Bool

	// healthConfirmed 防自更新后重复确认健康：新版连上并存活健康窗口后，清掉
	// update-pending 标记 + launcher 崩溃计数，告诉 launcher「新版真的活了、别回滚」。仅首个跨过
	// 健康窗口的连接 CAS 成功并清标记，后续连接 / 重连见已确认即跳过。
	healthConfirmed atomic.Bool

	metrics *hostMetrics // 本机 host 资源指标采集器（[#8]）：常驻采样，随心跳上报 relay

	// 断连可观测：connectedAt = 本次「已连上」时刻（dial 阶段失败=零值）；
	// lastDisc = 上次断连诊断，下次 hello 搭车上报 relay。Run/ConnectOnce 全程同一 goroutine 串行
	// （Run 调 ConnectOnce、返回后 recordDisconnect、再退避→下次 ConnectOnce），故这俩字段无并发、无需锁。
	connectedAt time.Time
	lastDisc    *wire.DisconnectInfo

	// firstBinaryNs 记录本连接首个二进制 PTY 帧的发送时间（Unix 纳秒，0 表示尚未发送）。
	// 各会话可并发调用 emitBinary，用原子 CAS 仅记录首帧。ConnectOnce 在每条新连接上归零
	// （须在 sendBin 置非 nil 前，否则抹掉刚冒出的首帧）。noteBinaryKill 据它算「二进制开始流动后多久被杀」
	// —— 这是「中间盒杀二进制帧」的真正判据（**不是连接 uptime**：二者仅在「连上即出二进制」时相等，
	// daemon 空闲后才由用户开会话时，二进制首字节远晚于握手，用 uptime 会假阴）。
	firstBinaryNs atomic.Int64

	// binaryKillStreak 累计「二进制子流被中间盒强断」连续次数：仅 Run goroutine
	// 读写（recordDisconnect 后调 noteBinaryKill），无并发。连续 ≥ binaryKillThreshold 即令 sup 回落 base64。
	binaryKillStreak int

	// connFailStreak 累计「dial 阶段连不上 relay」连续次数：仅 Run goroutine 读写，无并发。
	// 连续达 connFailGuidanceThreshold 即打可操作引导（落 stderr + guidance 文件），便于全靠代理出网的机器
	// 自助修连通性。真连上过（uptime>0）/ 鉴权断 → 复位为 0（不误报）。
	connFailStreak int

	mu            sync.Mutex
	send          chan linkItem  // 当前连接的 JSON 发送通道；断开时置 nil
	sendBin       chan []byte    // 当前连接的二进制 PTY 子流发送通道；断开时置 nil
	sendTun       chan []byte    // 当前连接的调试隧道发送通道；断开时置 nil
	connectionGen uint64         // guarded by mu, published with send and tunDone
	tunDone       chan struct{}  // 当前连接的 done 信号：隧道发送阻塞在背压上时据此立即失败，不等满超时
	tunnels       *tunnel.Client // 本机这一侧的隧道流；每条连接一份

	// eventOutbox is the durable, ACK-driven path for P0 terminal outcomes. It does not share the
	// ordinary 128-slot send queue: a term.output/control burst can never evict turn.done or
	// session.done. eventWake is edge-triggered (capacity 1); writePump always reads the journal
	// itself, so coalescing wakeups cannot lose work.
	eventOutbox         *eventOutbox
	eventOutboxMu       sync.RWMutex
	eventOutboxDiag     atomic.Pointer[eventOutbox]
	eventOutboxPath     string
	eventOutboxReopenMu sync.Mutex
	eventOutboxRetryAt  time.Time
	eventOutboxBackoff  time.Duration
	eventOutboxRequired bool
	// true until the first successful open has appended terminal successors for starts left by a
	// previous daemon process. Fatal reopens later in this process must not cancel active starts.
	eventOutboxNeedsStartupReconcile bool
	eventWake                        chan struct{}
	eventAckMode                     atomic.Int32
	usageAck                         atomic.Bool
	runtimeOptionsAck                atomic.Bool
	sessionReadyAck                  atomic.Bool
	waitToolCap                      atomic.Bool // relay 认得 waiting_tool 与钩子待取的行（CapDeliverWaitToolV1）
	pluginStateAck                   atomic.Bool
	eventEpoch                       atomic.Uint64
	eventErrorLogNs                  atomic.Int64
	eventAckMu                       sync.Mutex
	eventAckWorkers                  map[string]struct{}
	// eventCausalState counts ordinary frames accepted/written on the current socket. A durable
	// lifecycle event snapshots those counters at commit time, so the writer drains exactly its
	// predecessors before sending it; later live output cannot starve the terminal event.
	causalSnap          atomic.Pointer[causalState]
	eventCausalMu       sync.Mutex
	eventCausalState    *causalSendState
	eventCausalBarriers map[string]causalEventBarrier
	startHolds          map[string]string // session id -> session.started delivery id awaiting its outcome
	startRejected       map[string]string // session id -> rejected session.started delivery id, until the pump drops its held frames
	startBarrierMu      sync.Mutex
	startBarriers       map[string]chan sessionStartBarrierOutcome
	startReady          map[string]sessionStartBarrierOutcome
	startReadyOrder     []string
	startDeferred       map[string]struct{} // reservations whose successor is owned by resume cleanup
	startActive         map[string]string   // delivery id -> session id (current-process reservation)
	startBySession      map[string]string   // session id -> delivery id
	startApplied        map[string]struct{}
	startCanceled       map[string]struct{}
	sessionStartSlots   chan struct{}

	// Relay-issued generations accompany PTY input. Enter may answer a menu or be empty,
	// so capture the latest generation at the native completion signal, without a FIFO.
	turnMu     sync.Mutex
	latestTurn map[string]string

	// remote 关联跨机委派**发起方**的 reqID → 等待通道：RemoteExec/RemoteAgent 上行后据此
	// 等目标机回投的 remote.*.response 唤醒。始终非 nil（NewRelayLink 构造）。执行方（handleRemoteExec/Agent）
	// 不用它，见 proc_remote_exec.go。
	remote *remoteInitiator

	// quota 是智能体账户额度的本机只读探针 + 5 分钟成功缓存/singleflight。独立于 ProcSupervisor：
	// 读取额度绝不能创建会话、thread 或向用户现有 PTY 注入内容。
	quota *agentQuotaService

	// sayHi 是用户 opt-in 的固定问候执行器。独立临时目录 + provider 固定 argv；请求协议不含 prompt，
	// 也绝不向现有 PTY 注入。内部 reqId singleflight 防 relay 重投造成同一次计划重复消费。
	sayHi *agentSayHiService

	// 自更新升级避让 / 防饿死编排：单一在途闩 + pending + 每-target 上报去重。
	// upgradeMu 独立于 mu（避让编排与连接发送队列无关，避免锁竞争）。ctx 供强制路径短宽限 sleep / 轮询退出。
	// deferPhase 记每 target 已报到的生命周期阶段（1=deferred/2=imminent/3=forced），单调推进、每阶段只报一次。
	ctx                    context.Context
	upgradeMu              sync.Mutex
	upgradeRunsLoaded      bool
	upgradeRuns            map[string]wire.DaemonUpgradeStatus
	upgradeRunID           string
	upgradeProgressSnap    atomic.Pointer[upgradeProgress]
	upgradeDownloadRebuilt atomic.Bool
	activeUpgrade          *wire.DaemonUpgrade // protected by upgradeMu
	downloadRetryAt        time.Time           // protected by upgradeMu; belongs to pendingUpgrade
	upgradeInFlight        bool                // 有 executor 在跑（含下载 / 短宽限 sleep）：立即路径与轮询 / 会话关闭复检共用此闩
	pendingUpgrade         *wire.DaemonUpgrade // 最新待落地的避让目标（避让在途保留，轮询 / 会话关闭据此重试；最新 target 覆盖旧）
	deferPhase             map[string]int      // target → 已报生命周期阶段（去重上报，clearDeferState 时清）
	// 单测接缝：生产为 nil（取 os.Executable、用 newUpgradeExecutor 原样）。让单测把安装目录指到临时目录、
	// 把下载源指到本地服务，其余避让 / 强制 / marker 逻辑仍走生产路径。
	upgradeExe      func() (string, error)
	upgradeExecHook func(*upgradeExecutor)

	// 可续查发布任务（牵线 D2）：nil = 本机不是发布机（未登记入口 / 无 systemd 用户单元）。
	jobs *releaseJobManager

	// plugins 是这个版本装配的插件（daemon_plugins.go）：插件帧表与各挂点。单测最小 RelayLink 为 nil，等于不装插件。
	plugins *daemonPluginSet
	// journey 是诊断上报（journey.go）：三版都有，链接起来时接上宿主；单测最小 RelayLink 没接，等于不记。
	journey daemonJourney

	// bootID 是这次 daemon 进程的标识，运行时密钥与插件的密钥交付共用（initSecretGuard 生成）。
	bootID string
	// secretPool / secretGuard 是出口守卫与它的锁页池（secret_guard_setup.go）；建不起来时 secretGuardUnavailable 给原因。
	secretPool             *secretmem.Pool
	secretGuard            *secretguard.Guard
	secretGuardUnavailable wire.SecretErrorCode
	guardSinkAttached      bool
	// secretOwner 是本机登录身份（账号 id）的来源与补救。
	secretOwner *secretOwnerSub

	// 远程重启：单一在途闩（重复指令幂等吞掉）+ 可注入退出（单测验顺序不真退进程）。
	remoteWorkMu           sync.Mutex
	remoteWorkCount        int
	remoteWorks            map[string]wire.ActiveRemoteCommand
	remoteWorkSequence     uint64
	remoteWorkCancels      map[string]context.CancelFunc
	remoteRestartGate      bool
	restartWake            chan struct{} // session-close event wakes a deferred restart
	restartMu              sync.Mutex
	restartAttempt         *daemonRestartAttempt
	restartConnectionEpoch uint64
	restartSeenThrough     uint64
	restartCoverageBlocked bool
	// restartHelloEpoch is the latest hello's connection epoch. The hello never waits for
	// restartMu (a transition holds it across a durable commit); the next restartMu section
	// applies the per-connection reset instead.
	restartHelloEpoch  atomic.Uint64
	restartReceiptsAck atomic.Bool
	restartOutboxDirty atomic.Bool
	// restartSnap is republished at the end of every restartMu section; the write pump reads it
	// instead of waiting for restartMu, which a transition holds across a durable commit.
	restartSnap atomic.Pointer[wire.DaemonRestartOutbox]
	// outboxNegotiated records the connection epoch and journal object whose outbox epoch
	// state was last reset or negotiated. Until a successful one matches the current
	// connection and journal, the write pump does not take outbox frames.
	outboxNegotiated atomic.Pointer[outboxNegotiation]
	// outboxAck is the hello.ack the outbox negotiation applies, with its connection epoch.
	outboxAck   atomic.Pointer[outboxAckState]
	restartExit func() // 默认 os.Exit(0)；见 handleRestart

	// 受保护目录授权预检（macOS TCC）：仅 darwin 装配（startFSPrecheck），其余 nil。
	fsPre             *fsPrecheck
	remoteAgentMu     sync.Mutex
	remoteAgentCancel map[string]context.CancelFunc
	// remoteAgentKeepPorts 是一次性执行里执行方声明「收尾时留着」的调试服务端口，
	// 键与 remoteAgentCancel 相同（reqId），同一把锁保护。见 proc_reap_spare.go。
	remoteAgentKeepPorts map[string]map[int]bool
}

// wireSessionSettled 把「会话起好（或起不来）」接到送达队列：窗口里等着的送达当场被叫醒，不靠 30 秒兜底。
func (l *RelayLink) wireSessionSettled() {
	l.sup.SetSessionSettled(l.termDeliveries.wake)
	l.sup.dshAskAnswer = l.answerDSHAskFromREPL
}

// NewRelayLink 构建出站连接管理；内部建好 ProcSupervisor（emit / blob 回取都接到本 link）。
// 启动时跑一次能力探测：上报 = S 全集实探（I 与 A 解耦，
// 不再被 KITE_DAEMON_AGENTS 收窄——该变量只作 relay 侧 A 初始种子 + 可选起会话硬闸）。
func NewRelayLink(ctx context.Context, cfg *Config, log *zap.Logger) *RelayLink {
	return NewRelayLinkWithProbe(ctx, cfg, log, ProbeAgents)
}

// Probe injection lets native network gates advertise only the CLI under test.
func NewRelayLinkWithProbe(ctx context.Context, cfg *Config, log *zap.Logger, probe agentProbeFunc) *RelayLink {
	scanStarted := time.Now().UTC()
	store := newKeyringStore(cfg)
	l := &RelayLink{
		cfg:                              cfg,
		customAgents:                     customAgentStore{path: customAgentsPath()},
		containerFiles:                   &containerArchive{},
		restartWake:                      make(chan struct{}, 1),
		log:                              log,
		ctx:                              ctx, // 升级避让强制路径短宽限 sleep / defer 轮询退出用
		http:                             &http.Client{Timeout: 30 * time.Second},
		xferHTTP:                         newXferHTTPClient(),
		httpBase:                         httpBaseFromWS(cfg.RelayURL),
		agentProbe:                       probe,
		keyring:                          store,
		metrics:                          newHostMetrics(ctx, 5*time.Second), // [#8] 每 5s 采一次 CPU/内存/磁盘，心跳搭车上报
		remote:                           newRemoteInitiator(),               // 跨机委派发起方 reqID→等待通道
		quota:                            newAgentQuotaService(cfg),          // provider 订阅额度只读探针
		sayHi:                            newAgentSayHiService(cfg),          // 七家 CLI 固定问候隔离执行器
		latestTurn:                       make(map[string]string),
		eventCausalBarriers:              make(map[string]causalEventBarrier),
		eventOutboxRequired:              true,
		eventOutboxNeedsStartupReconcile: true,
		workspacePolicyRequired:          true,
		eventWake:                        make(chan struct{}, 1),
		eventOutboxPath:                  daemonEventOutboxPath(),
		sessionStartSlots:                make(chan struct{}, 8),
		remoteAgentCancel:                make(map[string]context.CancelFunc),
	}
	// Discover agents with edition hooks before seeding the model cache. Plugin Start still follows guardian and journey setup.
	l.plugins = assembleDaemonPlugins(daemonPlugins(l))
	l.agents = l.scanAgents(ctx)
	l.modelsCache = newAgentModelsCache()
	l.seedModelsFromCache()
	// 默认 reauth：交互式设备授权 + relay 入册（401 自愈兜底路）。
	l.reauth = func(ctx context.Context) (string, string, string, error) {
		return RunDeviceEnrollment(ctx, l.cfg, l.log)
	}
	l.silentReauth = enrollmentRefresh(cfg, store, log)
	for _, a := range l.agents {
		log.Info("能力探测", zap.String("agent", a.Name), zap.Bool("installed", a.Installed),
			zap.String("path", a.Path), zap.String("version", a.Version))
	}
	l.sup = NewProcSupervisor(ctx, cfg, l.emit, l.fetchBlob, log)
	l.sup.emitTimed = l.emitTimed
	var outboxErr error
	l.eventOutbox, outboxErr = l.openEventOutbox()
	l.eventOutboxDiag.Store(l.eventOutbox)
	if outboxErr != nil {
		// Fail closed for terminal outcomes. Keeping a corrupt/unwritable journal untouched is
		// safer than silently falling back to the lossy queue and claiming reliable delivery.
		log.Error("打开 daemon 终态事件 outbox 失败；可靠终态将保留在来源侧重试", zap.Error(outboxErr))
	}
	l.sup.permissionStartFailures = permissionStartFailures{cache: l.modelsCache, changed: l.emitModelsReading}
	l.sup.onACPModelsObserved = l.observeACPSessionModels
	l.sup.loadSessionApps = l.sessionApps
	l.sup.interjectFallback = func(cmd wire.TermDeliver) { l.termDeliveries.fallbackInterjection(l, cmd) }
	l.initDMUsage()
	l.sup.SetCriticalEmitter(l.emitCritical)
	l.sup.SetBestEffortEmitter(l.emitBestEffort)
	l.sup.SetSessionStartedBarrier(l.reserveAndAwaitSessionStartedWithTimeout)
	l.sup.SetSessionStartedResolvers(l.commitSessionStarted, l.cancelSessionStarted)
	l.sup.finishResumeStartReservation = l.completeUnstartedSession
	l.installPhaseDrainer()
	l.wireSessionSettled()
	l.sup.SetTurnGenerationCapture(l.peekTUITurnGeneration)
	// 真 TUI 官方 hook/notify 需要回调当前 daemon 的短命 tui-event 子命令。与 MCP 工具注入正交：
	// MCPInject=0 也必须保留任务完成提醒；解析失败只降级提醒，不影响 daemon 主流程。
	if exe, err := os.Executable(); err != nil {
		l.log.Warn("解析 daemon 可执行路径失败，真 TUI 完成提醒将降级", zap.Error(err))
	} else {
		l.sup.SetDaemonExecutable(exe)
	}
	// 二进制 PTY 子流：开关开时注入二进制发射器，PTY 输出据此走 BinaryMessage 子流。
	// 默认 on（去 base64 膨胀/省 CPU）；显式 KITE_DAEMON_TERM_BINARY=0 关闭时不注入，binaryTermEnabled() 恒 false 回落 base64。
	if cfg.TermBinary {
		l.sup.SetBinaryEmitter(l.emitBinary)
	}
	// 会话归档上行：开关开时注入归档上行器，会话结束据此把脱敏 gzip jsonl POST 到 relay。
	if cfg.Archive {
		l.sup.convLink = l
		l.sup.SetArchiveUploader(l.uploadArchive)
		l.sup.SetRecordUploader(l.uploadRecord)
	}
	// 升级避让：会话真结束 → 机器可能转空闲 → 立即复检在途避让升级，不必干等轮询。
	l.sup.onSessionClosedWake = l.signalRestartRecheck
	l.sup.SetOnSessionClosed(func() { go l.retryPendingUpgrade() })
	// 同一台机器上的 OpenCode 被升降级（1.x↔2.x）时，起会话前的重新判定会发现变化：补发一次能力上报，
	// 让 relay 侧的能力位与档位清单跟着刷新，而不是等下一次整机重扫。
	SetOpencodeFeaturesChanged(func() { l.rescanAgents() })
	// 出口守卫：插件启动之前装好（插件交付的值经它遮挡）。
	l.initSecretGuard(store)
	l.admin = newAdminRunner(cfg, l.bootID, l.emit)
	// 插件：装配帧表与各挂点、按顺序启动，要在 MCP 端点起来之前（端点的指引、工具清单、取值通道与身份表回调要问插件）。
	// 诊断队列在插件启动之前接上：插件启动时就可能经核心记旅程事件。
	l.journey.host = daemonPluginHost{l}
	l.journey.initJourney()
	l.sup.secretEligible = l.plugins.secretEligible
	l.sup.plugins = l.plugins
	l.plugins.start(ctx, daemonPluginHost{l})
	dshRuntimesPinned.Store(l.plugins.pinnedRuntimes())
	l.journeyScanFinished(uuid.NewString(), "startup", scanStarted, l.agents)
	l.initRuntimeKeys(ctx)
	// kite MCP server 注入：起本机 MCP unix socket（零入站口、仅本用户 0600），成功后
	// 令 supervisor 起真 TUI 时按 vendor 注入指向 stdio 桥的临时 MCP 配置。best-effort：失败 warn + 不注入
	// （降级不影响会话）。默认 on，KITE_DAEMON_MCP_INJECT=0 关。
	if cfg.MCPInject {
		l.startMCPEndpoint(ctx)
	}
	// 受保护目录授权预检（macOS TCC）：启动即试探常用受保护目录，把授权弹窗
	// 提前到接入时（人在 mac 前）；状态随 hello / fs.auth.updated 上报。非 darwin no-op。
	l.startFSPrecheck(ctx)
	l.initReleaseJobs()
	return l
}

// startMCPEndpoint 起本机 kite MCP server socket 并把 socket/daemon-bin 注入 supervisor。
// best-effort：任一步失败即 warn 并放弃注入（socket 为空 → spawnPTYSession 不注入），不影响 daemon 主流程。
func (l *RelayLink) startMCPEndpoint(ctx context.Context) {
	exe, err := os.Executable()
	if err != nil {
		l.log.Warn("解析 daemon 可执行路径失败，跳过 kite MCP 注入", zap.Error(err))
		return
	}
	l.sweepTempLeftovers()
	go l.sweepTempLeftoversEvery(ctx)
	ep, err := startMCPEndpoint(ctx, l, l.log)
	if err != nil {
		l.log.Warn("起 kite MCP server 失败，本次运行不注入跨机委派工具（降级）", zap.Error(err))
		return
	}
	l.sup.SetMCPEndpoint(ep.socketPath, exe)
	l.sup.SetMCPIdentities(ep.identities)
	if release := l.plugins.identityReleased(); release != nil {
		// 会话进程退出、凭据作废：告诉插件（交给这份凭据的密钥值随之作废，续接后要重新请求）。
		ep.identities.setOnRelease(release)
	}
}

// RestoreSessions 在 daemon 启动时凭持久化重挂上次 TUI 会话。
// 委派给 supervisor（仅 KITE_DAEMON_TUI_RESUME 开时真重挂）；单测可不挂 supervisor，nil 安全。
func (l *RelayLink) RestoreSessions() {
	if l.sup == nil {
		return
	}
	if !l.workspacePolicyRequired {
		l.sup.RestoreTUISessions()
		return
	}
	policy, ok := l.negotiatedWorkspacePolicy()
	if !ok {
		l.log.Warn("旧 relay 未协商 canonical workspace jail，拒绝自动重挂持久会话")
		return
	}
	l.sup.RestoreTUISessionsWithPolicy(policy)
}

func (l *RelayLink) PrepareRestoreSessions() {
	if l.sup != nil {
		l.sup.PrepareTUISessionRestore()
	}
}

// StartRestoreSessions starts restore exactly once without blocking daemon startup. Restore may
// wait for a session.started applied ACK, which only becomes possible after Run establishes a
// readable WebSocket. Keeping this asynchronous also lets a reconnect carry the same durable
// reservation instead of spawning a second child.
func (l *RelayLink) StartRestoreSessions() {
	l.restoreOnce.Do(func() { go l.RestoreSessions() })
}

func cloneWorkspacePolicy(policy *wire.WorkspacePolicy) *wire.WorkspacePolicy {
	if policy == nil {
		return nil
	}
	clone := &wire.WorkspacePolicy{}
	if policy.AllowedRoots != nil {
		clone.AllowedRoots = append([]string{}, policy.AllowedRoots...)
	}
	return clone
}

func (l *RelayLink) setWorkspaceNegotiation(policy *wire.WorkspacePolicy, ready bool) {
	l.workspacePolicyMu.Lock()
	l.workspacePolicy = cloneWorkspacePolicy(policy)
	l.workspacePolicyMu.Unlock()
	l.workspaceJailReady.Store(ready && policy != nil)
}

func (l *RelayLink) negotiatedWorkspacePolicy() (*wire.WorkspacePolicy, bool) {
	if !l.workspaceJailReady.Load() {
		return nil, false
	}
	l.workspacePolicyMu.RLock()
	defer l.workspacePolicyMu.RUnlock()
	return cloneWorkspacePolicy(l.workspacePolicy), l.workspacePolicy != nil
}

func (l *RelayLink) acceptsWorkspacePolicy(policy *wire.WorkspacePolicy) bool {
	if !l.workspacePolicyRequired {
		return true
	}
	return l.workspaceJailReady.Load() && policy != nil
}

const workspaceJailRejectMessage = "relay 未协商 canonical workspace jail，远端工作区动作已拒绝"

func (l *RelayLink) rejectWorkspaceCommand(policy *wire.WorkspacePolicy, sessionID string) bool {
	if l.acceptsWorkspacePolicy(policy) {
		return false
	}
	if l.log != nil {
		l.log.Warn(workspaceJailRejectMessage, zap.String("session", sessionID))
	}
	return true
}

// upgradeDrainTimeout 是自更新退出前「同步归档运行中会话」的整体超时上界（[hotfix 先归档再强升]）：
// 归档要在 os.Exit 前走完（否则 goroutine 被杀、归档丢），但绝不能因某条上行卡死无限拖住升级——
// 用户已明令升级。超时则记 warn 放行，best-effort 不阻断。
const upgradeDrainTimeout = 30 * time.Second

// drainBeforeUpgrade 在 daemon 自更新替换二进制后、os.Exit 重启前调（[hotfix 先归档再强升]）：
// 把本机运行中会话**同步**归档，根治「自更新杀会话 → transcript 归档丢失 + 用户会话莫名关闭」。
// 加超时上界（upgradeDrainTimeout），归档卡住继续升级，不让归档拖死用户明令的升级。
func (l *RelayLink) drainBeforeUpgrade() { l.drainBeforeExit("upgrade") }

func (l *RelayLink) drainBeforeExit(reason string) {
	if l.sup == nil {
		return
	}
	done := make(chan archiveCounts, 1)
	start := time.Now()
	go func() { done <- l.sup.drainArchives() }()
	var canceled <-chan struct{}
	if l.ctx != nil {
		canceled = l.ctx.Done()
	}
	label := "更新前归档对话"
	if reason == "restart" {
		label = "重启前归档对话"
	}
	select {
	case c := <-done:
		l.log.Info(label, zap.String("reason", reason), zap.Int("stored", c.stored), zap.Int("tooLarge", c.tooLarge), zap.Int("noSource", c.noSource), zap.Int("failed", c.failed), zap.Int64("durationMs", time.Since(start).Milliseconds()))
	case <-canceled:
		return
	case <-time.After(upgradeDrainTimeout):
		l.log.Warn(label+"超时", zap.String("reason", reason))
	}
}

// killSessionsBeforeUpgrade 在 daemon 自更新替换二进制后、drainBeforeUpgrade 归档之后、os.Exit 之前调
// 对本机所有会话走**同步**强制清理——SIGKILL 组杀（Unix）/ TerminateJobObject
// 树杀（Windows），闭合「os.Exit 后 PTY 子进程 reparent 到 init/systemd 继续存活」的孤儿窗口。
//
// 根治点：升级路径从不调可靠的组杀原语，只赌「os.Exit 一调 PTY 随之被杀」（假），孤儿残留 + TUIResume-ON
// restore 重生 = 双活/写冲突。CloseAllForUpgrade 同步强杀 + 置 draining 拒新会话，返回被清理数。
func (l *RelayLink) killSessionsBeforeUpgrade() { l.killSessionsBeforeExit("upgrade") }

func (l *RelayLink) killSessionsBeforeExit(reason string) {
	if l.sup == nil {
		return
	}
	if n := l.sup.CloseAllForUpgrade(); n > 0 {
		message := "更新前结束本机对话进程"
		if reason == "restart" {
			message = "重启前结束本机对话进程"
		}
		l.log.Info(message, zap.String("reason", reason), zap.Int("killed", n))
	}
}

// shutdown 按配置处置本机会话：graceful 只 interrupt 保活、kill 杀光。
func (l *RelayLink) shutdown() {
	if l.sup == nil { // 单测可不挂 supervisor，避免空指针。
		return
	}
	if l.cfg.GracefulShutdown() {
		l.log.Info("优雅停：interrupt 保活本机会话（不杀进程）")
		l.sup.CloseAllGraceful()
		return
	}
	l.sup.CloseAll()
}

// Run 跑出站连接主循环：拨号 → 服务 → 断开 → 退避重连，直到 ctx 取消。
func (l *RelayLink) Run(ctx context.Context) {
	l.registerOutboxStallSignal()
	l.registerConvStallSignal()
	go l.sup.runEndedSessionPruner(ctx)
	sandboxTemplateLink.Store(l)
	defer sandboxTemplateLink.CompareAndSwap(l, nil)
	l.bindRuntime(ctx)
	startDiagTrigger(ctx, l)
	startStallWatchdog(ctx, l, l.log)
	// 升级避让重试轮询：relay 通常只在(重)连时下发升级、不轮询，故 daemon 侧须
	// 自己定时复检「已避让的升级是否可落地 / 已过 cap 该逃生」——否则稳定长连的忙机永远等不到下一次下发。
	go l.deferPollLoop(ctx)
	// 发布任务续查：接回重启前仍在跑的任务（单元独立于 daemon，重启不影响它们）。
	l.startReleaseJobs()
	// 会话阻塞信号探测：claude 卡在原生提示时上行 session.blocked 点亮等待灯。
	go l.blockedProbeLoop(ctx)
	attempt := 0
	for {
		select {
		case <-ctx.Done():
			l.shutdown()
			return
		default:
		}

		err := l.ConnectOnce(ctx)
		if err != nil {
			// 记断连诊断：算 uptime + classify + sanitize，存 lastDisc 下次 hello 搭车；
			// 返回「上条连接是否健康存活过窗口」，据此复位退避。
			healthy := l.recordDisconnect(err)
			l.log.Warn("relay 连接断开 / 失败", zap.Error(err),
				zap.String("reason", l.lastDisc.Reason), zap.Int64("uptimeMs", l.lastDisc.UptimeMs))
			// 检测「二进制子流被中间盒强断」（首二进制帧后即 1006/reset 秒断连续 N
			// 次）→ 运行时回落 base64（下次重连即 base64、绕过杀二进制帧的中间盒）。记完诊断后调、单 goroutine 串行。
			l.noteBinaryKill(l.lastDisc.Reason)
			// 连不上引导：dial 阶段连续失败（uptime=0 + 网络断）累计达阈值 → 打可操作引导
			// （daemon.env 绝对路径 + HTTPS_PROXY 行 + opt-in 标志 + 按 OS 重启命令）落 stderr + guidance 文件，
			// 便于整机靠代理出网的机器自助修。真连上过（uptime>0）/ 鉴权断 → 复位计数（不误报）。
			if isConnectivityFailure(l.lastDisc.Reason, l.lastDisc.UptimeMs) {
				l.connFailStreak++
				l.emitConnectivityGuidance(l.connFailStreak)
			} else {
				l.connFailStreak = 0
			}
			// attempt 原仅在 401 自愈时复位、健康重连后从不复位 → 即便正常断连重连
			// 也一路退避到 ReconnectMax(30s) 干等。修：上条连接**健康存活过窗口**（≥ reconnectHealthyWindow）
			// 才复位 attempt，让正常重连快速恢复；「连上就秒断」（P0-1 那种 0.4s）**不**复位，继续指数退避
			// （避免在故障链路上疯狂快重连打爆中间盒/relay）。
			if healthy {
				attempt = 0
			}
		}

		// 永久移除：relay 报 reason=removed → 用户已从 web 删掉这台机器。
		// 清本机凭证 + **停掉出站循环退出**，**不**自动 re-enroll（不自己复活，根治「删了又自己加回来」）。
		// 与轮换（errAuthRejected → healAuth re-enroll）互斥，必须先判 removed。
		if errors.Is(err, errIdentityRetired) {
			l.log.Warn(errIdentityRetired.Error())
			if e := writeIdentityRetired(); e != nil {
				l.log.Warn("记录接入状态失败", zap.Error(e))
			}
			return
		}
		if errors.Is(err, errMachineRemoved) {
			l.handleRemoved()
			return
		}

		// 401 自愈：token 失效 / 吊销 / **轮换** → 先静默续期、
		// 失败回落交互式设备授权拿新 token。网络错（非 401）不进此分支，凭证不动。
		//
		// **无论自愈成败都走下方退避、不再无条件复位 attempt + 跳退避**：静默续期是全自动的（旧实现唯一
		// 路是交互式设备授权、靠人工阻塞天然限流），若 enroll 端签发的新 token 在 connect 端又被判 401
		// （relay 灰度/LB 后端不同步 / connect 侧配额·scope 持久拒 / 短 TTL+时钟偏移 / relay bug），
		// 「connect→401→refresh→enroll→connect→401」会形成**无退避热循环**（锤 account/refresh +
		// relay/enroll+connect、烧 CPU / 触发限流 / 被封 IP）。退避由 attempt 驱动即天然限流：401 握手
		// 失败 uptime=0 → recordDisconnect 判 healthy=false → attempt 不复位、随重复 401 指数增长到
		// ReconnectMax；真正连上并存活健康窗口后才由上方 healthy 分支复位 attempt。首次退避 ~ReconnectMin，
		// 不拖慢正常轮换恢复。
		if errors.Is(err, errAuthRejected) {
			l.healAuth(ctx)
		}

		select {
		case <-ctx.Done():
			l.shutdown()
			return
		default:
		}

		delay := jitter(backoffDelay(attempt, l.cfg.ReconnectMin, l.cfg.ReconnectMax))
		l.log.Info("等待重连", zap.Duration("after", delay))
		select {
		case <-ctx.Done():
			l.shutdown()
			return
		case <-time.After(delay):
		}
		// 退避结束、即将重新拨号：累加重连计数（搭车下次心跳上报 relay）。
		l.reconnects.Add(1)
		attempt++
	}
}

// reconnectHealthyWindow 是「上条连接算健康」的最小存活时长：连接存活 ≥ 它
// 才视为「链路真的健康过」，断连后据此复位退避 attempt（让正常重连秒恢复、不必干等 ReconnectMax=30s）。
//
// 取 10s 的依据：① 远大于 P0-1 那种「连上 ~0.4s 即断」的故障窗口 → 故障链路绝不被误判健康、不会疯狂快重连
// 打爆中间盒；② 略小于默认心跳间隔（Heartbeat=20s）——不强求熬过整个心跳周期才肯复位，避免「健康但偶发断」
// 的机器每次都从 ReconnectMax 慢恢复；③ 与自更新健康窗口（upgradeHealthWindow=60s，要求更严=确认新版稳）
// 区分：这里只为「正常重连别干等」，门槛低些合理。var（非 const）便于测试调小。
var reconnectHealthyWindow = 10 * time.Second

// recordDisconnect 据断开 err 记录上次连接的断连诊断：
//   - 算 uptimeMs：connectedAt 非零（真连上过）→ time.Since(connectedAt)；零值（dial 阶段就失败、没连上）→ 0。
//   - classify + sanitize 出 reason / errText，存进 l.lastDisc（下次 hello 搭车上报 relay）。
//   - 复位 connectedAt 为零值（下一轮 ConnectOnce 成功才重新钉，失败则保持零=如实「没连上」）。
//
// 返回「上条连接是否健康存活过窗口」（uptime ≥ reconnectHealthyWindow 且非 auth 断）：供 Run 据此复位退避
// attempt。auth 断（token 失效/移除）单列、走各自的自愈/停服分支，不参与快恢复判断。
// 全程同一 goroutine 串行调用（Run 里），无并发、无需锁。
func (l *RelayLink) recordDisconnect(err error) (healthy bool) {
	var uptimeMs int64
	if !l.connectedAt.IsZero() {
		uptimeMs = time.Since(l.connectedAt).Milliseconds()
		if uptimeMs < 0 { // 时钟回拨保护：负 uptime 无意义，钉 0。
			uptimeMs = 0
		}
	}
	reason := classifyDisconnect(err)
	l.lastDisc = &wire.DisconnectInfo{
		Reason:   reason,
		UptimeMs: uptimeMs,
		ErrText:  sanitizeErrText(err),
	}
	l.connectedAt = time.Time{}
	// 健康判定：真连上过（uptime>0）+ 存活过窗口 + 非鉴权断。auth 断不算「链路健康」（它本身要走自愈/停服）。
	return reason != "auth" && uptimeMs >= reconnectHealthyWindow.Milliseconds()
}

// binaryKillWindow 是「二进制帧一流动即被断」判定窗口：二进制 PTY 帧被中间盒/
// 代理强断是亚秒级（CHINAMI 实测：首二进制帧后 ~0.24s 即被 RST）。取 3s 给故障窗口留余量、又足够小 → 二进制
// 已正常流动过一段时间后才断的（别的断因）不会落进来。**判据是「首二进制帧后存活多久」而非连接 uptime**
// （见 firstBinaryNs）。var（非 const）便于测试调小。
var binaryKillWindow = 3 * time.Second

// binaryKillThreshold 是触发回落前需连续命中的「二进制 kill 签名」次数：取 2
// 兼顾快恢复（约 2 轮退避 ≈ 数秒即回落）与「不被单次网络抖动误触发」（误回落只是丢二进制性能、base64 零
// 回归，且重启重新探测可自愈，故门槛取低）。var 便于测试。
var binaryKillThreshold = 2

// isBinaryKillSignature 判一次断连是否符合「二进制 PTY 子流被中间盒/代理强断」签名：
//   - binaryFlowMs = 本连接「首个二进制帧发出 → 断开」存活毫秒（调用方据 firstBinaryNs 算；本连接从未发过
//     二进制帧时调用方根本不进此函数、按非签名处理）。>0 且 < binaryKillWindow = 二进制帧一流动就被 RST 的特征。
//   - reason 为「无 close 帧硬切」：abnormal_1006（无 close 帧异常断，中间盒强断典型）/ conn_reset（对端 RST）。
//     **不含** too_big_1009（base64 帧更大、回落反更易触发，方向相反）/ read_timeout（慢、非二进制特征）/
//     going_away / normal / auth 等。
//
// 注：relay 优雅停 / reconnect 互踢替换走的是硬关 socket（无 close 帧）→ daemon 侧也得 abnormal_1006/conn_reset
// （本 relay 不发 1001 going_away，见 ws_daemon/conn.close）。这类「relay 主动断」本不该误判成「二进制被杀」——
// 由调用方 noteBinaryKill 的「首二进制帧后窗口内」门控兜住：idle / 刚连上还没传二进制 / 二进制已稳流很久后被断
// 都不落签名；只有「二进制刚开始流动就连续被硬断」才命中。
func isBinaryKillSignature(reason string, binaryFlowMs int64) bool {
	if binaryFlowMs <= 0 || binaryFlowMs >= binaryKillWindow.Milliseconds() {
		return false
	}
	return reason == "abnormal_1006" || reason == "conn_reset"
}

// noteBinaryKill 据上次断连推进「二进制子流被强断」检测、必要时令 supervisor 运行时回落 base64
// 在 Run 的 recordDisconnect 之后调，全程单 goroutine 串行、无锁。
//
// 判据是「**首个二进制帧发出后多久被断**」（firstBinaryNs），不是连接 uptime——空闲健康连接活很久后用户
// 才从 web 开会话时，二进制首字节远晚于握手，用 uptime 会让真·被杀的场景假阴（漏判）。本连接**从未发过二进制帧**
// （firstBinaryNs==0：idle 断 / relay 重启或互踢时还没传二进制）→ 谈不上「二进制被杀」，按非签名复位 streak。
//
// 连续 binaryKillThreshold 次命中 → setBinaryFallback(true)（此后 emitOutput 走 base64、caps 不再声明
// term.binary、下次重连即 base64），并打一条带「如何恢复二进制性能」指引的 Warn。中间任一非签名断连 → 复位。
func (l *RelayLink) noteBinaryKill(reason string) {
	// 没 cfg / 没开二进制 / 没 supervisor / 已回落 → 无可回落，且已回落后不再累加（不重复触发、不重复打日志）。
	if l.cfg == nil || l.sup == nil || !l.cfg.TermBinary || l.sup.binaryFallbackActive() {
		return
	}
	firstNs := l.firstBinaryNs.Load()
	if firstNs == 0 {
		// 本连接从未发过二进制帧（idle 断 / relay 重启 / 互踢时还没传二进制）→ 非「二进制被杀」，复位 streak。
		l.binaryKillStreak = 0
		return
	}
	binaryFlowMs := time.Since(time.Unix(0, firstNs)).Milliseconds()
	if !isBinaryKillSignature(reason, binaryFlowMs) {
		l.binaryKillStreak = 0
		return
	}
	l.binaryKillStreak++
	if l.binaryKillStreak < binaryKillThreshold {
		return
	}
	l.sup.setBinaryFallback(true)
	l.log.Warn("检测到二进制 PTY 子流被中间盒/代理强断（二进制帧一流动即异常断），自动回落 base64 文本帧重连；"+
		"如需恢复二进制性能，请让本机代理对 relay 域名走直连 bypass（relay 多为国内服务、本不必走代理节点）",
		zap.Int("streak", l.binaryKillStreak), zap.String("reason", reason), zap.Int64("binaryFlowMs", binaryFlowMs))
}

// healAuth 处置一次 401（token 失效 / 轮换，reason≠removed）：**先静默续期、失败再交互式设备授权**
// 成功则原地更新 cfg + 落 keyring、返回 true。
// 失败（ctx 取消 / 授权未完成 / 无 account base）返回 false，由 Run 退避后重试。
//
// 只替换失效的 per-machine token。
// 保留 machineID，避免重新注册产生重复机器。
// 保留 refresh token，让设备在凭据失效时仍可静默续期。
//
// **换新成功前绝不清旧凭证**（[2026-07-17 事故]纵深防御）：旧实现开头就 ClearToken + cfg.Token=""，
// 是**不可逆**的——此后但凡自愈没走完（没人点授权 / account 不可达），旧 token 就永久没了，哪怕它
// 其实**完全有效**、只是被 relay 误判。当天正是如此：relay 一次 DB 抖动误回 401 → 这里抢先烧掉凭证
// → 凌晨无人点授权 → device_code 每 10 分钟过期一轮 → 机器整夜搁浅；而库里那枚 token 始终 revoked=0，
// 只要没被清掉，下一次重连（DB 恢复后）就能自己连上、事故根本不会发生。
// 现在改成：拿到新 token 时才由 applyNewAuth 覆盖（SaveToken 天然覆盖旧值）；自愈失败则原样保留旧
// 凭证，交给 Run 退避重连——relay 侧误判恢复即自动痊愈，无需人工。
// 代价：若 token 真已失效，会多带着废 token 重试几轮（退避有阶梯、且本就要等人点授权，无实质损失）；
// 换来的是「误判不再等于永久掉线」。relay 侧同步修为 503（authn.go ErrAuthUnavailable），双保险。
func (l *RelayLink) healAuth(ctx context.Context) bool {
	l.log.Warn("接入 token 已失效（relay 401），先尝试静默续期、失败再走交互式设备授权自愈（换新成功前保留旧凭证）")

	// 1) 静默续期（优先，无人值守）：refresh token → re-enroll 换新 per-machine token，免弹浏览器。
	if l.silentReauth != nil {
		l.refreshMu.Lock()
		token, machineID, refresh, err := l.silentReauth(ctx)
		if err == nil && token != "" {
			l.applyNewAuth(token, machineID, refresh, "静默续期")
			l.refreshMu.Unlock()
			return true
		}
		l.refreshMu.Unlock()
		l.log.Info("静默续期不可用，回落交互式设备授权", zap.Error(err))
	}

	// 2) 兜底：交互式设备授权（需人工在浏览器点批准）。
	if l.reauth == nil {
		return false
	}
	token, machineID, refresh, err := l.reauth(ctx)
	if err != nil {
		// 自愈未走完：**保留**旧凭证（可能只是 relay 误判 401），下轮重连仍用它——relay 恢复即自愈。
		l.log.Warn("重新设备授权失败，稍后重试（保留旧凭证：若 relay 侧为误判，恢复后可自动重连）", zap.Error(err))
		return false
	}
	l.applyNewAuth(token, machineID, refresh, "设备授权")
	return true
}

// applyNewAuth 落地一次自愈拿到的新凭证：更新内存 cfg + 持久化 token / machineID / refresh 到 keyring
// （失败不致命，下次仍可自愈）。via 标注来源（静默续期 / 设备授权）便于排障。refresh 为空则沿用旧值
// （服务端本轮未轮换 refresh）。
func (l *RelayLink) applyNewAuth(token, machineID, refresh, via string) {
	l.cfg.Token = token
	if machineID != "" {
		oldMachineID := l.cfg.MachineID
		if oldMachineID != "" && oldMachineID != machineID {
			// A journal is machine-scoped. Detach it before changing cfg so no writer on the new
			// authenticated socket can replay old-machine entries. Reopen will atomically rebind an
			// empty journal; pending old-machine entries remain untouched and fail closed for manual
			// recovery instead of being misattributed to the new machine.
			l.eventOutboxReopenMu.Lock()
			l.eventOutboxMu.Lock()
			oldBox := l.eventOutbox
			l.eventOutbox = nil
			l.eventOutboxDiag.Store(nil)
			l.eventOutboxMu.Unlock()
			if oldBox != nil {
				oldBox.Retire(fmt.Errorf("machine identity changed from %q to %q", oldMachineID, machineID))
			}
			l.eventOutboxRetryAt = time.Time{}
			l.eventOutboxBackoff = 0
			l.eventOutboxNeedsStartupReconcile = true
			l.cfg.MachineID = machineID
			l.eventOutboxReopenMu.Unlock()
			l.signalEventOutbox()
			if l.log != nil {
				l.log.Warn("重新入册更换了 machineId，已隔离旧身份的 daemon 终态 outbox",
					zap.String("oldMachine", oldMachineID), zap.String("newMachine", machineID))
			}
		} else {
			l.cfg.MachineID = machineID
		}
	}
	if ks, ok := l.keyring.(keyringStore); ok {
		if e := ks.SaveToken(token); e != nil {
			l.log.Warn("新 token 存 keyring 失败", zap.Error(e))
		}
		if l.cfg.MachineID != "" {
			_ = ks.SaveMachineID(l.cfg.MachineID)
		}
		if refresh != "" {
			if e := ks.SaveRefreshToken(refresh); e != nil {
				// 存不下 = 下次 401 只能弹浏览器等人点：必须可观测，不静默吞（原为 `_ =`）。
				l.log.Warn("refresh token 存 keyring 失败 → 静默续期材料未落盘，下次 401 仍需人工授权", zap.Error(e))
			}
		} else {
			// [2026-07-17 事故第二根因] 授权成功却没拿到 refresh → 静默续期对本机**根本不生效**，
			// 每次 401 都得人真去点浏览器（当晚正是如此：凌晨没人点 → 整夜掉线）。此前这一路完全静默，
			// 以致「已根治」的结论在存量机上长期不成立却无人察觉。诚实告警，别再假装有自愈能力。
			l.log.Warn("本次授权未取得 refresh token → 静默续期不可用：下次 relay 判 401 仍需人工在浏览器点授权",
				zap.String("via", via), zap.String("machine", l.cfg.MachineID))
		}
	}
	if l.log != nil {
		l.log.Info("已重新取得接入凭证，准备重连", zap.String("machine", l.cfg.MachineID), zap.String("via", via))
	}
}

// rejectReason 解析 relay 401 拒绝响应 body 的 reason 字段。
// body 形如 {"error":"…","reason":"removed"|"rotate"}；解析失败 / 缺字段一律回 rotate（向后兼容：
// 旧 relay 不带 reason，绝不误当永久移除）。读 body 限长防异常大响应。
func (l *RelayLink) rejectReason(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return wire.ReasonRotate
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return wire.ReasonRotate
	}
	var rej wire.AuthReject
	if json.Unmarshal(data, &rej) == nil {
		if rej.Reason == wire.ReasonRemoved || rej.Reason == wire.AuthRejectReasonRetired {
			return rej.Reason
		}
	}
	return wire.ReasonRotate
}

// handleRemoved 处置「永久移除」信号：用户已从 web 删掉本机。
//  1. 清本机 keyring 凭证（与轮换一致：失效 token 不留）；
//  2. **不** re-enroll（这是与 healAuth 的本质区别——不自己复活）；
//  3. 优雅停掉本机会话 + 退出出站循环（service 进程随之结束）；
//  4. 打印「如不再用请 service uninstall」指引——daemon 自己**不卸载服务**（卸载是用户决定 +
//     本机命令的事，relay/移除信号都卸不了本机服务，诚实引导不假装能卸）。
func (l *RelayLink) handleRemoved() {
	l.log.Warn("本机已被用户从 web 永久移除（relay reason=removed）：清 token 并停止出站连接，不再自动重新接入",
		zap.String("machine", l.cfg.MachineID))
	// 调用 ClearToken 清除 token 并保留 machineId。移除标记按机器码
	// 匹配，keyring 须留着 machineId 供下次启动门比对「标记机器码 == 本机机器码」；且保号 → 日后若重新
	// 接入仍复用同条 registry、不堆离线僵尸。
	if l.keyring != nil {
		if err := l.keyring.ClearToken(); err != nil {
			l.log.Warn("清空 keyring token 失败", zap.Error(err))
		}
		// 永久移除也清掉长效 account refresh token：机器已被撤，不该留可静默续期的凭证材料
		//（纵深防御——ensureCredentials 首启无静默路且被移除标记拦死，故不影响「不自我复活」核心属性）。
		if ks, ok := l.keyring.(keyringStore); ok {
			_ = ks.SaveRefreshToken("")
		}
	}
	l.cfg.Token = ""
	// 落持久「已移除」标记，**绑本机机器码**：根治「移除后又弹授权页」，同时收窄作用域——只焊本机器码这一台，
	// 不连坐共享配置目录里机器码不同的其它实例 / 条目。本进程退出后服务管理器（systemd --user
	// Restart=always / 计划任务登录自启）会重启 daemon，重启时 ensureCredentials 据「标记机器码 == 本机
	// 机器码」拒绝重新设备授权（不弹浏览器）。标记由用户 logout / 重装 / 卸载 / 成功连上 relay 时清除。
	if err := writeRemovedMarker(l.cfg.MachineID); err != nil {
		l.log.Warn("写移除标记失败：进程重启后可能重新弹授权，请尽快在本机执行 "+daemonSelfCmd("service uninstall")+" 彻底移除",
			zap.Error(err))
	}
	writeEnrollmentHint(l.log, "enroll.removed_hint")
	l.shutdown()
}

// clearStaleRemovedMarker 在成功连上 relay（relay 接纳本机接入）后调：relay 接纳 = 权威判定本机未被移除
// → 幂等清掉**本机机器码**的陈旧移除标记（scoped，不误清共享配置目录里别的实例 / 机器码的标记）。
// 无匹配标记则空操作。根治 remove-then-readd 孤儿标记焊死重启（[fix 2026-07-05]）。
func (l *RelayLink) clearStaleRemovedMarker() {
	if !removedMarkerMatches(l.cfg.MachineID) {
		return
	}
	if err := clearRemovedMarker(); err != nil {
		l.log.Warn("清除陈旧移除标记失败", zap.Error(err))
		return
	}
	l.log.Info("relay 已接纳本机接入，清除陈旧移除标记", zap.String("machine", l.cfg.MachineID))
}

// ConnectOnce 完成一次完整连接的生命周期：拨号 → hello → pump → 读循环 → 清理。
// 正常断开返回 nil（外层退避重连）。
func (l *RelayLink) ConnectOnce(ctx context.Context) error {
	// Capabilities are connection-scoped. Until this socket receives a matching hello.ack, no
	// command may inherit a previous relay connection's workspace policy.
	l.setWorkspaceNegotiation(nil, false)
	if l.sup != nil {
		l.sup.shellsEnabled.Store(false)
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+l.cfg.Token)

	// Proxy: http.ProxyFromEnvironment——relay 长连认 env 代理。原 Dialer 无 Proxy 字段=
	// 恒直连：靠系统/本地代理出网的机器，account 设备授权 / enroll 走 http.Transport 认 *_PROXY 能成，但
	// relay 长连（WS）连不上 → 机器授权了却在网页里始终看不到。ProxyFromEnvironment 无 env proxy（TUN 模式）
	// 时返回 nil → 仍直连，零默认影响；显式设了 HTTPS_PROXY 的机器 → relay 长连随之走代理。
	// EnableCompression：协商 permessage-deflate，压 daemon→relay 上行终端镜像（省 relay
	// 入向 + 本机上行带宽）。relay 侧同开；中间盒不支持则回落不压（无破坏）。
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Proxy: http.ProxyFromEnvironment, EnableCompression: l.cfg.WSCompression}
	ws, resp, err := dialer.DialContext(ctx, l.cfg.RelayURL, header)
	if err != nil {
		// 接出 dial 的 *http.Response：升级握手前 relay 以 401 拒绝（token 失效 / 吊销 / 移除）→ 据
		// 401 body 的 reason 分流：reason=removed → errMachineRemoved（停服
		// 不复活）；否则（rotate / 缺字段，向后兼容）→ errAuthRejected（清凭证 + 重新设备授权自愈）。
		// 其余（拒连 / 超时 / 5xx / DNS）是网络错，原样返回 → Run 退避重连、不清凭证。
		if resp != nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				switch l.rejectReason(resp) {
				case wire.ReasonRemoved:
					return errMachineRemoved
				case wire.AuthRejectReasonRetired:
					return errIdentityRetired
				}
				return errAuthRejected
			}
		}
		return err
	}
	defer ws.Close()

	// permessage-deflate 写压缩：协商成才生效（EnableCompression + relay 侧同开）；BestSpeed
	// 级别、终端 ANSI 压 ~80-90%、CPU 开销小。未协商则为无害 no-op。
	if l.cfg.WSCompression {
		ws.EnableWriteCompression(true)
		_ = ws.SetCompressionLevel(flate.BestSpeed) // BestSpeed 恒合法，err 不会非 nil
	}

	readTimeout := l.cfg.LinkReadTimeout
	if readTimeout <= 0 {
		readTimeout = linkPongWait
	}
	ws.SetReadLimit(maxLinkMessage)
	_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
	linkState := &linkDiagState{}
	ws.SetPongHandler(func(string) error {
		linkState.lastPongAt.Store(time.Now().UnixNano())
		_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
		return nil
	})
	ws.SetPingHandler(func(data string) error {
		_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
		return ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(linkWriteWait))
	})

	// 发 hello（携带能力探测富结构 + daemon 版本）。
	// 同时上报本机现存会话集：首连为空集、重连/重启续接后含存活会话。
	// HasRunningSessions=true 让 relay 据此 reconcile（库里 Running 但不在本集 = daemon 重启后没了的僵尸）。
	if l.secretOwner != nil {
		var owner string
		if !ownerFromRelay() {
			owner, _ = l.secretOwner.store.loadOwnerSub()
		}
		l.runtimeKeys.ReconcileIdentity(owner, l.cfg.MachineID)
	}
	running, runningRuns, startingRuns := l.sup.helloSessionRuns()
	allowShell := l.cfg.AllowShell // 上报物理 shell 闸现态（改 env 需重启 daemon → 重连 hello 自然刷新）
	adminRun := l.admin.availability()
	caps := l.caps()
	if adminRun.Available {
		caps = append(caps, wire.CapAdminRun)
	}
	secretUnavailable := l.plugins.helloSecretUnavailable()
	activeRemoteCommands, remoteWorkSequence := l.remoteWorkSnapshot()
	eventEpoch := l.eventEpoch.Add(1)
	restartAttempt, restartOutbox := l.restartHelloSnapshot(eventEpoch)
	l.queueModelsRead()
	l.mu.Lock()
	l.agents = l.overlayModels(l.agents)
	l.mu.Unlock()
	reported := l.reportedCustomAgents(l.currentAgents())
	hello, _ := wire.NewFrame(wire.TypeHello, l.dmHello(l.runtimeHello(wire.Hello{
		RestartOutboxKnown: restartOutbox.RestartOutboxKnown, RestartOutboxPending: restartOutbox.RestartOutboxPending,
		RestartAttemptKnown: restartOutbox.RestartAttemptKnown, RestartAttempt: restartAttempt,
		ActiveRemoteCommands: activeRemoteCommands, RemoteWorkSequence: remoteWorkSequence,
		StartedAt:                daemonStartedAt.Format(time.RFC3339Nano),
		RestartResumableSessions: l.sup.restartResumableSessions(),
		MachineID:                l.cfg.MachineID,
		Hostname:                 l.cfg.Hostname,
		OS:                       runtime.GOOS, // 上报本机 OS，供 web 按 OS 给命令文案 / 离线重拉引导
		Agents:                   reported.Agents,
		CustomAgentsRev:          reported.CustomAgentsRev,
		Workspace:                l.cfg.Workspace,
		Version:                  buildOptions.Version,  // 基线 SemVer（展示用）
		BuildRef:                 buildOptions.BuildRef, // 完整 build 标识（含 -rcN），供 relay 自更新精确比对
		Caps:                     caps,
		AdminRun:                 adminRun,
		RunningSessions:          running,
		RunningRuns:              runningRuns,
		StartingRuns:             startingRuns,
		HasRunningSessions:       true,
		SessionStates:            l.sup.liveSessionStates(),
		EndedSessions:            l.sup.EndedSessionIDs(),     // 所有本机已结束记录：含上轮 shutdown 已落定者，relay reconcile 据此越过 ghostSuspect 收敛终态
		ResumableSessions:        l.sup.ResumableSessionIDs(), // 本机已终结但可恢复的会话集，relay 落 Session.Resumable 供 web 亮「恢复会话」
		LastUpdateDownload:       localLastUpdateDownload(),
		FailedVersions:           localFailedVersions(), // 本机已回滚的坏版本，relay 据此 halt + 标状态
		LauncherRecovery:         localLauncherRecovery(),
		FailedVersionReasons:     localRollbackReasons(),    // 每个坏版本为什么进名单，让界面说人话
		LastDisconnect:           l.lastDisc,                // 上次断连诊断；首连 nil→omitempty 省略，重连必经一次断连→携带
		AllowShell:               &allowShell,               // 物理 shell 闸现态，供 web 预先置灰 + 机器设置展示
		FsAuthPending:            l.fsAuthPendingSnapshot(), // 受保护目录授权待办现态（非 darwin nil）；断连期变化靠重连 hello 收敛
		CredFileFallback:         credStorageDegraded(),     // 凭证存储已降级文件（headless 无 keyring），web 机器详情标注
		SecretUnavailable:        secretUnavailable,         // 密钥交付：本机没法安全保管交付值的原因码（能保管时为空并声明 CapSecretDelivery）
	})))
	// The read and write pumps are not running yet: nothing else would bound a stuck first write.
	_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
	if err := ws.WriteJSON(hello); err != nil {
		return err
	}

	// 每条新连接重置「首二进制帧时刻」为 0，**必须在 sendBin 置非 nil 之前**——
	// emitBinary 仅 sendBin!=nil 时记首帧，此刻 sendBin 仍为上轮 teardown 的 nil、无并发写者，重置安全；
	// 若放到 sendBin 之后则会抹掉本连接刚冒出的首帧标记。
	l.firstBinaryNs.Store(0)
	// Each WebSocket gets a new outbox attempt epoch. Until hello.ack arrives the write pump keeps
	// terminal outcomes on disk: only the relay can tell whether ACK semantics are available.
	// The outbox epoch reset waits on the journal commit lock, so it runs after the pumps start.
	l.resetDMConnection()
	l.eventAckMode.Store(eventAckModeUnknown)
	l.restartReceiptsAck.Store(false)
	l.usageAck.Store(false)
	l.runtimeOptionsAck.Store(false)
	l.sessionReadyAck.Store(false)
	l.waitToolCap.Store(false)
	l.pluginStateAck.Store(false)
	l.mcpServicesOffered.Store(false)
	l.mcpServices.invalidate()
	l.conversationToolsCap.Store(false)
	l.conversationTools.invalidate()

	ch := make(chan linkItem, linkSendBuffer)
	chBin := make(chan []byte, linkSendBuffer) // 二进制 PTY 子流发送队列
	// 调试隧道有自己的发送队列。它与 PTY 队列分开，是因为两者的背压策略相反——
	// PTY 满了可以丢中间帧（状态序列能自愈），隧道是字节流，丢一个字节就是内容损坏。
	chTun := make(chan []byte, linkSendBuffer)
	done := make(chan struct{})
	linkState.epoch = eventEpoch
	linkState.since = time.Now()
	linkState.send = ch
	l.diagLink.Store(linkState)
	l.mu.Lock()
	l.eventCausalMu.Lock()
	l.connectionGen = eventEpoch
	l.tunDone = done
	l.send = ch
	l.queuedConv = new(atomic.Int64)
	l.sendBin = chBin
	l.sendTun = chTun
	l.eventCausalState = &causalSendState{epoch: eventEpoch, jsonCh: ch, binaryCh: chBin}
	l.publishCausalSnapshotLocked()
	l.eventCausalMu.Unlock()
	l.mu.Unlock()

	go l.scheduleModelsRefresh(ctx)
	l.publishRemoteWorkSnapshot()
	if m := dshManaged(); m != nil && m.runtime != nil {
		m.runtime.wake(ctx)
	}
	// 隧道客户端每条连接一份：连接没了它名下的流也就没了，不跨重连续命。
	// tunDone 让阻塞在背压上的发送能立即失败，而不是等满 30 秒超时。
	l.mu.Lock()
	var tunnelOptions []tunnel.ClientOption
	if l.cfg.MCPEgress {
		tunnelOptions = append(tunnelOptions, tunnel.WithEgress(tunnel.DialMachineEgress(loopbackListenPorts)))
	}
	l.tunnels = tunnel.NewClient(l.log, l.enqueueTunnelFrame, tunnelOptions...)
	l.mu.Unlock()
	var closeOnce sync.Once
	teardown := func() {
		closeOnce.Do(func() {
			l.diagLink.CompareAndSwap(linkState, nil)
			l.mu.Lock()
			l.eventCausalMu.Lock()
			l.conversationToolsCap.Store(false)
			l.conversationTools.invalidate()
			l.send = nil
			l.sendBin = nil
			l.sendTun = nil
			l.tunDone = nil
			close(done)
			if state := l.eventCausalState; state != nil && state.epoch == eventEpoch {
				l.eventCausalState = nil
				l.causalSnap.Store(nil)
			}
			l.eventCausalMu.Unlock()
			l.mu.Unlock()
			l.admin.onLinkLost()
			// 连接没了，隧道流一条也活不下去：收干净本机那些 TCP，
			// 不留半开连接给系统超时去回收。
			if tc := l.tunnels; tc != nil {
				l.tunnels = nil
				go tc.CloseAll()
			}
			_ = ws.Close()
		})
	}
	defer teardown()

	// 写 pump（唯一写者）：JSON 队列 + 二进制 PTY 队列 + 周期心跳 ping。
	go l.runBlockersRefresher(ctx, done)
	go l.maintainOutboxConnection(done)
	go l.writePump(ws, ch, chBin, chTun, done, teardown, eventEpoch)
	// Read control frames during replay, and dispatch queued commands only after replay.
	readErr := make(chan error, 1)
	inbound := newInboundQueue(inboundQueueLimit)
	linkState.inbound.Store(inbound)
	defer inbound.close()
	go func() {
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				readErr <- err
				return
			}
			_ = ws.SetReadDeadline(time.Now().Add(readTimeout))
			msg := inboundMsg{}
			if mt == websocket.BinaryMessage {
				msg.binary = data
			} else if json.Unmarshal(data, &msg.frame) != nil {
				continue // bad JSON is isolated to that frame
			}
			if msg.frame.Type == wire.TypeAdminInput {
				l.dispatch(msg.frame)
				clear(data)
				continue
			}
			if !inbound.push(msg) {
				l.log.Error("下行帧积压超过上限，派发已长时间卡住，断开重连", zap.Int("limit", inboundQueueLimit), zap.String("type", msg.kind()))
				readErr <- errors.New("kite-daemon: inbound frame backlog exceeded its limit")
				return
			}
		}
	}()
	// The reader and writer are up; only now may the outbox epoch reset wait on a slow commit.
	go l.resetOutboxEpoch(eventEpoch)

	l.admin.resync()
	l.sup.replayDeliveryOutcomes()
	l.sup.replayConvState()
	l.resyncAllWaits()

	// 自更新健康确认：本连接存活过健康窗口（含 ≥1 次心跳往返）即视新版「真活了」，
	// 清 update-pending 标记 + launcher 崩溃计数。WS 升级成功本身已证 token 合法 + 握手通；再熬过窗口
	// 证心跳往返正常（窗口内 teardown 则不清，下次重连再试）。仅 update 在途时有实际动作（稳态空操作）。
	go l.confirmHealthAfterWindow(done)

	// 钉「已连上」时刻：供下次断连算 uptime（连上→断开存活时长）。
	// dial 阶段就失败时本字段保持上一轮 recordDisconnect 复位的零值 → uptime=0（如实=没连上）。
	l.connectedAt = time.Now()
	l.log.Info("已连上 relay", zap.String("machine", l.cfg.MachineID))

	// [fix 2026-07-05] relay 接纳本机接入（握手成功、未回 401 removed）= 权威判定「本机未被移除」→ 幂等
	// 清掉可能残留的、**本机机器码**的陈旧移除标记。根治 remove-then-readd 孤儿标记：曾有影子进程 / 重复
	// registry 条目被删写下标记，本机码又被 relay 重新接纳，标记却悬着 → 下次重启被启动门焊死。scoped：只清
	// 匹配本机码的标记，不误清共享目录里别的实例 / 机器码的标记。
	l.clearStaleRemovedMarker()

	go inbound.drain(func(m inboundMsg) {
		if m.binary != nil {
			l.dispatchBinary(m.binary)
			return
		}
		if m.frame.Type == wire.TypeDaemonRestart {
			var cmd wire.DaemonRestart
			if m.frame.Decode(&cmd) == nil {
				l.handleRestartAt(cmd, eventEpoch, true)
			}
			return
		}
		l.dispatch(m.frame)
	}, func(kind string, elapsed time.Duration, done bool) {
		if done {
			l.log.Warn("下行帧处理耗时过长（已完成）", zap.String("type", kind), zap.Duration("elapsed", elapsed))
			return
		}
		l.log.Warn("下行帧处理卡住，后续帧排队等待；心跳不受影响", zap.String("type", kind), zap.Duration("elapsed", elapsed))
	})

	// 读循环：下行命令 → supervisor。二进制子流：ReadMessage 区分 TextMessage（JSON
	// 控制面命令）与 BinaryMessage（PTY input 二进制帧）。relay 仅在本 daemon 协商了二进制（hello.Caps）时
	// 才发 BinaryMessage，否则发 JSON term.input——两路都能正确解。
	//
	// 🔴 僵尸免疫（与 proc_pty_common.go 应答排水配套）：读循环挪进独立 goroutine，
	// ConnectOnce 本体 select 在 readErr / done / ctx 上。此前 dispatch 在读 goroutine 内同步执行，任何
	// 阻塞（实锤：Resize/Kill 抢 feedEmu 持有的 emuMu）都让 ConnectOnce 永不返回 → Run() 永不重连 →
	// 零日志僵尸。现在即使某个 dispatch 再度卡死：不回 pong → relay 60s 判死 → writePump 写失败 →
	// teardown 关 done → ConnectOnce 立即返回、Run() 正常退避重连。relay 的 60s pong 判死由此从
	// 「致死一击」变成「自愈看门狗」。卡死的旧读 goroutine 泄漏但有界（阻塞源解除/进程重启即回收）。
	select {
	case err := <-readErr:
		return err
	case <-done:
		// writePump 写失败已 teardown：连接确死。不等读 goroutine（可能卡在 dispatch），直接返回重连。
		return errors.New("kite-daemon: write failure tore down the connection before the read loop returned")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *RelayLink) writePump(ws *websocket.Conn, ch chan linkItem, chBin, chTun chan []byte, done <-chan struct{}, teardown func(), eventEpoch uint64) {
	hb := time.NewTicker(l.cfg.Heartbeat)
	defer hb.Stop()
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	// Ordinary JSON frames of a session whose session.started has no outcome yet, in arrival
	// order. They count as written for other sessions' causal watermarks: they are not those
	// sessions' predecessors. Once the hold lifts they drain in bounded batches, and frames that
	// arrive meanwhile queue behind them so the session's order is kept.
	//
	// Bounded by the send buffer. When it is full the connection is torn down instead of letting
	// frames overtake the start ACK: ordinary frames are not durable across connections anyway,
	// and the reconnect hello makes the relay reconcile running sessions, while blocking the
	// pump would stall every other session's frames and drop them at the full send queue.
	held := map[string][]linkItem{}
	heldCount := 0
	slowTypes := make(map[wire.Type]time.Time)
	writeFrame := func(item linkItem) bool {
		l.logSlowLinkItem(item, len(ch), slowTypes)
		f := item.Frame
		_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
		if err := ws.WriteJSON(f); err != nil {
			l.heartbeatFailures.Add(1)
			return false
		}
		return true
	}
	writeOrdinary := func(item linkItem) bool {
		if item.queuedConv != nil {
			item.queuedConv.Add(-1)
		}
		f := item.Frame
		sessionID, hold := l.startHeld(f)
		if !hold && len(held) > 0 {
			sessionID = frameSessionID(f.Payload)
			_, hold = held[sessionID]
		}
		if !hold {
			return writeFrame(item)
		}
		if heldCount >= linkSendBuffer {
			if l.log != nil {
				l.log.Warn("ordinary frames held for unconfirmed session starts exceed the buffer; reconnecting",
					zap.String("sessionId", sessionID), zap.Int("held", heldCount))
			}
			return false
		}
		held[sessionID] = append(held[sessionID], item)
		heldCount++
		return true
	}
	for {
		select {
		case <-done:
			return
		case <-hb.C:
			if !l.writeHeartbeat(ws, eventEpoch) {
				teardown()
				return
			}
		default:
		}
		causal := l.causalSnap.Load()
		budget, more := heldFlushBatch, false
		for sessionID, frames := range held {
			if budget == 0 {
				more = true
				break
			}
			if causal != nil {
				if _, still := causal.startHolds[sessionID]; still {
					continue
				}
				if deliveryID, rejected := causal.startRejected[sessionID]; rejected {
					delete(held, sessionID)
					heldCount -= len(frames)
					if l.log != nil {
						l.log.Warn("dropped ordinary frames held for a rejected session start",
							zap.String("sessionId", sessionID), zap.String("deliveryId", deliveryID), zap.Int("frames", len(frames)))
					}
					continue
				}
			}
			n := min(len(frames), budget)
			for _, f := range frames[:n] {
				select {
				case <-hb.C:
					if !l.writeHeartbeat(ws, eventEpoch) {
						teardown()
						return
					}
				default:
				}
				if !writeFrame(f) {
					teardown()
					return
				}
			}
			budget -= n
			heldCount -= n
			if n == len(frames) {
				delete(held, sessionID)
			} else {
				held[sessionID] = frames[n:]
				more = true
			}
		}
		if causal != nil {
			for sessionID, deliveryID := range causal.startRejected {
				l.forgetStartRejected(sessionID, deliveryID)
			}
		}
		if more {
			// Yield between batches: the loop top serves heartbeat and shutdown. The priority
			// lane waits until the released frames are out, since they may precede its events.
			continue
		}
		if l.restartReceiptsAck.Load() && l.restartOutboxDirty.Swap(false) {
			snapshot := l.restartStatusSnapshot()
			frame, _ := wire.NewFrame(wire.TypeDaemonRestartOutbox, snapshot)
			_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
			if err := ws.WriteJSON(frame); err != nil {
				l.restartOutboxDirty.Store(true)
				teardown()
				return
			}
		}
		// P0 terminal outcomes have an independent durable priority lane. Next is fair across
		// sessions and FIFO within each session; it yields each entry once per connection epoch.
		mode := l.eventAckMode.Load()
		box := l.currentEventOutbox()
		if mode != eventAckModeUnknown && box != nil && l.outboxNegotiatedFor(eventEpoch, box) {
			if f, ok := box.nextEligible(eventEpoch, l.restartReceiptsAck.Load(), l.dmCanSendUsage()); ok {
				switch l.nextCausalPredecessor(f.DeliveryID, eventEpoch) {
				case causalLaneJSON:
					select {
					case <-done:
						return
					case <-hb.C:
						if !l.writeHeartbeat(ws, eventEpoch) {
							teardown()
							return
						}
					case predecessor := <-ch:
						if !writeOrdinary(predecessor) {
							teardown()
							return
						}
						l.noteCausalWritten(eventEpoch, causalLaneJSON)
					}
					continue
				case causalLaneBinary:
					select {
					case <-done:
						return
					case <-hb.C:
						if !l.writeHeartbeat(ws, eventEpoch) {
							teardown()
							return
						}
					case predecessor := <-chBin:
						_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
						if err := ws.WriteMessage(websocket.BinaryMessage, predecessor); err != nil {
							l.heartbeatFailures.Add(1)
							teardown()
							return
						}
						l.noteCausalWritten(eventEpoch, causalLaneBinary)
					}
					continue
				}
				deliveryID := f.DeliveryID
				eventMode := l.ackModeForEvent(f.Type, mode)
				outbound := l.dmOutbound(terminalEventFrameForAckMode(f, eventMode))
				// Mark before the socket write. A fast relay may ACK on the read pump before
				// WriteJSON returns; marking afterwards would resurrect a sentEpoch entry that ACK
				// already deleted. On write failure teardown advances the epoch, so retry is intact.
				box.MarkSent(deliveryID, eventEpoch)
				_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
				if err := ws.WriteJSON(outbound); err != nil {
					l.heartbeatFailures.Add(1)
					teardown()
					return
				}
				if eventMode == eventAckModeLegacy {
					// An old relay cannot ACK or dedupe. The successful write completes its legacy
					// delivery boundary; durable local deletion retries without blocking the writer.
					if f.Type == wire.TypeSessionStarted {
						if !l.markSessionStartReady(deliveryID) {
							// Successful legacy write is the applied boundary, but the durable
							// reservation remains held until local child registration commits.
							continue
						}
					}
					l.startAckTerminalEventWithBox(box, deliveryID)
				}
				continue
			}
		}
		select {
		case <-done:
			return
		case <-retry.C:
			// Unacknowledged restart entries retry in this connection, with the same identity.

		case <-l.eventWake:
			// Edge-trigger only; the next loop reads the journal. While negotiation is unknown
			// this intentionally does nothing and hello.ack will wake us again.
		case b := <-chBin:
			// 二进制 PTY 输出帧：BinaryMessage 直写（已编码好，含 sessionId 头 + seq）。
			_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
			if err := ws.WriteMessage(websocket.BinaryMessage, b); err != nil {
				l.heartbeatFailures.Add(1)
				teardown()
				return
			}
			l.noteCausalWritten(eventEpoch, causalLaneBinary)
		case b := <-chTun:
			// 调试隧道帧：同样是 BinaryMessage，已编码好、含 tunnelId + streamId 头。
			_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
			if err := ws.WriteMessage(websocket.BinaryMessage, b); err != nil {
				l.heartbeatFailures.Add(1)
				teardown()
				return
			}
		case f := <-ch:
			if !writeOrdinary(f) { // 写帧失败计数在 writeOrdinary 内。
				teardown()
				return
			}
			l.noteCausalWritten(eventEpoch, causalLaneJSON)
		case <-hb.C:
			if !l.writeHeartbeat(ws, eventEpoch) {
				teardown()
				return
			}
		}
	}
}

func (l *RelayLink) writeHeartbeat(ws *websocket.Conn, eventEpoch uint64) bool {
	// 心跳：先发一帧 heartbeat（更新 relay 侧 lastSeen + 搭车上报轻量计数），再 ping 探活。
	// 心跳 payload 带 daemon 进程内累计计数（重连 / 心跳失败），relay
	// 据此汇总 kite_relay_daemon_* gauge——daemon 不开入站口（零入站口红线）仍可观测。
	_ = ws.SetWriteDeadline(time.Now().Add(linkWriteWait))
	cpuPct, memPct, diskPct, disks := l.metrics.snapshot()
	blockers, blockersKnown := l.heartbeatBlockers()
	var progress upgradeProgress
	if snapshot := l.upgradeProgressSnap.Load(); snapshot != nil {
		progress = *snapshot
	}
	hbFrame, _ := wire.NewFrame(wire.TypeHeartbeat, wire.Heartbeat{
		FileDescriptors:              l.metrics.descriptorSnapshot(),
		ReconnectsTotal:              l.reconnects.Load(),
		NativeTelemetryFailuresTotal: l.nativeTelemetryFailureCount(),
		HeartbeatFailuresTotal:       l.heartbeatFailures.Load(),
		CPUPercent:                   cpuPct, // [#8] 本机 host 指标随心跳上报
		MemUsedPercent:               memPct,
		DiskUsedPercent:              diskPct, // 各盘里最满的一块（旧版是系统盘）
		Disks:                        disks,   // 按盘明细；旧 relay 不认、忽略
		UpgradeBlockersKnown:         blockersKnown,
		UpgradeBlockers:              blockers,
		UpgradeInProgress:            progress.InProgress,
		UpgradeRunID:                 progress.RunID,
		UpgradeTarget:                progress.Target,
	})
	if err := ws.WriteJSON(hbFrame); err != nil {
		l.heartbeatFailures.Add(1)
		return false
	}
	if state := l.diagLink.Load(); state != nil && state.epoch == eventEpoch {
		state.lastHeartbeatAt.Store(time.Now().UnixNano())
	}
	if err := ws.WriteMessage(websocket.PingMessage, nil); err != nil {
		l.heartbeatFailures.Add(1)
		return false
	}
	return true
}

func (l *RelayLink) maintainOutboxConnection(done <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	recovering := false
	for {
		// Fatal commits are recovered here only: callers report the error, this loop detaches
		// the fail-stopped journal object and reopens the durable file, whose entries replay.
		if box := l.currentEventOutbox(); box != nil && box.FatalError() != nil {
			l.logEventOutboxError("terminal event outbox commit failed; detaching and reopening it", box.FatalError(), "")
			l.invalidateFatalEventOutbox(box)
			recovering = true
		}
		if (l.eventOutboxRequired || recovering) && l.currentEventOutbox() == nil {
			if _, err := l.ensureEventOutbox(false); err == nil {
				recovering = false
				l.signalEventOutbox()
			}
		}
		// A reopened journal, or a failed negotiation, still owes this connection its epoch
		// negotiation and capability retirement before the write pump may take its frames.
		l.renegotiateOutbox()
		l.flushDMUsage(time.Now().UTC())
		select {
		case <-ticker.C:
		case <-done:
			return
		}
	}
}

func terminalEventFrameForAckMode(frame wire.Frame, mode int32) wire.Frame {
	if mode != eventAckModeLegacy {
		return frame
	}
	// Old relays must see the exact pre-feature envelope. Keep the original identity only in the
	// local worker so a successful legacy write can delete that durable record afterwards.
	frame.DeliveryID = ""
	frame.SessionSeq = 0
	frame.OutboxEpoch = ""
	return frame
}

// FS 请求 handler 注入点：生产恒定为 guarded 实现（逐操作 deadline + 整体硬顶）；
// 单测换成挂死 fake，验证 dispatch（= 读循环调用方）在 handler 永不返回时依然立即推进（零 FS IO）。
var (
	listDirFn   = listDirGuarded
	fileTreeFn  = handleFileTreeGuarded
	gitStatusFn = gitStatusGuarded
	gitExecFn   = gitExecGuarded
)

// dispatch 把下行命令派给 supervisor。
func (l *RelayLink) dispatch(f wire.Frame) {
	switch f.Type {
	case wire.TypeAdminRunPrepare:
		var cmd wire.AdminRunPrepare
		if l.admin != nil && f.Decode(&cmd) == nil {
			l.admin.prepare(cmd)
		}
	case wire.TypeAdminRunStart:
		var cmd wire.AdminRunStart
		if l.admin != nil && f.Decode(&cmd) == nil {
			l.admin.start(cmd)
		}
	case wire.TypeAdminRunCancel:
		var cmd wire.AdminRunCancel
		if l.admin != nil && f.Decode(&cmd) == nil {
			l.admin.cancel(cmd)
		}
	case wire.TypeAdminInput:
		var cmd struct {
			RunID string `json:"runId"`
			Data  []byte `json:"data"`
		}
		if l.admin != nil && len(f.Payload) <= 512 && f.Decode(&cmd) == nil {
			l.admin.input(cmd.RunID, cmd.Data)
		}
		clear(cmd.Data)
		clear(f.Payload)
	case wire.TypeAdminResize:
		var cmd wire.AdminResize
		if l.admin != nil && f.Decode(&cmd) == nil {
			l.admin.resize(cmd)
		}
	case wire.TypeAdminAttach:
		var cmd wire.AdminAttach
		if l.admin != nil && f.Decode(&cmd) == nil {
			l.admin.attach(cmd)
		}
	case wire.TypeMCPServicesChanged:
		l.handleMCPServicesChanged(f)
	case wire.TypeAgentReadinessCheck:
		var request wire.AgentReadinessCheck
		if f.Decode(&request) == nil {
			go l.handleReadinessCheck(request)
		}
	case wire.TypeHelloAck:
		var ack wire.HelloAck
		if f.Decode(&ack) != nil {
			return
		}
		if !ack.OK {
			l.log.Warn("relay hello.ack 未接纳连接，终态 outbox 保持待投", zap.String("message", ack.Message))
			return
		}
		if l.cfg != nil && ack.MachineID == l.cfg.MachineID {
			if store, ok := l.keyring.(keyringStore); ok {
				if err := store.PromoteAccepted(ack.MachineID, l.cfg.Token); err != nil {
					l.log.Warn("已接纳凭证迁移到安装 profile 失败", zap.Error(err))
				}
			}
		}
		l.onDMHelloAck(ack)
		l.restartReceiptsAck.Store(wire.HasCap(ack.Caps, wire.CapDaemonRestartReceipts))
		l.usageAck.Store(wire.HasCap(ack.Caps, wire.CapSessionUsageAck))
		l.runtimeOptionsAck.Store(wire.HasCap(ack.Caps, wire.CapRuntimeOptionsAck))
		l.sessionReadyAck.Store(wire.HasCap(ack.Caps, wire.CapSessionReadyV1))
		l.waitToolCap.Store(wire.HasCap(ack.Caps, wire.CapDeliverWaitToolV1))
		l.pluginStateAck.Store(wire.HasCap(ack.Caps, wire.CapSessionPluginStateAck))
		l.releaseTools.Store(wire.HasCap(ack.Caps, wire.CapReleaseToolsV1))
		l.teamSurface.Store(wire.HasCap(ack.Caps, wire.CapTeamSurfaceV1))
		l.skillSections.Store(slices.Clone(ack.SkillSections))
		var hidden map[string]bool
		if len(ack.UnavailableTools) > 0 {
			hidden = make(map[string]bool, len(ack.UnavailableTools))
			for _, name := range ack.UnavailableTools {
				hidden[name] = true
			}
		}
		l.unavailableTools.Store(hidden)
		l.debugPages.Store(wire.HasCap(ack.Caps, wire.CapDebugTunnel))
		l.mcpServicesOffered.Store(wire.HasCap(ack.Caps, wire.CapMCPServicesV1))
		l.conversationToolsCap.Store(wire.HasCap(ack.Caps, wire.CapConversationToolsV1))
		l.mcpServices.linkReady()
		l.onConvHelloAck(ack.Caps)
		setAgentStoreCapability(wire.HasCap(ack.Caps, wire.CapAgentStoreV1))
		workspaceJail := wire.HasCap(ack.Caps, wire.CapWorkspaceJailV1) && ack.WorkspacePolicy != nil
		l.setWorkspaceNegotiation(ack.WorkspacePolicy, workspaceJail)
		if !workspaceJail {
			l.log.Warn("relay 未协商 canonical workspace jail；远端起进程/文件动作将 fail-closed")
		}
		if wire.HasCap(ack.Caps, wire.CapDaemonEventAck) {
			l.eventAckMode.Store(eventAckModeReliable)
			l.log.Debug("relay 确认接入并启用可靠终态 ACK")
		} else {
			l.eventAckMode.Store(eventAckModeLegacy)
			l.log.Debug("relay 确认接入（旧版无可靠终态 ACK，legacy 退化）")
		}
		l.signalEventOutbox()
		l.journey.journeyReady.Store(wire.HasCap(ack.Caps, wire.CapJourneyV1))
		l.groupsCap.Store(wire.HasCap(ack.Caps, wire.CapGroupsV1))
		l.botsCap.Store(wire.HasCap(ack.Caps, wire.CapBotsV1))
		l.plugins.onHelloAck(ack)
		l.sup.shellsEnabled.Store(wire.HasCap(ack.Caps, wire.CapSessionShellsV1))
		go l.sup.resendShells()
		go l.sup.resendConvSubtasks()
		go l.jobs.ResendActive() // 发布任务：补报断线期间错过的状态（nil 安全）
		// Persisted TUI restore itself waits on the started barrier. Trigger it only after an
		// accepted hello ACK is being read, never synchronously before Run/ConnectOnce. restoreOnce
		// keeps reconnects from launching duplicate native resume processes.
		if workspaceJail || !l.workspacePolicyRequired {
			l.StartRestoreSessions()
		}
	case wire.TypeJourneyAck:
		var ack wire.JourneyAck
		if f.Decode(&ack) == nil && len(ack.IDs) <= 20 {
			go l.journey.ackJourney(ack.IDs, ack.RejectedIDs)
		}
	case wire.TypeSessionUsageResync:
		var request wire.SessionUsageResync
		if f.Decode(&request) == nil {
			l.resyncDMUsage(request, time.Now().UTC())
		}
	case wire.TypeDaemonEventAck:
		var ack wire.DaemonEventAck
		box := l.currentEventOutbox()
		if f.Decode(&ack) != nil || ack.DeliveryID == "" || box == nil {
			return
		}
		if typ, ok := box.EventType(ack.DeliveryID); ok && typ == wire.TypeDaemonRestartResult {
			if !l.restartReceiptsAck.Load() {
				return
			}
			if ack.Accepted != nil && !*ack.Accepted && ack.Reason == wire.RestartReceiptUnacceptable {
				if result, ok := box.restartReceiptForWarning(ack.DeliveryID); ok && l.log != nil {
					l.log.Warn("restart receipt refused", zap.String("code", wire.RestartReceiptUnacceptable), zap.String("requestId", result.RequestID), zap.String("phase", result.Status))
				}
			} else if ack.Accepted == nil || !*ack.Accepted {
				return
			}
		}
		if typ, ok := box.EventType(ack.DeliveryID); ok && typ == wire.TypeSessionStarted {
			if !ack.IsAccepted() {
				// A rejected admission is a terminal decision for this reservation. Publish
				// the negative outcome to the waiter before asynchronously fsync-deleting
				// the journal row. Never pass through markSessionStartReady: that method is
				// precisely the process-creation gate.
				if !l.markSessionStartRejected(ack.DeliveryID, ack.Reason) {
					l.startAckTerminalEventWithBox(box, ack.DeliveryID)
				}
				return
			}
			// For session.started this ACK is the routability barrier: relay sends it only after
			// SessionStore/history apply, not merely inbox receipt.
			if !l.markSessionStartReady(ack.DeliveryID) {
				// ACK receipt makes the start routable, but deletion is the local child-commit
				// record. Hold it until ProcSupervisor registers the child and TUI restore state.
				return
			}
		}
		// ACK deletion includes fsync. Never perform filesystem I/O on the WebSocket read pump;
		// outbox serializes concurrent ACK workers and replay remains safe until deletion commits.
		l.rejectDMUsage(ack)
		l.startAckTerminalEventWithBox(box, ack.DeliveryID)
	case wire.TypeAgentRunOptionsRequest:
		// 问某一家 CLI「你能选哪些模型」：起一次隔离 PTY、
		// 只发它自己的只读斜杠命令。异步跑——十几秒，绝不能占着读循环。
		var request wire.AgentRunOptionsRequest
		if f.Decode(&request) == nil {
			go l.probeAgentRunOptions(request)
		}
	case wire.TypeCustomAgentSet:
		var request wire.CustomAgentSet
		if f.Decode(&request) == nil {
			go l.handleCustomAgentSet(request)
		}
	case wire.TypeRescanAgents:
		// 远程重探 agent：用户装完新 agent 从 web 触发，daemon 运行中重跑
		// ProbeAgents + 上报新集，不重启进程、不碰客户机。异步跑——probe 含 --version 子进程调用
		// （每 agent 最多 3s），别阻塞读循环 dispatch。
		var request wire.RescanAgents
		if f.Decode(&request) == nil {
			go l.rescanAgents(request.ScanID)
		}
	case wire.TypeInstallAgent:
		// 请求自管安装（P5）：下载 + npm 安装要几分钟，后台跑，读循环不等。
		request, err := decodeInstallAgent(f)
		if err != nil {
			// 仅记拒绝码与解码错误，不记录原始 payload；拒绝发生在任何安装动作之前。
			l.log.Warn("拒绝安装请求帧", zap.String("code", "agent_install_frame_rejected"), zap.Error(err))
			return
		}
		go l.handleInstallAgent(request)
	case wire.TypeSessionStart:
		receivedAt := time.Now()
		var cmd wire.SessionStart
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if l.sup != nil {
					l.sup.emitSessionErrorForRequest(cmd.RequestID, "", "workspace_jail_required", workspaceJailRejectMessage, "")
				}
				return
			}
			l.startSessionAsync(cmd, receivedAt)
		}
	case wire.TypeSessionUpgradeDrain:
		l.handlePhaseUpgradeDrain(f)
	case wire.TypeTurnStarted:
		// relay 的代际边界与其后的输入共用同一 WS 控制队列；这里只登记，不回发、不触碰进程。
		var started wire.TurnStarted
		if f.Decode(&started) == nil {
			l.noteTurnStarted(started)
		}
	case wire.TypeMemberNotice:
		var cmd wire.MemberNotice
		if f.Decode(&cmd) == nil {
			if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { l.deliverMemberNotice(cmd) }) {
				l.log.Warn("成员通知入队失败", zap.String("sessionId", cmd.SessionID), zap.String("noticeId", cmd.NoticeID), zap.String("code", "operation_queue_full"))
				l.sup.emitSessionError(cmd.SessionID, "operation_queue_full", "operation_queue_full", "")
				l.emitMemberNoticeReceipt(cmd, "failed", cmd.Generation)
			}
		}
	case wire.TypeSessionPrompt:
		var cmd wire.SessionPrompt
		if f.Decode(&cmd) == nil {
			if !l.sup.promptOrder.submit(cmd.SessionID, len(cmd.Attachments) > 0 || l.isTermSession(cmd.SessionID), func() { l.promptFromOSS(cmd) }) {
				l.sup.emitSessionError(cmd.SessionID, "file_transfer_unavailable", "file_transfer_unavailable", "")
			}
		}
	case wire.TypeSessionStop:
		var cmd wire.SessionStop
		if f.Decode(&cmd) == nil {
			_ = l.sup.Stop(cmd)
		}
	case wire.TypeSessionKill:
		var cmd wire.SessionKill
		if f.Decode(&cmd) == nil {
			if cmd.PreflightMode != "" {
				go l.handleSessionKill(cmd)
			} else {
				l.handleSessionKill(cmd)
			}
		}
	case wire.TypeSessionResume:
		receivedAt := time.Now()
		var cmd wire.SessionResume
		if f.Decode(&cmd) == nil {
			run, duplicate := l.sup.registerResumeRun(cmd)
			if duplicate {
				return
			}
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				go func() {
					defer l.sup.settleResumeRun(run)
					l.sup.finishResumeRun(run, "workspace_jail_required", true, workspaceJailRejectMessage, nil)
				}()
				return
			}
			// A delivery immediately behind the resume sees it starting, before the
			// spawn goroutine gets to its first instruction.
			run.settleStarting = l.sup.markStarting(cmd.SessionID)
			go func() {
				if err := l.sup.resumeSessionAt(cmd, receivedAt, run); err != nil && !run.cancelled.Load() {
					l.log.Warn("恢复会话失败", zap.String("session", cmd.SessionID), zap.Error(err))
				}
			}()
		}
	case wire.TypeSessionForget:
		// 会话删除通知：relay 侧用户删除（已结束）会话卡 → 清本机 tui-sessions.json
		// 该 sid 续接记录（不再可恢复、不再随 hello 上报、不占 Ended LRU 配额）。goroutine 分发——记录清除
		// 含 FS 读写，读循环零 FS IO 是硬约束（不变量）。
		var cmd wire.SessionForget
		if f.Decode(&cmd) == nil {
			go l.sup.ForgetSession(cmd.SessionID)
			go l.plugins.onSessionRemoved(cmd.SessionID) // 会话被删：告诉插件（交给它的值作废，过滤指纹一并删掉）
		}
	case wire.TypeSessionViewers:
		// 会话观众态：无人看则停 term.output 上推、观众回来补屏。
		// goroutine 分发——SetSessionViewers 在观众回来时会 SnapshotTerm（抢 emuMu + 渲染整屏，是最贵的
		// 锁内操作，见 relaylink.go:1049 offload 同款理由）；读循环不做阻塞活是硬约束（僵尸事故）。
		var cmd wire.SessionViewers
		if f.Decode(&cmd) == nil {
			go l.sup.SetSessionViewers(cmd)
		}
	case wire.TypeConvSnapshotRequest:
		var cmd wire.ConvSnapshotRequest
		if f.Decode(&cmd) == nil {
			go l.sup.SnapshotConv(cmd)
		}
	case wire.TypeConvStreamState:
		var state wire.ConvStreamState
		if f.Decode(&state) == nil {
			if stream, ok := l.convStreams.Load(state.SessionID); ok {
				stream.(*convStream).onState(state)
			}
		}
	case wire.TypeConvIngestAck:
		var ack wire.ConvIngestAck
		if f.Decode(&ack) == nil {
			if stream, ok := l.convStreams.Load(ack.SessionID); ok {
				stream.(*convStream).onAck(ack)
			}
		}
	case wire.TypeConvEditRequest:
		var cmd wire.ConvEditRequest
		if f.Decode(&cmd) == nil {
			go l.sup.EditConv(cmd)
		}
	case wire.TypeConvSubtaskRequest:
		var cmd wire.ConvSubtaskRequest
		if f.Decode(&cmd) == nil {
			go l.sup.SubtaskConv(cmd)
		}
	case wire.TypeSessionResumeCheck:
		// 「还能不能接上」现查：读本机记录与原生文件，不进读循环。
		var cmd wire.SessionResumeCheck
		if f.Decode(&cmd) == nil {
			go l.sup.CheckResumableAndReply(cmd)
		}
	case wire.TypeSessionSwitchModel:
		// 对话中途换模型 / 深度（C33）：在 PTY 里替用户走一遍原生 `/model`，做完回 session.switch-result。
		// 事务最长 30 秒，不占住读循环；同一请求编号重发时原样回上次的结果（term_switch_model.go）。
		var cmd wire.SessionSwitchModel
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if l.sup != nil {
					l.sup.emitSessionError(cmd.SessionID, "workspace_jail_required", workspaceJailRejectMessage, "")
				}
				return
			}
			if l.sup != nil {
				go l.sup.SwitchModel(cmd)
			}
		}
	case wire.TypePermissionResp:
		var cmd wire.PermissionResponse
		if f.Decode(&cmd) == nil {
			_ = l.sup.Resolve(cmd)
		}
	case wire.TypeQuestionAnswer:
		// AskUserQuestion 回答：把选中项经 control_response 喂回 claude。
		var cmd wire.QuestionAnswer
		if f.Decode(&cmd) == nil {
			_ = l.sup.AnswerQuestion(cmd)
		}
	case wire.TypeDirListRequest:
		// 工作区目录浏览器：本机 ReadDir 子目录、回 dir.list.response。
		// 越权由 relay 守门（ownsMachine + AllowsWorkspace / git 模式 Prefixes 权威覆写），daemon 只做 FS 读。
		// Mode=git：扫 git 仓库列表（预算 + 硬顶上界）。
		// 普通浏览与 git 扫描一律 goroutine 分发——FS 读可被 TCC 授权待决 / 断连挂载
		// 无限挂起，内联跑等于把读循环押上：ping 停 → relay 60s 判死 → 整机断链全会话 suspend。
		// 读循环零 FS IO 是硬约束；handler 内部另有逐操作 deadline + 整体硬顶保证响应必达。
		var cmd wire.DirListRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeDirListResponse, wire.DirListResponse{
					ReqID: cmd.ReqID, Path: cmd.Path, Entries: []wire.DirEntry{}, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			handler := listDirFn
			if cmd.Mode == wire.DirListModeGit {
				handler = scanGitRepos
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeDirListResponse, handler(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeGitStatusRequest:
		// 会话工作区 git 状态直采：固定 argv 只读 git 子进程（3s 超时 + 5s 硬顶
		// 必回包）。goroutine 分发（同 dir.list：git 子进程在 TCC 保护目录 / 死挂载仓上同样可无限
		// 阻塞，读循环零子进程/FS IO 是钉死不变量）。Workspace 已由 relay 权威覆写。
		var cmd wire.GitStatusRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if rf, err := wire.NewFrame(wire.TypeGitStatusResponse, wire.GitStatusResponse{
					ReqID: cmd.ReqID, SessionID: cmd.SessionID, Workspace: cmd.Workspace, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeGitStatusResponse, gitStatusFn(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeAgentQuotaRequest:
		// 智能体账户额度读取：可能起短命 app-server，必须异步，
		// 不能把 25s 探针预算押在 relay 读循环上。relay 已按 sessionId 权威覆写 machine/agent/vendor。
		var cmd wire.AgentQuotaRequest
		if f.Decode(&cmd) == nil {
			go func() {
				var response wire.AgentQuotaResponse
				if l.quota == nil {
					response = quotaResponse(cmd, quotaFailure(
						wire.AgentQuotaStatusUnavailable, "probe_not_ready", "本机额度探针尚未就绪"), false)
				} else {
					response = l.quota.get(l.ctx, cmd)
				}
				if rf, err := wire.NewFrame(wire.TypeAgentQuotaResponse, response); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeDebugPortsRequest:
		// 使用现有宿主探针异步读取本机监听端口，
		// 数端口在有些系统上要拉起外部命令，不能把它押在 relay 读循环上。
		var cmd wire.DebugPortsRequest
		if f.Decode(&cmd) == nil {
			go func() {
				response := listDebugPorts(l.ctx, cmd.ReqID)
				if rf, err := wire.NewFrame(wire.TypeDebugPortsResponse, response); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeAgentAccountRequest:
		// 账号身份读取与额度读取独立：额度接口缺失/漂移不能再让设置页丢失登录身份。
		var cmd wire.AgentAccountRequest
		if f.Decode(&cmd) == nil {
			go func() {
				var response wire.AgentAccountResponse
				if l.quota == nil {
					response = wire.AgentAccountResponse{
						ReqID: cmd.ReqID, MachineID: cmd.MachineID, Agent: cmd.Agent, Vendor: cmd.Vendor,
						Status: wire.AgentAccountStatusUnavailable, ErrorCode: "probe_not_ready",
					}
				} else {
					response = l.quota.getAccount(l.ctx, cmd)
				}
				if rf, err := wire.NewFrame(wire.TypeAgentAccountResponse, response); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeAgentSayHiRequest:
		// 定时问候：起隔离短命 CLI、可能等待模型响应，必须异步；
		// service 内部按 reqId singleflight/短期记忆，relay 重投不会重复消耗。请求不含 prompt/argv/workspace。
		var cmd wire.AgentSayHiRequest
		if f.Decode(&cmd) == nil {
			go func() {
				var response wire.AgentSayHiResponse
				if l.sayHi == nil {
					response = wire.AgentSayHiResponse{
						ReqID: cmd.ReqID, MachineID: cmd.MachineID, Agent: cmd.Agent, Vendor: cmd.Vendor,
						ScheduleDate: cmd.ScheduleDate, Status: wire.AgentSayHiStatusUnavailable,
						ErrorCode: wire.AgentSayHiErrorAgentUnavailable, FinishedAtMs: time.Now().UnixMilli(),
					}
				} else {
					ctx := l.ctx
					if ctx == nil {
						ctx = context.Background()
					}
					response = l.sayHi.get(ctx, cmd)
				}
				if rf, err := wire.NewFrame(wire.TypeAgentSayHiResponse, response); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeGitExecRequest:
		// 会话工作区受控 git 写命令直执行：极窄白名单 + 固定 argv +
		// 执行前干净门自查（30s 硬顶必回包）。goroutine 分发（同读侧：git 子进程可无限阻塞，读循环
		// 零子进程/FS IO 不变量）。Workspace 已由 relay 权威覆写、op 白名单/grantee 禁写已在 relay 守门。
		var cmd wire.GitExecRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if rf, err := wire.NewFrame(wire.TypeGitExecResponse, wire.GitExecResponse{
					ReqID: cmd.ReqID, SessionID: cmd.SessionID, Workspace: cmd.Workspace, Op: cmd.Op,
					Refused: wire.GitExecRefusedScope, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeGitExecResponse, gitExecFn(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFileTreeRequest:
		// 远程文件中转：列目录树（含文件）。沙箱在 handler 内做；owner/scope 已在 relay 守门。
		// goroutine 分发（同上：读循环零 FS IO）。
		var cmd wire.FileTreeRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFileTreeResponse, wire.FileTreeResponse{
					ReqID: cmd.ReqID, Root: cmd.Root, RelPath: cmd.RelPath,
					Entries: []wire.FileEntry{}, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeFileTreeResponse, fileTreeFn(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFilePutCommit:
		// 投喂落盘：拉字节（OSS 预签名 / relay blob）→ 沙箱 → 原子写。异步（含网络 IO，别堵读循环）。
		var cmd wire.FilePutCommit
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFilePutResult, wire.FilePutResult{
					ReqID: cmd.ReqID, Status: wire.FileStatusError, RelPath: cmd.RelPath, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeFilePutResult, l.handleFilePut(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFileGetRequest:
		// 取走下载：读文件 PUT 到 OSS（或 relay blob）。异步（含网络 IO）。
		var cmd wire.FileGetRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFileGetResponse, wire.FileGetResponse{
					ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeFileGetResponse, l.handleFileGet(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFileOpRequest:
		// 整理：mkdir/delete/rename/move，均过沙箱。
		// goroutine 分发（读循环零 FS IO）：resolveInWorkspace 的 EvalSymlinks 与
		// RemoveAll/Rename 同样可撞 TCC 待决 / 死挂载而无限挂起，内联跑会拖停 ping → 整机断链。
		// 不加整体硬顶：写类操作「报了超时但稍后真执行」比无响应更误导；挂死时仅该请求无响应，
		// 链路与其它请求不受影响。
		var cmd wire.FileOpRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFileOpResult, wire.FileOpResult{
					ReqID: cmd.ReqID, Op: cmd.Op, Status: wire.FileStatusError, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeFileOpResult, l.handleFileOp(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFileReadRequest:
		// 文件在线预览：沙箱读；非富预览 ≤1MB 内联回；
		// image/pdf/html 放宽到 50MB，超 1MB 走 OSS/relay-blob 旁路（含网络 IO，异步不堵读循环）。
		// owner/scope 已在 relay 守门。
		var cmd wire.FileReadRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFileReadResponse, wire.FileReadResponse{
					ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeFileReadResponse, l.handleFileRead(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFileWriteRequest:
		// 文件在线编辑保存：沙箱 + 原子写回。owner/scope 已在 relay 守门。
		// goroutine 分发（读循环零 FS IO，同 FileOpRequest——写类不加硬顶）。
		var cmd wire.FileWriteRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFileWriteResponse, wire.FileWriteResponse{
					ReqID: cmd.ReqID, Status: wire.FileStatusError, RelPath: cmd.RelPath, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeFileWriteResponse, l.handleFileWrite(cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeFileStatRequest:
		// 对话里的路径在不在（打磨 N5）：只回存在与否和类型，不回内容。沙箱与根目录校验同文件页。
		var cmd wire.FileStatRequest
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeFileStatResponse, wire.FileStatResponse{
					ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				var agentRoots []string
				if l.sup != nil && cmd.SessionID != "" && (cmd.WorkspacePolicy == nil || len(cmd.WorkspacePolicy.AllowedRoots) == 0) {
					agentRoots = l.sup.sessionFileRoots(cmd.SessionID, cmd.Root)
				}
				if rf, err := wire.NewFrame(wire.TypeFileStatResponse, handleFileStat(cmd, agentRoots...)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeSessionCommandRequest:
		var req wire.SessionCommandRequest
		if f.Decode(&req) == nil && l.sup != nil {
			l.sup.onSessionCommandRequest(req)
		}
	case wire.TypeSessionChangesRequest:
		// 会话自开始以来的工作目录改动（打磨 N5）：读基线、跑 git，异步回，读循环零 IO。
		var cmd wire.SessionChangesRequest
		if f.Decode(&cmd) == nil && l.sup != nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if rf, err := wire.NewFrame(wire.TypeSessionChangesResponse, wire.SessionChangesResponse{
					ReqID: cmd.ReqID, SessionID: cmd.SessionID, State: wire.SessionChangesUnavailable, Reason: wire.SessionChangesReadFailed,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeSessionChangesResponse, l.sup.SessionChanges(l.cmdCtx(), cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeSessionFileDiffRequest:
		var cmd wire.SessionFileDiffRequest
		if f.Decode(&cmd) == nil && l.sup != nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if rf, err := wire.NewFrame(wire.TypeSessionFileDiffResponse, wire.SessionFileDiffResponse{
					ReqID: cmd.ReqID, SessionID: cmd.SessionID, Path: cmd.Path, Status: wire.FileStatusError, Error: wire.SessionChangesReadFailed,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				if rf, err := wire.NewFrame(wire.TypeSessionFileDiffResponse, l.sup.SessionFileDiff(l.cmdCtx(), cmd)); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeTermAttachPath:
		// 拖 workspace 内已存在文件/目录进终端 = 注入文件引用：
		// daemon 沙箱解析相对路径后调 ttySpec.formatFileRef 注入 PTY。owner 守门 / 路由已在 relay 侧做。
		var cmd wire.TermAttachPath
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if l.sup != nil {
					l.sup.emitSessionError(cmd.SessionID, "workspace_jail_required", workspaceJailRejectMessage, "")
				}
				return
			}
			if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { l.sup.AttachTermPath(cmd) }) {
				l.sup.emitSessionError(cmd.SessionID, "operation_queue_full", "operation_queue_full", "")
			}
		}
	case wire.TypeTermInput:
		// 真 TUI 镜像：web 按键 / 粘贴字节写进 PTY stdin。base64 解码后透传，
		// 解码失败丢弃该帧（不写半截字节污染终端）。owner 守门 / 路由已在 relay 侧做。
		accepted := time.Now()
		var cmd wire.TermInput
		if f.Decode(&cmd) == nil {
			if data, err := base64.StdEncoding.DecodeString(cmd.DataB64); err == nil {
				// Claude 强制送达自行进入 promptOrder，时限从收到帧开始。
				if l.sup.submitClaudeForceInput(cmd, data, accepted) {
					return
				}
				if cmd.Via != wire.ConvViaAgent && len(data) > 0 {
					l.sup.preemptQuestionDrive(cmd.SessionID)
				}
				if !l.sup.promptOrder.submit(cmd.SessionID, cmd.Paste && cmd.Submit, func() {
					noteTurn := func() {
						if cmd.Generation != "" {
							l.noteTurnStarted(wire.TurnStarted{SessionID: cmd.SessionID, Generation: cmd.Generation})
						}
					}
					if cmd.Paste {
						// Strict paste records the turn boundary only after writing the body.
						l.sup.writeTermInput(cmd, data, noteTurn)
						return
					}
					noteTurn()
					l.sup.writeTermInput(cmd, data, nil)
				}) {
					// 输入排队满：带 requestId 的照常回执；不带的回一条限流的失败回执。
					// 都不再发 session.error——那会写进会话历史、广播给账号的所有连接。
					if cmd.RequestID != "" {
						result := wire.TermInputResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Result: "failed", Reason: "input_queue_full"}
						if reply, err := wire.NewFrame(wire.TypeTermInputResult, result); err == nil {
							l.emit(reply)
						}
					} else {
						l.sup.emitLimitedInputResult(cmd.SessionID, "input_queue_full")
					}
				}

			} else {
				l.log.Warn("term.input base64 解码失败，丢弃", zap.String("session", cmd.SessionID), zap.Error(err))
			}
		}
	case wire.TypeTermQueueWithdraw:
		var cmd wire.TermQueueWithdraw
		if f.Decode(&cmd) == nil {
			go func() {
				result := l.sup.handleQueueWithdraw(cmd)
				if reply, err := wire.NewFrame(wire.TypeTermQueueWithdrawResult, result); err == nil {
					l.emit(reply)
				}
			}()
		}
	case wire.TypeTermDeliveryCancel:
		var cmd wire.TermDeliveryCancel
		if f.Decode(&cmd) == nil {
			if ds := l.sup.acpSessionFor(cmd.SessionID); ds != nil {
				// DSH 的 ACP 对象自带 FIFO 与账本，取消直接交给它（回报由对象自己上行）。
				go ds.CancelDelivery(cmd)
			} else {
				go l.termDeliveries.cancel(l, cmd)
			}
		}
	case wire.TypeTermDeliver:
		var cmd wire.TermDeliver
		if f.Decode(&cmd) == nil {
			if ds := l.sup.acpSessionFor(cmd.SessionID); ds != nil {
				// 同一会话的送达帧按到达顺序逐条受理（对象内部落盘，不压在读循环上）。
				if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { ds.Deliver(cmd) }) {
					l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Generation: cmd.Generation,
						Outcome: wire.DeliverFailed, Reason: wire.DeliverReasonNotSent})
				}
			} else {
				l.termDeliveries.enqueue(l, cmd)
			}
		}
	case wire.TypeTermSubmit:
		// 提交一段文字并读屏核实（追加-3）：停顿、回显等待、确认全在这里本地计时。要等好几秒，
		// 不能压在读循环上；同一会话的帧进队列按序逐帧做完（一帧写完并核实后才轮到下一帧），
		// 结果经 term.submit.result 回给 relay。
		var cmd wire.TermSubmit
		if f.Decode(&cmd) == nil {
			if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { l.deliverTermSubmit(cmd) }) {
				l.replyTermSubmitFailed(cmd, "queue_full")
			}
		}
	case wire.TypeTermResize:
		// 真 TUI 镜像：终端尺寸变化 → pty.Setsize（agent 收 SIGWINCH 重排）。
		var cmd wire.TermResize
		if f.Decode(&cmd) == nil {
			l.sup.ResizeTerm(cmd)
		}
	case wire.TypeTermAttach:
		// 真 TUI 图片/文件上传（大文件 blob 通道）：
		// 字节解析（inline base64 / 经 fetchBlob 取回 dataRef）在 AttachTerm 内部做——失败诚实
		// emit session.error（不静默，红线 G1）。owner 守门 / 路由已在 relay 侧做。
		// AttachTerm 内部含 fetchBlob 出站 HTTPS（大文件路），内联跑会因网络
		// 慢/挂拖停读循环 → 不回 pong → relay 判死断连（同 FileRead/Write 已 go 分发的理由）。异步化：读循环
		// 零网络 IO。attach 是一次性用户拖拽动作、低频，与后续输入的相对序无强约束（注入的是离散文件路径）。
		var cmd wire.TermAttach
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if l.sup != nil {
					l.sup.emitSessionError(cmd.SessionID, "workspace_jail_required", workspaceJailRejectMessage, "")
				}
				return
			}
			if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { l.sup.AttachTerm(cmd) }) {
				l.sup.emitSessionError(cmd.SessionID, "operation_queue_full", "operation_queue_full", "")
			}
		}
	case wire.TypeTermCompose:
		// 把一整条草稿填进输入行、不提交。与 term.attach 同样异步：
		// 附件落盘是文件 IO，不该压在读循环上。
		var cmd wire.TermCompose
		if f.Decode(&cmd) == nil {
			if l.rejectWorkspaceCommand(cmd.WorkspacePolicy, cmd.SessionID) {
				if l.sup != nil {
					l.sup.emitSessionError(cmd.SessionID, "workspace_jail_required", workspaceJailRejectMessage, "")
				}
				return
			}
			if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { l.composeTermFromOSS(cmd) }) {
				l.sup.emitSessionError(cmd.SessionID, "operation_queue_full", "operation_queue_full", "")
			}
		}
	case wire.TypeTermSnapshotReq:
		// 真 TUI 重连补屏：回当前终端回滚缓冲给 web 一次性重放。
		// SnapshotTerm 抢 emuMu + 全屏 renderScreenSnapshot 是最贵的锁内操作；
		// 内联跑在读循环上，会被 codex 高频 feedEmu（30fps 全屏重绘）持锁拖停 → 读循环不回 pong → relay
		// 60s 判死 → 断连；重连后 web 补屏风暴（连发 snapshot.req）把读循环反复焊死成每 60s 断连自循环
		// （见 proc_pty_common.go:129 注释 + 生产实测）。异步化（仿本文件 FileRead/Write 既有 go 分发）：读
		// 循环零阻塞、pong 常通、补屏不再拖停同机别路会话的输入。快照是无状态读、幂等（web 按 lastSeq 去重），
		// 并发多个 goroutine 安全（各自抢 emuMu 串行、各 emit 自己的响应）。
		var cmd wire.TermSnapshotRequest
		if f.Decode(&cmd) == nil {
			go l.sup.SnapshotTerm(cmd)
		}
	case wire.TypeTermMenuSelect:
		// CLI 选项点选：把 web 的菜单选择翻译成裸字节注入 PTY。owner/scope 守门、路由已在 relay 侧。
		var cmd wire.TermMenuSelect
		if f.Decode(&cmd) == nil {
			if !l.sup.promptOrder.submit(cmd.SessionID, true, func() { l.sup.SelectTermMenu(cmd) }) {
				l.sup.emitSessionError(cmd.SessionID, "operation_queue_full", "operation_queue_full", "")
				l.sup.emitMenuResult(cmd, "", wire.MenuReasonBusy)
			}
		}
	case wire.TypeConvAnswer:
		// 对话页提问卡的作答（web / MCP → relay → daemon）：驱动终端把整组答案填完，结局经 conv.answer.result 回给发起方。
		// 驱动要等屏幕，别占读循环；同一会话的操作仍按序排队。
		var cmd wire.ConvAnswer
		if f.Decode(&cmd) == nil {
			l.sup.launchConvAnswer(cmd)
		}
	case wire.TypeDaemonUpgrade:
		// daemon 自更新：relay 下发目标版本号 → daemon 自拼下载地址、验签、原子替换、重启。
		// 异步处理（别堵读循环——下载 / 校验耗时）。WS-2 仅接线 + stub 观测，真正下载执行见 WS-4。
		var cmd wire.DaemonUpgrade
		if f.Decode(&cmd) == nil {
			go l.handleUpgrade(cmd)
		}
	case wire.TypeJobStart, wire.TypeJobStatus, wire.TypeJobCancel:
		l.handleReleaseJobFrame(f)
	case wire.TypeActionWorkspaceResolveRequest:
		var req wire.ActionWorkspaceResolveRequest
		if f.Decode(&req) == nil {
			go func() {
				response := wire.ActionWorkspaceResolveResponse{ReqID: req.ReqID}
				canonical, gitRef, repoFingerprint, err := resolveActionWorkspace(req)
				if err != nil {
					response.ErrorCode = "workspace_invalid"
					response.Message = err.Error()
				} else {
					response.CanonicalWorkspace = canonical
					response.CanonicalGitRef = gitRef
					response.RepoFingerprint = repoFingerprint
				}
				if rf, encodeErr := wire.NewFrame(wire.TypeActionWorkspaceResolveResponse, response); encodeErr == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeWorkspaceCloneRequest:
		// 把项目取到本机：clone 可能要跑上几分钟，绝不堵读循环。
		var req wire.WorkspaceCloneRequest
		if f.Decode(&req) == nil {
			go func() {
				response := runWorkspaceClone(req)
				if rf, encodeErr := wire.NewFrame(wire.TypeWorkspaceCloneResponse, response); encodeErr == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeActionWorkdirRequest:
		// 受控工作流行动的工作目录：worktree / 任务书 / 验收命令 / 提交 / PR。
		// 与其它工作区动作同一把闸：relay 没协商工作区策略就拒，一步都不做。
		var req wire.ActionWorkdirRequest
		if f.Decode(&req) == nil {
			if l.rejectWorkspaceCommand(req.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeActionWorkdirResponse, wire.ActionWorkdirResponse{
					ReqID: req.ReqID, Op: req.Op,
					ErrorCode: wire.ActionWorkdirErrRepoRejected, Message: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go func() {
				response := runActionWorkdir(req)
				if rf, err := wire.NewFrame(wire.TypeActionWorkdirResponse, response); err == nil {
					l.emit(rf)
				}
			}()
		}
	case wire.TypeRemoteExecRequest:
		// 跨机委派**执行方**：relay 授权放行后路由来的一次性 shell 命令。含子进程 IO，
		// 走 goroutine 不堵读循环（同 handleFilePut/Get 范式）；本机物理闸 ALLOW_SHELL 在 runRemoteExec 内终判。
		var req wire.RemoteExecRequest
		if f.Decode(&req) == nil {
			if l.rejectWorkspaceCommand(req.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeRemoteExecResponse, wire.RemoteExecResponse{
					ReqID: req.ReqID, OriginMachineID: req.OriginMachineID, TargetMachineID: req.TargetMachineID,
					Status: wire.RemoteStatusDenied, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go l.handleRemoteExec(req)
		}
	case wire.TypeRemoteAgentRequest:
		receivedAt := time.Now()
		// 跨机委派**执行方**：一次性 headless agent 委派（不带 skip-permissions）。含子进程 IO，走 goroutine。
		var req wire.RemoteAgentRequest
		if f.Decode(&req) == nil {
			if l.rejectWorkspaceCommand(req.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
					ReqID: req.ReqID, OriginMachineID: req.OriginMachineID, TargetMachineID: req.TargetMachineID,
					Status: wire.RemoteStatusDenied, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go l.handleRemoteAgent(req, receivedAt)
		}
	case wire.TypeRemoteAgentCancel:
		var req wire.RemoteAgentCancel
		if f.Decode(&req) == nil {
			l.cancelRemoteAgent(req.ReqID)
		}
	case wire.TypeRemoteFilePutRequest:
		// 跨机文件传输**执行方**：relay 授权放行后路由来的写文件请求。
		// 含出站 HTTP（拉 OSS 中转字节）+ FS IO，走 goroutine 不堵读循环（同 handleRemoteExec 范式）。
		var req wire.RemoteFilePutRequest
		if f.Decode(&req) == nil {
			if l.rejectWorkspaceCommand(req.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeRemoteFilePutResponse, wire.RemoteFilePutResponse{
					ReqID: req.ReqID, OriginMachineID: req.OriginMachineID, TargetMachineID: req.TargetMachineID,
					Status: wire.RemoteStatusDenied, Path: req.Path, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go l.handleRemoteFilePut(req)
		}
	case wire.TypeRemoteFileReadRequest:
		// 跨机文件传输**执行方**：沙箱读文件 + 出站 HTTP 上传中转位，走 goroutine。
		var req wire.RemoteFileReadRequest
		if f.Decode(&req) == nil {
			if l.rejectWorkspaceCommand(req.WorkspacePolicy, "") {
				if rf, err := wire.NewFrame(wire.TypeRemoteFileReadResponse, wire.RemoteFileReadResponse{
					ReqID: req.ReqID, OriginMachineID: req.OriginMachineID, TargetMachineID: req.TargetMachineID,
					Status: wire.RemoteStatusDenied, Error: workspaceJailRejectMessage,
				}); err == nil {
					l.emit(rf)
				}
				return
			}
			go l.handleRemoteFileRead(req)
		}
	case wire.TypeContainerSnapshotRequest:
		var req wire.ContainerSnapshotRequest
		if f.Decode(&req) == nil {
			go l.handleContainerSnapshot(req)
		}
	case wire.TypeContainerRunIORequest:
		var req wire.ContainerRunIORequest
		if f.Decode(&req) == nil {
			go l.handleContainerRunIO(req)
		}
	case wire.TypeContainerModelTicket:
		l.onModelTicket(f)
	case wire.TypeAgentKeyReady, wire.TypeAgentKeyFailed, wire.TypeAgentKeyConfirmed:
		l.runtimeKeys.HandleFrame(f)
	case wire.TypeReviewResponse:
		// 评审答复：发问的那次调用还在等就交给它；已不在等的是晚到的待决项答复
		// 按 relay 的意思送进发问会话并回执（review_delivery.go）。
		l.handleReviewResponse(f)
	case wire.TypeRemoteExecResponse, wire.TypeRemoteAgentResponse, wire.TypeRemoteListResponse,
		wire.TypeAttachRequestResult,
		wire.TypeRemoteFilePutResponse, wire.TypeRemoteFileReadResponse, wire.TypeRemoteFileXferSlotResponse,
		wire.TypeActionToolResponse, wire.TypeDebugTunnelRequestResult, wire.TypeSessionAppsResponse:
		// 这些回执由目标机或 relay 返回。
		// 根据 reqId 唤醒对应的等待调用。
		// 等待者包括 RemoteExec、RemoteAgent、RemoteList、RequestAttach、RequestReview、
		// RemotePutFile、RemoteReadFile 和 requestFileXferSlot。
		var meta struct {
			ReqID string `json:"reqId"`
		}
		if f.Decode(&meta) == nil && meta.ReqID != "" {
			l.remote.deliver(meta.ReqID, f)
		}
	default:
		// 核心不处理的帧交给登记了它的插件。没有插件登记的 unknown 帧（旧 daemon 收到新版才有的 type、
		// 或这个版本没装的插件的帧）静默忽略、不 panic、不断连——fleet 自更新「协议偏斜不变砖」的关键。
		if h := l.plugins.frame(f.Type); h != nil {
			h(l.ctx, f)
		}
	}
}

func (l *RelayLink) startSessionAsync(cmd wire.SessionStart, received ...time.Time) {
	receivedAt := time.Now()
	if len(received) > 0 {
		receivedAt = received[0]
	}
	settleDeliveryStart := l.prepareDeliveryStart(cmd)
	run := func() {
		defer settleDeliveryStart()
		l.noteJourney(journey.Event{Kind: "daemon_received", AttemptID: cmd.RequestID, Status: "accepted"})
		sid, err := l.sup.startAgentAt(cmd, receivedAt)
		if err != nil {
			l.noteJourney(journey.Event{Kind: "process_started", AttemptID: cmd.RequestID, Status: "failed", Reason: "spawn_failed"})
			if l.log != nil {
				l.log.Warn("起会话失败", zap.Error(err))
			}
		} else {
			l.noteJourney(journey.Event{Kind: "process_started", AttemptID: cmd.RequestID, SessionID: sid, Status: "completed"})
		}
	}
	if l.sessionStartSlots == nil { // minimal/unit links retain an unbounded single test dispatch.
		go run()
		return
	}
	select {
	case l.sessionStartSlots <- struct{}{}:
		go func() {
			defer func() { <-l.sessionStartSlots }()
			run()
		}()
	default:
		settleDeliveryStart()
		if l.sup != nil {
			l.sup.emitSessionErrorForRequest(cmd.RequestID, "", "session_start_busy", "并发启动请求过多，请稍后重试。", "")
		}
	}
}

func (l *RelayLink) startAckTerminalEventWithBox(box *eventOutbox, deliveryID string) {
	if box == nil || deliveryID == "" || !box.Has(deliveryID) {
		return
	}
	l.eventAckMu.Lock()
	if l.eventAckWorkers == nil {
		l.eventAckWorkers = make(map[string]struct{})
	}
	if _, running := l.eventAckWorkers[deliveryID]; running {
		l.eventAckMu.Unlock()
		return
	}
	l.eventAckWorkers[deliveryID] = struct{}{}
	l.eventAckMu.Unlock()
	go l.ackTerminalEvent(box, deliveryID)
}

func (l *RelayLink) ackTerminalEvent(box *eventOutbox, deliveryID string) {
	defer func() {
		l.eventAckMu.Lock()
		delete(l.eventAckWorkers, deliveryID)
		l.eventAckMu.Unlock()
	}()
	backoff := 50 * time.Millisecond
	var lastLog time.Time
	for {
		var typ wire.Type
		if box == nil || box.FatalError() != nil {
			if box != nil {
				l.invalidateFatalEventOutbox(box)
				box = nil
			}
			var reopenErr error
			box, reopenErr = l.ensureEventOutbox(false)
			if reopenErr != nil {
				if l.log != nil && (lastLog.IsZero() || time.Since(lastLog) >= 30*time.Second) {
					l.log.Warn("持久化 daemon 终态 ACK 后 outbox 重开失败，退避重试",
						zap.Error(reopenErr), zap.String("deliveryId", deliveryID))
					lastLog = time.Now()
				}
				goto waitRetry
			}
			// The replacement object loaded the same journal identity. Keep this worker attached
			// to it so a duplicate ACK suppressed by the delivery-id singleflight cannot strand
			// the reopened FIFO.
			l.signalEventOutbox()
		}
		typ, _ = box.EventType(deliveryID)
		if err := box.Ack(deliveryID); err == nil {
			if typ == wire.TypeDaemonRestartResult {
				l.restartOutboxDirty.Store(true)
			}
			// The ACK may have opened the next FIFO entry for this session; wake immediately
			// rather than waiting for heartbeat or unrelated traffic.
			l.signalEventOutbox()
			l.clearCausalBarrier(deliveryID)
			l.clearSessionStartTracking(deliveryID)
			return
		} else {
			if box.FatalError() != nil {
				// persistAtomic entered fail-stop after an uncertain post-rename commit. Never let
				// this object write again; the next iteration reopens and reconciles the on-disk file.
				l.invalidateFatalEventOutbox(box)
				box = nil
			}
			if l.log != nil && (lastLog.IsZero() || time.Since(lastLog) >= 30*time.Second) {
				l.log.Warn("持久化 daemon 终态 ACK 失败，连接内退避重试", zap.Error(err),
					zap.String("deliveryId", deliveryID))
				lastLog = time.Now()
			}
		}
	waitRetry:
		timer := time.NewTimer(backoff)
		ctx := l.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 2*time.Second {
			backoff *= 2
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
		}
	}
}

// emit 把一条上行事件写进当前连接的发送队列（断开时丢弃）。
// currentAgents 取当前能力探测快照（加锁）：与运行中 rescanAgents 的写并发安全。
func (l *RelayLink) currentAgents() []wire.AgentInfo {
	l.mu.Lock()
	agents := l.agents
	l.mu.Unlock()
	return l.withRuntimeKeyFacts(agents)
}

func (l *RelayLink) scanAgents(ctx context.Context) []wire.AgentInfo {
	probe := l.agentProbe
	if probe == nil {
		probe = ProbeAgents
	}
	// 探全部支持的 vendor，能力发现不受会话白名单限制。
	return probe(ctx, nil, func(ctx context.Context, vendor string, bins []string) wire.AgentInfo {
		return l.probeAgent(ctx, vendor, bins, probeOneAgent)
	})
}

// rescanAgents 运行中重探本机 agent 并把新能力集上报 relay。
// daemon 原本只在启动时 ProbeAgents 一次（NewRelayLink），之后永不更新——用户装完新 agent 状态不刷新。
// 本方法由 relay 下发 daemon.rescan-agents 触发：只重跑探测、更新缓存、补发 agents-updated，
// 不重启进程、不动会话。relay 收 agents-updated 后按 scope 重过滤 + 刷新机群视图。
func (l *RelayLink) rescanAgents(scanIDs ...string) {
	started := time.Now().UTC()
	scanID := ""
	if len(scanIDs) > 0 {
		scanID = scanIDs[0]
	}
	scanID = l.journeyScanStarted(scanID, "manual", started)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// 重探前先重刷进程 PATH（applyPATHFix 幂等——mergePATH 的 seen+os.Stat 去重可安全重复调）。
	// 进程 PATH 是启动时一次性冻结的快照：新装 CLI 的落点目录若在 daemon 启动那刻尚不存在（被 mergePATH 的
	// os.Stat 跳过，如全新 ~/.bun/bin、新 nvm node 版本目录、当时尚未建的 ~/.npm-global/bin），只重跑 ProbeAgents
	// 的 LookPath 仍用旧 PATH、探不到，须重启 daemon 才认出。这里在探测前重跑 applyPATHFix 让此刻已存在的目录
	// 纳入 PATH，根治「运行时新装 codex 须重启接入程序才识别」。
	applyPATHFix(ctx, l.log)
	l.runtimeKeys.resetLocal()
	agents := l.scanAgents(ctx)
	l.mu.Lock()
	// 起 PTY 问出来的那份清单要盖回去：常规重探只跑 `--help`，
	// 不盖的话用户刚刷出来的模型清单会被这一次重探悄悄抹掉，界面上又变回「这家给不出清单」。
	modelsVersionChanged := false
	for _, fresh := range agents {
		for _, old := range l.agents {
			if fresh.Name == old.Name && fresh.Version != old.Version {
				modelsVersionChanged = true
			}
		}
	}
	l.agents = l.overlayModels(agents)
	agents = l.agents
	l.mu.Unlock()
	l.journeyScanFinished(scanID, "manual", started, agents)
	for _, a := range agents {
		l.log.Info("远程重探 agent", zap.String("agent", a.Name), zap.Bool("installed", a.Installed),
			zap.String("path", a.Path), zap.String("version", a.Version))
	}
	f, err := wire.NewFrame(wire.TypeAgentsUpdated, l.reportedCustomAgents(agents))
	if err != nil {
		l.log.Warn("构 agents-updated 帧失败", zap.Error(err))
		return
	}
	l.emit(f)
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	if modelsVersionChanged {
		go l.RefreshModelsIfDue(parent, time.Now())
	}
}

func (l *RelayLink) noteTurnStarted(started wire.TurnStarted) {
	if started.SessionID == "" || started.Generation == "" {
		return
	}
	l.turnMu.Lock()
	if l.latestTurn == nil {
		l.latestTurn = make(map[string]string)
	}
	l.latestTurn[started.SessionID] = started.Generation
	l.turnMu.Unlock()
	l.acceptArbiterTurnStarted(started)
}

// peekTUITurnGeneration 在 vendor 原生完成信号出现的当下捕获代际。只 peek、不提前删除：若短
// 仲裁窗内 blocked 胜出而不发 done，原代际仍可供后续真实完成；成功 emit 时 attachTurnGeneration
// 会在值仍相等时清掉。后续新 Enter 即刻覆盖 latest，但不会改写已捕获到旧完成闭包里的值。
func (l *RelayLink) peekTUITurnGeneration(sessionID string) string {
	l.turnMu.Lock()
	generation := l.latestTurn[sessionID]
	l.turnMu.Unlock()
	return generation
}

func (l *RelayLink) attachTurnGeneration(f wire.Frame) wire.Frame {
	l.turnMu.Lock()
	defer l.turnMu.Unlock()
	bound := l.previewTurnGenerationLocked(f)
	l.commitTurnGenerationLocked(bound)
	return bound
}

// previewTurnGenerationLocked binds the generation without mutating the queues. Reliable emit
// keeps turnMu across preview→fsync→commit, so a disk failure cannot advance a generation and a
// concurrent turn.started cannot race into the event being persisted.
func (l *RelayLink) previewTurnGenerationLocked(f wire.Frame) wire.Frame {
	if f.Type != wire.TypeTurnDone {
		return f
	}
	var done wire.TurnDone
	if f.Decode(&done) != nil || done.SessionID == "" {
		return f
	}
	if done.Generation == "" {
		// Bind native completion to the latest relay-issued turn.
		done.Generation = l.latestTurn[done.SessionID]
	}
	if done.Generation == "" {
		return f // 旧 relay 未下发边界：保持 legacy 空 generation
	}
	raw, err := json.Marshal(done)
	if err != nil {
		return f
	}
	bound := f
	bound.Payload = raw
	return bound
}

func (l *RelayLink) commitTurnGenerationLocked(f wire.Frame) {
	switch f.Type {
	case wire.TypeTurnStarted:
		var started wire.TurnStarted
		if f.Decode(&started) == nil && started.SessionID != "" && strings.HasPrefix(started.Generation, "d:") {
			if l.latestTurn == nil {
				l.latestTurn = make(map[string]string)
			}
			l.latestTurn[started.SessionID] = started.Generation
		}
	case wire.TypeSessionDone:
		var done wire.SessionDone
		if f.Decode(&done) == nil {
			delete(l.latestTurn, done.SessionID)
		}
	case wire.TypeTurnDone:
		var done wire.TurnDone
		if f.Decode(&done) != nil || done.SessionID == "" || done.Generation == "" {
			return
		}
		// TUI captured generation: only clear latest if it still names the same turn, never a
		// newer Enter that arrived before persistence completed.
		if l.latestTurn[done.SessionID] == done.Generation {
			delete(l.latestTurn, done.SessionID)
		}

	}
}

func (l *RelayLink) currentEventOutbox() *eventOutbox {
	l.eventOutboxMu.RLock()
	box := l.eventOutbox
	l.eventOutboxMu.RUnlock()
	return box
}

func (l *RelayLink) ensureEventOutbox(force bool) (*eventOutbox, error) {
	if box := l.currentEventOutbox(); box != nil {
		return box, nil
	}
	l.eventOutboxReopenMu.Lock()
	defer l.eventOutboxReopenMu.Unlock()
	if box := l.currentEventOutbox(); box != nil {
		return box, nil
	}
	now := time.Now()
	if !force && now.Before(l.eventOutboxRetryAt) {
		return nil, fmt.Errorf("daemon event outbox reopen deferred until %s", l.eventOutboxRetryAt.Format(time.RFC3339Nano))
	}
	path := l.eventOutboxPath
	if path == "" {
		return nil, errors.New("daemon event outbox reopen path is empty")
	}
	box, err := l.openEventOutbox()
	if err != nil {
		if l.eventOutboxBackoff <= 0 {
			l.eventOutboxBackoff = 200 * time.Millisecond
		} else {
			l.eventOutboxBackoff *= 2
			if l.eventOutboxBackoff > 30*time.Second {
				l.eventOutboxBackoff = 30 * time.Second
			}
		}
		l.eventOutboxRetryAt = now.Add(l.eventOutboxBackoff)
		return nil, err
	}
	l.eventOutboxMu.Lock()
	l.eventOutbox = box
	l.eventOutboxDiag.Store(box)
	l.eventOutboxMu.Unlock()
	l.eventOutboxRetryAt = time.Time{}
	l.eventOutboxBackoff = 0
	if l.log != nil {
		l.log.Info("daemon 终态 outbox 已自愈重开", zap.String("path", path))
	}
	return box, nil
}

// openEventOutbox is called under eventOutboxReopenMu after construction. The constructor itself
// calls it before the link escapes, so the same startup reconciliation rule applies there too.
func (l *RelayLink) openEventOutbox() (*eventOutbox, error) {
	machineID := ""
	if l.cfg != nil {
		machineID = l.cfg.MachineID
	}
	box, err := newEventOutbox(l.eventOutboxPath, machineID)
	if err != nil {
		return nil, err
	}
	if l.eventOutboxNeedsStartupReconcile {
		var resumable []string
		if l.sup != nil {
			resumable = l.sup.ResumableSessionIDs()
		}
		orphaned, reconcileErr := box.ReconcileOrphanStarts(l.canRestoreReservedStart, resumable)
		if reconcileErr != nil {
			return nil, reconcileErr
		}
		l.eventOutboxNeedsStartupReconcile = false
		if len(orphaned) > 0 && l.log != nil {
			l.log.Warn("启动时收口未提交的 session.started，已追加可靠 session.done",
				zap.Strings("sessions", orphaned))
		}
	}
	return box, nil
}

// canRestoreReservedStart recognizes the durable local TUI record written after child registration
// and before StartCommitted. It intentionally covers that narrow crash window, preventing startup
// reconciliation from emitting a false session.done immediately before restoring the same session.
func (l *RelayLink) canRestoreReservedStart(sessionID string) bool {
	if l.cfg == nil || !l.cfg.TUIResume || sessionID == "" {
		return false
	}
	record, ok := newSessionStateStore().get(sessionID)
	if !ok || record.Ended || record.ResumeKey == "" || !ttySpecFor(record.Vendor).resumeRestoresContext {
		return false
	}
	if l.cfg.AgentSpecFor(record.Vendor).Bin == "" || validateWorkspace(record.Workspace) != nil {
		return false
	}
	return true
}

func (l *RelayLink) invalidateFatalEventOutbox(box *eventOutbox) {
	if box == nil || box.FatalError() == nil {
		return
	}
	l.eventOutboxMu.Lock()
	if l.eventOutbox == box {
		l.eventOutbox = nil
		l.eventOutboxDiag.Store(nil)
	}
	l.eventOutboxMu.Unlock()
	l.signalEventOutbox()
}

func (l *RelayLink) registerSessionStartBarrierLocked(deliveryID string) chan sessionStartBarrierOutcome {
	ready := make(chan sessionStartBarrierOutcome, 1)
	if outcome, alreadyReady := l.startReady[deliveryID]; alreadyReady {
		delete(l.startReady, deliveryID)
		ready <- outcome
		close(ready)
	} else {
		if l.startBarriers == nil {
			l.startBarriers = make(map[string]chan sessionStartBarrierOutcome)
		}
		l.startBarriers[deliveryID] = ready
	}
	return ready
}

func (l *RelayLink) publishSessionStartOutcomeLocked(deliveryID string, outcome sessionStartBarrierOutcome) (notified bool) {
	if ready := l.startBarriers[deliveryID]; ready != nil {
		delete(l.startBarriers, deliveryID)
		ready <- outcome
		close(ready)
		return true
	}
	if l.startReady == nil {
		l.startReady = make(map[string]sessionStartBarrierOutcome)
	}
	if _, exists := l.startReady[deliveryID]; exists {
		return false
	}
	l.startReady[deliveryID] = outcome
	l.startReadyOrder = append(l.startReadyOrder, deliveryID)
	if len(l.startReadyOrder) > 256 {
		oldest := l.startReadyOrder[0]
		l.startReadyOrder = l.startReadyOrder[1:]
		delete(l.startReady, oldest)
	}
	return false
}

// markSessionStartReady records the relay's applied/routable ACK but deliberately retains the
// journal entry until the child is registered. It returns true only when no current-process child
// may follow (startup orphan or canceled barrier), in which case ACK deletion may begin now.
func (l *RelayLink) markSessionStartReady(deliveryID string) (resolve bool) {
	if deliveryID == "" {
		return false
	}
	l.startBarrierMu.Lock()
	if l.startApplied == nil {
		l.startApplied = make(map[string]struct{})
	}
	l.startApplied[deliveryID] = struct{}{}
	_, active := l.startActive[deliveryID]
	_, canceled := l.startCanceled[deliveryID]
	l.publishSessionStartOutcomeLocked(deliveryID, sessionStartBarrierOutcome{accepted: true})
	l.startBarrierMu.Unlock()
	return !active || canceled
}

func (l *RelayLink) markSessionStartRejected(deliveryID, reason string) bool {
	if deliveryID == "" {
		return false
	}
	l.startBarrierMu.Lock()
	l.publishSessionStartOutcomeLocked(deliveryID, sessionStartBarrierOutcome{
		accepted: false, reason: strings.TrimSpace(reason),
	})
	_, deferred := l.startDeferred[deliveryID]
	l.startBarrierMu.Unlock()
	return deferred
}

func (l *RelayLink) markSessionStartCanceled(deliveryID string) (alreadyApplied bool) {
	l.startBarrierMu.Lock()
	if l.startCanceled == nil {
		l.startCanceled = make(map[string]struct{})
	}
	l.startCanceled[deliveryID] = struct{}{}
	_, alreadyApplied = l.startApplied[deliveryID]
	l.startBarrierMu.Unlock()
	return alreadyApplied
}

func (l *RelayLink) clearSessionStartTracking(deliveryID string) {
	l.startBarrierMu.Lock()
	sessionID := l.startActive[deliveryID]
	delete(l.startActive, deliveryID)
	delete(l.startDeferred, deliveryID)
	delete(l.startApplied, deliveryID)
	delete(l.startCanceled, deliveryID)
	delete(l.startReady, deliveryID)
	delete(l.startBarriers, deliveryID)
	if sessionID != "" && l.startBySession[sessionID] == deliveryID {
		delete(l.startBySession, sessionID)
	}
	l.startBarrierMu.Unlock()
}

func (l *RelayLink) commitSessionStarted(sessionID string) {
	l.startBarrierMu.Lock()
	deliveryID := l.startBySession[sessionID]
	l.startBarrierMu.Unlock()
	if deliveryID == "" {
		return
	}
	backoff := 25 * time.Millisecond
	for {
		if l.ctx != nil && l.ctx.Err() != nil {
			return
		}
		box := l.currentEventOutbox()
		if box == nil {
			var err error
			box, err = l.ensureEventOutbox(false)
			if err != nil {
				l.logEventOutboxError("启动日志重开失败，持续退避重试", err, wire.TypeSessionStarted)
			}
		}
		if box != nil {
			if err := box.MarkStartCommitted(deliveryID); err == nil {
				break
			} else {
				l.invalidateFatalEventOutbox(box)
				l.logEventOutboxError("持久化本地子进程启动提交失败，退避重试", err, wire.TypeSessionStarted)
			}
		}
		if err := l.waitStartOutboxRetry(backoff); err != nil {
			return
		}
		if backoff < 500*time.Millisecond {
			backoff *= 2
		}
	}
	l.deleteHeldSessionStart(sessionID, deliveryID)
}

func (l *RelayLink) cancelSessionStarted(sessionID string) {
	l.startBarrierMu.Lock()
	deliveryID := l.startBySession[sessionID]
	l.startBarrierMu.Unlock()
	if deliveryID != "" {
		l.deleteHeldSessionStart(sessionID, deliveryID)
	}
}

// deleteHeldSessionStart keeps retrying durable deletion until it succeeds or daemon ctx ends.
// Callers first either persist StartCommitted or append a compensating session.done.
func (l *RelayLink) deleteHeldSessionStart(sessionID, deliveryID string) {
	backoff := 10 * time.Millisecond
	for {
		if l.ctx != nil && l.ctx.Err() != nil {
			return
		}
		box := l.currentEventOutbox()
		if box == nil {
			var err error
			box, err = l.ensureEventOutbox(false)
			if err != nil {
				l.logEventOutboxError("启动日志重开失败，持续退避重试", err, wire.TypeSessionStarted)
			}
		}
		if box != nil && !box.Has(deliveryID) {
			l.clearCausalBarrier(deliveryID)
			l.clearSessionStartTracking(deliveryID)
			l.signalEventOutbox()
			return
		}
		if box != nil {
			l.startAckTerminalEventWithBox(box, deliveryID)
		}
		if err := l.waitStartOutboxRetry(backoff); err != nil {
			return
		}
		if backoff < 500*time.Millisecond {
			backoff *= 2
			if backoff > 500*time.Millisecond {
				backoff = 500 * time.Millisecond
			}
		}
	}
}

func (l *RelayLink) removeSessionStartBarrier(deliveryID string, ready <-chan sessionStartBarrierOutcome) {
	l.startBarrierMu.Lock()
	if current := l.startBarriers[deliveryID]; current != nil && current == ready {
		delete(l.startBarriers, deliveryID)
	}
	l.startBarrierMu.Unlock()
}

func (l *RelayLink) compensateUnstartedSession(box *eventOutbox, started wire.Frame, cause error) error {
	sessionID, err := criticalDaemonEventSessionID(started)
	if err != nil {
		return err
	}
	var startedFact wire.SessionStarted
	_ = started.Decode(&startedFact)
	frame, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{
		SessionID: sessionID, RunID: startedFact.RunID, Code: "start_barrier_cancelled", Message: cause.Error(),
	})
	if err != nil {
		return err
	}
	// Once started is durable, returning without a durable terminal successor would let a restart
	// replay a ghost Running session. Retry independently of the canceled request context, but obey
	// daemon shutdown. Until storage recovers the held start remains durable; startup
	// reconciliation must append its terminal successor before any replay.
	backoff := 50 * time.Millisecond
	var lastErr error
	for {
		if l.ctx != nil && l.ctx.Err() != nil {
			return l.ctx.Err()
		}
		if box == nil || box.FatalError() != nil {
			if box != nil {
				l.invalidateFatalEventOutbox(box)
				box = nil
			}
			box, lastErr = l.ensureEventOutbox(false)
		}
		if box != nil {
			if _, lastErr = box.Enqueue(frame); lastErr == nil {
				l.signalEventOutbox()
				return nil
			}
			if box.FatalError() != nil {
				l.invalidateFatalEventOutbox(box)
				box = nil
			}
		}
		l.logEventOutboxError("取消会话启动后持久化补偿 session.done 失败，退避重试", lastErr, wire.TypeSessionDone)
		if err := l.waitStartOutboxRetry(backoff); err != nil {
			return err
		}
		if backoff < 2*time.Second {
			backoff *= 2
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
		}
	}
}

type startBarrierFailed struct {
	deliveryID string
	cause      error
}

func (e startBarrierFailed) Error() string { return e.cause.Error() }
func (e startBarrierFailed) Unwrap() error { return e.cause }

func (l *RelayLink) completeUnstartedSession(run *resumeRun, done wire.SessionDone) bool {
	frame, err := wire.NewFrame(wire.TypeSessionDone, done)
	if err != nil {
		return false
	}
	backoff := 50 * time.Millisecond
	for !l.emitCritical(frame) {
		if l.waitStartOutboxRetry(backoff) != nil {
			return false
		}
		backoff = min(backoff*2, 2*time.Second)
	}
	l.markSessionStartCanceled(run.startDeliveryID)
	l.deleteHeldSessionStart(run.sessionID, run.startDeliveryID)
	return true
}

func (l *RelayLink) reserveAndAwaitSessionStartedWithTimeout(ctx context.Context, frame wire.Frame, timeout time.Duration) error {
	if frame.Type != wire.TypeSessionStarted {
		return errors.New("session start barrier requires session.started")
	}
	box, err := l.ensureEventOutbox(true)
	if err != nil {
		return fmt.Errorf("open durable event outbox: %w", err)
	}
	sessionID, err := criticalDaemonEventSessionID(frame)
	if err != nil {
		return err
	}
	// The durable reservation is held until its ownership and ordering are published.
	committed, err := box.enqueueBatch(true, frame)
	if err != nil {
		l.invalidateFatalEventOutbox(box)
		return fmt.Errorf("persist session.started: %w", err)
	}
	stored := committed[0]
	l.startBarrierMu.Lock()
	l.eventCausalMu.Lock()
	if l.startActive == nil {
		l.startActive = make(map[string]string)
	}
	if l.startBySession == nil {
		l.startBySession = make(map[string]string)
	}
	run, _ := ctx.Value(resumeBarrierContextKey{}).(*resumeRun)
	if run != nil {
		run.startDeliveryID = stored.DeliveryID
		if l.startDeferred == nil {
			l.startDeferred = make(map[string]struct{})
		}
		l.startDeferred[stored.DeliveryID] = struct{}{}
	}
	l.startActive[stored.DeliveryID] = sessionID
	l.startBySession[sessionID] = stored.DeliveryID
	l.rememberCausalBarrierLocked(stored.DeliveryID)
	ready := l.registerSessionStartBarrierLocked(stored.DeliveryID)
	if l.startHolds == nil {
		l.startHolds = make(map[string]string)
	}
	l.startHolds[sessionID] = stored.DeliveryID
	delete(l.startRejected, sessionID)
	l.publishCausalSnapshotLocked()
	box.publish(committed)
	l.eventCausalMu.Unlock()
	l.startBarrierMu.Unlock()
	rejected := false
	defer func() { l.releaseStartHold(sessionID, stored.DeliveryID, rejected) }()
	l.signalEventOutbox()
	var timeoutC <-chan time.Time
	var timer *time.Timer
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		timeoutC = timer.C
		defer timer.Stop()
	}
	select {
	case outcome := <-ready:
		if !outcome.accepted {
			// Relay durably rejected this reservation. Its NACK ACKs/deletes the local
			// started row; there is no accepted lifecycle to compensate with session.done.
			rejected = true
			return sessionStartRejectedError{reason: outcome.reason}
		}
		if ctx.Err() == nil {
			return nil
		}
		err = ctx.Err()
	case <-ctx.Done():
		err = ctx.Err()
		l.removeSessionStartBarrier(stored.DeliveryID, ready)
	case <-timeoutC:
		err = fmt.Errorf("relay did not apply session.started within %s", timeout)
		l.removeSessionStartBarrier(stored.DeliveryID, ready)
	}
	if run != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		return startBarrierFailed{deliveryID: stored.DeliveryID, cause: err}
	}
	if compensateErr := l.compensateUnstartedSession(box, stored, err); compensateErr != nil {
		return fmt.Errorf("session.started reserved but barrier failed (%v), compensation failed: %w", err, compensateErr)
	}
	if l.markSessionStartCanceled(stored.DeliveryID) {
		l.startAckTerminalEventWithBox(l.currentEventOutbox(), stored.DeliveryID)
	}
	return fmt.Errorf("session.started barrier failed after durable reservation: %w", err)
}

func (l *RelayLink) signalEventOutbox() {
	if l.eventWake == nil {
		return
	}
	select {
	case l.eventWake <- struct{}{}:
	default:
	}
}

func (l *RelayLink) rememberCausalBarrierLocked(deliveryID string) {
	if deliveryID == "" || l.eventCausalState == nil {
		return
	}
	state := l.eventCausalState
	if l.eventCausalBarriers == nil {
		l.eventCausalBarriers = make(map[string]causalEventBarrier)
	}
	l.eventCausalBarriers[deliveryID] = causalEventBarrier{
		epoch: state.epoch, jsonTarget: state.jsonAccepted, binaryTarget: state.binaryAccepted,
	}
}

func (l *RelayLink) publishCausalSnapshotLocked() {
	l.causalSnap.Store(&causalState{send: l.eventCausalState, barriers: maps.Clone(l.eventCausalBarriers), startHolds: maps.Clone(l.startHolds), startRejected: maps.Clone(l.startRejected)})
}

// releaseStartHold lets the session's held ordinary frames go once its session.started barrier
// returned: ACK, timeout or cancellation. On a relay rejection the held frames are dropped: the
// session never started, so they must not reach the relay as if it had.
func (l *RelayLink) releaseStartHold(sessionID, deliveryID string, rejected bool) {
	l.eventCausalMu.Lock()
	if l.startHolds[sessionID] == deliveryID {
		delete(l.startHolds, sessionID)
		if rejected {
			if l.startRejected == nil {
				l.startRejected = make(map[string]string)
			}
			l.startRejected[sessionID] = deliveryID
		}
		l.publishCausalSnapshotLocked()
	}
	l.eventCausalMu.Unlock()
	l.signalEventOutbox()
}

// forgetStartRejected clears a rejection once the write pump has dropped the frames it held.
func (l *RelayLink) forgetStartRejected(sessionID, deliveryID string) {
	l.eventCausalMu.Lock()
	if l.startRejected[sessionID] == deliveryID {
		delete(l.startRejected, sessionID)
		l.publishCausalSnapshotLocked()
	}
	l.eventCausalMu.Unlock()
}

// startHeld reports whether an ordinary JSON frame belongs to a session whose start is unconfirmed.
func (l *RelayLink) startHeld(frame wire.Frame) (string, bool) {
	snapshot := l.causalSnap.Load()
	if snapshot == nil || len(snapshot.startHolds) == 0 {
		return "", false
	}
	sessionID := frameSessionID(frame.Payload)
	_, held := snapshot.startHolds[sessionID]
	return sessionID, sessionID != "" && held
}

func (l *RelayLink) nextCausalPredecessor(deliveryID string, epoch uint64) causalLane {
	snapshot := l.causalSnap.Load()
	if snapshot == nil || snapshot.send == nil || snapshot.send.epoch != epoch {
		return causalLaneNone
	}
	barrier, ok := snapshot.barriers[deliveryID]
	if !ok || barrier.epoch != epoch {
		return causalLaneNone
	}
	if snapshot.send.jsonWritten.Load() < barrier.jsonTarget {
		return causalLaneJSON
	}
	if snapshot.send.binaryWritten.Load() < barrier.binaryTarget {
		return causalLaneBinary
	}
	return causalLaneNone
}

func (l *RelayLink) noteCausalWritten(epoch uint64, lane causalLane) {
	if snapshot := l.causalSnap.Load(); snapshot != nil && snapshot.send != nil && snapshot.send.epoch == epoch {
		switch lane {
		case causalLaneJSON:
			snapshot.send.jsonWritten.Add(1)
		case causalLaneBinary:
			snapshot.send.binaryWritten.Add(1)
		}
	}
}

func (l *RelayLink) clearCausalBarrier(deliveryID string) {
	l.eventCausalMu.Lock()
	if _, present := l.eventCausalBarriers[deliveryID]; present {
		delete(l.eventCausalBarriers, deliveryID)
		l.publishCausalSnapshotLocked()
	}
	l.eventCausalMu.Unlock()
}

// enqueueOrdinaryJSON makes queue acceptance and its causal watermark one atomic observation.
// status is 0=disconnected, 1=accepted, 2=queue full.
//
// 密钥交付的出口守卫 ⑤ 挂在这里：emit / emitSecretFrame / 将来新增的任何 emitX 最终都汇到这三处
// 最底层入队点之一（另两处是 enqueueOrdinaryBinary 与 eventOutbox.Enqueue），所以绕不过去。
func (l *RelayLink) enqueueOrdinaryJSON(frame wire.Frame) int {
	return l.enqueueOrdinaryJSONForGeneration(frame, 0, secretExitOrdinaryJSON).status
}

func (l *RelayLink) queueClock() time.Time {
	if l.queueNow != nil {
		return l.queueNow()
	}
	return time.Now()
}

func (l *RelayLink) logSlowLinkItem(item linkItem, depth int, last map[wire.Type]time.Time) {
	now := l.queueClock()
	delay := now.Sub(item.enqueuedAt)
	if l.log == nil || item.enqueuedAt.IsZero() || delay <= 2*time.Second || now.Sub(last[item.Type]) < time.Minute {
		return
	}
	last[item.Type] = now
	l.log.Warn("上行帧排队偏慢", zap.String("type", string(item.Type)), zap.Int("bytes", len(item.Payload)),
		zap.Int64("queueMs", delay.Milliseconds()), zap.Int("depth", depth), zap.Int64("convAhead", item.convAhead))
}

func (l *RelayLink) emitTimed(f wire.Frame, exit string) emitTiming {
	timing := l.enqueueOrdinaryJSONForGeneration(f, 0, exit)
	if timing.status == 2 {
		l.noteDroppedWaitFrame(f)
		if l.log != nil {
			l.log.Warn("上行队列满，丢弃事件", zap.String("type", string(f.Type)))
		}
	}
	return timing
}

func (l *RelayLink) enqueueOrdinaryJSONForGeneration(frame wire.Frame, gen uint64, exit string) (timing emitTiming) {
	start := time.Now()
	frame = secretEgressFrame(frame, exit)
	queueStart := time.Now()
	timing.guard, timing.bytes = queueStart.Sub(start), len(frame.Payload)
	defer func() { timing.queue = time.Since(queueStart) }()
	l.mu.Lock()
	defer l.mu.Unlock()
	if gen != 0 && (l.connectionGen != gen || l.tunDone == nil) {
		return timing
	}
	ch := l.send
	if ch == nil {
		return timing
	}
	l.eventCausalMu.Lock()
	defer l.eventCausalMu.Unlock()
	if l.queuedConv == nil {
		l.queuedConv = new(atomic.Int64)
	}
	item := linkItem{Frame: frame, enqueuedAt: l.queueClock(), convAhead: l.queuedConv.Load()}
	if frame.Type == wire.TypeConvSnapshot || frame.Type == wire.TypeConvEvent || frame.Type == wire.TypeConvTurn {
		item.queuedConv = l.queuedConv
		item.queuedConv.Add(1)
	}
	select {
	case ch <- item:
		if state := l.eventCausalState; state != nil && state.jsonCh == ch {
			state.jsonAccepted++
		}
		timing.status = 1
	default:
		if item.queuedConv != nil {
			item.queuedConv.Add(-1)
		}
		timing.status = 2
	}
	return timing
}

func (l *RelayLink) enqueueOrdinaryBinary(payload []byte) int {
	payload = secretEgressBinary(payload)
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := l.sendBin
	if ch == nil {
		return 0
	}
	l.eventCausalMu.Lock()
	defer l.eventCausalMu.Unlock()
	select {
	case ch <- payload:
		if state := l.eventCausalState; state != nil && state.binaryCh == ch {
			state.binaryAccepted++
		}
		return 1
	default:
		return 2
	}
}

func (l *RelayLink) logEventOutboxError(message string, err error, typ wire.Type) {
	if l.log == nil {
		return
	}
	now := time.Now().UnixNano()
	last := l.eventErrorLogNs.Load()
	if last != 0 && time.Duration(now-last) < 30*time.Second {
		return
	}
	if !l.eventErrorLogNs.CompareAndSwap(last, now) {
		return
	}
	fields := []zap.Field{zap.String("type", string(typ))}
	if err != nil {
		fields = append(fields, zap.Error(err))
	}
	l.log.Error(message, fields...)
}

// emitCritical durably records turn.done/session.done before consuming their generation or
// source-side completion state. The writer reads this journal through its own priority lane; it is
// therefore independent of the ordinary bounded send queue and safe while disconnected.
func (l *RelayLink) emitCritical(f wire.Frame) bool {
	if f.Type == wire.TypeSessionUsage && l.dmUsage != nil {
		return l.recordDMUsage(f)
	}
	return l.emitDMCritical(f)
}

// emitBestEffort 只在终态持久化超过上限时用：走普通上行队列，不落盘、不等 ACK。
// 连接不在时这一帧就没了，relay 由下一次 hello 的在跑列表对账结束它。
func (l *RelayLink) emitBestEffort(f wire.Frame) {
	if status := l.enqueueOrdinaryJSON(f); status == 2 && l.log != nil {
		l.log.Warn("上行队列满，丢弃尽力发送的终态", zap.String("type", string(f.Type)))
	}
}

func (l *RelayLink) emitDMCritical(f wire.Frame) bool {
	// Old relays ignore unknown ordinary frames but reject unknown reliable ones. Never
	// journal plugin frames until the relay explicitly promises to acknowledge them.
	if (f.Type == wire.TypeSessionEffortState || f.Type == wire.TypeSessionMCPState) && !l.pluginStateAck.Load() {
		if status := l.enqueueOrdinaryJSON(f); status == 2 && l.log != nil {
			l.log.Warn("上行队列满，丢弃未协商确认的插件状态", zap.String("type", string(f.Type)))
		}
		return true // best effort also completes when disconnected; never wait for an old relay's ACK
	}
	if !isCriticalDaemonEvent(f.Type) {
		return false
	}
	box := l.currentEventOutbox()
	if box == nil && l.eventOutboxRequired {
		var reopenErr error
		box, reopenErr = l.ensureEventOutbox(false)
		if reopenErr != nil {
			l.logEventOutboxError("可靠终态未持久化：outbox 不可用且自愈重开失败", reopenErr, f.Type)
			return false
		}
	}
	if box == nil {
		if l.eventOutboxRequired {
			l.logEventOutboxError("可靠终态未持久化：outbox 不可用", nil, f.Type)
			return false
		}
		// Minimal/unit links created without NewRelayLink retain the historical in-memory path.
		f = l.attachTurnGeneration(f)
		switch l.enqueueOrdinaryJSON(f) {
		case 1:
			return true
		case 2:
			if l.log != nil {
				l.log.Warn("上行队列满，丢弃 legacy 终态事件", zap.String("type", string(f.Type)))
			}
		}
		return false
	}

	l.turnMu.Lock()
	bound := l.previewTurnGenerationLocked(f)
	stored, err := l.enqueueDMTerminal(box, bound)
	if err == nil {
		l.eventCausalMu.Lock()
		for _, entry := range stored {
			l.rememberCausalBarrierLocked(entry.DeliveryID)
		}
		l.commitTurnGenerationLocked(bound)
		l.publishCausalSnapshotLocked()
		box.publish(stored)
		l.eventCausalMu.Unlock()
	}
	l.turnMu.Unlock()
	if err != nil {
		l.invalidateFatalEventOutbox(box)
		l.logEventOutboxError("持久化 daemon 终态事件失败，来源状态不推进", err, f.Type)
		return false
	}
	l.signalEventOutbox()
	return true
}

func (l *RelayLink) emit(f wire.Frame) {
	if f.Type == wire.TypeAgentsUpdated && l.runtimeKeys != nil {
		// Rescan, model refresh, installation and key transitions all use this
		// sender. Capture facts at enqueue time so a delayed callback cannot send
		// an older acquisition snapshot after a newer one.
		l.runtimeFactsMu.Lock()
		defer l.runtimeFactsMu.Unlock()
		var update wire.AgentsUpdated
		if f.Decode(&update) != nil {
			return
		}
		update.Agents = l.withRuntimeKeyFacts(update.Agents)
		payload, err := json.Marshal(update)
		if err != nil {
			return
		}
		f.Payload = payload
	}
	if isCriticalDaemonEvent(f.Type) {
		if !l.eventOutboxRequired {
			_ = l.emitCritical(f)
			return
		}
		// Deprecated headless adapters expose a void Emit callback, so they cannot retry a
		// failed fsync themselves. Keep their Run loop at the source event until persistence
		// succeeds (or daemon shutdown cancels); never silently consume a terminal callback.
		for !l.emitCritical(f) {
			retry := time.NewTimer(200 * time.Millisecond)
			if l.ctx == nil {
				<-retry.C
				continue
			}
			select {
			case <-l.ctx.Done():
				retry.Stop()
				return
			case <-retry.C:
			}
		}
		return
	}
	if status := l.enqueueOrdinaryJSON(f); status == 2 {
		l.noteDroppedWaitFrame(f)
		l.log.Warn("上行队列满，丢弃事件", zap.String("type", string(f.Type)))
	}
}

// emitBinary 把一条已编码好的二进制 PTY 帧写进当前连接的二进制发送队列（断开时丢弃）。
// 队列满即丢本帧——daemon 侧 16ms 合批已降帧率，relay 侧另有背压，本地满概率极低。
// 丢帧的真实代价（纠正旧注释「后续帧覆盖终态正确」的错误假设）：差分渲染 TUI 丢中间帧
// 后，web 网格与本地 VT 权威模型永久分叉（真实 cell 残影）。丢帧仍是正确降级（阻塞会卡 PTY 泵），且每次
// 丢帧都以 seq 缺口暴露给 web（seq 已 +1、缺号即丢），web 检出缺口自动重拉快照 rebase 自愈。
func (l *RelayLink) emitBinary(b []byte) {
	l.mu.Lock()
	connected := l.sendBin != nil
	l.mu.Unlock()
	if !connected {
		return
	}
	// 记本连接首个二进制帧时刻（atomic CAS 只记首帧、后续帧 Load 即返回不进 CAS）。
	// 供 noteBinaryKill 判「二进制流动后多久被杀」——这才是中间盒杀帧的真正窗口，与连接 uptime 解耦。
	if l.firstBinaryNs.Load() == 0 {
		l.firstBinaryNs.CompareAndSwap(0, time.Now().UnixNano())
	}
	if status := l.enqueueOrdinaryBinary(b); status == 2 {
		l.log.Debug("二进制 PTY 上行队列满，丢弃本帧（保最新，终态由后续帧覆盖）")
	}
}

// caps 返回本 daemon 声明的连接级能力：开关开时含 term.binary。
// 返回 nil（默认 off）时 hello.Caps 走 omitempty——relay 视本机不支持二进制、发 base64 over JSON（零回归）。
//
// 运行时二进制回落置位后**不再声明 term.binary**——与 emitOutput 走 base64
// 保持一致（避免「声明二进制却发文本」的协议偏斜），让 relay 对本机维持 base64 over JSON、不期待二进制帧。
// l.sup==nil（单测最小 RelayLink）时视为未回落、按 cfg.TermBinary 声明（向后兼容现有 caps 测试）。
func (l *RelayLink) caps() []string {
	// 远程重启：始终声明——重启只依赖服务管理器拉起（systemd/launchd/launcher），
	// 与自更新下载源无关；relay 据此对旧 daemon 诚实 409、不下发。
	caps := []string{
		wire.CapEnrollCodeFile, wire.CapUnappliedDetailsV1, wire.CapAgentACPV1, wire.CapACPModelV1,
		wire.CapDaemonRestartPlan, wire.CapUpgradeStateInHeartbeat, wire.CapAgentQuota, wire.CapAgentAccount, wire.CapAgentSayHi,
		wire.CapFileReadExtract, wire.CapCachePutTagging, wire.CapSmallAttachmentV1, wire.CapWorkspaceJailV1, wire.CapShellProfilesV1, wire.CapShellDefaultOn, wire.CapWorkspaceCloneV1,
		wire.CapActionWorkdirV1, wire.CapMemberEventsV1, wire.CapTTYEffortV1, wire.CapRemoteShellV2, wire.CapTermSubmitV1, wire.CapTermDeliverV2, wire.CapInitialDelivery, wire.CapTermDeliverGuardV1, wire.CapTermDeliverJoinV1, wire.CapTermDeliverNativeQueueV1, wire.CapTermQueueWithdrawV1, wire.CapTermDeliverCommandV1, wire.CapTermDeliverShellV1, wire.CapCodexAppServerV1, wire.CapClaudeForceEscV1,
		wire.CapTermInputReceiptV1, wire.CapTermInputPasteV1, wire.CapConvPageV1, wire.CapTermMenuResultV1, wire.CapOpencodeEffortV1, wire.CapConvAnswerV1, wire.CapConvAnswerForwardV1, wire.CapSessionReadyV1,
		wire.CapSessionShellsV1, wire.CapConvDeltaV1, wire.CapConvRecordV1, wire.CapSessionResumeCheckV1, wire.CapConvSubtaskV1, wire.CapConvSubtaskProcessV1, wire.CapConvTurnReplayV1, wire.CapMCPServicesV1, wire.CapConversationToolsV1, wire.CapBotRunV1,
		// 密钥交付：本版会话启动帧里的 SecretEligible 是 daemon 按核对记录逐会话判出来的，
		// relay 可以信它代替厂商白名单 + TUI。旧 daemon 不声明，relay 沿用旧规则。
		wire.CapSecretEligible,
		wire.CapSessionResumeModeV1, wire.CapSessionRunCancelV1,
	}
	if l.cfg.Archive {
		caps = append(caps, wire.CapConvStoreV1)
	}
	if l.customAgents.path != "" && l.cfg.AllowShell {
		caps = append(caps, wire.CapCustomAgentsV1)
	}
	if l.cfg.ContainerMode {
		caps = append(caps, wire.CapContainerMode)
		caps = append(caps, l.plugins.helloCaps(daemonext.HelloCapsContainer,
			l.daemonFacts())...)
	}
	if l.jobs.Supported() {
		caps = append(caps, wire.CapReleaseJobV1)
	}
	// 自管安装：安装表可用才声明，relay 据此决定能不能给这台机器下发「请求安装」。
	// v2 表示这台 daemon 能装表里的每一家、并认带 version 的安装帧；旧 daemon 只认 DSH。
	if _, err := agents.Catalog(); err == nil && dshManaged() != nil {
		caps = append(caps, wire.CapAgentSelfInstallV1, wire.CapAgentRuntimeV1, wire.CapAgentInstallV2)
	}
	// DSH 的 ACP 承载：对象、送达账本、审批与投影都在本版就位，声明后 relay 才可以按 acp 给这台机器起 DeepSeek 会话。
	caps = append(caps, wire.CapAgentDSHACP, wire.CapAgentACPV1)
	// 升级排空：四个接缝都装好了才声明；relay 据此对这台机器改走「空闲会话先排空」的升级路径。
	if l.phaseDrainer != nil {
		caps = append(caps, wire.CapSessionUpgradeDrain)
	}
	// 升级关停：能一次关停全部会话、不要求先空闲。relay 据此走关机名单路径。
	if l.phaseDrainer != nil {
		caps = append(caps, wire.CapSessionUpgradeShutdown)
	}
	// 模型与中途换模型能力按已核实的 PTY 承载声明。
	// 中途换模型替用户走原生 /model 选择器。
	caps = append(caps, wire.CapTTYModelV1, wire.CapSessionSwitchModel, wire.CapACPSessionSwitch)
	// OpenCode 2.x 可通过插件桥切换模型。
	caps = append(caps, wire.CapOpenCodeSwitchModel)
	box := l.currentEventOutbox()
	if box == nil && l.eventOutboxRequired {
		box, _ = l.ensureEventOutbox(false)
	}
	if box != nil || !l.eventOutboxRequired {
		// Real links declare this only when their durable journal opened successfully. Minimal
		// test links (eventOutboxRequired=false) keep the protocol-cap tests zero-config.
		caps = append(caps, wire.CapDaemonEventAck)
		if box != nil {
			caps = append(caps, wire.CapDaemonRestartReceipts)
		}
	}
	// 更新通道须同时有可信公钥与可用下载源，relay 才能向本机下发自动更新。
	if base, _ := configuredDaemonReleaseBase(daemonUpdateChannel()); base != "" {
		caps = append(caps, wire.CapAutoUpdate)
	}
	if l.cfg.TermBinary && (l.sup == nil || !l.sup.binaryFallbackActive()) {
		caps = append(caps, wire.CapTermBinary)
	}
	// 调试隧道：声明了 relay 才会给这台机器开隧道；旧 daemon 不声明 → relay 结构化拒绝，
	// 界面说「这台机器的云鸢版本还不支持」，而不是发一个会被静默忽略的帧假装开了。
	caps = append(caps, wire.CapDebugTunnel, wire.CapMCPEgress)
	caps = append(caps, wire.CapDebugPorts)
	caps = append(caps, wire.CapTermCompose)
	// 会话内工具里有 end_action：行动页「请主对话写收尾记录」靠它。
	caps = append(caps, wire.CapEndActionTool)
	if l.runtimeKeys.Available() {
		caps = append(caps, wire.CapAgentKeyInjectV2)
		if l.plugins != nil && len(l.plugins.plugins) == 0 {
			caps = append(caps, wire.CapAgentKeySealed)
		}
	}
	caps = append(caps, l.plugins.helloCaps(daemonext.HelloCapsTail,
		l.daemonFacts())...)
	return caps
}

func (l *RelayLink) handleSessionKill(cmd wire.SessionKill) {
	var err error
	if cmd.PreflightMode != "" {
		ctx, cancel := context.WithTimeout(l.ctx, permissionSwitchPreflightBudget)
		err = l.sup.PreflightPermissionSwitch(ctx, cmd)
		cancel()
	}
	if err == nil {
		if cmd.RunID != "" {
			l.sup.KillRun(cmd)
		} else {
			err = l.sup.Kill(cmd)
		}
	}
	result := wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillAccepted}
	if err != nil {
		result.Status, result.Code, result.Message = wire.SessionKillFailed, "kill_failed", err.Error()
		switch {
		case errors.Is(err, errKillSessionNotFound):
			result.Code = wire.SessionKillCodeNotFound
		case errors.Is(err, errKillPermissionMode), errors.Is(err, errKillResumeUnavailable):
			result.Code = err.Error()
			l.sup.emitSessionErrorForRequest(cmd.RequestID, cmd.SessionID, result.Code, "", "")
		}
	}
	if frame, err := wire.NewFrame(wire.TypeSessionKillResult, result); err == nil {
		l.emit(frame)
	}
}

// dispatchBinary 处理 relay 下行的一条二进制 PTY input 帧：解头取 sessionId + 字节，
// 写进对应会话的 PTY stdin。owner 守门 / 路由已在 relay 侧做（与 JSON term.input 同一守门）。坏帧丢弃、不断连。
func (l *RelayLink) dispatchBinary(data []byte) {
	// 二进制子流分两路：隧道帧交给隧道客户端，其余是 PTY input。
	// 分流按类型字节做，两条子流的帧型不重叠（wire 层有回归钉住）。
	if wire.IsTunnelFrame(data) {
		if tc := l.tunnelClient(); tc != nil {
			tc.OnFrame(data)
		}
		return
	}
	sessionID, payload, err := wire.DecodeTermInputBinary(data)
	if err != nil || sessionID == "" {
		l.log.Debug("丢弃非法二进制 input 帧")
		return
	}
	if len(payload) > 0 {
		l.sup.preemptQuestionDrive(sessionID)
	}
	if !l.sup.promptOrder.submit(sessionID, false, func() { l.sup.WriteTermInput(wire.TermInput{SessionID: sessionID}, payload) }) {
		l.sup.emitLimitedInputResult(sessionID, "input_queue_full")
	}
}

// fetchBlob 经出站 HTTPS 从 relay 获取按引用传输的暂存附件。
// 携 per-machine token（Bearer）让 relay 据此解本机 owner、校「取回方 == 上传者 owner」
// （堵 ref 泄露即任意人下他人截图）。
func (l *RelayLink) fetchBlob(ref string) (mime, b64 string, err error) {
	req, err := http.NewRequest(http.MethodGet, l.httpBase+wire.DaemonBlobPathPrefix+url.PathEscape(ref), nil)
	if err != nil {
		return "", "", err
	}
	if l.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	}
	resp, err := l.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	// 必须查状态码（[修 fetchBlob 静默写错误体]）：不查则 relay 的非 200 响应（404 附件过期 / owner 不符、
	// 413 过大、429 限频）的 JSON 错误体会被当作字节 base64 回去 → 上层 file.put 解码后原样写盘
	//（拿 `{"error":"附件不存在或已过期"}` 当文件内容）、term.attach 把错误体当图喂给 agent，且都报成功。
	// 故非 200 读一截 body 进错误信息、诚实失败（与 httpGetURL/httpPutURL 同款守门，红线 G1）。
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return "", "", fmt.Errorf("blob 取回 %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxLinkMessage))
	if err != nil {
		return "", "", err
	}
	return resp.Header.Get("Content-Type"), base64.StdEncoding.EncodeToString(data), nil
}

const maxLinkMessage = 8 << 20 // 8MB

func (l *RelayLink) UploadActionResult(
	ctx context.Context,
	sessionID, workOrderID, schema, sha string,
	size int64,
	putURL string,
	data []byte,
) error {
	if putURL != "" {
		return l.httpPutURLContext(ctx, putURL, wire.ActionResultContentType, data)
	}
	if l.cfg.Token == "" {
		return errors.New("无 per-machine token，无法上传结构化结果")
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, l.httpBase+wire.DaemonActionResultsPath, bytes.NewReader(data),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Kite-Session-Id", sessionID)
	req.Header.Set("X-Kite-Work-Order-Id", workOrderID)
	req.Header.Set("X-Kite-Result-Schema", schema)
	req.Header.Set("X-Kite-Result-Sha256", sha)
	req.Header.Set("X-Kite-Result-Size", strconv.FormatInt(size, 10))
	resp, err := l.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("relay 结构化结果上传失败：%d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// uploadArchive 经出站 HTTPS 把一段脱敏 + gzip 的会话 jsonl POST 到 relay 归档。
// 携 per-machine token（Bearer）让 relay 据此解本机 owner、把归档绑定到该 owner（同 blob 的 owner 模型）。
// sessionId/rawSize 走 query/header（relay 据 sessionId 关联会话记录、据 rawSize 落索引）。
// 无 token / 网络错 / 非 200 返回 err，调用方（archiveSession）记 warn——归档失败不影响会话主路。
func (l *RelayLink) uploadArchive(sessionID string, rawSize int, vendor string, gzData []byte) error {
	if l.cfg.Token == "" {
		return errors.New("无 per-machine token，不上行会话归档")
	}
	u := l.httpBase + wire.DaemonSessionArchivePath + "?sessionId=" + url.QueryEscape(sessionID)
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(gzData))
	if err != nil {
		return err
	}
	if gzData == nil {
		req.Header.Set("X-Kite-Archive-Skipped", "too_large")
	} else {
		req.Header.Set("Content-Type", "application/gzip")
		req.Header.Set("Content-Encoding", "gzip")
	}
	req.Header.Set("X-Kite-Archive-Raw-Size", strconv.Itoa(rawSize))
	req.Header.Set("X-Kite-Archive-Redacted", "1") // daemon 侧已脱敏（relay 二次校验兜底）
	if vendor != "" {
		// vendor 权威源在 daemon meta；relay 建档时活跃会话可能已不在内存
		// map（会话已结束被移除 / reconcile 丢弃 / daemon 重连掉出活跃集）→ 取不到 sess.Vendor →
		// 归档列空。随 header 上行让 relay 兜底回落到这个值。
		req.Header.Set("X-Kite-Archive-Vendor", vendor)
	}
	req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	resp, err := l.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("relay 归档失败：%d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// uploadRecord 上行一份会话记录：归档之后调用，relay 按 <machine, sessionId> 找最新归档行。
func (l *RelayLink) uploadRecord(sessionID string, gzData []byte) error {
	if l.cfg.Token == "" {
		return errors.New("无 per-machine token，不上行会话记录")
	}
	u := l.httpBase + wire.DaemonSessionRecordPath + "?sessionId=" + url.QueryEscape(sessionID)
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(gzData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/gzip")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	resp, err := l.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("relay 记录上行失败：%d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// backoffDelay 计算第 attempt 次重连的退避时长（指数 + 上限），无 jitter（便于单测）。
func backoffDelay(attempt int, min, max time.Duration) time.Duration {
	if min <= 0 {
		min = time.Second
	}
	if max <= 0 || max < min {
		max = 30 * time.Second
	}
	if attempt < 0 {
		attempt = 0
	}
	// min * 2^attempt，防溢出。
	d := min
	for i := 0; i < attempt; i++ {
		d *= 2
		if d >= max {
			return max
		}
	}
	if d > max {
		return max
	}
	return d
}

// jitter 给退避加 ±20% 抖动，避免重连风暴同步。
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	delta := float64(d) * 0.2
	return d + time.Duration((rand.Float64()*2-1)*delta)
}

// httpBaseFromWS 把 wss://host/path 推导成 https://host（回取 blob 用）。
func httpBaseFromWS(wsURL string) string {
	u, err := url.Parse(wsURL)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	return u.Scheme + "://" + u.Host
}

// probeAgentRunOptions 问某一家 CLI「你能选哪些模型」，并把结果回给 relay
// （由用户在设置里点刷新触发）。
//
// 🔴 它要起一个**真的** CLI 进程、约十几秒（不发 prompt、零推理、零计费）。所以：
//   - 粒度是「这一家」，不是整机九家一起；
//   - 同一家同时只跑一个（用户连点两下刷新不该起两个进程）；
//   - 不论成败都回一帧——relay 那头有人在同步等着，不回它只能等到超时，
//     界面上就变成一个转不完的圈。
func (l *RelayLink) probeAgentRunOptions(request wire.AgentRunOptionsRequest) {
	agent := strings.TrimSpace(request.Agent)
	response := wire.AgentRunOptionsResponse{ReqID: request.ReqID, Agent: agent}
	if agent == "" {
		response.Status = wire.AgentRunOptionsUnavailable
		response.Code = "agent_required"
		l.emitAgentRunOptions(response)
		return
	}
	if planRunOptions(wire.VendorOf(agent)) {
		response.Status, response.Code = wire.AgentRunOptionsUnavailable, "check_unavailable"
		l.emitAgentRunOptions(response)
		return
	}
	l.mu.Lock()
	bin, efforts, ok := l.reserveRunOptionsProbeLocked(agent)
	l.mu.Unlock()
	if !ok {
		response.Status, response.Code = wire.AgentRunOptionsUnavailable, "probe_in_progress"
		l.emitAgentRunOptions(response)
		return
	}
	l.emitModelsReading()
	l.runAgentRunOptionsProbe(request, agent, bin, efforts)
}

func (l *RelayLink) reserveRunOptionsProbeLocked(agent string) (string, []string, bool) {
	if l.runOptionsProbing == nil {
		l.runOptionsProbing = make(map[string]bool, 2)
	}
	if l.runOptionsProbing[agent] {
		return "", nil, false
	}
	l.runOptionsProbing[agent] = true
	for _, info := range l.agents {
		if info.Name == agent {
			return info.Path, append([]string(nil), info.Efforts...), true
		}
	}
	return "", nil, true
}

// runAgentRunOptionsProbe 读一次可选模型并回报。
func (l *RelayLink) runAgentRunOptionsProbe(request wire.AgentRunOptionsRequest, agent, bin string, efforts []string) {
	response := wire.AgentRunOptionsResponse{ReqID: request.ReqID, Agent: agent}

	// 思考深度那一项 `--help` 已经给得出（几十毫秒那条路），照原样带回去；
	// PTY 这一趟只补模型清单——这一版 claude 的选择器同屏虽然也显示 effort，
	// 但它显示的是**当前档位**，不是可选全集，据它列下拉会漏掉别的档。
	response.Efforts = efforts
	if bin == "" && !isManagedAgentVendor(agent) {
		l.mu.Lock()
		delete(l.runOptionsProbing, agent)
		l.mu.Unlock()
		l.emitModelsReading()
		response.Status = wire.AgentRunOptionsUnavailable
		response.Code = "cli_not_found"
		l.emitAgentRunOptions(response)
		return
	}
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, agentModelsReadTimeout(wire.VendorOf(agent)))
	defer cancel()
	// 取数优先级：有「列模型」子命令的家先走它（几百毫秒、输出就是取值），
	// 没有的才起 PTY 问那一屏（十几秒，还要按家维护展示名→取值的映射）。
	models, status, code, modelEfforts := l.readAgentModels(ctx, agent, bin, &response.ModelLabels)
	response.Models, response.Status, response.Code, response.ModelEfforts = models, status, code, modelEfforts
	// OpenCode 2.x：深度按模型给，随同一次刷新一起读；1.x / 判不出时留空。
	if refresh := modelEffortsOnRefresh(wire.VendorOf(agent)); refresh != nil {
		refresh(ctx, bin, l.log, &response)
	}
	l.log.Info("问 CLI 要可选模型", zap.String("agent", agent),
		zap.String("status", status), zap.String("code", code), zap.Int("models", len(models)),
		zap.Int("modelEfforts", len(response.ModelEfforts)))
	// 存进覆盖层并补一次 agents-updated（下次打开设置页不必再等十几秒），同时落盘。
	// 成败都记结局（relay 与网页据此如实说「读没读成、为什么」）；手动读取失败不动自动重试的退避起点：
	// 他马上还会再点，也不该因为多点几次就把自动重试推远。
	var cliVer string
	l.mu.Lock()
	for _, info := range l.agents {
		if info.Name == agent {
			cliVer = info.Version
			break
		}
	}
	l.mu.Unlock()
	// 用户手动点的（有 ReqID）不动退避；自动读（DeepSeek 的定时复查、密钥事件后的补读）失败才计入退避。
	l.storeReadModels(agent, cliVer, models, status, code, request.ReqID != "", time.Now(), response.Efforts, response.ModelEfforts, response.ModelLabels)
	l.emitAgentRunOptions(response)
}

func (l *RelayLink) emitAgentRunOptions(response wire.AgentRunOptionsResponse) {
	// Automatic probes publish agents-updated, never an uncorrelated RPC response.
	if response.ReqID == "" {
		return
	}
	frame, err := wire.NewFrame(wire.TypeAgentRunOptionsResponse, response)
	if err != nil {
		l.log.Warn("构 agent-run-options 响应帧失败", zap.Error(err))
		return
	}
	l.emit(frame)
}

// applyTTYModels 把「起 PTY 问出来的」模型清单盖到能力集上，返回**新的一份**。
//
// 盖而不是合并：两份清单来自同一个 CLI 的两种问法，PTY 那份更准（`--help` 只有 codebuddy
// 会列模型）。合并只会得到一份来源不明、真假掺半的清单。
//
// 🔴 返回新 slice 而不是就地改：currentAgents() 把 l.agents 原样交出去、调用方在锁外遍历它。
// 就地改元素等于和那些读者赛跑。能力集的既有写法一直是**整份替换**（rescanAgents），这里照办。
func applyTTYModels(agents []wire.AgentInfo, models map[string][]string) []wire.AgentInfo {
	if len(models) == 0 {
		return agents
	}
	out := append([]wire.AgentInfo(nil), agents...)
	for i := range out {
		if list, found := models[out[i].Name]; found && len(list) > 0 {
			out[i].Models = append([]string(nil), list...)
		}
	}
	return out
}

// tunnelClient 取当前连接的隧道客户端。连接不在时返回 nil，调用方据此丢帧。
func (l *RelayLink) tunnelClient() *tunnel.Client {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tunnels
}

// enqueueTunnelFrame 把一条已编码的隧道帧排进隧道队列。
//
// 与 enqueueOrdinaryBinary 的关键差异是**满了要等**：隧道搬的是字节流，丢一帧就是内容损坏。
// 等待期间不持 l.mu——否则一条慢隧道会把整条 link 的控制面一起锁死。
// 返回 false 表示连接已断或等待超时，调用方据此收掉那一条流（不影响别的流，也不断连接）。
func (l *RelayLink) enqueueTunnelFrame(payload []byte) bool {
	l.mu.Lock()
	ch, done := l.sendTun, l.tunDone
	l.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- payload:
		return true
	default:
	}
	timer := time.NewTimer(tunnel.DeliverWait)
	defer timer.Stop()
	select {
	case ch <- payload:
		return true
	case <-done:
		return false
	case <-timer.C:
		l.log.Warn("调试隧道出站队列满且等待超时，收掉该流（不断连接）")
		return false
	}
}

// Decode OSS attachments locally; no file bytes arrive in a relay control frame.
func (l *RelayLink) composeTermFromOSS(cmd wire.TermCompose) {
	for i := range cmd.Attachments {
		attachment := &cmd.Attachments[i]
		if attachment.GetURL == "" {
			l.sup.emitSessionError(cmd.SessionID, "file_transfer_unavailable", "file_transfer_unavailable", "")
			return
		}
		data, err := l.httpGetURL(attachment.GetURL)
		if err != nil {
			l.sup.emitSessionError(cmd.SessionID, "file_transfer_unavailable", "file_transfer_unavailable", "")
			return
		}
		attachment.DataB64 = base64.StdEncoding.EncodeToString(data)
	}
	l.sup.ComposeTerm(cmd)
}

func (l *RelayLink) promptFromOSS(cmd wire.SessionPrompt) {
	if l.ctx != nil && l.ctx.Err() != nil {
		return
	}
	for i := range cmd.Attachments {
		attachment := &cmd.Attachments[i]
		if attachment.GetURL == "" {
			l.sup.emitSessionError(cmd.SessionID, "file_transfer_unavailable", "file_transfer_unavailable", "")
			return
		}
		data, err := l.httpGetURL(attachment.GetURL)
		if err != nil || verifyAttachDigest(data, attachment.Digest) != nil {
			l.sup.emitSessionError(cmd.SessionID, "file_transfer_unavailable", "file_transfer_unavailable", "")
			return
		}
		attachment.Inline = base64.StdEncoding.EncodeToString(data)
		attachment.DataRef = ""
	}
	if cmd.Generation != "" {
		// New relays commit the generation in the same frame as the input. Register it
		// before Prompt so even an immediate adapter completion observes the boundary.
		l.noteTurnStarted(wire.TurnStarted{SessionID: cmd.SessionID, Generation: cmd.Generation})
	}
	if err := l.sup.Prompt(cmd); err != nil {
		// A Prompt error alone does not prove a provider/network failure or a
		// process exit. Report the fact without inventing a terminal reason.
		code := ""
		if errors.Is(err, errDeliveryRequired) {
			code = "delivery_required" // DSH Prompt already emitted session.error.
		}
		if cmd.Generation != "" {
			a := l.sup.sessionTurnArbiter(cmd.SessionID, "")
			a.observeUntilSettled(Fact{SessionID: cmd.SessionID, RunID: a.currentRun(), Generation: cmd.Generation, Kind: FactTurnFailed, Source: "process", Code: code})
		}
	}
}

// ReleaseToolsOffered 报告 relay 是否说这个账号接入了发布（会话内本地 MCP 据此列发布工具）。
func (l *RelayLink) ReleaseToolsOffered() bool { return l.releaseTools.Load() }

func (l *RelayLink) DebugPagesOffered() bool {
	return !l.plugins.debugPagesNeedOffer() || l.debugPages.Load()
}

// isTermSession is only a runtime transport check. Relay remains the identity/permission authority.
func (l *RelayLink) isTermSession(sessionID string) bool {
	l.sup.mu.Lock()
	defer l.sup.mu.Unlock()
	_, ok := l.sup.sessions[sessionID].(termSession)
	return ok
}

// A retry budget would strand the held started record and block its session's FIFO. Keep
// retrying until persistence recovers or daemon shutdown cancels; request cancellation alone
// cannot discard the causal predecessor of turn.done. Error reporting is rate-limited above.
func (l *RelayLink) waitStartOutboxRetry(delay time.Duration) error {
	ctx := l.ctx
	if ctx == nil {
		return errors.New("session start retry requires daemon context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *RelayLink) TeamSurfaceEnabled() bool { return l.teamSurface.Load() }

func (l *RelayLink) SkillSections() []string {
	sections, _ := l.skillSections.Load().([]string)
	return slices.Clone(sections)
}

func (l *RelayLink) unavailableMCPTools() map[string]bool {
	hidden, _ := l.unavailableTools.Load().(map[string]bool)
	return hidden
}
