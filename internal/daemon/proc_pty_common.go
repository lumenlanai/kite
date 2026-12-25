package daemon

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/lib/termsnap"

	vt "github.com/charmbracelet/x/vt"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/kit/termmark"
	"github.com/lumenlanai/kite/wire"
)

// ── 真 TUI 进 PTY 的 OS 无关上层逻辑────────────
//
// 本文件无构建标签：把「输出泵合批 + scrollback ring + emit + 文件附件 + 中断/关闭语义」抽成 OS 无关
// 实现，Unix（creack/pty，proc_pty.go）与 Windows（ConPTY，proc_pty_windows.go）共用同一 ptySession，
// 各平台共用上层会话逻辑，只有 ptyBackend 按平台实现。

// ptyBackend 是「真 PTY 承载」的 OS 特定底层：Unix=creack/pty ptmx + 进程组；
// Windows=ConPTY 伪控制台 + 管道。ptySession 经此接口读写字节 / 调尺寸 / 终结，不直接碰平台原语。
type ptyBackend interface {
	// Read 读 PTY 渲染好的输出字节（阻塞，EOF=进程退出 / 已关闭）。
	Read(p []byte) (int, error)
	// Write 把按键 / 粘贴字节写进 PTY 输入。
	Write(p []byte) (int, error)
	// Resize 调 PTY 窗口尺寸（触发 agent TUI 重排）。
	Resize(cols, rows uint16) error
	// Close 终结会话：杀进程（组）+ 关句柄；幂等。带平台各自的「宽限期后强杀」语义。
	Close() error
	// ForceKill 同步、即时强杀整个进程（组/树），无 SIGTERM 宽限、无异步 goroutine
	// daemon 自更新 os.Exit 前的最后一道收口——Close 的 SIGKILL 兜底
	// 推在等 3s 宽限的 goroutine 里，会被随即而来的 os.Exit 摧毁 → 孤儿残留。ForceKill 直接组杀
	// （Unix `kill(-pid, SIGKILL)` / Windows `TerminateJobObject`），返回即已发出致命信号。幂等。
	ForceKill() error
	// Wait 阻塞至子进程退出并 reap（避免僵尸）；Run 收尾调一次。
	Wait() error
}

type stopArm struct {
	turnID string
	seq    uint64
}

// ptySession 是 termSession 的真实现：裸 agent bin 跑进 PTY，输出泵成 term.output 上行、
// 下行 term.input 字节写回 PTY。挂回 ProcSupervisor.sessions 复用生命周期：
// Stop = 写 TUI 原生中断键（Esc，非 Ctrl-C，按 vendor 经 ttySpec）中断当前 turn、进程存活；
// Close = backend.Close（杀进程组 + 关句柄，不可续）。
func (s *ptySession) foregroundBusy() (bool, bool) {
	p, ok := s.backend().(interface{ foregroundBusy() (bool, bool) })
	if !ok {
		return false, false
	}
	return p.foregroundBusy()
}

type ptySession struct {
	terminalMarks *termmark.Tracker                // set before Run; only the PTY output loop uses it
	lastCommand   atomic.Pointer[wire.LastCommand] // last published state for daemon hello

	restartMu           sync.Mutex
	replacement         atomic.Pointer[ptyBackendRef]
	launchAttempt       atomic.Pointer[ptyLaunchAttempt]
	programStatus       statusArbiter
	programStatusPrompt atomic.Pointer[string]
	startupFailure      atomic.Value

	// wakeup 记 Claude Code 定时唤醒（ScheduleWakeup）挂在哪一轮，见 pty_wakeup.go。
	wakeup wakeupLatch

	hookInterject  bool
	interjectInbox []wire.TermDeliver // guarded by deliveryMu

	resumed                     bool // selected native resume path, immutable after spawn
	shellMu                     sync.Mutex
	backgroundShells            int
	shellRunID, shellGeneration string
	lifecycleRunID              string
	// upgrade 是升级排空的记账（pty_upgrade_drain.go）；零值可用。
	upgrade ptyUpgradeState
	// Enabled only by the isolated network diagnostic test.
	diagnostic atomic.Pointer[ptyDiagnosticObserver]

	customInitialReady    atomic.Bool
	deliveryMu            sync.Mutex
	lastViewerInputAt     atomic.Int64   // terminal user activity, Unix milliseconds
	eraseRetries          map[string]int // 每条送达「回显对不上、删净重来」的次数（持 deliveryMu），超过上限回终态
	inputLock             termInputLock  // 送达事务持有期间缓冲观看者按键（term_input_lock.go）
	outputHold            atomic.Bool    // 锁期间不向观看者推画面；解锁时补发整屏
	heldOutput            atomic.Bool    // 锁期间确有画面被压住
	outputTick            chan struct{}  // 每次有新输出就放一个信号（容量 1，非阻塞），等待态据此重判，不轮询
	claudeUserStash       atomic.Bool    // Claude 的暂存槽此刻被占着（用户按过 ctrl+s，或送达事务占着）
	switchApproval        atomic.Pointer[switchApproval]
	owedDraft             atomic.Pointer[switchOwedDraft] // 换模型没能确认收尾、草稿还欠着没放回（term_switch_model.go）
	pairs                 pairBook                        // 等记录配对的送达（term_deliver_pair.go）
	pairer                deliveryPairer
	recordsRead           recordsReadLatch // 进程退出后记录读取器已退出（term_deliver_pair.go）
	startupPaste          *startupPaste    // 启动期贴进去、还没见到的正文（持 deliveryMu，term_deliver_startup.go）
	startupStopped        map[string]bool  // 贴过、但有人按过回车或分不清是谁的字：这几条不再贴（持 deliveryMu）
	startupInputSeen      bool             // 这个进程的输入框回显过云鸢贴的字（持 deliveryMu）
	viewerKeys            atomic.Uint64    // 观看者写进终端的次数（终端自动应答不算）
	viewerEnters          atomic.Uint64    // 其中带回车的次数
	nativeRolloutBound    atomic.Bool      // activity verified from the PTY process writable descriptors
	convSrcPath           atomic.Value     // string：对话投影现在读的记录文件，配对的偏移从它取
	subtask               subtaskState     // 子任务自己的过程（conv_subtask_process.go）
	instOnce              sync.Once
	inst                  string
	convMu                sync.Mutex // lock order: convMu -> emuMu; never held with supervisor.mu
	questionDrive         atomic.Pointer[askDriveControl]
	viewerInputSeq        atomic.Uint64
	menuAnswerMu          sync.Mutex // 一次只跑一个多步作答（自由输入 / 多选 / Chat）；持有期间不持 convMu 等屏幕
	convRelayMu           sync.Mutex
	convRelayStop         func()
	openCodeConv          *openCodeConvState
	convProj              *convproj.Projection // 原生记录的对话投影；没有可读记录的智能体为 nil
	convStream            *convStream
	convSubtaskMu         sync.Mutex
	convSubtaskPending    *wire.ConvSubtaskSummary
	convSubtaskTimer      *time.Timer
	convSubtaskGeneration uint64
	claudeTranscriptWake  chan struct{} // first-tool hook wakes the single transcript-tail owner
	convPairing           *convproj.Pairing
	convImages            convImageReferences
	convFeedMu            sync.Mutex      // 保护 convPending；不与 convMu 嵌套持有
	convPending           []convproj.Line // 读到、还没投影的记录行（含暂缓着的）
	convViewers           bool
	convSubscriptions     int
	convWatched           atomic.Bool                           // 有观看者或订阅者：变化帧才发
	convWaitID            string                                // 当前开着的审批卡（菜单编号）
	convWaitGone          time.Time                             // 菜单从屏幕上消失的起点，等记录给结果的宽限从这里算
	convWaitTimer         bool                                  // 宽限到点的重算已排（持 convMu）
	permWait              *permissionWait                       // 授权钩子正接着的确认（持 convMu，conv_permission_wait.go）
	permHeld              atomic.Bool                           // permWait 非空（屏幕菜单探测免锁读）
	permDropMu            sync.Mutex                            // 叶子锁，只护 permDrop
	permDrop              []string                              // 作答或收卡后才到、要整条丢弃的 blocked 事件号
	ask                   *askCard                              // 当前开着的提问卡（持 convMu）；终态只来自记录（conv_ask_card.go）
	askEnded              map[string]*askCard                   // 已到终态的提问卡，留 requestId 回执供重放（持 convMu）
	askOpen               atomic.Bool                           // 有一张开着的提问卡（deliveryBlocked 免锁读）
	askInfo               atomic.Pointer[wire.TermQuestionCard] // 提问卡此刻的状态摘要，随 term.questions 交给 relay
	askQuestionsSent      bool                                  // 已向 relay 发过这张卡的 term.questions（持 convMu）
	askQuestionsSig       string                                // 上次发出的 term.questions 原文（持 convMu），内容不变不重发
	stopArm               atomic.Pointer[stopArm]
	lastConvTurn          atomic.Pointer[wire.ConvTurn] // 最近一次上报的一轮边界；重连后重报（conv_reconnect_replay.go）
	convSignal            atomic.Pointer[convSignal]    // immutable native type/command commitment, cleared on input
	convSignalGeneration  atomic.Uint64
	convSignalObserver    func(*convSignal)         // recorder-only observer, installed before Run
	convHookObserver      func(tuiCompletionRecord) // recorder-only: every native hook record, installed before Run
	convVendor            string
	workspaceTrustAlert   atomic.Bool
	composerSeenReady     atomic.Bool // the composer has been ready once; trust screens are a startup state only
	sup                   *ProcSupervisor
	sessionID             string
	workspace             string  // 落 term.attach 上传文件用
	tty                   ttySpec // 该 vendor 的 TUI 差异：中断键 / 文件引用语法

	be ptyBackend // 平台底层（Unix ptmx / Windows ConPTY），

	// out 是密钥交付的过滤器 ③（secret_output.go）：Run 的 flush 在分叉之前把 pending 交给它（只有 Run 这一个
	// goroutine 用）。
	out *secretOutputFilter

	seq       atomic.Int64
	closeOnce sync.Once
	closed    atomic.Bool // 是否被主动 Close（kill）；区分 session.done 的 killed/exited

	// waitDone/waitOK 记 be.Wait（= cmd.Wait / 进程退出状态）的结果：Run 收尾在
	// emitDone 前写入，emitDone / spawnPTYSession 收尾 goroutine 经 cleanExit() 读。waitOK = Wait 返回 nil
	//（Unix/Windows 语义一致 = 退出码 0）；非零退出（段错 / OOM / 外部 kill -9）Wait 返回 ExitError → false。
	waitDone atomic.Bool
	waitOK   atomic.Bool
	// doneReported 在 session.done 已交给 relay 发送路径后置位。升级只能据此忽略 supervisor map 的
	// 收尾残项，避免在 waitDone 与终态上报之间的窄窗抢先退出 daemon、反而把 relay 留在 running。
	doneReported atomic.Bool
	// doneMu/doneEmitted 让 session.done 只报一次：Run 收尾与关闭看门弃置 Run（AbandonRun）可能都会去报。
	doneMu      sync.Mutex
	doneEmitted bool
	// finishRun 是 spawn 时装上的 Run 之后的收尾（自带 once）；AbandonRun 也调它。
	finishRun func()
	// abandonOnce：弃置 Run 只做一次。
	abandonOnce sync.Once

	// noViewer 记「relay 说这个会话**没有**人在看」（relay 经 session.viewers 边沿
	// 触发下发）。true → emitTermOutputFrame 静默上推（仍喂模拟器 + ring，状态自洽、agent 照跑、菜单/
	// AI 名探测不受影响）；true→false（观众回来）→ 补发一次 snapshot 补屏。热路径读，故用 atomic 无锁。
	//
	// 🔴 **存的是「无观众」而非「有观众」，正是为了让零值 = 安全值**：Go 零值 false = 有观众 = 照常上推。
	// 失效方向必须朝「多发」——少发 = 用户看到黑屏/花屏（致命），多发 = 浪费流量（可容忍）。
	// 若反过来存 hasViewer，则任何用 `&ptySession{...}` 字面量绕过构造函数的路径都会拿到零值 false =
	// 「无观众」= 静默不发 —— 一个漏写就是黑屏。这里让语言的默认行为站在安全那一侧。
	noViewer atomic.Bool

	// activity 是 supervisor 在 spawn 时 bindActivity 交进来的「最近字节活跃时刻」计时：
	// emitOutput（agent 输出）/ WriteInput（用户输入）触点各 Store now()，升级避让门据活跃窗口判忙。热路径
	// 无锁（atomic），nil-safe（未 bind 的会话 / 单测不更新）。指针与 supervisor.sessActivity[id] 同一个。
	activity *atomic.Int64

	// 终端回滚缓冲：保最近 ringCap 字节原始 PTY 输出。
	// 转向后 Snapshot 改走 VT 屏幕模型（下方 emu），ring 仅留作菜单探测（maybeDetectMenu 读 ring 尾）+ emu 不可用时兜底。
	ringMu  sync.Mutex
	ring    []byte
	ringSeq int64 // ring 截止处的 seq（= 最后一次 append 时的 seq），随 snapshot 回给 web 去重

	// VT 屏幕模型快照（[残影修]）：用真·终端模拟器吃下所有 PTY 字节、维护权威屏幕 + scrollback。
	// Snapshot 时把当前屏渲染成自包含可重放序列（见 renderScreenSnapshot），取代裸 ring 回放——后者长会话被
	// 256KB 截断即从历史帧半截开始、累积相对状态被破坏 → 光标悬空/输入框丢失/残影。emuMu 把「喂字节 / Resize /
	// 渲染快照」串成原子（普通 *Emulator 非线程安全，故自管锁、不用 SafeEmulator）。
	emuMu        sync.Mutex
	emu          *vt.Emulator
	emuDrainDone chan struct{}
	// emuSan 把喂给 emu 的字符串序列载荷里的非 ASCII 字节转成 %XX（emuMu 守）：屏幕模型的解析表
	// 把 UTF-8 续字节当 C1 控制符，会把 Claude 写进窗口标题的新会话名截成正文画进输入行（term_emu_sanitize.go）。
	emuSan emuStringSanitizer
	// screenWake 在每批输出喂进屏幕模型之后广播一次，读屏等待方（菜单应答的逐步读回）据此醒来再读，不按时间轮询。
	screenWake screenWake
	emuSeq     int64            // emu 已吃到的最后 seq（与渲染的屏幕一致）→ 作快照 lastSeq 供 web 去重
	modes      *termModeTracker // 私有模式追踪（app 光标键/鼠标/bracketed paste/alt 屏），快照时重放恢复
	// pasteStripper 让网页粘贴服从终端此刻的 ?2004（见 pty_paste_mode.go）。
	// 有状态：一次粘贴可能被拆进多个 term.input 帧，首尾标记落在不同帧里。
	pasteStripper pasteMarkerStripper
	// lastScreenSig 是上一次**真发出**的 alt 屏快照签名（emuMu 守）：与新渲染的
	// 快照签名相同 → 屏没变 → 整个窗口丢弃、不发不涨 seq。退出 alt 屏时清空（重进 alt 屏首帧必发）。
	lastScreenSig string

	// lastAltArchive 保存 TUI 发 ?1049l 恢复主屏前的最后一屏明文。OpenCode 等全屏 TUI 的主屏通常为空，
	// 若只在进程结束后渲染，正常退出/网页关闭都会得到空归档。与 emu 同由 emuMu 守。
	lastAltArchive string

	// altScreen 是「当前是否在备用屏」的无锁快照：feedEmu 在 emuMu 下 scan 模式后
	// Store，Run 输出泵循环无锁 Load 据此分档合批窗口（alt-screen 全屏 TUI 降帧率削 web 帧风暴）。
	altScreen atomic.Bool

	// 当前 PTY 尺寸（[残影修·去冗余 SIGWINCH]，emuMu 守）：Resize 据此对同尺寸 resize 短路——重连/切格的
	// forceResize、同尺寸重挂会重发**相同**尺寸，若照发 SIGWINCH，claude readline 会在输入行有长文本时按同列
	// 重排、把同句尾段残影再画一遍 → 被 emu 吃进快照、每次重连越积越长（真机「输入栏标题重复累计」根因）。
	// 尺寸真变（用户拉窗）才落 SIGWINCH。初值 = spawn 尺寸（下方 newPTYSession，含 80×24 兜底后的实际值）。
	curCols uint16
	curRows uint16

	// CLI 选项菜单旁路探测去抖：lastMenuSig=上次已 emit 的 menuID（""=上次无菜单）；
	// 签名不变不重发，配合 16ms flush 合批 → 稳态零冗余 term.menu 帧。
	menuMu      sync.Mutex
	lastMenuSig string

	// 会话智能命名：真 TUI 裸字节镜像 daemon 不解析对话，但 claude 把 AI 生成标题
	// 写进 transcript jsonl 的 ai-title 行。armed（仅 claude 会话置真，热路径无锁 gate）时，emitOutput 在
	// 产出停顿 2.5s（debounce timer）读 transcript 尾提取 AI 名、变化即上报。aiTitleID=claude archiveID
	// （定位 jsonl），lastAITitle 去重。aiTitleMu 守 timer/id/lastAITitle（非热路径）。
	aiTitleArmed atomic.Bool
	aiTitleMu    sync.Mutex
	aiTitleTimer *time.Timer
	aiTitleID    string
	lastAITitle  string

	// codex 结构化旁路面板：vendor==codex 时 startCodexPanels 起会话级 tail goroutine
	// （旁路读 rollout jsonl → todo.update 帧）。进程 Wait 后必须先通过 panelFinalize
	// 做最后一次同步追读并等 panelDone，再允许 session.done 入可靠队列；否则 2s ticker 的尾帧可能落在
	// session.done 之后，把已结束父会话的子智能体重新显示成 active。panelMu 只守通道起停快照。
	panelMu       sync.Mutex
	panelStop     chan struct{}
	panelFinalize chan struct{}
	panelDone     chan struct{}
	// panelSealed 在「等面板 tailer 收尾超时」时置位：此后迟到的面板帧一律丢弃，
	// 保住「终态之后不会被面板帧复活」。
	panelSealed atomic.Bool

	// endStep 记收尾走到（或卡在）哪一步，供超时日志指出卡点。
	// 收尾 goroutine 与读循环写，日志读取用 endStepValue。
	endStep atomic.Value

	// lastAssistantText 是 claude transcript 旁路读到的最后一段助手正文（见 claude_todo_tail.go）。
	// claude 的完成钩子载荷不含任何摘要，「一轮已完成」的通知正文取自这里；空 = 本轮没话可说，
	// relay 侧据此不发无内容通知。atomic：tail goroutine 写、完成路径读。
	lastAssistantText atomic.Value

	completionOutput chan struct{} // Ephemeral watcher wakeup; rebuilt at each spawn.
	// codexProto 是这个 codex 对话的官方接口承载（codex_thread_state.go）：忙闲、等待、送达都按协议事件；
	// 非 codex 会话为空。
	codexProto atomic.Pointer[codexProtoSession]

	// lastInputNano 是最近一次**用户输入类动作**（WriteInput/SelectMenu/Attach*/Prompt/Stop）的时刻
	// （热路径无锁）。与 activity 不同：activity 被 emitOutput（agent 输出）也刷新，
	// 不能用来判「人在打字」。3ms 交互快 flush 只在最近 ptyInteractiveWindow 内有过输入时生效——回归
	// 「砍打字回显延迟」的本义；纯流式期（codex 内联小 delta 恒 ≤512B）不再逐帧快 flush 成 200-380fps
	// 帧风暴，回落 16ms 合批。
	lastInputNano    atomic.Int64
	memberOutputNano atomic.Int64
	memberWorking    atomic.Bool
	enterTurn        enterTurnState
	// spawnedAt 是 PTY 拉起的时刻（只写一次）；enterWritten 表示这个终端收到过提交回车（任一入口）。
	// 两者合起来判 Codex 是否还在启动期：初始化完成前它会丢掉终端里待处理的输入（app/startup.rs）。
	spawnedAt    time.Time
	enterWritten atomic.Bool
	// shellEcho：此刻有一条用户命令（对话里的 `!命令`）的送达事务在写这个终端，输入框读回显时要认命令模式的提示符 !。
	// 事务持输入锁、同一会话串行，开始时置位、结束时清掉；平时（含别的送达）读输入框一律不认 !，认不出就等。
	shellEcho atomic.Bool
	// resizedAt 是最近一次真的改了尺寸的时刻（UnixNano）；Codex 改尺寸后约 2 s 才重画底部。
	resizedAt       atomic.Int64
	memberQuiet     bool
	memberQuietSent time.Time
}

// outputSeq 给首条任务 readiness gate 提供无锁进度锚，避免轮询 Snapshot 时反复渲染整屏 VT。
func (s *ptySession) outputSeq() int64 { return s.seq.Load() }

// ptyRingCap 是终端回滚缓冲上界：256KB——菜单探测读 ring 尾用 + emu 兜底，有界防 OOM。
const ptyRingCap = 256 * 1024

// ptyScrollbackLines 是 VT 屏幕模型保留的历史行上限（[残影修]）：~2000 行——远超一屏、够日常向上回看，
// 又有界防长会话内存膨胀。快照渲染时这些历史行会落进 web xterm 的 scrollback、可向上滚。
const ptyScrollbackLines = termsnap.ScrollbackLines

// newPTYSession 把已起好的平台 backend 包成 ptySession（Unix / Windows 的 startXxx 调）。
// cols/rows 为 PTY 起始尺寸，用于初始化 VT 屏幕模型（与 PTY 同尺寸，后续 Resize 同步）。
func newPTYSession(p *ProcSupervisor, sessionID string, tty ttySpec, workspace string, be ptyBackend, cols, rows uint16) *ptySession {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	emu := vt.NewEmulator(int(cols), int(rows))
	emu.SetScrollbackSize(ptyScrollbackLines)
	// 🔴 应答排水（生产僵尸事故根修，证据=SIGQUIT goroutine dump）：TUI 发终端查询（claude 启动
	// 必发 CSI c 设备属性查询）时，emu 把应答写进其内部**无缓冲 io.Pipe**——无人读则 emu.Write 永久阻塞，
	// 而 feedEmu 正持着 emuMu → dispatch(term.resize) 抢锁卡死读循环 → 不回 pong → relay 60s 判死 →
	// ConnectOnce 永不返回 → daemon 零日志僵尸（升级重连风暴必触发）。应答本就该丢弃：真 TUI 的查询由
	// web xterm 应答（经 term.input 回 PTY），本 emu 只是快照用旁路屏幕模型，其应答若也回 PTY 反而双答
	// 干扰 TUI。排水 goroutine 随 emu 存活（session 级、有界）。CPR 也不代答：即时代答在 Codex 0.166 上
	// 实测会让它停到下一次输入（KZ3d v3）；送达改在 deliverOnce 上锁前等、runDeliveryTx 写正文前查（KZ3d v3.2）。
	emuDrainDone := make(chan struct{})
	go func() {
		defer close(emuDrainDone)
		_, _ = io.Copy(io.Discard, emu)
	}()
	// noViewer 不显式初始化：零值 false = 有观众 = 照常上推，正是所需的安全默认（见字段注释）。
	ps := &ptySession{
		sup:                  p,
		sessionID:            sessionID,
		spawnedAt:            time.Now(),
		workspace:            workspace,
		tty:                  tty,
		be:                   be,
		emu:                  emu,
		emuDrainDone:         emuDrainDone,
		outputTick:           make(chan struct{}, 1),
		claudeTranscriptWake: make(chan struct{}, 1),
		modes:                newTermModeTracker(int(rows)),
		curCols:              cols, // = spawn 尺寸（80×24 兜底已应用）；Resize 据此对同尺寸短路
		curRows:              rows,
		// 密钥交付 ③：PTY 字节只能经这个过滤器写 ring、模拟器和上行。没装守卫时原样透传。
		out: newSecretOutputFilter(sessionID, secretPTYIdleFlush),
	}
	return ps
}

func (s *ptySession) ID() string { return s.sessionID }

// PTY 输出合批参数：
//   - ptyFlushInterval：合批窗口。高频满屏滚动/思考动画下，把多次 PTY read 合成一帧，帧率封顶
//     ~1/16ms≈62fps —— 大幅降低帧风暴 + relay 每连接 64 帧队列打满→断连的概率（顺滑且少掉连）。
//   - ptyFlushBytes：累积超此即时 flush（不等满窗口），避免大块输出憋成超大帧/高延迟。
const (
	ptyFlushInterval = 16 * time.Millisecond
	ptyFlushBytes    = 48 * 1024
	// [修 #3] 交互期小输出（人打字回显，稀疏）按更短窗口快 flush，砍掉回显被 16ms 合批窗口推迟的 ≤16ms 延迟感；
	// 滚屏/大块输出（pending 超 ptyInteractiveBytes）仍走 16ms 合批封顶帧率——原防帧风暴 / 防 relay 每连接 64 帧
	// 队列打满断连的设计意图不回退（小输出稀疏且自限：pending 一超 512B 即回落 16ms 合批）。
	ptyFlushInteractive = 3 * time.Millisecond
	ptyInteractiveBytes = 512
	// 交互期窗口：最近此时长内有过用户输入类动作，小输出才走 3ms 快 flush。
	// 复现台坐实：codex ≥0.14x 内联渲染的流式小 delta（≤512B）恒命中快 flush，被放大到 200-380fps
	// 帧风暴（16ms 合批的 ~6 倍帧数），白耗全链（帧头/系统调用/relay 扇出/浏览器事件/弱链路排队）。
	// 快 flush 本义是「人打字回显不等 16ms」——输入后 1s 窗口足够覆盖回显与连续击键，流式期自然回落合批。
	ptyInteractiveWindow = time.Second
	// alt-screen 分档合批窗口（加固）：全屏 TUI（codex/opencode/trae 等）进备用屏每 tick
	// 整屏重绘，逐帧上行会在 web 单主线程堆成帧风暴饿死按键回显。alt-screen 会话把合批窗口从 16ms 放大到 ~33ms
	// （有效帧率 ~62fps→~30fps），把更多中间重绘合并进一帧、砍帧数——原生终端也不逐子帧渲染，终态一致不失真。
	// ptyFlushBytes（48KB）即时 flush 仍在，故大块输出延迟有界；非 alt-screen（claude 内联/纯日志）不变。
	ptyFlushIntervalAlt = 33 * time.Millisecond
	// alt-screen 塌帧阈值：一个 flush 窗口累积重绘字节达此，才渲染当前屏快照并
	// 与原始字节比尺寸——快照更短才「塌」（emitAltCollapsed）。低于此的小 delta 直接发原始（不渲染、零额外
	// 开销）。仅作「是否值得渲染比较」的廉价前置门；真正保证「绝不反增流量」的是渲染后 len(快照)<len(原始)
	// 的尺寸比较。合批（33ms/字节即时）只削帧数不削解析量，本阈值路把 N 次整屏重绘的解析量塌成 1 屏。
	altCollapseThreshold = 4 * 1024
)

// Run 泵 PTY 输出 → 按 ~16ms 窗口合批 → term.output，直到进程退出 / 关闭；收尾 reap + emit session.done。
// 由 supervisor 在独立 goroutine 调（spawnPTYSession）。
func (s *ptySession) Run() {
	defer s.closeEmulator()
	// 收尾每一步留一行日志（会话、步骤、距收尾开始的耗时）：曾有会话被关后收尾一直没跑完、日志里定不到卡在哪一步。
	// endStart 放在读循环之前：关闭请求之后读循环返回的那一刻也要记 read_drain。
	endStart := time.Now()
	endStep := func(step string) {
		s.endStep.Store(step)
		if s.sup != nil && s.sup.log != nil {
			s.sup.log.Info("会话收尾", zap.String("session", s.sessionID), zap.String("step", step), zap.Duration("took", time.Since(endStart)))
		}
	}
	var werr error
	for {
		be := s.backend()
		s.runPTYOutput(be, endStep)
		endStep("wait_start")
		werr = be.Wait()
		if !s.retryLaunchFlag(werr) {
			break
		}
	}
	s.waitOK.Store(werr == nil)
	s.waitDone.Store(true)
	s.sup.dropEnterTurn(s, "")
	s.sup.settlePendingInterjects(s, true, "")
	endStep("reaped")
	// Codex rollout 写盘与 PTY EOF 没有共同事件边界。同步追读并 join 面板 tailer，保证最后一条
	// todo.update 已进入普通发送队列，随后 session.done 的 causal watermark 才会
	// 覆盖它；同一连接上终态绝不会被晚到 active 面板帧反向复活。
	reader := s.finalizeCodexPanels()
	endStep("panels_done")
	s.convProcessExited() // 最后一批记录已读完：没收尾的轮记为已结束
	s.releasePermission()
	s.finishRecords(reader)
	endStep("turns_closed")
	if !s.sup.drainTUIOutcomesBeforeSessionDone(s.sessionID) {
		endStep("outcomes_aborted")
		return
	}
	endStep("outcomes_drained")
	s.emitFinalSnapshot()
	if !s.emitDoneBounded(doneDurableLimit) {
		// 只有 daemon 关停才会走到这里：不把没持久化的终态当成已消费。
		return
	}
	s.doneReported.Store(true)
	endStep("done_reported")
	s.archiveOnDone()
	endStep("archived")
	// 会话终结即通知 relay 清本会话作用域 OSS 临时文件（跨机传输中转件）。
	// It remains best-effort and follows the durable session.done barrier.
	if pf, err := wire.NewFrame(wire.TypeSessionFilesPurge, wire.SessionFilesPurge{SessionID: s.sessionID}); err == nil {
		s.sup.emit(pf)
	}
}

func (s *ptySession) runPTYOutput(be ptyBackend, endStep func(string)) {
	endStep("running")
	out := make(chan []byte, 256)
	programStatusEnabled := len(s.tty.programStatus.states) != 0 && envBool("KITE_DAEMON_PROGRAM_STATUS", true)
	var statusScanner programStatusScanner
	go func() {
		var queryScanner programStatusScanner
		defer close(out)
		buf := make([]byte, 32*1024)
		var readSeq uint64
		for {
			n, err := be.Read(buf)
			if n > 0 {
				if programStatusEnabled && s.tty.programStatus.query {
					queryScanner.feed(buf[:n], func(report programStatusReport) {
						if report.query {
							s.replyProgramStatusQuery()
						}
					})
				}
				readSeq++
				if s.closed.Load() {
					// 关闭请求之后仍读到数据：读循环还没退出，记下这一刻的卡点。
					endStep("read_drain")
				}
				if observer := s.diagnostic.Load(); observer != nil && observer.Read != nil {
					observer.Read(time.Now(), readSeq, n)
				}
				b := make([]byte, n)
				copy(b, buf[:n]) // 拷贝：buf 下一轮会被覆盖
				out <- b
			}
			if err != nil {
				if s.closed.Load() {
					endStep("read_drain")
				}
				return // 进程退出（PTY EOF）/ backend 被 Close
			}
		}
	}()

	ticker := time.NewTicker(ptyFlushInterval)
	defer ticker.Stop()
	var pending []byte
	lastFlush := time.Now()
	flush := func() {
		if s.sup != nil {
			s.sup.runtimeCheck.ptyFlushes.Add(1)
			s.sup.runtimeCheck.ptyBytes.Add(int64(len(pending)))
		}
		// 密钥交付 ③：在分叉到 emitOutput / emitAltCollapsed **之前**过滤——ring、模拟器、上行
		// 以及从它们派生的一切（快照、菜单、提问、阻塞提示、归档明文）看到的都是过滤后的字节。过滤器可能扣住
		// 一截「恰好是某个变形前缀」的尾巴，空闲 30 ms 后放行；平时的回显不会被扣住。
		var data filteredOutput
		exit := secretExitPTY
		if s.altScreen.Load() && len(pending) >= altCollapseThreshold {
			exit = secretExitPTYCollapsed
		}
		if len(pending) > 0 {
			// 只在有新字节时喂：空喂会把扣住的尾巴重新扣一次、重置它的空闲计时，尾巴就永远放不出来。
			data = s.out.Filter(pending, exit)
			pending = nil
		}
		data = data.Join(s.out.Idle(time.Now(), exit))
		s.observeTerminalMarks(data.Bytes())
		if data.Len() > 0 {
			if programStatusEnabled {
				statusScanner.feed(data.Bytes(), s.observeProgramStatus)
			}
			// alt-screen 累积重绘达阈值 → 尝试塌成一次渲染快照上行（削 web 解析量、
			// 治输入回显被帧洪流饿死）；否则 / 非 alt 屏走原始字节。进/出 alt 屏的转场帧（含 ?1049h/l）：进场由
			// altScreen.Load()==false 天然走 emitOutput 原始路；出场由 emitAltCollapsed 内 feed 后判 !inAlt 回落原始。
			if s.altScreen.Load() && data.Len() >= altCollapseThreshold {
				s.emitAltCollapsed(data)
			} else {
				s.emitOutput(data)
			}
		}
		lastFlush = time.Now()
	}
	readerDone := false
	for !readerDone {
		select {
		case b, ok := <-out:
			if !ok {
				readerDone = true
				break // 退出 select；for !readerDone 随即结束
			}
			pending = append(pending, b...)
			switch {
			case len(pending) >= ptyFlushBytes:
				flush() // 大块即时发，别憋成超大帧
			case !s.altScreen.Load() && len(pending) <= ptyInteractiveBytes &&
				time.Since(lastFlush) >= ptyFlushInteractive && s.recentInput():
				// [修 #3] 交互期小输出快 flush 仅限**非 alt 屏**（人打字回显）。alt-screen 全屏 TUI 的小帧是
				// 动画/流式重绘（非人回显），走 3ms 快 flush 会绕过 33ms 合批与塌帧、逐帧上行成帧洪流
				// ——alt 屏一律累积到 33ms 窗口，让 flush 塌帧生效。
				// 再限**最近 1s 内有用户输入**：非 alt 屏的流式小 delta（codex 内联）
				// 否则恒命中此路、被放大成 200-380fps 帧风暴；纯流式期回落 16ms 合批，打字回显不受影响。
				flush()
			}
		case <-ticker.C:
			// alt-screen 会话分档：ticker 每 16ms 醒一次，但仅当距上次 flush 达当前模式的
			// 合批窗口才真 flush——非 alt-screen 窗口=16ms（每 tick 即 flush，不变）；alt-screen 窗口=33ms
			// （约每两 tick 才 flush 一次，降帧率削帧风暴）。大块（≥48KB）仍在 <-out 分支即时 flush，延迟有界。
			window := ptyFlushInterval
			if s.altScreen.Load() {
				window = ptyFlushIntervalAlt
			}
			if time.Since(lastFlush) >= window || (len(pending) == 0 && s.out.Held() > 0) {
				flush()
			}
		}
	}
	flush() // 收尾残余
	if tail := s.out.Close(secretExitPTY); tail.Len() > 0 {
		s.observeTerminalMarks(tail.Bytes())
		s.emitOutput(tail) // 进程已退出：扣住的尾巴（已遮好）无条件放行
	}

}

// cleanExit 判本会话是否**真·正常退出**：
// ① 非 kite 主动 Close/ForceKill（closed=false）——kite kill=SIGTERM，claude 不 flush jsonl；
// ② **且**进程退出码 == 0（be.Wait 返回 nil）——此前只看 ①，进程崩溃（段错/OOM/外部 kill -9，同样非 kite
// 主动 close）也被算 clean → claude 崩溃可能截断 jsonl 最后写入，`--resume` 对无效会话起空白（实证，
// 违红线 G1），却被标 resumable。取不到退出结果（Wait 未返回 / backend 异常）按不 clean 处理（fail-closed）。
//
// 事实依据（2026-07-14 本机实证）：现代 claude code 的 transcript jsonl 为**实时增量落盘**（运行中会话
// ~/.claude/projects/*/<sid>.jsonl mtime 秒级刷新、随对话增长），故正常退出（exit 0）resume 有事实基础；
// 崩溃场景落盘完整性无保证 → 一律不标 resumable。
func (s *ptySession) cleanExit() bool {
	return !s.closed.Load() && s.waitDone.Load() && s.waitOK.Load()
}

// runtimeEnded 在 Wait 完成且 session.done 已交给 relay 发送路径后为 true；此后即使 supervisor map
// 删除/持久记录 markEnded 尚在排队，也不再属于升级避让或 hello running 集合。
func (s *ptySession) runtimeEnded() bool { return s.doneReported.Load() }

func (s *ptySession) terminalEnding() bool { return s.waitDone.Load() }

// emitOutput 把一段 PTY 字节经 term.output 上行（daemon→relay→web），并存进回滚缓冲。
func (s *ptySession) emitOutput(out filteredOutput, resetHistory ...bool) {
	defer s.syncConvWaiting()
	data := out.Bytes()
	if observer := s.diagnostic.Load(); observer != nil {
		if observer.Output != nil {
			observer.Output(time.Now(), s.seq.Load(), data)
		}
		defer func() {
			if observer.Fed != nil {
				observer.Fed(time.Now(), s.seq.Load())
			}
		}()
	}
	if !s.tty.quietUsesVisibleText {
		s.memberOutputNano.Store(time.Now().UnixNano())
	}
	s.noteActivity() // 输出触点（agent 在干活 = 活跃）：升级避让门据活跃窗口判忙
	seq := s.seq.Add(1)
	s.appendRing(out, seq, len(resetHistory) != 0 && resetHistory[0])
	s.feedEmu(out, seq) // [残影修] 同一批字节喂进 VT 屏幕模型 + 私有模式追踪（供 Snapshot 渲染）
	// CLI 选项菜单旁路探测：在合批后的 emit 时机只读 ring 尾识别结构化菜单 → emit term.menu。
	// 放在 term.output 上行**之后**调（不阻塞热路径关键字节），探测只读拷贝、不写 PTY（不违注入红线）。
	defer s.maybeDetectMenu()
	defer s.maybeDetectWorkspaceTrust()
	// 会话智能命名：仅 claude 会话 armed，热路径只做一次原子 Load；产出停顿去抖读 ai-title。
	if s.aiTitleArmed.Load() {
		s.bumpAITitle()
	}
	s.emitTermOutputFrame(seq, data)
	select {
	case s.completionOutput <- struct{}{}:
	default:
	}
	select {
	case s.outputTick <- struct{}{}:
	default:
	}
}

// emitTermOutputFrame 把一段载荷经 term.output 上行（binary 子流优先、回落 base64 JSON）。从 emitOutput
// 抽出，供 alt-screen 塌帧路（emitAltCollapsed）复用——「喂进模拟器的原始字节」与「上行的载荷字节」可不同。
func (s *ptySession) emitTermOutputFrame(seq int64, payload []byte) {
	// 无人看则不上推：关网页 ≠ 关会话（真 TUI 常驻是设计），codex 这类
	// alt-screen TUI 空闲也恒定重绘 —— 这些字节 relay 收了也是 broadcast 空循环、零投递。
	//
	// 只掐**上推**这一处：调用方已喂过模拟器 + ring（见 emitOutput / emitAltCollapsed），故屏幕模型、
	// 菜单探测、AI 名提取、agent 本身全部照常；观众回来时经 SetSessionViewers 补发 snapshot 补屏。
	// 默认 true（newPTYSession）→ 旧 relay / 没收到过信号时行为不变。
	if s.noViewer.Load() {
		return
	}
	if s.outputHold.Load() {
		s.heldOutput.Store(true)
		return
	}
	if s.sup.binaryTermEnabled() {
		s.sup.emitBinary(wire.EncodeTermOutputBinary(s.sessionID, seq, payload))
		return
	}
	f, err := wire.NewFrame(wire.TypeTermOutput, wire.TermOutput{
		SessionID: s.sessionID,
		Seq:       seq,
		DataB64:   base64.StdEncoding.EncodeToString(payload),
	})
	if err != nil {
		return
	}
	s.sup.emit(f)
}

// emitAltCollapsed 把备用屏幕在一个 flush 窗口内的多次重绘合成一次上行。
// 原始字节仍进入模拟器和 ring，供状态更新与重连使用。term.output 可改发模拟器渲染的
// 「当前屏快照」（自包含 clear+整屏 render+modeRestore+光标）——把 N 次整屏重绘的**解析量**塌成 1 屏，断崖式
// 削 web 单主线程解析负担（治输入回显被帧洪流饿死）。厂商无关（gate 在 alt-screen 终端模式，非厂商）。
//
// 无损前提：alt 屏无 scrollback（中间重绘帧纯废弃态、丢之无损）；快照是模拟器对同一批字节的权威渲染
// （终态逐 cell 一致）；modeRestore 每帧重断言私有模式（丢原始字节不致 web 模式失同步）。
// 绝不反增流量：仅当渲染快照**严格短于**原始累积字节才塌，否则发原始（大屏 / 小 delta 天然回落原始路）。
func (s *ptySession) emitAltCollapsed(out filteredOutput) {
	defer s.syncConvWaiting()
	data := out.Bytes()
	if observer := s.diagnostic.Load(); observer != nil {
		if observer.Output != nil {
			observer.Output(time.Now(), s.seq.Load(), data)
		}
		defer func() {
			if observer.Fed != nil {
				observer.Fed(time.Now(), s.seq.Load())
			}
		}()
	}
	s.noteActivity()
	defer s.maybeDetectMenu()
	defer s.maybeDetectWorkspaceTrust()

	// 屏未变则不发：codex(ratatui) alt-screen 空闲也恒定整屏重绘，塌帧后每个窗口
	// 仍发一张**内容相同**的快照 —— 零信息量、纯浪费（且计费口径记的是压缩前字节，WS 压缩省不掉它）。
	//
	// 🔴 seq 只在**真发时**才涨（下方 repaintAltLocked 内 Add）：若照涨却不发，web 会检出 seq 缺口 →
	// 触发 TerminalView 重拉整屏快照，反而增加开销。emuSeq 同样只在实际发送时更新，
	// 保 snapshot 的 lastSeq 与 web 实收的最后 seq 一致。
	repaint, seq, send := s.repaintAltLocked(out)
	if !send {
		// 屏未变：不发帧、不涨 seq。ring 仍记（重连兜底 + 菜单探测读 ring 尾），沿用当前 seq。
		s.appendRing(out, s.seq.Load(), false)
		return
	}
	s.appendRing(out, seq, false)
	if repaint != nil && len(repaint) < len(data) {
		s.emitTermOutputFrame(seq, repaint) // 塌帧：省流量 + 削解析量
		return
	}
	s.emitTermOutputFrame(seq, data) // 回落原始（已喂过模拟器，不重复喂）
}

// repaintAltLocked 在 emuMu 下原子完成「喂字节 → 渲染当前屏 → 与上屏比签名 → 定 seq」。
//
// 返回 send=false 仅当：仍在 alt 屏 + 渲染成功 + 快照签名与上一次**发出**的完全一致（= 屏没变）。
// 此时不涨 seq、不动 emuSeq —— 对 web 而言这个窗口从未发生过，无缺口、不触发 resync。
//
// 其余一切情况（模拟器不可用 / 退出 alt 屏 / 屏变了）一律 send=true，失效方向朝「发」。
func (s *ptySession) repaintAltLocked(data filteredOutput) (repaint []byte, seq int64, send bool) {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()

	// 传当前 emuSeq = 先不动它（feedEmuLocked 里 seq 的唯一用途就是末尾赋给 emuSeq）；
	// 真发时下方再按新 seq 更新，故「不发」路径天然保持 emuSeq 不变。
	s.feedEmuLocked(data, s.emuSeq)

	commit := func() (int64, bool) {
		n := s.seq.Add(1)
		s.emuSeq = n
		return n, true
	}
	if s.modes == nil || s.emu == nil {
		seq, send = commit()
		return nil, seq, send // 兜底：发原始
	}
	inAlt := s.modes.inAltScreen()
	s.altScreen.Store(inAlt)
	if !inAlt {
		s.lastScreenSig = "" // 退出 alt 屏：清签名，重进时首帧必发（别与退屏前的旧屏误判相同）
		seq, send = commit()
		return nil, seq, send // 发原始保转场精确
	}
	// restoreSeqLive（非 restoreSeq）：排除 alt 屏切换模式——web 已在 alt 屏，每帧重发 ?1049h 会覆盖 DECSC
	// 存槽的原主屏光标、致退出 alt 屏时光标错位。只重断言光标键/鼠标/粘贴等模式。
	rendered := renderScreenSnapshot(s.emu, s.modes.restoreSeqLive(), s.modes.cursorVisible())
	sig := screenSig(rendered)
	if sig != "" && sig == s.lastScreenSig {
		return nil, 0, false // 屏未变：整个窗口丢弃
	}
	s.lastScreenSig = sig
	seq, send = commit()
	return rendered, seq, send
}

// screenSig 算一屏快照的去重签名。抄 codex_rollout_tail.go panelSig 的范式：
// 热路径每 33ms 一次，用 FNV-1a 而非留整份快照做全量比对（省一份屏大小的常驻内存 + 逐字节比较）。
// 快照含光标位置与私有模式重断言，故光标移动/模式变化都会改签名 —— 不会把「有变化」误判成「没变」。
func screenSig(rendered []byte) string {
	if len(rendered) == 0 {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(rendered)
	return strconv.FormatUint(h.Sum64(), 16)
}

// ringAlignWindow 是淘汰之后往后找换行的范围。
const ringAlignWindow = 4 << 10

// ringAlignAfterEvict 按字节淘汰之后，从下一个换行之后开始留（ringAlignWindow 内找得到的话）：不留下切掉一半的
// 那一行。被切断的「值的前半截 + 遮罩」只剩一截，对不上续接遮罩记录的长度，会在快照开头露出来（安全复审第 4 轮
// N5）；切断的转义序列也随之丢掉。
func ringAlignAfterEvict(b []byte) []byte {
	if i := bytes.IndexByte(b[:min(len(b), ringAlignWindow)], '\n'); i >= 0 {
		return b[i+1:]
	}
	return b
}

// appendRing 把一段输出追加进回滚缓冲、超界淘汰最旧。记 ring 截止 seq 供 snapshot 去重。
func (s *ptySession) appendRing(data filteredOutput, seq int64, reset bool) {
	s.ringMu.Lock()
	if reset {
		s.ring = nil
	}
	s.ring = append(s.ring, data.Bytes()...)
	if len(s.ring) > ptyRingCap {
		keep := ringAlignAfterEvict(s.ring[len(s.ring)-ptyRingCap:])
		s.ring = append(make([]byte, 0, ptyRingCap), keep...)
	}
	s.ringSeq = seq
	s.ringMu.Unlock()
}

// feedEmu 把一批 PTY 字节喂进 VT 屏幕模型 + 私有模式追踪（[残影修]）。Emulator 是流式解析、跨 Write 维护状态，
// 故合批/被截断的转义序列也能正确累积（这正是裸 ring 按字节截断做不到、而屏幕模型做得到的根本原因）。
// emuMu 串行化「喂字节 / Resize / 渲染快照」三者，保证快照取到自洽的一屏 + 自洽的 emuSeq。
func (s *ptySession) feedEmu(data filteredOutput, seq int64) {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	s.feedEmuLocked(data, seq)
	if s.modes != nil {
		// 更新 alt-screen 快照供 Run 循环分档合批（在 emuMu 下更新、Run 无锁 Load）。
		s.altScreen.Store(s.modes.inAltScreen())
	}
}

// feedEmuLocked 喂入一批输出，并在 `?1049l/?47l/?1047l` 的终结字节真正切回主屏前捕获 alt 最后一屏。
// 预判 tracker 是权威 tracker 的深拷贝，故既支持同一批内「内容+退屏」，也支持跨批截断的退出序列。
// 调用方必须持 emuMu。
func (s *ptySession) feedEmuLocked(out filteredOutput, seq int64) {
	data := out.Bytes()
	if !s.tty.quietUsesVisibleText || strings.TrimSpace(stripANSI(data)) != "" {
		s.memberOutputNano.Store(time.Now().UnixNano())
	}
	if s.emu == nil {
		if s.modes != nil {
			s.modes.scan(data)
		}
		return
	}
	exitAt := -1
	if probe := s.modes.clone(); probe != nil {
		wasAlt := probe.inAltScreen()
		for i := range data {
			probe.scan(data[i : i+1])
			inAlt := probe.inAltScreen()
			if wasAlt && !inAlt {
				exitAt = i
				break
			}
			wasAlt = inAlt
		}
	}
	if exitAt >= 0 {
		// 不写入退出序列的最后一个字节：模拟器此时仍在 alt 屏，但已吃到同批的所有最终绘制内容。
		writeSanitized(s.emu, &s.emuSan, data[:exitAt])
		if s.modes != nil {
			s.modes.scan(data[:exitAt])
		}
		s.lastAltArchive = s.renderEmuPlaintextLocked()
		writeSanitized(s.emu, &s.emuSan, data[exitAt:])
		if s.modes != nil {
			s.modes.scan(data[exitAt:])
		}
	} else {
		writeSanitized(s.emu, &s.emuSan, data)
		if s.modes != nil {
			s.modes.scan(data)
		}
	}
	s.emuSeq = seq
	s.screenWake.broadcast()
}

// Snapshot 返回「当前屏 + scrollback + 光标 + 私有模式」的自包含可重放序列 + 截止 seq（[残影修]）。
// 取代旧「裸 ring 拷贝」——后者长会话被 256KB 截断即残缺/错乱（光标悬空/输入框丢失/残影）。
// emu 不可用（极端兜底）才回落裸 ring，保 G1 降级可用、不卡白屏。
// cols/rows与快照字节同在 emuMu 下取得（渲染时刻的模拟器行列，
// 即 PTY 行列）——web 先按此行列 resize 再写字节，杜绝跨行列 reflow 分叉；裸 ring 兜底路尺寸
// 语义不成立（字节可能跨多个历史行列），回 0 让 web 走现行为。
func (s *ptySession) Snapshot() ([]byte, int64, uint16, uint16) {
	s.emuMu.Lock()
	if s.emu != nil {
		out := s.renderScreenLocked()
		var plain string
		guard := secretEgressGuard()
		active := guard.Active()
		if active {
			plain = s.renderEmuPlaintextLocked()
		}
		seq := s.emuSeq
		cols, rows := clampDim(s.emu.Width()), clampDim(s.emu.Height())
		s.emuMu.Unlock()
		// 差分重绘拆开的值可能只在纯文本中连续。命中时用遮好的纯文本替换整屏。
		if active {
			if masked, n := guard.TextIn(s.sessionID, []byte(plain)); n > 0 {
				noteSecretHit(s.sessionID, secretExitScreen)
				out = plaintextScreenSnapshot(masked)
			} else {
				out = secretEgressText(s.sessionID, out, secretExitScreen)
			}
		}
		if len(out) > 0 {
			return out, seq, cols, rows
		}
		// 渲染空（屏未初始化等）→ 落裸 ring 兜底。
	} else {
		s.emuMu.Unlock()
	}
	s.ringMu.Lock()
	out := append([]byte(nil), s.ring...)
	seq := s.ringSeq
	s.ringMu.Unlock()
	return secretEgressText(s.sessionID, out, secretExitScreen), seq, 0, 0
}

// renderScreenLocked 把当前屏渲染成自包含可重放序列（未遮挡）。调用方持 emuMu 且 emu 非空。
func (s *ptySession) renderScreenLocked() []byte {
	var restore string
	if s.modes != nil {
		restore = s.modes.restoreSeq()
	}
	return renderScreenSnapshot(s.emu, restore, s.modes.cursorVisible())
}

// inputScreen 是输入框识别读的屏：与 Snapshot 同一渲染、同一份字节，只是不走出口遮挡——遮挡会把整屏换成
// 无色纯文本，灰色占位就被当成了草稿。这份字节只在进程内交给输入框解析器，不保存、不记日志、不上行；
// 屏幕内容离开 daemon 一律经 Snapshot 或既有遮挡出口。emu 不在或渲染为空时回落 Snapshot。
func (s *ptySession) inputScreen() []byte {
	s.emuMu.Lock()
	if s.emu != nil {
		out := s.renderScreenLocked()
		s.emuMu.Unlock()
		if len(out) > 0 {
			return out
		}
	} else {
		s.emuMu.Unlock()
	}
	raw, _, _, _ := s.Snapshot()
	return raw
}

// plaintextScreenSnapshot 把遮好的纯文本做成一段可重放的终端快照：清屏、回到左上角、逐行写出。
func plaintextScreenSnapshot(text []byte) []byte {
	out := make([]byte, 0, len(text)+len(text)/40+16)
	out = append(out, "\x1b[0m\x1b[2J\x1b[3J\x1b[H"...)
	for i, c := range text {
		if c == '\n' {
			if i == len(text)-1 {
				break
			}
			out = append(out, '\r', '\n')
			continue
		}
		out = append(out, c)
	}
	return out
}

// 终态持久化的上限：每次重试间隔与总预算。到期后不再等持久化，
// 改用 sup 的尽力通道直接发一次 session.done；连接也不在时由 relay 下一次 hello 的在跑列表对账结束它。
const (
	doneDurableRetry = 200 * time.Millisecond
	doneDurableLimit = 5 * time.Second
)

// endStepValue 读收尾当前步骤（没走过任何一步时为空）。
func (s *ptySession) endStepValue() string {
	if v, ok := s.endStep.Load().(string); ok {
		return v
	}
	return ""
}

// emitDone 进程结束时把 session.done 可靠持久化，让 relay 落 endedAt、web 置只读。
// 最终屏快照由 Run 在进入本函数前发出；本函数只做可重试的终态事务，不重复归档/清理副作用。
func (s *ptySession) emitDone() bool {
	s.doneMu.Lock()
	defer s.doneMu.Unlock()
	if s.doneEmitted {
		return true
	}
	if !s.emitDoneOnce() {
		return false // 没报成不消耗这一次，交给下一次重试
	}
	s.doneEmitted = true
	return true
}

// emitDoneBounded 在 limit 内反复尝试持久化终态；到期改用尽力通道发一次（不持久化）后返回 true。
// 只有 daemon 关停（ctx 结束）才返回 false，表示这份终态没有交出去、不能当成已消费。
func (s *ptySession) emitDoneBounded(limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if s.emitDone() {
			return true
		}
		if !time.Now().Before(deadline) {
			if s.sup != nil && s.sup.log != nil {
				s.sup.log.Error("会话终态未能持久化，改为尽力直接发送一次",
					zap.String("session", s.sessionID), zap.String("step", s.endStepValue()),
					zap.Duration("waited", limit),
					zap.String("detail", "持久化失败的具体原因见同一会话的 daemon 终态事件写入日志"))
			}
			s.emitDoneBestEffort()
			return true
		}
		timer := time.NewTimer(doneDurableRetry)
		if s.sup != nil && s.sup.ctx != nil {
			select {
			case <-s.sup.ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
			continue
		}
		<-timer.C
	}
}

// emitDoneBestEffort 不走持久化队列，直接把这次 session.done 交给 relay；升级关停的等待也在这里被唤醒，
// 免得 closeForUpgrade 因为终态没能持久化而一直等下去。
func (s *ptySession) emitDoneBestEffort() {
	s.doneMu.Lock()
	defer s.doneMu.Unlock()
	if s.doneEmitted {
		return
	}
	frame, upgradeEnd, ok := s.doneFrame()
	if ok && s.sup != nil {
		if s.sup.emitBestEffort != nil {
			s.sup.emitBestEffort(frame)
		} else if s.sup.emit != nil {
			s.sup.emit(frame)
		}
		if upgradeEnd != "" {
			s.recordUpgradeDone(frame)
		}
	}
	s.doneEmitted = true
}

func (s *ptySession) doneFrame() (frame wire.Frame, upgradeEnd string, ok bool) {
	code := "exited"
	switch failure, _ := s.startupFailure.Load().(string); {
	case failure == errKiteToolsNotConnected.Error():
		code = failure
	case s.closed.Load():
		code = "killed" // kite 主动 kill（SIGTERM）
	case failure != "":
		code = failure
	}
	// 会话终结即实时报 resumable，让 web 无需等重连快照即亮/灰「恢复会话」（权威态另经
	// Hello.ResumableSessions 重连回填）。cleanExit 分流：claude 仅**真·正常退出**（非 kite kill 且退出码==0，
	// 收窄——崩溃不算 clean）可恢复（见 contextPersistedOnEnd）。
	resumable := s.sup.sessionResumable(s.sessionID, s.cleanExit())
	// 升级排空（R3/D8）：空闲时被 kite 关掉的会话按「正常结束」判可恢复，否则每次升级都会丢掉续接入口。
	upgradeEnd = s.upgradeEnd()
	if upgradeEnd != "" {
		code, resumable = upgradeEnd, s.sup.sessionResumable(s.sessionID, true)
	}
	f, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: s.sessionID, RunID: s.lifecycleRunID, Code: code, Resumable: resumable})
	if err != nil {
		return wire.Frame{}, "", false
	}
	return f, upgradeEnd, true
}

func (s *ptySession) emitDoneOnce() bool {
	f, upgradeEnd, ok := s.doneFrame()
	if !ok {
		return false
	}
	if !s.sup.emitTerminal(f) {
		return false
	}
	if upgradeEnd != "" {
		s.recordUpgradeDone(f)
	}
	return true
}

// archiveOnDone 会话结束时按 vendor 分派归档：
//   - 有文件源的 vendor（claude/codex）→ archiveSessionAsync（异步读文件）；
//   - 其余 agent TUI vendor（opencode/qoder/copilot/trae/…）→ **此刻**（会话对象仍活、emu 可读）
//     同步渲染 emu 明文快照，再 archiveTermstreamAsync 上行（异步归档拿不到 emu，故必须现在捕获）。
//
// shell 会话（kind=shell）不归档——它是远端原生 shell 终端、非 agent 会话资产。
func (s *ptySession) archiveOnDone() {
	p := s.sup
	if p == nil || !p.cfg.Archive || p.archiveUpload == nil {
		return
	}
	p.mu.Lock()
	meta, ok := p.sessMeta[s.sessionID]
	p.mu.Unlock()
	if !ok || meta.kind == wire.SessionKindShell {
		return
	}
	recordGz := s.recordPayload(meta)
	if isArchivableFileVendor(meta.vendor) {
		p.archiveSessionAsync(s.sessionID, recordGz)
		return
	}
	// termstream 兜底：现在渲染 emu 明文（s 仍活），异步上行。
	p.archiveTermstreamAsync(s.sessionID, meta.vendor, s.renderEmuPlaintext(), recordGz)
}

// recordPayload 在会话对象还活着的时候定格一份结构化会话记录，gzip 后交给归档 chain
// 在上行归档成功之后接着上行。没有投影（这家没有可读记录）或没装上行者时返回 nil，由 relay 的补算兜底。
func (s *ptySession) recordPayload(meta sessionMeta) []byte {
	if s == nil || s.sup == nil || s.sup.recordUpload == nil {
		return nil
	}
	proj := s.convProj
	if proj == nil {
		proj = convproj.New(convproj.Options{SessionID: s.sessionID, Vendor: s.convVendor})
	}
	complete := s.finishOpenCodeConv()
	if !complete && s.openCodeRebuildPending() {
		s.convStream.closeIncomplete()
	}
	endedAt := time.Now().UnixMilli()
	if s.convStream != nil {
		_, active := s.convStream.active()
		proj.ProcessExited(endedAt)
		if queued := s.convStream.end(endedAt, wire.ConvRecordOutcome{}, complete); queued && active {
			return nil
		}
	}
	return buildRecordPayload(proj, convproj.RecordOptions{
		MachineID: s.sup.cfg.MachineID,
		Vendor:    meta.vendor,
		Workspace: meta.workspace,
		EndedAt:   endedAt,
		Complete:  complete,
	}, true)
}

// renderEmuPlaintext 把 VT 模拟器的 scrollback + 当前屏渲染成**纯文本**（无 ANSI），供 termstream 归档
// 有界 ~2000 行 scrollback + 一屏（emu 自身上界），行尾空白裁掉。emuMu 串行化读取。
func (s *ptySession) renderEmuPlaintext() string {
	s.emuMu.Lock()
	current := s.renderEmuPlaintextLocked()
	fallback := s.lastAltArchive
	s.emuMu.Unlock()
	if strings.TrimSpace(current) == "" && fallback != "" {
		current = fallback
	}
	// 密钥交付 ④：渲染后的明文再扫一遍（归档 ⑦ 还会再扫一次）。
	return string(secretEgressText(s.sessionID, []byte(current), secretExitScreen))
}

// renderEmuPlaintextLocked 是 renderEmuPlaintext 的锁内实现，也供退 alt 屏的临界点捕获复用。
// 调用方必须持 emuMu。
func (s *ptySession) renderEmuPlaintextLocked() string {
	if s.emu == nil {
		return ""
	}
	var b strings.Builder
	// 截断诚实标注：emu 不记溢出（vt Scrollback.Push 满即静默丢最早行，接口已核实
	// 无溢出计数），只能近似判定两类已知丢失——① alt-screen 会话 scrollback 不计入、仅归档最终一屏
	// （全屏 TUI agent 运行期常态）；② 主屏 scrollback 打满（Len>=上限）≈ 更早行已滚出。标注拼进明文
	// 开头随正文入档（零 schema 改动），relay 按 wire.ArchiveNotePrefix 跳过它派生标题。
	if s.emu.IsAltScreen() {
		b.WriteString(wire.ArchiveNotePrefix)
		b.WriteString("本会话为全屏终端界面（alt-screen）、无结构化 transcript，归档仅保留会话结束时的最终一屏内容。\n\n")
	} else if sb := s.emu.Scrollback(); sb != nil && sb.Len() >= ptyScrollbackLines {
		b.WriteString(wire.ArchiveNotePrefix)
		fmt.Fprintf(&b, "本会话为终端明文快照归档、无结构化 transcript，历史缓冲已达上限 %d 行——更早内容已滚出、未能保留。\n\n", ptyScrollbackLines)
	}
	// scrollback 历史（仅主屏；alt 屏无 scrollback）。
	if !s.emu.IsAltScreen() {
		for _, line := range s.emu.Scrollback().Lines() {
			b.WriteString(strings.TrimRight(plaintextLine(line), " "))
			b.WriteByte('\n')
		}
	}
	w, h := s.emu.Width(), s.emu.Height()
	for y := 0; y < h; y++ {
		var row strings.Builder
		for x := 0; x < w; x++ {
			if c := s.emu.CellAt(x, y); c != nil && c.Content != "" {
				row.WriteString(c.Content)
			} else {
				row.WriteByte(' ')
			}
		}
		b.WriteString(strings.TrimRight(row.String(), " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// emitFinalSnapshot 把会话结束那一刻的终端回滚缓冲上行给 relay 持久化。
func (s *ptySession) emitFinalSnapshot() {
	data, lastSeq, _, _ := s.Snapshot()
	if len(data) == 0 {
		return
	}
	data, _ = termmark.StripCommandLines(data)
	// 终屏快照会被 relay 落库、被云鸢的读屏工具读到：已知形态的密钥在出 daemon 之前就脱敏（牵线 KR-SNAP）。
	if f, err := wire.NewFrame(wire.TypeTermSnapshotPersist, wire.TermSnapshotPersist{
		SessionID: s.sessionID,
		DataB64:   base64.StdEncoding.EncodeToString(redact.Terminal(data)),
		LastSeq:   lastSeq,
	}); err == nil {
		s.sup.emit(f)
	}
}

// WriteInput 把 web 按键 / 粘贴字节写进 PTY stdin。
//
// 🔴 写进去之前先让粘贴服从终端**此刻**的模式：`?2004` 关着时摘掉网页附加的
// bracketed-paste 标记（见 pty_paste_mode.go）。判据只有 daemon 有——网页那边不知道当前
// 模式，也不该知道。不摘的后果是隐藏输入拿到的第一个字节是 ESC，粘进去的 key 凭空多了
// 六个字符（2026-08-31 用户实撞）。
func (s *ptySession) WriteInput(data []byte) error {
	s.noteActivity() // 输入触点（用户在敲 = 活跃）：升级避让门据活跃窗口判忙
	s.noteRawInput() // 交互快 flush 窗口触点；裸字节不作废证明，见 noteRawInput
	data = s.pasteStripper.strip(data, s.bracketedPasteOn())
	if len(data) == 0 {
		// 整帧只有一对标记：模式关着时它本来就不该存在，写个空进去没有意义。
		return nil
	}
	s.noteViewerKeys(data) // 写之前记：字一进终端就可能被读到，送达那边不能看漏
	n, err := s.backend().Write(data)
	// Pasted line breaks are drafts. Only a separately submitted Enter can begin work.
	if err == nil && (string(data) == "\r" || string(data) == "\n") {
		if n != len(data) {
			return io.ErrShortWrite
		}
		s.memberWorking.Store(true)
		s.enterWritten.Store(true)
		if s.sup != nil {
			s.sup.armOpencodeEffortReadbackDeadline(s.sessionID, s)
		}
	}
	return err
}

// noteInput 记一次用户输入类动作时刻（热路径无锁），并让「有人在等」的证明作废。
// 注入文字、提交、附件、点选这类语义化的写入都走它：它们都是冲着这张菜单（或输入框）去的，用掉一次就是用掉了。
func (s *ptySession) noteInput() {
	s.convSignal.Store(nil)
	s.lastInputNano.Store(time.Now().UnixNano())
}

// noteRawInput 是 WriteInput 的触点：终端里的裸字节只记「有过输入」，**一律不作废**「有人在等」的证明。
//
// 裸字节是什么（方向键、回车、焦点、鼠标、终端应答，SS3 还是 CSI 写法）云鸢不去分类：以屏幕为准。
// 用户在终端里真的答掉了菜单，菜单就从屏幕上消失，revokeResolvedConvSignal 随即作废证明；同一块屏幕换成了
// 另一个问题，卡 ID（只由问题本身决定）对不上，旧卡的点选照样被拒。曾经任何输入都清证明：菜单还在屏上、
// 证明却没了，之后网页上每次点选都被判「菜单已变更」（2026-10-23 用户实撞，点了没反应）。
// 证明另外在原生事件给出 active / completed、被新一代证明取代时作废。
func (s *ptySession) noteRawInput() {
	s.lastInputNano.Store(time.Now().UnixNano())
}

// recentInput 报告最近 ptyInteractiveWindow 内是否有过用户输入类动作——Run 输出泵据此决定小输出
// 是否走 3ms 交互快 flush。
func (s *ptySession) recentInput() bool {
	last := s.lastInputNano.Load()
	return last != 0 && time.Since(time.Unix(0, last)) <= ptyInteractiveWindow
}

// ptySession（真 TUI 主路会话）必须实现活跃计时绑定 + await-input 自报——否则升级避让门对 TUI 会话
// 退化为「仅 seed、永不更新活跃 / 无 await-input 判忙」，静默失效。编译期钉死。
var (
	_ activityBindable      = (*ptySession)(nil)
	_ awaitInputProbe       = (*ptySession)(nil)
	_ awaitInputDetailProbe = (*ptySession)(nil)
	_ runtimeEndedProbe     = (*ptySession)(nil)
	_ terminalEndingProbe   = (*ptySession)(nil)
)

// bindActivity 接住 supervisor 的活跃计时指针（spawn 时 seedActivityLocked 调）。
func (s *ptySession) bindActivity(a *atomic.Int64) { s.activity = a }

// noteActivity 记一次字节活跃时刻（emitOutput / WriteInput 触点调，热路径无锁）。nil-safe。
func (s *ptySession) noteActivity() {
	if s.activity != nil {
		s.activity.Store(time.Now().UnixNano())
	}
}

// workspaceTrustPrompt is an alert only: screen text is not authority to answer
// or approve a menu. Only registered trust screens count: the existing Claude
// dialog (legacyWorkspaceTrust) and startup markers that name a trust screen.
// Codex attaches with --remote and shows no trust menu (0.161.0 / 0.167.0, untrusted workspace).
func workspaceTrustPrompt(spec ttySpec, screen string) bool {
	lower := strings.ToLower(screen)
	if spec.legacyWorkspaceTrust && quotaTTYTrustPrompt(lower) &&
		(strings.Contains(lower, "folder") || strings.Contains(lower, "directory") || strings.Contains(lower, "workspace")) {
		return true
	}
	for _, marker := range workspaceTrustMarkers(spec) {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func workspaceTrustMarkers(spec ttySpec) []string {
	var markers []string
	for _, marker := range spec.composerReady.startupMarkers {
		if marker = strings.ToLower(marker); isTrustMarker(marker) {
			markers = append(markers, marker)
		}
	}
	return markers
}

// isTrustMarker：这条启动标记说的是「信任这个目录吗」的启动画面（只在输入框首次就绪前算数）。
func isTrustMarker(marker string) bool {
	return strings.Contains(strings.ToLower(marker), "trust")
}

// workspaceTrustOnScreen matches a trust screen only before the composer is first
// ready. Afterwards the same words are conversation text, such as search results.
func (s *ptySession) workspaceTrustOnScreen() bool {
	if s.composerSeenReady.Load() || !s.tty.legacyWorkspaceTrust && len(workspaceTrustMarkers(s.tty)) == 0 {
		return false
	}
	screen := s.menuScreen()
	if workspaceTrustPrompt(s.tty, string(screen)) {
		return true
	}
	if _, ready := tuiInputBox(s.convVendor, screen); ready && !startingUp(s.convVendor, screen, false) {
		s.composerSeenReady.Store(true)
	}
	return false
}

func (s *ptySession) maybeDetectWorkspaceTrust() {
	if s.sup == nil || s.convVendor == "" {
		return
	}
	blocked := s.workspaceTrustOnScreen()
	if blocked == s.workspaceTrustAlert.Load() {
		return
	}
	if blocked {
		if s.sup.setTUIBlocked(s.sessionID, s.convVendor, true, "", "workspace-trust", "", 0) {
			s.workspaceTrustAlert.Store(true)
		}
	} else {
		s.sup.setTUIBlocked(s.sessionID, s.convVendor, false, "", "workspace-trust", "", 0)
		s.workspaceTrustAlert.Store(false)
	}
}

// awaitingInput 报告本会话此刻是否停在 await-input 态（原生 permission / 菜单 / 提问提示）。
// **按需**扫当前屏尾识别结构化菜单（如 Claude/Kimi 的权限 / 提问提示）——供升级避让门把「字节静默但在等
// 用户输入」的会话显式判忙，不误判空闲杀掉可恢复上下文。仅有可靠菜单探测器的 vendor 返回真值；
// 其余无 ttySpec.menuDetect 的 vendor 恒 false。**不依赖 MenuDetect 总开关**
// （那只 gate 向 web emit chips；此处只读屏尾判态、不上行），故默认配置下 await-input 判忙照样生效。
func (s *ptySession) awaitingInput() bool {
	if s.workspaceTrustOnScreen() {
		return true
	}
	if s.tty.menuDetect == nil {
		return false
	}
	data := s.menuScreen()
	if panel := nativePanelFor(s.convVendor); panel != nil {
		if p := panel(data); p.present {
			return true
		}
	}
	tail := data
	if len(tail) > menuDetectTailBytes {
		tail = tail[len(tail)-menuDetectTailBytes:]
	}
	_, ok := s.tty.menuDetect(tail)
	return ok
}

// awaitInputDetail 与 awaitingInput 同一次屏尾扫描，额外带出菜单 prompt（如 kimi 的
// "Run this command?" / question 提问行），供 session.blocked 通知文案透出等待内容。
func (s *ptySession) awaitInputDetail() (bool, string) {
	if s.workspaceTrustOnScreen() {
		return true, ""
	}
	if s.tty.menuDetect == nil {
		return false, ""
	}
	data := s.menuScreen()
	if panel := nativePanelFor(s.convVendor); panel != nil {
		if p := panel(data); p.present {
			return true, p.menu.prompt
		}
	}
	tail := data
	if len(tail) > menuDetectTailBytes {
		tail = tail[len(tail)-menuDetectTailBytes:]
	}
	menu, ok := s.tty.menuDetect(tail)
	if !ok {
		return false, ""
	}
	return true, menu.prompt
}

// Resize 调 PTY 窗口尺寸（agent TUI 重排），并同步 VT 屏幕模型尺寸（[残影修]），
// 让 emu 的网格与 PTY 一致——否则快照按旧尺寸渲染、web 按新尺寸 fit，又回到尺寸不一致的残影老路。
func (s *ptySession) Resize(cols, rows uint16) error {
	if observer := s.diagnostic.Load(); observer != nil && observer.Resize != nil {
		observer.Resize("before", time.Now(), cols, rows)
		defer func() { observer.Resize("after", time.Now(), cols, rows) }()
	}

	if cols == 0 || rows == 0 {
		return s.backend().Resize(cols, rows) // 非法尺寸交底层兜底（ResizeTerm 已挡 <=0，此为纵深防御）
	}
	s.emuMu.Lock()
	// 同尺寸短路（[残影修·去冗余 SIGWINCH]）：重连/切格 forceResize、同尺寸重挂会重发相同尺寸；照发 SIGWINCH
	// 会让 claude 在输入行有长文本时按同列重排残影 → emu 吃进快照、每次重连越积越长。尺寸没变就别惊动 PTY。
	if cols == s.curCols && rows == s.curRows {
		s.emuMu.Unlock()
		return nil
	}
	if s.emu != nil {
		s.emu.Resize(int(cols), int(rows))
		if s.modes != nil {
			s.modes.resize(int(rows))
		}
	}
	s.curCols, s.curRows = cols, rows
	s.resizedAt.Store(time.Now().UnixNano())
	s.emuMu.Unlock()
	return s.backend().Resize(cols, rows)
}

// AttachFile 把 web 上传的图片/文件落到 <workspace>/.kite-uploads/、把绝对路径注入 PTY stdin
// 文件名净化 + os.CreateTemp 唯一化防覆盖/路径穿越。返回绝对路径供日志。
func (s *ptySession) AttachFile(mime, name string, data []byte) (string, error) {
	return s.AttachFileAt(s.workspace, mime, name, data)
}

// AttachFileAt is the production relay path: ProcSupervisor passes the canonical workspace
// returned by canonicalWorkspaceWithinPolicy, and all subsequent filesystem operations use that
// returned spelling rather than the request's potentially symlinked spelling.
func (s *ptySession) AttachFileAt(workspace, mime, name string, data []byte) (string, error) {
	if workspace == "" {
		return "", fmt.Errorf("会话无工作区，无法落地附件")
	}
	dir, err := resolveInWorkspace(workspace, ".kite-uploads")
	if err != nil {
		return "", err
	}
	if err := prepareUploadDirectory(dir); err != nil {
		return "", err
	}
	path, err := writeAttachmentFile(dir, mime, name, data)
	if err != nil {
		return "", err
	}
	s.noteInput() // 附件注入=用户输入
	if _, werr := s.backend().Write([]byte(s.tty.formatFileRef(path))); werr != nil {
		return path, werr
	}
	return path, nil
}

// writeAttachmentFile 把一份附件字节落进上传目录，返回落地路径。
// 抽出来是因为「落盘」与「注入输入行」现在有两个消费者：term.attach 落一个就注一个，
// term.compose 要先把几张图都落好、再连同正文一次性写进输入行（见 ComposeDraft）。
func writeAttachmentFile(dir, mime, name string, data []byte) (string, error) {
	base, ext := safeAttachName(name, mime)
	f, err := os.CreateTemp(dir, base+"-*"+ext)
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, werr := f.Write(data); werr != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", werr
	}
	if cerr := f.Close(); cerr != nil {
		return "", cerr
	}
	return path, nil
}

// ComposeDraft 把一整条草稿（正文 + 几个附件）填进 PTY 输入行，**不提交**。
//
// 三件事按顺序发生，缺一条都会出问题：
//
//  1. **先换一行**（leadingNewline）：用户输入行里可能已经敲了半句话，直接写会黏在后面。
//     换行不能裸写 \n——在没开 bracketed paste 的 TUI 里那就是提交键，等于替用户按了回车。
//     所以整段（换行 + 正文 + 路径）在 TUI 开着 ?2004 时用 bracketed paste 包裹：包裹内的
//     换行是字面换行，TUI 当多行输入的一部分收下。没开 ?2004 时退化成用空格分隔——
//     不好看，但绝不会替用户提交（诚实降级优先于好看）。
//  2. **附件先全部落盘再拼**：落一张注一张的话，中途失败会在输入行里留下半截路径。
//  3. **全程不写 \r**：这是「不主动发送」的字面意思——用户在终端里看一眼，自己按回车。
func (s *ptySession) ComposeDraft(text string, attachments []composeAttachment, leadingNewline bool) error {
	if strings.ContainsRune(text, 0x1b) {
		// 与 Prompt 同口径：裸 ESC 能提前闭合 bracketed paste、注入任意控制序列。
		return fmt.Errorf("正文含 ESC 控制字符，拒绝注入终端")
	}
	workspace := s.workspace
	if workspace == "" && len(attachments) > 0 {
		return fmt.Errorf("会话无工作区，无法落地附件")
	}

	var paths []string
	if len(attachments) > 0 {
		dir, err := resolveInWorkspace(workspace, ".kite-uploads")
		if err != nil {
			return err
		}
		if err := prepareUploadDirectory(dir); err != nil {
			return err
		}
		for _, a := range attachments {
			path, err := writeAttachmentFile(dir, a.Mime, a.Name, a.Data)
			if err != nil {
				return err
			}
			paths = append(paths, path)
		}
	}

	body := strings.ReplaceAll(text, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	for _, p := range paths {
		if body != "" {
			body += "\n"
		}
		body += s.tty.formatFileRef(p)
	}
	if body == "" {
		return nil
	}

	bracketed := s.bracketedPasteOn()
	if leadingNewline {
		if bracketed {
			body = "\n" + body
		} else {
			// 没开 bracketed paste：换行会被当提交，只能用空格把它与前面的输入隔开。
			body = " " + body
		}
	}
	if !bracketed {
		// 同理，正文里的换行也会被逐行当回车——退化成空格，宁可挤在一行也不替用户发出去。
		body = strings.ReplaceAll(body, "\n", " ")
	} else {
		body = bracketedPasteStart + body + bracketedPasteEnd
	}
	s.noteInput() // 填草稿=用户输入
	_, err := s.backend().Write([]byte(body))
	return err
}

// composeAttachment 是 ComposeDraft 收到的一个附件（字节已解出并校验）。
type composeAttachment struct {
	Name string
	Mime string
	Data []byte
}

// AttachFileRef 把 workspace 内已存在文件/目录的引用注入 PTY 输入行。
//
// 与 AttachFile 区分：不收字节、不落临时文件——拖拽 workspace 已有路径时只需注入引用。过同款沙箱
// （resolveInWorkspace 防 ../ / 绝对路径 / symlink 逃逸）确认 relPath 真落在 root 内且目标存在，
// 然后注入**相对 workspace 的路径**（agent cwd=workspace，`@相对路径` 才解析得到）经 ttySpec.formatFileRef
// 按 vendor 分流（裸路径 / @）。注入走 backend.Write（与 AttachFile 同口径）。
//
// 控制字符卫生（[review b]）：清洗后的 ref 含 \r/\n 一律拒——否则注入 PTY 会被当回车提交 / 多行污染
// 输入行（红线 G1：宁可诚实回错也不注入不可控字节）。root 空回落会话自身 workspace（二者同源）。
func (s *ptySession) AttachFileRef(root, relPath string) (string, error) {
	if root == "" {
		root = s.workspace
	}
	if root == "" {
		return "", fmt.Errorf("会话无工作区，无法注入文件引用")
	}
	// 沙箱解析：拒穿越 / 绝对路径 / symlink 逃逸；绝对路径仅用于校验存在，不注入。
	abs, err := resolveInWorkspace(root, relPath)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(abs); statErr != nil {
		return "", fmt.Errorf("文件不存在")
	}
	// 注入相对路径（cwd=workspace 下 `@相对路径` 才解析得到）；Clean 去前导 ./ 防注入歧义。
	ref := filepath.Clean(relPath)
	if ref == "." || ref == "" {
		return "", fmt.Errorf("不能引用工作区根")
	}
	// 控制字符卫生：含换行/回车拒注入（防被当回车提交 / 多行污染输入行）。
	if strings.ContainsAny(ref, "\r\n") {
		return "", fmt.Errorf("路径含非法控制字符")
	}
	s.noteInput() // 引用注入=用户输入
	if _, werr := s.backend().Write([]byte(s.tty.formatFileRef(ref))); werr != nil {
		return ref, werr
	}
	return ref, nil
}

// bracketed paste 包裹序列：告诉 TUI「这一整段是一次粘贴」，段内 \n 按插入换行处理、不当回车提交。
const (
	bracketedPasteStart = "\x1b[200~"
	bracketedPasteEnd   = "\x1b[201~"
)

// bracketedPasteOn 取会话当前的 ?2004 状态（emuMu 守 modes，与喂字节串成原子）。
func (s *ptySession) bracketedPasteOn() bool {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	return s.modes.bracketedPasteOn()
}

// Prompt 把一整段正文注入 PTY 输入行并提交（领队 / 执行体的首条契约、MCP 远程发消息走此路；
// 网页端有人在看时走 term.input 逐键直发、不经这里）。
//
// 🔴 三条真机血泪（领队契约「躺在输入框里发不出去」根因，与 web 草稿层 termDraft.ts 同源）：
//  1. **正文与提交回车必须分两次写、中间留停顿**。并进同一次 write 时，\r 落在 TUI 的粘贴突发探测窗内，
//     被当成「粘贴内的换行」插入输入行——契约整段可见、agent 却一动不动。停顿长度按 vendor 取
//     （ttySpec.enterSettle，codex 最宽）。
//  2. **多行正文在 TUI 开着 ?2004 时用 bracketed paste 包裹**：否则内嵌 \n 可能被逐行当回车，把一份契约
//     切成好几个 turn。TUI 没开 ?2004 就裸写，绝不盲发包裹序列（会变成输入行里的垃圾字符）。
//     Codex 单行同样明确粘贴：接收端积压可能抹掉发送端停顿，必须界定正文与提交回车。
//  3. **正文里的裸 ESC 一律拒发**：既能提前闭合 bracketed paste、也能注入任意控制序列（与 AttachFileRef
//     的控制字符卫生同口径）。诚实回错 + 上报，不做「过滤后照发」的静默篡改。
//
// 停顿是同步 sleep（调用方多为独立 goroutine）。两次 write 都成功才返回 nil，
// 失败即上报 session.error；写入成功不等于 TUI 已执行。
func (s *ptySession) Prompt(p wire.SessionPrompt) error {
	if p.Text == "" {
		return nil
	}
	if strings.ContainsRune(p.Text, 0x1b) {
		return fmt.Errorf("正文含 ESC 控制字符，拒绝注入终端")
	}
	// 归一换行：裸 \r 会被 TUI 当提交键，一段正文里混着 \r 就会在中途把半截契约发出去。
	body := strings.ReplaceAll(p.Text, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	if (strings.Contains(body, "\n") || s.tty.promptSingleLinePaste) && s.bracketedPasteOn() {
		body = bracketedPasteStart + body + bracketedPasteEnd
	}
	s.noteInput() // 注入=用户输入
	if _, err := s.backend().Write([]byte(body)); err != nil {
		return err
	}
	time.Sleep(s.tty.enterSettle())
	s.noteInput()
	_, err := s.backend().Write([]byte{'\r'})
	if err == nil {
		s.memberWorking.Store(true)
		s.enterWritten.Store(true)
	}
	return err
}

// Resolve / AnswerQuestion：真 TUI 审批 / 提问回归终端原生（用户在网页终端操作），无独立通道——空实现。
// （决策留痕：CLI 选项点选**不复用 AnswerQuestion**——它是 no-op、复用 = 回选无效；M2 走全新
// term.menu.select → SelectMenu 按键注入路，与 headless question 路彻底隔离，AnswerQuestion no-op 保持不动。）
func (s *ptySession) Resolve(wire.PermissionResponse) error    { return nil }
func (s *ptySession) AnswerQuestion(wire.QuestionAnswer) error { return nil }

// maybeDetectMenu 在 emitOutput 末尾只读探测真 TUI 选项菜单：仅本 vendor 有探测器且总开关开时跑。
// 复用 ring 拷贝（只读，不另起旁路读 PTY、不写 PTY、不违注入红线）；签名去抖：菜单签名不变不重发。
// ok=false（识别不出）也 emit 一帧空 Options 让 web 清 chips（菜单消失），但去抖保证「持续无菜单」不刷帧。
func (s *ptySession) maybeDetectMenu() {
	shells := s.sup != nil && s.sup.shellsEnabled.Load()
	if carrierExact(s.convVendor) == carrierClaudeTx && (s.stopArm.Load() != nil || shells) {
		data := s.menuScreen()
		if shells {
			s.maybeReportShells(data)
		}
		s.detectMenuScreen(data)
		s.maybeSettleStop(data)
		return
	}
	s.detectMenuScreen(nil)
}

func (s *ptySession) detectMenuScreen(data []byte) {
	if s.tty.menuDetect == nil || !s.sup.menuDetectEnabled() || s.permHeld.Load() {
		return
	}
	if data == nil {
		data = s.menuScreen()
	} // 当前屏，只读，不含滚屏历史
	tail := data
	if len(tail) > menuDetectTailBytes {
		tail = tail[len(tail)-menuDetectTailBytes:]
	}
	m, ok := s.detectEmitMenu(tail)
	sig := ""
	if ok {
		sig = menuSig(m) + menuStateSig(m)
	}
	s.menuMu.Lock()
	if sig == s.lastMenuSig { // 去抖：签名不变（含持续无菜单 ""）不重发
		s.menuMu.Unlock()
		return
	}
	s.lastMenuSig = sig
	s.menuMu.Unlock()
	s.emitMenu(m, ok)
}

// emitMenu 把探测结果构造成 wire.TermMenu 上行（只直播不落库，对标 term.output）。
// ok=false → Options=nil、MenuID=""（菜单消失，web 清 chips）。
func (s *ptySession) emitMenu(m detectedMenu, ok bool) {
	ev := wire.TermMenu{SessionID: s.sessionID, HighlightIndex: -1, Options: []wire.TermMenuOption{}}
	if ok {
		ev.MenuID = menuSig(m)
		ev.Style = m.style
		ev.Prompt = m.prompt
		ev.Multi = m.multi
		// 工具确认框：和对话卡同一份核对结果，让读菜单的智能体也看得到是哪个工具、什么参数。
		if signal := s.convSignal.Load(); signal != nil && signal.tool != nil {
			if verified, _, matched := detectTrustedConvMenu(s.convVendor, s.conversationScreen(), signal); matched {
				ev.Prompt = truncateACPRunes(signal.tool.Name+"\n"+verified.prompt, 499) // 参数已遮盖
			}
		}
		ev.Options, ev.HighlightIndex = offeredMenuOptions(m)
	}
	if f, err := wire.NewFrame(wire.TypeTermMenu, ev); err == nil {
		s.sup.emit(f)
	}
}

// SelectMenu 把 web 的菜单点选翻译成裸字节注入 PTY（取代草案「复用 no-op AnswerQuestion」）：
// 编号菜单发数字 + 回车；箭头菜单据当前高亮位发若干方向键 + 回车。注入前**重探校验 menuID**（stale guard）：
// 菜单已变/已消失即不注入、发一帧空 term.menu 让 web 清 chips（红线：绝不盲注到错位置）。
func (s *ptySession) SelectMenu(menuID string, optIndex int) error {
	return s.AnswerMenu(menuID, menuAnswer{index: optIndex})
}

// selectPlain 是「点一下就答」的普通选项（含 conv 的普通选项与旧式菜单 chips）：一次写入，不读回。
func (s *ptySession) selectPlain(menuID string, optIndex int) error {
	conversation := strings.HasPrefix(menuID, "conv:")
	if s.tty.menuDetect == nil && !conversation {
		return &menuSelectError{code: wire.MenuReasonUnsupported, msg: "该 vendor 无菜单探测，忽略点选"}
	}
	var m detectedMenu
	var ok bool
	if conversation {
		// 校验与最后的写入共用 convMu，卡片被收起之后不会再有点选漏过去。
		s.convMu.Lock()
		defer s.convMu.Unlock()
		if s.permWait != nil {
			return &menuSelectError{code: wire.MenuReasonChanged, msg: "菜单已变更，点选作废"}
		}
		m, ok = s.detectConversationMenu(s.conversationScreen())
	} else {
		tail := s.menuScreen()
		if len(tail) > menuDetectTailBytes {
			tail = tail[len(tail)-menuDetectTailBytes:]
		}
		m, ok = s.detectEmitMenu(tail)
	}
	wantID := menuSig(m)
	if conversation {
		wantID = convInteractionID(m, s.convSignal.Load())
	}
	if !convMenuCurrent(ok, wantID, menuID) {
		// stale guard：菜单已变/已消失 → 不注入，清去抖签名 + 发空 term.menu 让 web 回落键条。
		s.menuMu.Lock()
		s.lastMenuSig = ""
		s.menuMu.Unlock()
		s.emitMenu(detectedMenu{}, false)
		return &menuSelectError{code: wire.MenuReasonChanged, msg: "菜单已变更，点选作废"}
	}
	if !conversation && (m.userOnly || optIndex >= 0 && optIndex < len(m.options) && m.options[optIndex].userOnly) {
		return &menuSelectError{code: wire.MenuReasonUnsupported, msg: "user confirmation required"}
	}
	if optIndex < 0 || optIndex >= len(m.options) {
		return &menuSelectError{code: wire.MenuReasonOutOfRange, msg: "点选越界"}
	}
	seq := menuKeys(m, optIndex)
	s.noteInput()                    // 菜单点选=用户输入
	_, err := s.backend().Write(seq) // 与 WriteInput 同口径，经 backend 写 PTY
	return err
}

// menuKeys 是在菜单 m 上选第 optIndex 项要按的键。
func menuKeys(m detectedMenu, optIndex int) []byte {
	if key := m.options[optIndex].key; key != "" { // 编号菜单：数字 + 回车（最稳，design-spec c）
		return append([]byte(key), '\r')
	}
	// 箭头高亮菜单：算高亮→目标步数，方向键 + 回车
	var seq []byte
	delta := optIndex - m.highlightIndex
	down, up := []byte{0x1b, '[', 'B'}, []byte{0x1b, '[', 'A'}
	for i := 0; i < delta; i++ {
		seq = append(seq, down...)
	}
	for i := 0; i < -delta; i++ {
		seq = append(seq, up...)
	}
	return append(seq, '\r')
}

// Stop 中断当前 turn（进程存活、可续）：向 PTY 写该 vendor 的 TUI 原生中断键。
// agent TUI 的 turn 中断按 ttySpec 注入（多数为 Esc 而非 Ctrl-C）；opencode 需「Esc → 停顿 80ms → 再 Esc」冲出。
func (s *ptySession) Stop() error {
	s.preemptQuestionDrive()
	ib := s.tty.interrupt()
	s.noteInput() // 中断键=用户输入
	// poll-ok: 撤回以记录里的 popAll 为主信号，上限 1 秒，见 stop_withdraw.go
	if err := s.withdrawNativeQueue(); err != nil {
		return err
	}
	var arm *stopArm
	if carrierExact(s.convVendor) == carrierClaudeTx && s.convProj != nil && !s.closed.Load() {
		if id, state := s.convProj.CurrentTurn(); state == wire.ConvTurnRunning {
			arm = &stopArm{turnID: id, seq: uint64(s.seq.Load())}
			s.stopArm.Store(arm)
			if s.closed.Load() {
				s.stopArm.CompareAndSwap(arm, nil)
			}
		}
	}
	if _, err := s.backend().Write(ib); err != nil {
		if arm != nil {
			s.stopArm.CompareAndSwap(arm, nil)
		}
		return err
	}
	if s.tty.interruptFlush {
		time.Sleep(interruptFlushDelay)
		if _, err := s.backend().Write(ib); err != nil {
			return err
		}
	}
	return nil // 轮次由原生记录或 Claude 停止后恢复的输入框收束
}

// Close 终结会话：经 backend.Close 杀进程（组）+ 关句柄 → Run 读循环结束 → reap → emit session.done。
// 幂等（closeOnce）。平台各自的「宽限期后强杀」语义在 backend.Close 内。
func (s *ptySession) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.stopArm.Store(nil)
		s.stopAITitle() // 停 ai-title 去抖 timer，防会话结束后回调空转
		s.releasePermission()
		// 不在这里停 codex panel tailer：Close 只负责促使 PTY EOF/Wait，Run 随后会同步 final scan +
		// join。若此处先关 tailer，kill 边界最后落盘的 subagent 终态会永久漏读。
		s.restartMu.Lock()
		defer s.restartMu.Unlock()
		_ = s.backend().Close()
	})
	return nil
}

// ForceKill 同步强杀本会话进程（组/树），供 daemon 自更新退出前收口：
// 直调 backend.ForceKill（Unix `kill(-pid,SIGKILL)` / Windows `TerminateJobObject`）——无 SIGTERM 宽限、
// 无异步 goroutine，返回即致命信号已发出，绝不把 SIGKILL 留在会被 os.Exit 摧毁的 goroutine 里。
//
// **绝不与 Close 共用 closeOnce 门控 be.ForceKill**（对抗式核验发现的竞态）：若并发的 web SessionKill /
// 9C 重启已抢先 Close（Unix 只同步发 SIGTERM + 把 SIGKILL 兜底推进 3s goroutine，会被随即 os.Exit 摧毁），
// 共用 once 会让本 ForceKill 沦为 no-op → SIGTERM-ignoring 会话（shell / mid-syscall TUI）在 os.Exit 后
// 成孤儿，正是本修复要闭合的窗口。故直发 be.ForceKill（幂等：Unix reaped 守卫 + 幂等 ptmx 关 + 组 SIGKILL；
// Windows TerminateJobObject 幂等），确保同步 SIGKILL 一定发出。closeOnce.Do(空) 抢占 once，防随后 Close 再
// 走 be.Close 冗余 SIGTERM/arm goroutine。标 closed=true 使 Run 收尾按 killed 记。
func (s *ptySession) ForceKill() error {
	s.closed.Store(true)
	s.closeOnce.Do(func() {}) // 抢占 once，防随后 Close 再发冗余 SIGTERM；但 be.ForceKill 无论 once 是否已被 Close 消费都必发
	s.releasePermission()
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	return s.backend().ForceKill()
}

// ── OS 无关辅助（env / 文件名净化 / 上传清理）：Unix 与 Windows 真 TUI 共用 ───────────────────────

// ptyEnv 继承宿主环境 + 强制覆盖终端环境（保订阅态：不动 HOME、不注入 API key）。
// 强制 TERM=xterm-256color（网页 xterm.js 兼容）/ COLORTERM=truecolor / UTF-8 locale。
func ptyEnv() []string {
	env := make(map[string]string, len(os.Environ())+3)
	for _, e := range os.Environ() {
		if i := strings.IndexByte(e, '='); i > 0 {
			key := e[:i]
			// 这些身份 / 凭据是每会话下发的，绝不是 daemon 级默认值。剥掉误继承的旧值：
			// 普通会话因此看不到它们，显式下发的一次性值也只有唯一一处权威来源。
			if key == "DEERLIGHT_CONTEXT_TOKEN" || key == "DEERLIGHT_WRITE_TOKEN" || key == codexOriginEnv || key == mcpSessionKeyEnv {
				continue
			}
			env[key] = e[i+1:]
		}
	}
	env["TERM"] = "xterm-256color"
	env["COLORTERM"] = "truecolor"
	if !localeIsUTF8(env) {
		env["LANG"] = "C.UTF-8"
		delete(env, "LC_ALL")
		delete(env, "LC_CTYPE")
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	// 系统代理透传：探测本机系统代理并入 env，让 codex/claude/opencode/shell
	// 子进程吃得到代理出口；只在用户未显式设过任何 *_PROXY 时注入（mergeProxyEnv 内尊重不覆盖）。
	out = mergeProxyEnv(out, detectSystemProxy())
	return out
}

// localeIsUTF8 报告环境 locale 是否已是 UTF-8（LC_ALL > LC_CTYPE > LANG 任一含 UTF-8 即算）。
func localeIsUTF8(env map[string]string) bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		v := strings.ToUpper(env[k])
		if strings.Contains(v, "UTF-8") || strings.Contains(v, "UTF8") {
			return true
		}
	}
	return false
}

// safeAttachName 把 web 上报的附件名净化成安全的 base + ext。
func safeAttachName(name, mime string) (base, ext string) {
	name = filepath.Base(strings.TrimSpace(name))
	ext = filepath.Ext(name)
	base = sanitizeFileToken(strings.TrimSuffix(name, ext))
	ext = sanitizeFileToken(ext)
	if base == "" || base == "." {
		base = "upload"
	}
	if ext == "" || ext == "." {
		ext = extFromMime(mime)
	}
	return base, ext
}

// sanitizeFileToken 只保留 [A-Za-z0-9._-]，其余换 _（防路径穿越 / shell 注入 / 控制字符）。
func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// .kite-uploads 清理策略阈值。
const (
	uploadsTTL      = 24 * time.Hour
	uploadsCapBytes = 128 * 1024 * 1024 // 128MB
)

// cleanupUploads 对 .kite-uploads 目录做 TTL + 容量上限清理（best-effort）。
func cleanupUploads(dir string) {
	cleanupUploadsWithLimits(dir, uploadsTTL, uploadsCapBytes)
}

func cleanupUploadsWithLimits(dir string, ttl time.Duration, capBytes int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		path string
		size int64
		mod  time.Time
	}
	var files []item
	var total int64
	now := timeNow()
	for _, e := range entries {
		if e.IsDir() || e.Name() == ".gitignore" {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		if now.Sub(info.ModTime()) > ttl {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		files = append(files, item{path: filepath.Join(dir, e.Name()), size: info.Size(), mod: info.ModTime()})
		total += info.Size()
	}
	if total <= capBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= capBytes {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
}

// extFromMime 据 mime 给图片附件补扩展名（无名截图常无扩展名）；未知回落 .bin。
func extFromMime(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	default:
		return ".bin"
	}
}

// Common staging directory policy for workspace uploads and terminal attachments.
func prepareUploadDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".gitignore"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		_, writeErr := f.WriteString("*\n")
		closeErr := f.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
	} else if !os.IsExist(err) {
		return err
	}
	cleanupUploads(dir)
	return nil
}

// abandonStackLimit 是弃置 Run 时写进日志的 goroutine 栈的上限。
const abandonStackLimit = 64 << 10

// AbandonRun 由关闭看门在强杀后仍收不完时调用：把全部 goroutine 栈写进日志一次（定位卡在哪），
// 后台回收子进程，自己报 session.done（closed=true，码是 killed），再做 Run 之后的收尾把它从登记表移除。
// 卡住的 Run 之后若自己返回，emitDone 与收尾都有 once，不会再做一遍。
func (s *ptySession) AbandonRun(reason string) {
	s.abandonOnce.Do(func() {
		endStart := time.Now()
		// 弃置点也封住面板：置位之后迟到的面板帧一律丢弃，并让 tailer 尽快退出，不再等它。
		s.panelSealed.Store(true)
		s.panelMu.Lock()
		if s.panelStop != nil {
			close(s.panelStop)
			s.panelStop, s.panelFinalize, s.panelDone = nil, nil, nil
		}
		s.panelMu.Unlock()
		buf := make([]byte, abandonStackLimit)
		n := runtime.Stack(buf, true)
		if s.sup != nil && s.sup.log != nil {
			s.sup.log.Error("会话关闭后收尾卡住，弃置 Run", zap.String("session", s.sessionID),
				zap.String("reason", reason), zap.String("step", s.endStepValue()),
				zap.Duration("took", time.Since(endStart)), zap.String("stacks", string(buf[:n])))
		}
		go func() { _ = s.backend().Wait() }()
		if !s.emitDoneBounded(doneDurableLimit) {
			return
		}
		s.doneReported.Store(true)
		if s.finishRun != nil {
			s.finishRun()
		}
	})
}
