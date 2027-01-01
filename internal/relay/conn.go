package relay

import (
	"compress/flate"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/notify"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/wire"
)

// enableWSCompression 对已升级的 ws 连接开启 permessage-deflate 写压缩。仅在握手协商成
// （对端也支持 + Upgrader/Dialer EnableCompression 开）时真生效，否则为无害 no-op。终端 ANSI 高度可压
// （满屏空格 + 重复转义），BestSpeed 即得 ~80-90% 压缩、CPU 开销小——砍 relay→web 出向流量（计费大头）。
func enableWSCompression(ws *websocket.Conn) {
	ws.EnableWriteCompression(true)
	_ = ws.SetCompressionLevel(flate.BestSpeed) // BestSpeed 恒合法，err 不会非 nil
}

// pongWait / pingPeriod 用 var（非 const）：便于测试注入短超时，复现「daemon 读循环被拖住→pong 停→
// relay 60s 判死」的时序（keepalive_test.go）。生产恒为默认值、运行时不改。
// pingPeriod 取 pongWait/3：daemon 读期限同为 60s，一次慢写或 GC 停顿把某次 ping 推迟后，
// 读期限内仍有下一次 ping 可续期（54s 周期只剩 6s 余量）。
var (
	pongWait   = 60 * time.Second
	pingPeriod = pongWait / 3
)

// 连接参数（WS 心跳 / 写超时 / 缓冲）。
const (
	writeWait      = 10 * time.Second
	sendBufferSize = 64
	maxMessageSize = 4 << 20 // 4MB（JSON 控制面：含小图内联附件；大图走 dataRef）

	// ptyBinaryReadLimit —— 二进制子流启用时的连接读上限。
	// 二进制 PTY 帧去了 base64，单帧不再因 33% 膨胀撞 4MB；但仍给一个宽裕上界防异常巨帧打爆内存。
	// daemon 侧 16ms 合批 + ptyFlushBytes=48KB 让正常帧远小于此；此上限只兜「单次大块输出突发」。
	ptyBinaryReadLimit = 16 << 20 // 16MB
	// ptyOutBufferSize —— PTY 二进制输出队列容量。满时丢中间帧只保最新，
	// **不断连接**。注意（纠正旧注释的错误假设）：对差分渲染 TUI（claude Ink 增量重绘），
	// 丢中间帧 ≠ 终态正确——后续差分落在错误网格上，web 侧网格与 daemon 权威模型永久分叉（真实 cell 残影）。
	// 丢帧仍是正确的降级选择（必达会拖垮/断连慢消费端），但分叉由 web 端 seq 缺口检测 → 重拉快照自愈收敛；
	// 队列压力源另由 term.watch 门控收窄（没人看的会话不再入队）。
	ptyOutBufferSize = 256

	// ── 调试隧道出站队列──
	//
	// 隧道是**字节流**，与另外两条队列的降级策略都不同：控制面满即断连（必达且量小）、
	// PTY 满即丢中间帧（状态序列可由 seq 缺口重拉快照自愈）；隧道两种都不能用——
	// 丢一个字节就是内容损坏，而占满共享的控制面队列会连坐会话态与审批。
	// 因此它独占第三条队列，满时**阻塞发送方**：搬字节的 goroutine 停下来，上游 TCP
	// 接收窗口自然收紧，dev server 被 TCP 背压减速——这正是我们要的「降级为慢」。
	tunnelOutBufferSize = 256
	// tunnelEnqueueWait 是背压等待的上界。超过它说明对端长时间不消费，此时只收掉
	// **那一条流**（reason=congested），不丢字节、也不断整条长连（PTY 与行动链共用它）。
	tunnelEnqueueWait = 30 * time.Second
)

// outKind 区分 writePump 要写的 WS 消息类型。
type outKind int

const (
	outJSON      outKind = iota // 控制面 JSON 帧（TextMessage，可靠必达）
	outInputSlot                // PTY 输入槽（两条控制帧之间的输入拼在一起，见 inputslot.go）
)

// outMsg 是写泵队列里的一条出站消息：JSON 控制帧或 PTY 输入槽。
type outMsg struct {
	enqueuedAt   time.Time
	convAhead    int
	conversation bool
	kind         outKind
	notifyCount  *wire.Frame // mutable only under sendMu, consumed once by writeOut
	json         wire.Frame  // kind==outJSON 时有效
	slot         *inputSlot  // kind==outInputSlot 时有效
}

// wsConn 封装一条 WebSocket：单写者（write pump 串行化写）+ 两条出站队列。
// gorilla/websocket 要求同一连接同一时刻只有一个写者，故所有出站走写泵串行化。
//
// 两条队列分离：
//   - send（控制面 JSON）：满则**断连**（控制面必达，丢了会话态/审批就错乱）。
//   - ptyOut（PTY 二进制）：满则**丢中间帧只保最新、不断连**（终端是状态序列，后续帧全量覆盖终态正确，
//     慢消费 web 端不连坐其它会话 / 控制面）。
//
// termBinary 标本连接是否协商启用二进制 PTY 子流（hello.Caps / web query 协商，见 ws_daemon/ws_web）。
// 未启用时 PTY 字节走 base64 over JSON 经 send（零回归）。
type wsConn struct {
	observeWebQueue bool
	queuedConv      int                     // protected by sendMu
	queueWarnings   map[wire.Type]time.Time // write pump only
	groupsCap       bool
	botsCap         bool
	botRunCap       bool
	watchCap        bool     // daemon 声明了托管观察（wire.CapWatchV1）
	watchShells     []string // daemon 握手时报的可用 shell 清单
	notifyRules     notify.Rules
	admissionGen    uint64 // assigned by the hub before publication
	convGen         int64
	containerMode   bool
	teamChannelCap  bool
	daemonOwner     string // immutable authenticated machine owner, set before Hub publication
	agentKeyCap     bool
	agentKeySealed  bool
	agentKeyV2      bool
	agentKeyPeer    *ext.AgentKeyPeer
	agentKeyFrames  chan wire.Frame
	lastHeartbeat   atomic.Pointer[wire.Heartbeat]
	heartbeatWake   chan struct{}
	upgradeProgress atomic.Pointer[upgradeProgress]
	upgradeStatus   upgradeStatusQueue
	// upgradeStateInHeartbeatCap is frozen from hello before admission; a
	// heartbeat's install state is authoritative only when this is true.
	upgradeStateInHeartbeatCap bool
	// upgradeHeartbeatSeen is set when this connection's heartbeat is applied,
	// which is after hello reconciliation has finished.
	upgradeHeartbeatSeen atomic.Bool
	// shutdownContinued is set on this connection's first heartbeat with known
	// blockers, the point at which an open shutdown list may continue.
	shutdownContinued              atomic.Bool
	upgradeVersion, upgradeBuildID string // immutable after admission
	inputTracePending              atomic.Int32
	reliableQ                      chan reliableIngressItem
	reliableQWarned                bool // only used by the main ingress worker
	ingress                        *daemonIngress
	// 无 requestId 的输入失败回执限流：每会话每原因最近一次回出的时刻。只告诉发起这条连接，不广播、不落库。
	inputNoticeMu sync.Mutex
	inputNoticeAt map[string]time.Time
	ws            *websocket.Conn

	fleetDelta  bool // 握手后只读
	fleetSendMu sync.Mutex
	fleetSent   fleetSentState // 由本连接的 fleetSendMu 保护

	// actor 是 web 连接的已验签 account 身份（多租定向广播按它过滤；daemon 连接置空）。
	// 接入握手后只读、广播时无并发写，故无需额外锁。
	pendingNotifyCount        *wire.Frame
	actor                     string
	fileWatchNamespace        string
	fileTreeWatches           map[string]wire.FileTreeUnwatch
	notifySessionCategory     bool   // web 在握手时声明支持 session 分类，之后只读
	decisionKinds             bool   // web 在握手时声明 caps=decision-kinds（认得待看记录 kind=view 与改条件申请 kind=criteria_change 的帧），之后只读
	appEventsCap              bool   // web 在握手时声明 caps=app.events.v1，收 app.event 帧；之后只读
	delegated                 bool   // 本连接是委托短票（不是用户本人的网页登录）；握手后只读
	decisionApp               bool   // Native App with approvals.read, fixed for this authenticated connection.
	userWeb                   bool   // 握手时按 isUserWebIdentity 判定：用户本人的网页登录（daemon 票、委托票都不是）；握手后只读
	sourceIP                  string // 连接来源 IP（审计透传，握手后只读）
	ua                        string // 连接 User-Agent（审计透传，握手后只读）
	termBinary                bool   // 本连接协商启用二进制 PTY 子流
	sessionPaging             bool   // 本连接声明会按页取较早已结束的会话：机群快照只带进行中 + 最近已结束的，删除靠 session.removed 帧（见 wire.TypeSessionRemoved）
	memberEventsCap           bool
	termDeliverCap            bool
	termDeliverGuardCap       bool
	termDeliverJoinCap        bool
	termDeliverNativeQueueCap bool
	convTurnReplayCap         bool // 每次连上都会重报每个对话最近的一轮边界与提问卡状态（wire.CapConvTurnReplayV1）
	termQueueWithdrawCap      bool
	codexAppServerCap         bool // daemon 的 codex 对话走官方接口（wire.CapCodexAppServerV1）：强制送达由 daemon 打断后送出
	claudeForceEscCap         bool
	termDeliverCommandCap     bool
	termDeliverShellCap       bool // daemon 认得 TermDeliver.Kind=shell（用户在对话里运行的命令，wire.CapTermDeliverShellV1）
	initialDeliveryCap        bool
	convPageSelfCap           bool
	convStoreCap              bool
	convStoreOwner            string
	termPasteCap              bool
	termInputReceiptCap       bool // daemon 会回 term.input.result（hello.Caps = term.input-result.v1）；旧 daemon 不回，relay 不能等
	convAnswerForwardCap      bool // daemon drives without holding input and releases at ten seconds
	convSubtaskCap            bool
	sessionShellsCap          bool
	convSubtaskProcessCap     bool // daemon 认 conv.subtask.request 并回 conv.subtask.process（hello.Caps = conv.subtask.process.v1）
	convAnswerCap             bool // daemon 认 conv.answer 并回 conv.answer.result（hello.Caps = conv.answer.v1）；旧 daemon 不认，relay 不往它发
	termMenuResultCap         bool // daemon 会回 term.menu.result（hello.Caps = term.menu-result.v1）；旧 daemon 不回，relay 不能等
	menuApprovalCap           bool // daemon 给审批菜单打标记（hello.Caps = menu.approval.v1）
	appWrite                  bool // web 连接：应用里的本人（decisionApp 且带 sessions.write）
	deviceConfirmCap          bool // web 连接：应用认得 confirm_required 等原因码（caps=device_confirm.v1）
	termSubmitCap             bool // daemon 自己计停顿并读屏确认提交（hello.Caps = term.submit.v1，追加-3）
	ttyEffortCap              bool // daemon 把交互会话的思考深度真实拼进启动参数（hello.Caps）
	ttyModelCap               bool // daemon 把交互会话所选模型真实拼进启动参数（hello.Caps）
	modelKeyCap               bool // daemon 声明 model.key.v1：目录、快照、用量帧与换模型回执输出规范键；没声明的是旧 daemon，收入口统一换算、发送边界查回原生值
	acpModelCap               bool
	agentACPCap               bool // daemon 宣告通用 ACP 承载（agent.acp.v1）。
	dshACPCap                 bool // daemon 能以 ACP 承载 DSH（hello.Caps = agent.dsh.acp.v1）；没声明的机器上 DSH 走旧路径
	opencodeEffortCap         bool // daemon 支持 OpenCode 2.x 按模型深度（hello.Caps: opencode.effort.v1）
	opencodeSwitchCap         bool // daemon 能经 OpenCode 2.x 插件桥在对话中换模型（hello.Caps = opencode.switch-model.v1）
	switchModelCap            bool // daemon 会处理 session.switch-model 并回 session.switch-result（hello.Caps = session.switch-model.v1）；旧 daemon 不认，relay 不开放换模型
	acpSwitchCap              bool
	sessionResumeCheckCap     bool // daemon 会现查「这段对话还能不能接上」（hello.Caps = session.resume.check.v1）；旧 daemon 退回 hello 旗标
	restartMu                 sync.Mutex
	restartRetryWake          chan struct{}
	restartReconciling        bool
	restartReceiptsCap        bool
	restartProof              wire.DaemonRestartOutbox
	restartDispatchSeq        uint64
	restartDispatched         map[string]uint64
	restartIdentityUncertain  bool
	restartStartedAt          string
	restartPending            map[string]restartPending
	restartExitObservations   map[string]restartExitObservation
	restartRemoteCommands     map[string]wire.ActiveRemoteCommand
	restartRemoteSequence     uint64
	restartReceiptLimiter     *ratelimit.Keyed
	restartPlanCap            bool
	releaseJobCap             bool // 本连接 daemon 声明 release-job.v1：能执行可续查的发布任务
	secretValueFormatCap      bool // 本连接协商了 secret.value_format.v1（以密钥交付能力为前提）
	secretFieldsCap           bool // 本连接还协商了 secret.fields.v1：daemon 会带成对字段，本 relay 认得（只在 secretDeliveryCap 时有意义）
	secretDeliveryCap         bool // 本连接双方协商了 secret.delivery.v1：daemon 能安全保管交付值，且本 relay 开着密钥请求（汇流 KY）
	secretEligibleCap         bool // daemon 按会话上报可交付位（hello.Caps = secret.eligible.v1）
	sessionResumeModeCap      bool
	sessionResumeModeV2Cap    bool // 认 permissionResolve / fallbackMode，对话中换权限要它
	runCancelCap              bool
	quotaCap                  bool // 本连接 daemon 声明支持 agent.quota（旧 daemon 缺失时 relay 立即诚实降级）
	sayHiCap                  bool // 本连接 daemon 声明支持 agent.say-hi（旧 daemon 不接收后台外部调用）
	eventAckCap               bool // 双方协商 daemon.event-ack；仅 durable(MySQL) relay 可置 true
	smallAttachmentCap        bool
	workspaceJailCap          bool // 本连接 daemon 声明支持 relay effective roots 的 canonical workspace 终判
	// agentInstallCap —— 本连接 daemon 会执行「请求安装智能体」（自管安装）。不声明的一帧都不发。
	agentInstallCap   bool
	agentInstallV2Cap bool   // 能装安装表里的每一家，并认带 version 的安装帧（CapAgentInstallV2）。
	customAgentsRev   *int64 // initial revision negotiated in hello
	agentRuntimeCap   bool   // daemon 托管运行环境 v1；不与旧安装能力混用。
	agentRuntimeView  bool   // web 出站接收方声明支持 runtime.v1。
	// actionWorkdirCap —— 本连接 daemon 会执行受控工作流行动的工作目录操作。
	actionWorkdirCap     bool
	remoteShellV2Cap     bool // This connection honors the shared one-hour shell limit and parent-exit output drain.
	shellProfilesCap     bool // 本连接 daemon 会校验 shellProfile；旧 daemon 不得静默忽略 PowerShell 选择
	debugTunnelCap       bool // 本连接 daemon 声明支持调试隧道子流；未声明即结构化拒绝开隧道，不炸连接
	debugPortsCap        bool // 本连接 daemon 认得「列一下在监听的端口」
	mcpServicesCap       bool
	conversationToolsCap bool
	mcpEgressCap         bool
	addonHost            *wire.AddonHostHello
	addonBootID          string
	addonLocalCap        bool
	addonAppCap          bool
	addonFetchCap        bool
	addonFileCap         bool
	cachePutTaggingCap   bool // actual uploader supports signed x-oss-tagging, reset on each connection
	termComposeCap       bool // 本连接 daemon 认得「把一整条草稿填进输入行、不提交」
	endActionToolCap     bool // 本连接 daemon 的会话内工具里有 end_action

	send   chan outMsg
	ptyOut chan []byte
	// inp 是发往 daemon 的输入槽状态（sendMu 守）；inputDropped 在连接关闭时对每个丢掉输入的发起连接回调一次，
	// 由 relay 在 daemon 接入时挂上（nil = 不告知）。
	inp          inputSlotState
	inputDropped func(origin *wsConn, sessionID string)
	// tunOut 是调试隧道字节的独立出站队列：不丢帧、满则阻塞，见上方常量注释。
	tunOut chan []byte
	log    *zap.Logger
	// sendMu makes "closed check + control enqueue" atomic with close. A select on both
	// a closed channel and a writable buffered channel chooses randomly; without this lock,
	// an already-closed daemon could still accept a prompt and falsely report delivery.
	sendMu   sync.Mutex
	closeOne sync.Once
	closed   chan struct{}

	// dropped 累计被背压丢弃的 PTY 帧数（仅观测 / 日志降噪用）。
	dropMu  sync.Mutex
	dropped int64

	// ── PTY watch 门控（仅 web 连接使用）──
	// web 经 term.watch 声明「正在观看的会话全集」，PTY output 只投递命中集合的会话。从未声明过的连接
	// （旧 web / daemon 连接）恒全量。残影根因链一环：没人看的会话洪峰把共享 ptyOut 队列打满 → 挤丢
	// 可见会话的帧 → 差分流分叉成真实 cell 残影；门控把压力源掐掉（自愈兜残余）。
	watchMu        sync.RWMutex
	convWatch      map[string]struct{} // opt-in only; legacy connections never subscribe implicitly
	convSnapshotAt map[string]time.Time
	// compat: T-29 (scripts/guards/transitions.md)
	// legacyConv：这条网页连接没声明认得「库里首屏 + 尾页」，对话按整窗读法应答；握手时定，之后只读。
	legacyConv    bool
	legacyConvAt  map[string]legacyConvPos // 旧读法连接手上的版本，watchMu 守护
	watchSet      map[string]struct{}
	watchDeclared bool

	// ── 端到端流控（仅 web 连接使用）──
	// 弱链路根因：终端镜像无背压推流，链路任何一跳持续吞吐低于流速时，陈旧帧在内核 TCP 缓冲堆成
	// 十几秒（ptyOut 的 drop-oldest 在其上层、根本不触发），按键回显排在其后 → 秒级卡死，堆满
	// writeWait 后杀连接。在途封顶从端到端上界住这层膨胀：web 消费到字节（真写入 xterm）后回
	// term.ack，relay 记 per-session「已发未 ack」字节；超 ackCap 即跳过入队（丢新帧→seq 缺口→
	// web 既有 resync 自愈补最新屏）。ackCap<=0 或该会话未收到首个 ack 前不封顶（旧 web 零回归；
	// 防「声明了却永不 ack」把流饿死）。
	ackCap    int // 每 (conn,session) 在途字节上限（0=未启用）
	ackMu     sync.Mutex
	ackStates map[string]*termAckState
	flowDrops int64 // 被在途封顶跳过的帧数（观测）
}

// termAckState 是一条 web 连接对某会话的在途账本（ackMu 守）。
type termAckState struct {
	engaged  bool // 已收到该会话首个 ack（此后才封顶）
	fifo     []ackEntry
	inFlight int
}

// ackEntry 记一条已入队未 ack 的 PTY 帧（seq 单调，ack 到 seq 即清 ≤seq 的全部条目）。
type ackEntry struct {
	seq  int64
	size int
}

// preEngageFIFOMax 是未 engaged 前 fifo 的内存护栏：从未 ack 的会话（终端未挂载等）不封顶也不该
// 无界记账，超界丢掉最旧一半（ack 语义按 seq 单调清账，丢旧条目不影响正确性、只影响该段在途精度）。
const preEngageFIFOMax = 4096

// noteTermAck 记录 web 已消费某会话至 seq：首个 ack 使该会话进入封顶模式，
// 并清掉账本中 seq 及更早的在途条目。
func (c *wsConn) noteTermAck(sessionID string, seq int64) {
	if c.ackCap <= 0 || sessionID == "" {
		return
	}
	c.ackMu.Lock()
	defer c.ackMu.Unlock()
	if c.ackStates == nil {
		c.ackStates = make(map[string]*termAckState, 4)
	}
	st := c.ackStates[sessionID]
	if st == nil {
		st = &termAckState{}
		c.ackStates[sessionID] = st
	}
	st.engaged = true
	keep := st.fifo[:0]
	inFlight := 0
	for _, e := range st.fifo {
		if e.seq > seq {
			keep = append(keep, e)
			inFlight += e.size
		}
	}
	st.fifo = keep
	st.inFlight = inFlight
}

// admitPTY 报告一条 PTY 帧是否允许向本连接入队，并记账。
// 拒绝 = 在途已超上限（丢新帧，web 以 seq 缺口自愈）；未启用 / 未 engaged 恒放行。
func (c *wsConn) admitPTY(sessionID string, seq int64, size int) bool {
	if c.ackCap <= 0 || sessionID == "" {
		return true
	}
	c.ackMu.Lock()
	defer c.ackMu.Unlock()
	if c.ackStates == nil {
		c.ackStates = make(map[string]*termAckState, 4)
	}
	st := c.ackStates[sessionID]
	if st == nil {
		st = &termAckState{}
		c.ackStates[sessionID] = st
	}
	if st.engaged && st.inFlight >= c.ackCap {
		c.flowDrops++
		return false
	}
	if !st.engaged && len(st.fifo) >= preEngageFIFOMax {
		st.fifo = append(st.fifo[:0], st.fifo[len(st.fifo)/2:]...)
	}
	st.fifo = append(st.fifo, ackEntry{seq: seq, size: size})
	st.inFlight += size
	return true
}

// setTermWatch 整体替换本连接的观看会话全集（幂等；空集合法 = 暂不看任何 PTY 流）。
func (c *wsConn) setTermWatch(sids []string) {
	set := make(map[string]struct{}, len(sids))
	for _, s := range sids {
		if s != "" {
			set[s] = struct{}{}
		}
	}
	c.watchMu.Lock()
	c.watchSet = set
	c.watchDeclared = true
	c.watchMu.Unlock()
}

// addTermWatch 把单个会话并入 watch 集（保险丝：term.snapshot.request 即隐式观看——
// 请求了快照的连接显然在看该会话，即使 term.watch 帧丢失/时序错乱也不落入「终端静默冻结」的失效模式）。
// 仅对已声明过 watch 的连接生效：未声明的旧 web 本就全量放行，若在此翻转 watchDeclared 反而会把其余
// 会话全部拦掉（fail-open 原则）。后续全集声明会整体替换、自然纠偏。
func (c *wsConn) addTermWatch(sessionID string) {
	if sessionID == "" {
		return
	}
	c.watchMu.Lock()
	if c.watchDeclared {
		if c.watchSet == nil {
			c.watchSet = make(map[string]struct{}, 1)
		}
		c.watchSet[sessionID] = struct{}{}
	}
	c.watchMu.Unlock()
}

// termWatchAllows 报告该连接是否应收某会话的 PTY 输出。未声明过 watch 的连接（旧 web）恒真——零回归。
func (c *wsConn) termWatchAllows(sessionID string) bool {
	c.watchMu.RLock()
	defer c.watchMu.RUnlock()
	if !c.watchDeclared {
		return true
	}
	_, ok := c.watchSet[sessionID]
	return ok
}

func newWSConn(ws *websocket.Conn, log *zap.Logger) *wsConn {
	return &wsConn{
		ws:     ws,
		send:   make(chan outMsg, sendBufferSize),
		ptyOut: make(chan []byte, ptyOutBufferSize),
		tunOut: make(chan []byte, tunnelOutBufferSize),
		log:    log,
		closed: make(chan struct{}),
	}
}

// enqueue 非阻塞地把一条控制面 JSON 帧塞进发送队列；队列满（慢消费者）则关闭连接，避免拖垮 relay。
// 控制面必达：会话态 / 审批 / 快照丢了会让 web 视图错乱，故满即断（既有语义不变）。
func (c *wsConn) enqueue(f wire.Frame) bool {
	f.Payload = notificationPayloadView(c.notifyRules, f.Type, f.Payload, c.notifySessionCategory)
	c.sendMu.Lock()
	select {
	case <-c.closed:
		c.sendMu.Unlock()
		return false
	default:
	}
	c.inp.open = nil // 控制帧入队即关槽：之后的输入只能进它后面新开的槽，顺序不变（设计 I8）
	select {
	case c.send <- c.queuedJSON(f):
		if c.observeWebQueue && isQueuedConversation(f.Type) {
			c.queuedConv++
		}
		c.sendMu.Unlock()
		return true
	default:
		c.sendMu.Unlock()
		c.log.Warn("ws 控制面发送队列满，断开慢连接")
		c.close()
		return false
	}
}

// 大批量通知刷新是可由 REST/持久 SSE 补齐的提示，不得挤满队列并断掉终端/审批。
// 只用于通知批读的刷新+计数；其它控制帧仍保留既有必达、满即断连语义。
func (c *wsConn) enqueueNotificationHint(f wire.Frame) bool {
	f.Payload = notificationPayloadView(c.notifyRules, f.Type, f.Payload, c.notifySessionCategory)
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	select {
	case <-c.closed:
		return false
	default:
	}
	if f.Type == wire.TypeNotificationUnread && c.pendingNotifyCount != nil {
		*c.pendingNotifyCount = f
		return true
	}
	if len(c.send) >= cap(c.send)/2 {
		if c.log != nil {
			c.log.Debug("notification hint dropped", zap.String("reason", "control_queue_reserved"), zap.String("type", string(f.Type)))
		}
		return false
	}
	c.inp.open = nil
	msg := c.queuedJSON(f)
	if f.Type == wire.TypeNotificationUnread {
		c.pendingNotifyCount = &f
		msg.notifyCount = &f
	}
	select {
	case c.send <- msg:
		return true
	default:
		c.pendingNotifyCount = nil
		return false
	}
}

// enqueuePTYBinary 把一条**已编码好**的二进制 PTY 帧塞进 PTY 队列（ WS-2 背压核心）。
//
// 与 enqueue（控制面必达）本质不同：PTY 流**队列满时丢掉队首最旧帧、塞入最新帧，绝不断整条连接**——
// 慢的那条 web 连接不连坐别的会话 / 别的连接 / 控制面。
//
// 丢帧的真实代价（纠正旧注释「丢中间终态正确」的错误假设）：差分渲染 TUI（claude 主界
// 面 Ink 增量重绘 = 相对光标移动 + 局部擦行）丢中间帧后，后续差分落在错误网格 → web 网格与 daemon 权威
// VT 模型**永久分叉**（真实 cell 残影，第 10 轮根因）。丢帧仍是正确降级（必达会把慢消费端拖到断连，更糟），
// 但每一次丢帧都以 seq 缺口的形式暴露给 web（daemon 每帧 seq+1），web 端检出缺口即重拉快照 rebase 自愈。
//
// 返回 false 仅表示连接已关（正常路径恒 true：丢帧不算失败）。
func (c *wsConn) enqueuePTYBinary(b []byte) bool {
	for {
		select {
		case <-c.closed:
			return false
		case c.ptyOut <- b:
			return true
		default:
			// 队列满：丢掉最旧一帧（非阻塞取），再回到 for 顶重试塞最新。极端情况下别的 goroutine 可能抢先
			// 填回，故循环重试而非单次——但绝不阻塞、绝不断连。
			select {
			case old := <-c.ptyOut:
				c.dropMu.Lock()
				c.dropped++
				dropped := c.dropped
				c.dropMu.Unlock()
				// 每丢 256 帧 warn 一次（降噪）。带被丢帧的 sessionID（解帧头即得，不碰 payload）——
				// 残影报障可归因到「哪个会话在哪条连接被挤丢」（可观测）。
				if dropped%256 == 0 {
					droppedSid := ""
					if _, sid, err := wire.BinarySessionID(old); err == nil {
						droppedSid = sid
					}
					c.log.Warn("PTY 二进制流背压：慢连接丢中间帧（差分流将分叉，web seq 缺口自愈兜底）",
						zap.Int64("droppedTotal", dropped), zap.String("droppedSession", droppedSid))
				}
			default:
				// 别的 goroutine 刚把它取空——回 for 顶直接塞。
			}
		}
	}
}

// enqueueTunnel 把一条已编码好的隧道帧塞进隧道队列。
//
// 与另外两条 enqueue 的**语义差异**是本函数存在的全部理由：
//   - enqueue：队列满 → 断整条连接（控制面必达且量小）；用户输入不走这条断连路（见 enqueueTermInput）；
//   - enqueuePTYBinary：队列满 → 丢中间帧保最新（终端是状态序列，靠 seq 缺口自愈）；
//   - 本函数：队列满 → **等**，最多等 tunnelEnqueueWait。字节流丢一个字节就是内容损坏，
//     而阻塞会让上游 TCP 接收窗口自然收紧，把压力如实传导回 dev server。
//
// 返回 false 表示连接已关或等待超时；调用方据此收掉**那一条流**，不要断整条长连——
// PTY 与行动链共用这条连接，不能被一条慢隧道连坐。
func (c *wsConn) enqueueTunnel(b []byte) bool {
	// 「已关」与「队列还有空位」两个 case 同时就绪时，select 会**随机**挑一个——那会让一条
	// 已经关掉的连接报告入队成功（与 enqueue 用 sendMu 挡住的是同一个形状，全量回归实测撞到过）。
	// 所以快路径在锁下先单独判 closed 再入队；慢路径（队列已满）此时只有 closed 与超时在竞争，
	// 不存在随机误判，且**不持锁**——一条慢隧道不能把控制面锁死。
	c.sendMu.Lock()
	select {
	case <-c.closed:
		c.sendMu.Unlock()
		return false
	default:
	}
	select {
	case c.tunOut <- b:
		c.sendMu.Unlock()
		return true
	default:
	}
	c.sendMu.Unlock()

	timer := time.NewTimer(tunnelEnqueueWait)
	defer timer.Stop()
	select {
	case <-c.closed:
		return false
	case c.tunOut <- b:
		return true
	case <-timer.C:
		c.log.Warn("调试隧道出站队列满且等待超时，收掉该流（不断连接）",
			zap.Duration("waited", tunnelEnqueueWait))
		return false
	}
}

func (c *wsConn) closedNow() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// close 幂等关闭。
func (c *wsConn) close() {
	c.closeOne.Do(func() {
		c.sendMu.Lock()
		close(c.closed)
		dropped := c.releaseInputLocked()
		c.sendMu.Unlock()
		if c.ws != nil { // 防御：无底层 socket 的连接（如测试替身）close 不 panic。
			_ = c.ws.Close()
		}
		// 槽里没写出的输入作废：按记下的发起连接各告知一次（限流，只回发起的那个网页）。
		if c.inputDropped != nil {
			for _, o := range dropped {
				c.inputDropped(o.conn, o.sessionID)
			}
		}
	})
}

// writePump 串行写出两条出站队列（控制面 JSON + PTY 二进制），并周期 ping 探活。应在独立 goroutine 跑。
//
// gorilla/websocket 单连接同一时刻只能有一个写者——本 pump 是唯一写者，故 JSON（TextMessage）与
// PTY（BinaryMessage）两类消息都从这里串行写出，互不竞争。控制面队列优先级不显式拔高（两条都 select），
// 但控制面满即断连、PTY 满即丢帧，二者降级策略不同已在 enqueue 侧体现。
func (c *wsConn) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.close()
	}()
	for {
		select {
		case <-c.closed:
			return
		case m, ok := <-c.send:
			if !ok {
				_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
				_ = c.ws.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if !c.writeOut(m) {
				return
			}
		case b := <-c.ptyOut:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.BinaryMessage, b); err != nil {
				c.log.Debug("ws PTY 二进制写出失败", zap.Error(err))
				return
			}
		case b := <-c.tunOut:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.BinaryMessage, b); err != nil {
				c.log.Debug("ws 隧道二进制写出失败", zap.Error(err))
				return
			}
		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func isQueuedConversation(kind wire.Type) bool {
	return kind == wire.TypeConvSnapshot || kind == wire.TypeConvEvent || kind == wire.TypeConvTurn
}

// Call holding sendMu so the count describes the frames ahead at enqueue.
func (c *wsConn) queuedJSON(frame wire.Frame) outMsg {
	if !c.observeWebQueue {
		return outMsg{kind: outJSON, json: frame}
	}
	return outMsg{kind: outJSON, json: frame, enqueuedAt: time.Now(),
		convAhead: c.queuedConv, conversation: isQueuedConversation(frame.Type)}
}

func (c *wsConn) logQueueDelay(m outMsg, now time.Time) {
	delay := now.Sub(m.enqueuedAt)
	if m.enqueuedAt.IsZero() || delay <= 2*time.Second || now.Sub(c.queueWarnings[m.json.Type]) < time.Minute {
		return
	}
	if c.queueWarnings == nil {
		c.queueWarnings = make(map[wire.Type]time.Time)
	}
	c.queueWarnings[m.json.Type] = now
	c.log.Warn("网页帧排队偏慢", zap.String("type", string(m.json.Type)), zap.Int("bytes", len(m.json.Payload)),
		zap.Int64("queueMs", delay.Milliseconds()), zap.Int("depth", len(c.send)), zap.Int("convAhead", m.convAhead))
}

// writeOut 写一条控制面消息（JSON 或输入槽）。返回 false 表示写出错、应退出写泵。
func (c *wsConn) writeOut(m outMsg) bool {
	if m.conversation {
		c.sendMu.Lock()
		c.queuedConv--
		c.sendMu.Unlock()
	}
	if m.notifyCount != nil {
		c.sendMu.Lock()
		m.json = *m.notifyCount
		if c.pendingNotifyCount == m.notifyCount {
			c.pendingNotifyCount = nil
		}
		c.sendMu.Unlock()
	}
	switch m.kind {
	case outInputSlot:
		return c.writeInputSlot(m.slot)
	default: // outJSON
		c.logQueueDelay(m, time.Now())
		_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
		if err := c.ws.WriteJSON(m.json); err != nil {
			c.log.Debug("ws 控制面写出失败", zap.Error(err))
			return false
		}
	}
	return true
}

// prepareRead 设置读超时与 pong 续期；调用方随后在自己的 goroutine 跑 read loop。
// termBinary 启用时放宽读上限到 ptyBinaryReadLimit（二进制 PTY 帧去 base64 后仍可能有大块突发，
// ）；否则维持 4MB（既有 JSON 上限不变）。
func (c *wsConn) prepareRead() {
	limit := int64(maxMessageSize)
	if c.termBinary {
		limit = ptyBinaryReadLimit
	}
	c.ws.SetReadLimit(limit)
	_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	c.ws.SetPongHandler(func(string) error {
		_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})
}
