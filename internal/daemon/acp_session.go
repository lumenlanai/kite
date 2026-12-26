package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// DSH（DeepSeek Harness）的 ACP 承载：一个 ACP 子进程对应一个 acpSession 对象。
//
// 对象有五个状态（starting / idle / turn / cancelling / closed），closed 是吸收态：之后迟到的回调（goroutine 收尾、
// 晚到的 update）发出的一切帧都被丢弃。续接时新建对象、新 runId，不复用旧的。
// 送达（FIFO、账本、截止）在 acp_deliver.go，ACP 通知与批准在 acp_updates.go，起进程在 acp_spawn.go。
// 锁：mu 是会话事件锁，保护状态、FIFO、账本、事件序号与订阅；任何会调到秘密过滤泵的 Write / Flush 的地方都不得持 mu
// （泵放行时在它自己的锁里回调到持 mu 的函数）。

type dshState int

const (
	dshStarting dshState = iota
	dshIdle
	dshRunning
	dshCancelling
	dshClosed
)

func (s dshState) String() string {
	return [...]string{"starting", "idle", "turn", "cancelling", "closed"}[s]
}

// 取消的两道时限：30 秒仍无响应结束子进程。期间只要收到任何响应就回 idle，不杀。
const (
	dshCancelKillAfter = 30 * time.Second
	dshTextFlushEvery  = 250 * time.Millisecond
)

// ErrDSHClosed 说明对象已关闭，不再受理任何操作。
var errDSHClosed = errors.New("dsh: session closed")

// dshClock 是对象用的时钟：生产用系统时钟，测试换虚拟时钟（截止、取消时限都靠它）。
type dshClock = deliveryClock
type dshTimer = deliveryTimer

type realDSHClock struct{}

func (realDSHClock) Now() time.Time { return time.Now() }
func (realDSHClock) AfterFunc(d time.Duration, f func()) dshTimer {
	// poll-ok: 这是时钟接缝，不是轮询；调用方的主信号是 session/prompt 的响应与撤回，定时器只负责「到期就不再写出」「文本合批」「停止未确认提示」这些到点语义
	return time.AfterFunc(d, f)
}

// dshHooks 是测试接缝（故障注入点）。生产里全为 nil。
type dshHooks struct {
	// afterSend：Peer.Write（Send）返回之后、written 落盘之前。
	afterSend func(id string)
	// beforePromptRead runs before attachment contents are read, outside the session lock.
	beforePromptRead func(id string)
}

type dshOptions struct {
	Vendor         string
	Profile        *acpProfile
	AuthKeyPresent bool
	Identity       dshIdentity
	SessionID      string
	Workspace      string
	// Agent 是智能体名（如 deepseek-harness），写进 dsh-state 供续接。
	Agent string
	// Peer 是已经建好的 ACP 对端（读循环由调用方起）；Cmd 可以为 nil（测试）。
	Peer *acp.Peer
	Cmd  *exec.Cmd
	// Emit 是上行（未过门）。对象自己在它前面加 closed 吸收门。
	Emit          adapter.Emit
	EmitTimed     func(wire.Frame, string) emitTiming
	Clock         dshClock
	Log           *zap.Logger
	NoteConvShape func(wire.ConvShape)
	// LedgerDir / RecordsDir 为空表示不落盘（只有无账本的测试会这样；生产恒给）。
	LedgerDir  string
	RecordsDir string
	// RequestID 回显在 SessionStarted 上（续接时是 relay 带来的 SessionResume.RequestID）。
	RequestID        string
	HandshakeTimeout time.Duration
	// MCPServers 是 session/new 与 session/resume 的 mcpServers（会话密钥在 env 里，只留内存，不进账本和记录）。
	MCPServers        any
	MCPDeclared       []wire.SessionMCPListingServer
	AppMCPUnavailable bool
	// SaveLedger 默认 saveDeliveryLedger；测试可换成会失败的版本。
	SaveLedger func(dir string, l deliveryLedger) error
	Hooks      dshHooks
	// ModelKeyOn 报告 relay 是否声明了 model.key.v1；会话内目录（choices）据此输出键或原生值。nil 视为没见到。
	ModelKeyOn func() bool
	// EmitTerminal 把终态帧可靠落盘（outbox），返回 true 才算落盘成功；升级排空的 session.done 走它。
	// 为空时退回普通上行（测试）。
	EmitTerminal func(wire.Frame) bool
	// RecordUpload / MachineID 用于 ACP 会话结束时上行结构化记录；为空时跳过，
	// 由 relay 的补算兜底。
	RecordUpload RecordUploader
	MachineID    string
	ConvStream   *convStream
}

const (
	acpTerminalNone int32 = iota
	acpTerminalDeferred
	acpTerminalClosedDeferred
)

type acpSession struct {
	terminalOwner          atomic.Int32
	deferredCloseMessage   string // guarded by mu
	recordReleased         bool   // guarded by mu
	vendor                 string
	keyOn                  func() bool // 见 model_key.go：relay 声明了 model.key.v1
	profile                *acpProfile
	authKeyPresent         bool
	permissionUnapplied    bool
	permissionMetaRejected bool
	permissionCLIVersion   string
	selectedModel          string
	selectedEffort         string
	selectionLive          bool
	lastEchoModel          string
	lastEchoEffort         string
	restoreReplaying       atomic.Bool
	restoreChunkKind       string
	restoreChunkText       string
	restoreChunkID         int
	noteConvShape          func(wire.ConvShape)
	ignored                map[string]int
	ignoredSent            map[string]int
	ignoredDirty           bool
	shapeBacklog           []wire.ConvShape

	turnArbiter        *turnArbiter
	waitSnapshotSendMu sync.Mutex
	restoreParts       waitRestoreAssembler

	runtimeVersion string
	onLocalResult  func(wire.AgentRuntimeKeyLocalState)

	identity             dshIdentity
	id, workspace, runID string
	lifecycleRunID       string
	agent                string
	requestID            string
	clock                dshClock
	initialClass         string // 首条改走送达时它的类别，起会话时定下
	log                  *zap.Logger
	ledgerDir            string
	handshakeTimeout     time.Duration
	mcpServers           any
	mcpDeclared          []wire.SessionMCPListingServer
	appMCPUnavailable    bool
	saveLedger           func(dir string, l deliveryLedger) error
	hooks                dshHooks
	rec                  *dshRecorder
	cmd                  *exec.Cmd
	peer                 *acp.Peer
	processDone          chan struct{}
	rawEmit              adapter.Emit
	rawEmitTimed         func(wire.Frame, string) emitTiming

	// 上行门：关闭后一律丢弃。emit 持读锁，close 持写锁，所以 close 返回之后不会再有帧在途。
	outMu     sync.RWMutex
	outClosed bool

	configMu      sync.Mutex
	configuring   bool
	configOptions []dshConfigOption
	config        map[string]string
	onConfig      func(model, effort string, effortAbsent bool)
	// imageAdvertised：握手时 DSH 声明的 promptCapabilities.image——这条连接本身收不收图片块。
	// 声明为否时发图片块会被整条拒绝（-32602），连文字都送不到；见 acp_image.go。
	imageAdvertised   bool
	imageModel        string
	lastSavedModel    string
	mu                sync.Mutex
	state             dshState
	upgradeStopped    bool // old instance is quiesced; its durable resume snapshot is frozen
	agentID           string
	nativeIDs         []string
	dshUsageBase      map[string]wire.Usage // DSH：每个原生会话 id 认下时的累计用量（基线），见 acp_usage_dsh.go
	lastPlanSig       string
	led               deliveryLedger
	fifo              []*deliveryItem
	inflight          *deliveryItem // FIFO slot; turnPrompts owns the active ACP requests
	sendNowMode       string
	turnPrompts       []*deliveryItem
	held              []*deliveryItem
	steerCap          bool          // the peer declared _meta["kite.steer"] at initialize
	steering          *deliveryItem // taken from held and offered to the running turn
	steerSettle       dshTimer
	forceTimer        dshTimer
	forceReply        func(result string)
	unconfirmedJoin   *deliveryItem
	permRespPending   int
	stopRequested     bool
	forcePending      bool
	lane              writeLane
	turnSeq           int
	resumed           bool
	resumeMethod      string
	replSeq           int
	turn              *dshTurn
	waits             map[string]*dshWait
	permissionClasses map[string]bool
	permissionTools   map[string]string
	asks              []dshAskRecord
	waitDone          map[string]struct{} // 已经答过或撤回的 wait（后到的入口据此得到 answer_taken，而不是「不存在」）
	// recovered 是上一个对象留下的、要在握手成功后对 relay 回报的 uncertain
	recovered []wire.TermDelivered

	// Durable projection history sequence.
	seq int64

	// 取消计时
	cancelKill dshTimer
	// 助手正文：filteredText 是到目前为止放行的全文，按时间合批进投影
	text        dshTextState
	thought     dshTextState
	textPump    *secretOutputPump
	thoughtPump *secretOutputPump
	// toolPumps：每个工具调用编号一个流式过滤泵（E7）。工具输出可能分多块上报，
	// 逐块遮会在块边界漏掉值；按工具调用编号攒成一条流再遮。
	toolPumps        map[string]*acpToolPump
	toolOutcomes     map[string]*acpToolOutcome
	toolOutcomeOrder []string
	patchBytes       int64

	proj *convproj.Projection

	// relay 受理答复并建送达行；nil 时只更新题目状态供展示。
	onAskAnswered func(waitID string, optionIDs []string) error

	closeCode string
	doneOnce  sync.Once
	// handshakeAt 是握手完成（进入 idle）的时刻，关闭诊断据此算「距握手多少毫秒」（rc6 P57）。
	handshakeAt time.Time

	// R3 升级排空（dsh_upgrade_drain.go）：hold / frozen 是标志位，不是跨步持有的锁。
	upgradeHold        bool
	upgradeFrozen      bool
	retainWaitsOnClose bool
	closeResumable     bool
	doneFrame          wire.Frame
	doneCommitted      bool
	emitTerminal       func(wire.Frame) bool
	recordUpload       RecordUploader
	convStream         *convStream
	machineID          string
}

type dshTurn struct {
	lastSuccess  uint64
	usage        *wire.Usage
	stopReason   string
	promptError  *acp.Error
	rpcFailure   *wire.TurnFailure // J13 original RPC envelope, retained only for unknown-error handoff
	runID        string            // captured at open; a late callback cannot borrow the next run
	key          string
	item         *deliveryItem
	userID       string
	user         dshHistoryFact
	message      []rune
	messageSpace bool
	errorCode    string
	failure      *wire.TurnFailure
}

type dshTextState struct {
	id      string
	acc     string
	dirty   bool
	timer   dshTimer
	counter int
}

func newACPSession(o dshOptions) *acpSession {
	if o.Clock == nil {
		o.Clock = realDSHClock{}
	}
	if o.Log == nil {
		o.Log = zap.NewNop()
	}
	if o.SaveLedger == nil {
		o.SaveLedger = saveDeliveryLedger
	}
	if o.HandshakeTimeout == 0 {
		o.HandshakeTimeout = acpHandshakeTimeout
	}
	dshOptionDefaults(&o)
	s := &acpSession{
		vendor: o.Vendor, profile: o.Profile, authKeyPresent: o.AuthKeyPresent,
		identity: o.Identity, id: o.SessionID, workspace: o.Workspace, agent: o.Agent, requestID: o.RequestID, clock: o.Clock, log: o.Log,
		ledgerDir: o.LedgerDir, handshakeTimeout: o.HandshakeTimeout, mcpServers: o.MCPServers,
		mcpDeclared: o.MCPDeclared, appMCPUnavailable: o.AppMCPUnavailable,
		saveLedger: o.SaveLedger, hooks: o.Hooks, keyOn: o.ModelKeyOn, cmd: o.Cmd, peer: o.Peer, rawEmit: o.Emit, rawEmitTimed: o.EmitTimed,
		processDone: make(chan struct{}), state: dshStarting, emitTerminal: o.EmitTerminal,
		recordUpload: o.RecordUpload, machineID: o.MachineID, convStream: o.ConvStream,
		noteConvShape: o.NoteConvShape, ignoredSent: make(map[string]int),
		waits: map[string]*dshWait{}, permissionClasses: map[string]bool{}, permissionTools: map[string]string{},
		toolPumps: map[string]*acpToolPump{},
	}
	s.config = map[string]string{}
	if s.emitTerminal == nil {
		s.emitTerminal = func(f wire.Frame) bool { s.out(f); return true }
	}
	s.runID = newDSHRunID(o.Clock.Now())
	s.rec = newDSHRecorder(o.RecordsDir, o.SessionID)
	opt := convproj.Options{
		SessionID: o.SessionID, Cwd: o.Workspace, Vendor: acpProjectionVendor, ReportFrom: o.Clock.Now().UnixMilli(),
		Mask: convMaskBeforeClip, Sink: s.onConvDelta, TurnSink: s.onConvTurn,
	}
	if s.convStream != nil {
		s.convStream.options(&opt)
		opt.IngestItem = func(it wire.ConvItem) bool {
			return !strings.HasPrefix(it.ID, o.SessionID+":acp-replay:")
		}
	}
	s.proj = convproj.New(opt)
	s.textPump = newSecretOutputPump(o.SessionID, secretExitDSH, secretStreamIdleFlush, func(out filteredOutput) { s.onAgentText(string(out.Bytes())) })
	s.thoughtPump = newSecretOutputPump(o.SessionID, secretExitDSH, secretStreamIdleFlush, func(out filteredOutput) { s.onThought(string(out.Bytes())) })
	return s
}

var dshRunSeq atomic.Int64

func newDSHRunID(now time.Time) string {
	return "r" + strconv.FormatInt(now.UnixMilli(), 36) + "-" + strconv.FormatInt(dshRunSeq.Add(1), 36)
}

// ── 上行 ───────────────────────────────────────────────────────────────────────

// out 是对象唯一的上行入口。关闭之后什么都不发（迟到的 goroutine 收尾、晚到的 update 都在这里被吸收）。
func (s *acpSession) out(f wire.Frame) {
	s.outMu.RLock()
	defer s.outMu.RUnlock()
	if s.outClosed || s.rawEmit == nil {
		return
	}
	s.rawEmit(f)
}

func (s *acpSession) outFrame(t wire.Type, v any) {
	if f, err := wire.NewFrame(t, v); err == nil {
		s.out(f)
	}
}

// outConv uses the common queue guard for snapshots sent through RelayLink.
func (s *acpSession) outConv(t wire.Type, v any) emitTiming {
	start := time.Now()
	f, err := wire.NewFrame(t, v)
	marshal := time.Since(start)
	if err != nil {
		return emitTiming{status: -1, marshal: marshal}
	}
	if s.rawEmitTimed != nil {
		s.outMu.RLock()
		defer s.outMu.RUnlock()
		if s.outClosed {
			return emitTiming{status: -1, marshal: marshal}
		}
		timing := s.rawEmitTimed(f, secretExitScreen)
		timing.marshal = marshal
		return timing
	}
	start = time.Now()
	f = secretEgressFrame(f, secretExitScreen)
	guard := time.Since(start)
	s.out(f)
	return emitTiming{status: -1, bytes: len(f.Payload), guard: guard, marshal: marshal}
}

func (s *acpSession) nativeSessionIDs() (vendor, workspace string, ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vendor, s.workspace, append(slices.Clone(s.nativeIDs), s.agentID)
}

func (s *acpSession) EditPatch(actionID string, index int) (path, patch, reason string) {
	return s.proj.EditPatch(actionID, index)
}

// A requested edit reply still has to reach the relay if the session closes while it is being read.
func (s *acpSession) emitConvFrame(t wire.Type, v any) {
	if f, err := wire.NewFrame(t, v); err == nil && s.rawEmit != nil {
		if s.rawEmitTimed != nil {
			s.rawEmitTimed(f, secretExitScreen)
			return
		}
		s.rawEmit(secretEgressFrame(f, secretExitScreen))
	}
}

func (s *acpSession) onConvDelta(d wire.ConvDelta) {
	if !s.restoreReplaying.Load() {
		s.outConv(wire.TypeConvEvent, d)
	}
}

func (s *acpSession) onConvTurn(t wire.ConvTurn) {
	if !s.restoreReplaying.Load() {
		s.outConv(wire.TypeConvTurn, t)
	}
}

// closeOut 在发出最后一帧之后关门。
func (s *acpSession) closeOutWith(last *wire.Frame) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if s.outClosed {
		return
	}
	if last != nil && s.rawEmit != nil {
		s.rawEmit(*last)
	}
	s.outClosed = true
}

// emitConvSnapshot 回应 relay 转来的取快照请求（先过出口遮罩）。
func (s *acpSession) emitConvSnapshot(req wire.ConvSnapshotRequest) {
	s.restoreCommonWaits(req.RestoredWaits)
	req.SessionID = s.id
	route, through := s.convStream.tailRoute(req)
	if route == tailBusy {
		if f, ok := snapshotBusyFrame(req); ok {
			s.out(f)
			return
		}
	}
	start := time.Now()
	snap := s.snapshotDSHAt(req, route, through)
	built := time.Now()
	timing := s.outConv(wire.TypeConvSnapshot, snap)
	logConvSnapshot(s.log, s.id, req, snap, built.Sub(start), time.Since(built), timing)
}

func (s *acpSession) emitDelivered(res wire.TermDelivered) { s.outFrame(wire.TypeTermDelivered, res) }

// ── adapter.Session ───────────────────────────────────────────────────────────

func (s *acpSession) ID() string { return s.id }

// Run 等对象的进程退出，并在退出时发 SessionDone（closed 门在它之后关）。
func (s *acpSession) Run() {
	<-s.processDone
}

// Prompt 是旧的 adapter 入口：DSH 的送达走 term.deliver，不走这里。
var errDeliveryRequired = errors.New("delivery_required")

func (s *acpSession) Prompt(wire.SessionPrompt) error {
	s.outFrame(wire.TypeSessionError, wire.SessionError{SessionID: s.id, Code: "delivery_required"})
	return errDeliveryRequired
}

func (s *acpSession) AnswerQuestion(wire.QuestionAnswer) error { return nil }

// Stop 只中断当前这一轮（不杀进程）。
func (s *acpSession) Stop() error { return s.Cancel() }

// Close 终结对象并结束子进程。
func (s *acpSession) Close() error {
	s.mu.Lock()
	s.closeLocked(dshCloseViaClose, "closed", s.closedMessage(), nil)
	s.mu.Unlock()
	s.killProcess()
	return nil
}

// ForceKill stops the process for daemon upgrade without ending the logical
// session. The old object rejects late callbacks; its state and ledger stay
// available to the next instance, including unanswered asks.
func (s *acpSession) ForceKill() error {
	s.mu.Lock()
	if s.state != dshClosed {
		s.upgradeStopped = true
		s.state = dshClosed
		if s.cancelKill != nil {
			s.cancelKill.Stop()
		}
		if s.text.timer != nil {
			s.text.timer.Stop()
		}
		s.closeDeliveryPromptsLocked()
		for _, it := range s.fifo {
			if it.timer != nil {
				it.timer.Stop()
			}
		}
		s.fifo, s.inflight, s.turn = nil, nil, nil
		s.clearToolOutcomesLocked()
	}
	s.mu.Unlock()
	// Upgrade has no terminal session or ask-withdrawal event.
	s.closeOutWith(nil)
	if s.cmd != nil {
		select {
		case <-s.processDone:
		default:
			killProcGroup(s.cmd)
		}
	}
	s.killProcess()
	if s.textPump != nil {
		s.textPump.Close()
	}
	if s.thoughtPump != nil {
		s.thoughtPump.Close()
	}
	if s.cmd == nil {
		s.markProcessDone()
	}
	return nil
}

func (s *acpSession) killProcess() {
	if s.peer != nil {
		_ = s.peer.Close()
	}
	if s.cmd != nil {
		select {
		case <-s.processDone:
		case <-time.After(2 * time.Second):
			killProcGroup(s.cmd)
			select {
			case <-s.processDone:
			case <-time.After(2 * time.Second):
				s.log.Error("DSH ACP process group did not reap after kill", zap.String("session", s.id))
			}
		}
	}
}

var _ adapter.Session = (*acpSession)(nil)
var _ forceKiller = (*acpSession)(nil)

// ── 握手 ──────────────────────────────────────────────────────────────────────

type acpHandshakeError struct {
	cause   error
	message string
}

func (e acpHandshakeError) Error() string { return e.message }
func (e acpHandshakeError) Unwrap() error { return e.cause }

// handshakeContext bounds the handshake; a negative timeout leaves the deadline to parent.
func (s *acpSession) handshakeContext(parent context.Context) (context.Context, context.CancelFunc) {
	if s.handshakeTimeout < 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, s.handshakeTimeout)
}

// The peer must initialize and create or restore a session before accepting prompts.
func (s *acpSession) handshake(parent context.Context, resumeID string) error {
	ctx, cancel := s.handshakeContext(parent)
	defer cancel()
	go s.watchPeer()
	fail := func(code string, err error) error {
		if s.profile.startManaged == nil {
			err = acpHandshakeError{cause: err, message: secretText(s.id, err.Error())}
		}
		s.mu.Lock()
		s.closeLocked(dshCloseViaHandshake, code, err.Error(), err)
		s.mu.Unlock()
		return err
	}
	var initialized struct {
		ProtocolVersion int `json:"protocolVersion"`
		AgentInfo       struct {
			Version string `json:"version"`
		} `json:"agentInfo"`
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
		AgentCapabilities struct {
			LoadSession         bool `json:"loadSession"`
			SessionCapabilities struct {
				Resume json.RawMessage `json:"resume"`
			} `json:"sessionCapabilities"`
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
			Meta struct {
				Steer int `json:"kite.steer"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
	}
	if err := s.peer.Call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]string{"name": "kite-daemon", "version": "0.26.8"},
	}, &initialized); err != nil {
		return fail(s.handshakeCode(err), fmt.Errorf("initialize: %w", err))
	}
	if initialized.ProtocolVersion != 1 {
		return fail("handshake_failed", fmt.Errorf("unsupported ACP protocol %d", initialized.ProtocolVersion))
	}
	s.permissionCLIVersion = permissionCLIVersion(initialized.AgentInfo.Version)
	if s.authKeyPresent && s.profile.authMethod != "" {
		for _, method := range initialized.AuthMethods {
			if method.ID != s.profile.authMethod {
				continue
			}
			if err := s.peer.Call(ctx, "authenticate", map[string]string{"methodId": method.ID}, nil); err != nil {
				return fail(s.handshakeCode(err), fmt.Errorf("authenticate: %w", err))
			}
			break
		}
	}
	servers := s.mcpServers
	if servers == nil {
		servers = []any{}
	}
	resumeMethod := "session/resume"
	if s.profile.startManaged == nil {
		advertised := string(initialized.AgentCapabilities.SessionCapabilities.Resume)
		canResume := s.profile.resume&acpResumeSession != 0 && advertised != "" && advertised != "null" && advertised != "false"
		canLoad := s.profile.resume&acpLoadSession != 0 && initialized.AgentCapabilities.LoadSession
		switch {
		case canResume:
		case canLoad:
			resumeMethod = "session/load"
		default:
			resumeMethod = ""
		}
	}
	var created dshConfigResult
	form := s.profile.permissions[s.identity.PermissionMode]
	create := func(method string, params map[string]any) error {
		if len(form.sessionMeta) == 0 {
			return s.peer.Call(ctx, method, params, &created)
		}
		params["_meta"] = form.sessionMeta
		err := s.peer.Call(ctx, method, params, &created)
		var refused *acp.Error
		if !errors.As(err, &refused) || ctx.Err() != nil {
			return err
		}
		delete(params, "_meta")
		created = dshConfigResult{}
		if err = s.peer.Call(ctx, method, params, &created); err == nil {
			s.permissionMetaRejected = true
		}
		return err
	}
	if resumeID != "" {
		if resumeMethod == "" {
			return fail("not_resumable", errors.New("ACP peer did not advertise an allowed resume method"))
		}
		if resumeMethod == "session/load" {
			s.restoreReplaying.Store(true)
			s.proj.Replaying(true)
		}
		err := create(resumeMethod, map[string]any{"sessionId": resumeID, "cwd": s.workspace, "mcpServers": servers})
		if resumeMethod == "session/load" {
			s.flushOutputPumps()
			s.proj.Replaying(false)
			s.restoreReplaying.Store(false)
		}
		if err != nil {
			return fail(s.handshakeCode(err), fmt.Errorf("%s: %w", resumeMethod, err))
		}
		if created.SessionID != "" && created.SessionID != resumeID {
			return fail("not_resumable", errors.New("ACP peer returned a different sessionId while resuming"))
		}
		created.SessionID = resumeID
	} else {
		if err := create("session/new", map[string]any{"cwd": s.workspace, "mcpServers": servers}); err != nil {
			return fail(s.handshakeCode(err), fmt.Errorf("session/new: %w", err))
		}
		if created.SessionID == "" {
			return fail("handshake_failed", errors.New("session/new returned an empty sessionId"))
		}
	}
	options, permissionErr := s.profile.applyPermission(ctx, s.peer, created.SessionID, form)
	s.permissionUnapplied = permissionErr != nil
	if len(options) != 0 {
		created.ConfigOptions = options
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return errDSHClosed
	}
	s.agentID = created.SessionID
	s.sendNowMode = s.profile.sendNowAt(initialized.AgentInfo.Version)
	s.steerCap = initialized.AgentCapabilities.Meta.Steer == 1
	s.rememberNativeIDLocked(s.agentID)
	s.resumed = resumeID != ""
	s.resumeMethod = resumeMethod
	s.setConfigEchoLocked(created.ConfigOptions)
	s.imageAdvertised = initialized.AgentCapabilities.PromptCapabilities.Image
	s.imageModel = s.modelNativeLocked()
	s.state = dshIdle
	s.handshakeAt = s.clock.Now()
	s.proj.SetCommands(s.commandsLocked())
	s.rec.add(s.clock.Now(), "session", map[string]any{"runId": s.runID, "nativeId": s.agentID, "resumed": resumeID != ""})
	s.saveStateLocked()
	s.pumpLocked()
	return nil
}

func (s *acpSession) handshakeCode(err error) string {
	var response *acp.Error
	if s.profile.startManaged == nil && errors.As(err, &response) && response.Code == -32000 {
		return "agent_login_required"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "handshake_timeout"
	}
	return "handshake_failed"
}

// announceRecovered 把上一个对象留下的 uncertain 对 relay 回报一次（握手成功、登记之后）。
func (s *acpSession) announceRecovered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	recovered := s.recovered
	s.recovered = nil
	for _, r := range recovered {
		s.emitDelivered(r)
	}
}

// watchPeer 在 ACP 对端断开（管道 EOF / 子进程退出）时关闭对象。
func (s *acpSession) watchPeer() {
	if s.peer == nil {
		return
	}
	<-s.peer.Done()
	s.mu.Lock()
	s.closeLocked(dshCloseViaPeerDone, "closed", s.closedMessage(), nil)
	s.mu.Unlock()
}

// ── Session operations ─────────────────────────────────────────────────────────

func (s *acpSession) turnRunningLocked() bool {
	return s.state == dshRunning || s.state == dshCancelling || s.inflight != nil
}

// SetConfig 是 /model、/effort：只在两轮之间生效。
func (s *acpSession) SetConfig(id, value string) error {
	switch id {
	case dshOptModel:
		return s.configure(value, "")
	case dshOptEffort:
		return s.configure("", value)
	default:
		return errors.New("dsh: unsupported config option")
	}
}

func (s *acpSession) rememberNativeIDLocked(id string) {
	if id == "" {
		return
	}
	if i := slices.Index(s.nativeIDs, id); i >= 0 {
		s.nativeIDs = slices.Delete(s.nativeIDs, i, i+1)
	}
	s.nativeIDs = append(s.nativeIDs, id)
	s.noteDSHUsageBaseLocked(id)
	const maxNativeIDs = 16
	if len(s.nativeIDs) > maxNativeIDs {
		s.nativeIDs = slices.Delete(s.nativeIDs, 0, len(s.nativeIDs)-maxNativeIDs)
	}
}

// Clear 是 /clear：开新的 ACP 会话（session/new），旧记录保留。
func (s *acpSession) Clear() error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.Lock()
	switch {
	case s.state == dshClosed:
		s.mu.Unlock()
		return errDSHClosed
	case s.turnRunningLocked():
		s.mu.Unlock()
		return errDSHTurnRunning
	case s.state != dshIdle:
		s.mu.Unlock()
		return errors.New("dsh: session not ready")
	}
	s.configuring = true
	s.mu.Unlock()
	defer s.finishConfig()
	var created dshConfigResult
	servers := s.mcpServers
	if servers == nil {
		servers = []any{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.peer.Call(ctx, "session/new", map[string]any{"cwd": s.workspace, "mcpServers": servers}, &created); err != nil {
		return err
	}
	if created.SessionID == "" {
		return errors.New("session/new returned an empty sessionId")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return errDSHClosed
	}
	s.agentID = created.SessionID
	s.rememberNativeIDLocked(s.agentID)
	s.configOptions, s.config = nil, map[string]string{}
	s.setConfigEchoLocked(created.ConfigOptions)
	s.rec.add(s.clock.Now(), "session", map[string]any{"runId": s.runID, "nativeId": s.agentID, "cleared": true})
	s.saveStateLocked()
	return nil
}

// Exit 是 /exit：等同用户关闭。
func (s *acpSession) Exit() error { return s.Close() }

// ── 关闭 ──────────────────────────────────────────────────────────────────────

// closeLocked 把对象带进 closed（吸收态）：未决送达判 uncertain、没写出的 relay 送达判 not_sent、撤回所有等待、
// 发 SessionDone，然后关上行门。可重复调用，只有第一次生效。调用时持 mu。
// via 说明关闭来自哪条路径（dshCloseVia*），只进诊断日志。
func (s *acpSession) closeLocked(via, code, message string, cause error) {
	if s.state == dshClosed {
		return
	}
	// Flush while the turn and output gate still exist. Pump callbacks take mu.
	s.mu.Unlock()
	if s.textPump != nil {
		s.textPump.Close()
	}
	if s.thoughtPump != nil {
		s.thoughtPump.Close()
	}
	s.closeToolPumps()
	s.mu.Lock()
	if s.state == dshClosed {
		return
	}
	// 只有真正生效的那次记诊断（上面放锁冲刷时可能有并发的关闭在等）。
	s.logCloseLocked(via, code, message, cause)

	deferred := s.terminalOwner.CompareAndSwap(acpTerminalDeferred, acpTerminalClosedDeferred)
	if deferred {
		s.deferredCloseMessage = message
	}
	s.state = dshClosed
	s.closeCode = code
	s.clearToolOutcomesLocked()
	if s.cancelKill != nil {
		s.cancelKill.Stop()
	}
	now := s.clock.Now()
	// 送达：可能已经写出的一律 uncertain（不重发）；没写出的 relay 送达能证明没发出；REPL 本地的留在账本里，续接后接着发。
	s.closeDeliveryPromptsLocked()
	for _, it := range s.fifo {
		if it.timer != nil {
			it.timer.Stop()
		}
		if it.repl {
			continue
		}
		s.finishItemLocked(it, wire.DeliverFailed, wire.DeliverReasonNotSent, true)
	}
	s.fifo = nil
	// 升级排空要把未答的提问带过升级（relay 据 session.done 置 CarryOpen），所以这条路径不撤回它们。
	if !s.retainWaitsOnClose {
		s.cancelWaitsLocked()
		s.withdrawAsksLocked()
	}
	s.text.dirty = false
	if s.text.timer != nil {
		s.text.timer.Stop()
	}
	s.rec.add(now, "closed", map[string]any{"code": code})
	// The relay only offers manual resume when the persisted ACP identity is usable.
	// A failed state write must not claim that the conversation can be resumed.
	var resumable bool
	var resumeWorkspace string
	if !deferred {
		s.saveStateLocked()
		resumeState, resumeErr := loadDSHState(s.ledgerDir)
		if resumeErr == nil {
			resumeWorkspace = resumeState.Workspace
		}
		resumable = resumeErr == nil && !resumeState.ClosedAt.IsZero() && s.agentID != "" && resumeState.NativeID == s.agentID && resumeState.Workspace != "" && resumeState.RunID == s.runID
		resumable = resumable && (s.profile.startManaged != nil || s.resumeMethod != "")
	}
	s.closeResumable = resumable
	// 投影：开着的一轮记 ended。这一步的帧还在门里，要在门关上之前发。
	if s.turn != nil {
		s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryTurnClose, TurnID: s.turn.key, TurnState: wire.ConvTurnEnded, At: now.UnixMilli()})
	}
	s.turn = nil
	proj := s.proj
	// 先放行投影（它自己的 Sink 会走 out），再发 SessionDone 并关门。
	s.mu.Unlock()
	proj.DSHProcessExited(now.UnixMilli())
	queued := s.convStream.end(now.UnixMilli(), wire.ConvRecordOutcome{Code: code}, true)
	s.convStream.wakeDeferredResync()
	if !queued && s.recordUpload != nil {
		if gz := buildRecordPayload(proj, convproj.RecordOptions{
			MachineID: s.machineID,
			Vendor:    acpProjectionVendor,
			Workspace: resumeWorkspace,
			EndedAt:   now.UnixMilli(),
			Complete:  true,
		}, false); len(gz) > 0 {
			sid, upload := s.id, s.recordUpload
			go func() {
				if err := upload(sid, gz); err != nil {
					s.log.Warn("会话记录上行 relay 失败", zap.String("session", sid), zap.Error(err))
				}
			}()
		}
	}
	if s.textPump != nil {
		s.textPump.Close()
	}
	done, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: s.id, RunID: s.lifecycleRunID, Code: code, Message: message, Resumable: resumable})
	upgradeDone, upgradeCommitted := err == nil && code == wire.DSRErrorDaemonUpgrading, false
	switch {
	case deferred:
		s.closeOutWith(nil)
	case upgradeDone:
		// 升级排空的结束事实必须先可靠落盘；没落盘成功的由 PublishDone 重发同一帧。
		upgradeCommitted = s.emitTerminal(done)
		s.closeOutWith(nil)
	case err == nil:
		s.closeOutWith(&done)
	default:
		s.closeOutWith(nil)
	}
	s.mu.Lock()
	if upgradeDone {
		s.doneFrame, s.doneCommitted = done, upgradeCommitted
	}
	if s.cmd == nil {
		s.markProcessDone() // 没有真进程（测试里的进程内对端）：对象关闭就等于「进程」结束
	}
}

// 关闭路径（诊断用）：同一个 code=closed 可能来自用户关闭、对端管道结束或进程退出，日志靠它分开（rc6 P57）。
const (
	dshCloseViaClose      = "close"          // Close / Exit：用户或 relay 关闭、启动后半段失败
	dshCloseViaHandshake  = "handshake"      // 握手失败
	dshCloseViaPeerDone   = "peer_done"      // ACP 对端 Done（读循环结束或本端 Peer.Close）
	dshCloseViaDisconnect = "acp_disconnect" // 读循环返回之后的收尾
	dshCloseViaExit       = "process_exit"   // 子进程退出
	dshCloseViaWrite      = "write_failed"
	dshCloseViaStale      = "agent_session_gone"
	dshCloseViaCancel     = "cancel_timeout"
	dshCloseViaUpgrade    = "upgrade_drain"
)

// logCloseLocked 在 closeLocked 第一次生效时记一条诊断：code、message、cause、来自哪条路径、当时状态、距握手完成多少毫秒。
func (s *acpSession) logCloseLocked(via, code, message string, cause error) {
	sinceHandshake := int64(-1)
	if !s.handshakeAt.IsZero() {
		sinceHandshake = s.clock.Now().Sub(s.handshakeAt).Milliseconds()
	}
	causeText := ""
	if cause != nil {
		causeText = cause.Error()
	}
	s.log.Info("DSH 会话关闭", zap.String("session", s.id), zap.String("via", via), zap.String("code", code),
		zap.String("message", message), zap.String("cause", causeText), zap.String("state", s.state.String()),
		zap.Bool("inflight", s.inflight != nil), zap.Int64("sinceHandshakeMs", sinceHandshake))
}

// peerRecentMethods 是 ACP 对端最近几帧的方法名（不含内容），进程退出日志带上它。
func (s *acpSession) peerRecentMethods() []string {
	if s.peer == nil {
		return nil
	}
	return s.peer.RecentMethods()
}

// markProcessDone 在子进程退出（cmd.Wait 返回）时调用，也由没有真进程的对象在关闭时调用。可重复调用。
func (s *acpSession) markProcessDone() { s.doneOnce.Do(func() { close(s.processDone) }) }

func (s *acpSession) exitCode() int {
	if s.cmd != nil && s.cmd.ProcessState != nil {
		return s.cmd.ProcessState.ExitCode()
	}
	return -1
}

// onProcessExit 是子进程退出后的收尾：对象还没关就按退出方式关掉（带退出错误）。
func (s *acpSession) closedMessage() string {
	if vendor, ok := wire.VendorSpecByName(s.vendor); ok {
		return agenttext.T(agenttext.ZH, "acp.closed_named", agenttext.P{"agent": vendor.Display})
	}
	return agenttext.T(agenttext.ZH, "acp.closed", nil)
}

func (s *acpSession) onProcessExit(waitErr error) {
	code, message := "closed", s.closedMessage()
	if waitErr != nil {
		code, message = "exit_error", agenttext.T(agenttext.ZH, "acp.exited", nil)
	}
	s.mu.Lock()
	s.closeLocked(dshCloseViaExit, code, message, waitErr)
	s.mu.Unlock()
}

// A broken ACP stream cannot carry another turn even if the child is still alive.
// Close the logical session first; reap the child separately from the read loop.
func (s *acpSession) onACPDisconnect() {
	s.mu.Lock()
	wasOpen := s.state != dshClosed
	s.closeLocked(dshCloseViaDisconnect, "exit_error", agenttext.T(agenttext.ZH, "acp.disconnected", nil), nil)
	s.mu.Unlock()
	if wasOpen {
		go s.killProcess()
	}
}

func (s *acpSession) serveACP(ctx context.Context) {
	err := s.peer.Serve(ctx)
	result := "eof"
	if err != nil {
		result = err.Error()
		if s.profile.startManaged == nil {
			result = secretText(s.id, result)
			s.log.Warn("ACP peer disconnected", zap.String("session", s.id), zap.String("error", result))
		} else {
			s.log.Warn("DSH ACP peer 退出", zap.String("session", s.id), zap.Error(err))
		}
	}
	ctxErr := ""
	if ctx.Err() != nil {
		ctxErr = ctx.Err().Error()
	}
	s.log.Info("DSH ACP 读循环返回", zap.String("session", s.id), zap.String("result", result), zap.String("ctxErr", ctxErr),
		zap.Strings("recentMethods", s.peerRecentMethods()))
	s.onACPDisconnect()
}

func (s *acpSession) snapshotDSH(req wire.ConvSnapshotRequest) wire.ConvSnapshot {
	route, through := s.convStream.tailRoute(req)
	return s.snapshotDSHAt(req, route, through)
}

// snapshotDSHAt 按已经定好的去向取快照。
func (s *acpSession) snapshotDSHAt(req wire.ConvSnapshotRequest, route tailAnswer, through int64) wire.ConvSnapshot {
	var snapshot wire.ConvSnapshot
	// 对话已入库时网页先读库里的首屏，再向电脑要尾巴：只回入库位置之后的条目与进行中层。
	if route == tailPage {
		snapshot = s.proj.TailSnapshot(req, through)
	} else {
		snapshot = s.proj.Snapshot(req)
	}
	for i := range snapshot.Items {
		// E7：快照是回到上下文与网页的出口，先过密钥守卫，再走通用脱敏。
		text := secretEgressText(s.id, []byte(snapshot.Items[i].Text), secretExitDSH)
		snapshot.Items[i].Text = string(redact.Terminal(text))
	}
	return snapshot
}

// modelNativeLocked 是会话当前模型的原生值（ACP 选项里的 currentValue）；调用方持 s.mu。
func (s *acpSession) modelNativeLocked() string {
	for _, option := range s.configOptions {
		if option.ID == dshOptModel {
			return option.CurrentValue
		}
	}
	return ""
}

func (s *acpSession) commands() []wire.ConvCommand {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commandsLocked()
}

func (s *acpSession) commandsLocked() []wire.ConvCommand {
	if !s.isDSH() || s.handshakeAt.IsZero() {
		return nil
	}
	return []wire.ConvCommand{{Name: "mcp", ArgsHint: "server_name"}}
}
