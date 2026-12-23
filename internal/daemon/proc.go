package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/journey"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// BlobFetcher 取回 relay 暂存的附件（dataRef → mime + base64）。
type BlobFetcher func(dataRef string) (mime, b64 string, err error)

// stderrTailLines 是缓存的 stderr 尾部行数（环形）；起会话失败上报时回传给 web 自诊断。
const stderrTailLines = 50

// errUpgradeDraining 表示 daemon 正处于自更新强制清理阶段（即将 os.Exit 重启换二进制），暂拒新会话
// 此刻起的会话既会被立即强杀、也无处存活，如实拒绝而非静默起一个必死会话。
var errUpgradeDraining = errors.New("daemon: 自更新清理在途，暂拒新会话")

// agentExecCmd 构建 agent 子进程命令（跨平台 launcher）。
//
// Windows 上 npm 装的 claude 是 `claude.cmd`/`.bat` shim，`CreateProcess` 不能直接跑批处理
// → 先 `exec.LookPath`（含 PATHEXT）解析绝对路径，再按后缀包一层（见 agentExecCmdResolved）。
//
// 类 Unix：PATH 命中沿用裸 bin 直跑（零行为变更）；PATH miss → per-vendor 私有落点兜底、命中用绝对
// 路径（官方脚本装进 ~/.opencode/bin 等服务 PATH 盲区的 CLI 也能起，与探测同解析口径）。
func agentExecCmd(ctx context.Context, bin string, args []string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		if resolved, ok := resolveAgentBin(bin); ok {
			return agentExecCmdResolved(ctx, resolved, args)
		}
		return taskEnvScrubbedCmd(newSysCmd(ctx, bin, args...))
	}
	if _, err := exec.LookPath(bin); err == nil {
		return taskEnvScrubbedCmd(newSysCmd(ctx, bin, args...)) // PATH 命中：裸 bin 直跑（既有行为，零回归）
	}
	if abs, ok := lookupVendorPrivateBin(bin); ok {
		return taskEnvScrubbedCmd(newSysCmd(ctx, abs, args...)) // PATH miss：vendor 私有落点兜底、绝对路径起
	}
	return taskEnvScrubbedCmd(newSysCmd(ctx, bin, args...)) // 全 miss：退裸 bin（与既有 miss 行为一致，交 exec 报 not found）
}

func taskEnvScrubbedCmd(cmd *exec.Cmd) *exec.Cmd {
	// The daemon can itself be launched from a Codex session. Never let that parent's origin leak
	// into child tools: session-producing Codex paths inject a fresh process origin explicitly.
	cmd.Env = envWithout(withoutDeerlightTaskEnv(os.Environ()), codexOriginEnv)
	return cmd
}

// agentExecCmdResolved 用**已解析**的绝对路径构建命令（避免重复 LookPath 系统调用，[nit]）。
// 调用方已自己 LookPath 出 resolved 时走这条，按后缀包 launcher：
//   - `.cmd`/`.bat` → `cmd.exe /c <resolved> args…`
//   - `.ps1`        → `powershell -NoProfile -File <resolved> args…`
//   - `.exe` / 类 Unix → 直跑（resolved 绝对路径）。
func agentExecCmdResolved(ctx context.Context, resolved string, args []string) *exec.Cmd {
	// 经 newSysCmd 统一保证无可见控制台窗口：cmd.exe /c claude.cmd /
	// powershell / 裸 exe 都得 CREATE_NO_WINDOW + HideWindow——否则 npm shim 经 cmd.exe 起会闪/留一个子
	// 控制台窗口。一次性调用、ACP 与 --version 探测走这里；真 TUI（ConPTY）路走 newTermSession 原生
	// CreateProcess，自带伪控制台、单独处理无窗口，不经此函数。其它平台 newSysCmd 的无窗口为 no-op。
	if runtime.GOOS == "windows" {
		low := strings.ToLower(resolved)
		switch {
		case strings.HasSuffix(low, ".cmd"), strings.HasSuffix(low, ".bat"):
			// BatBadBut：cmd.exe 会把 .cmd 垫片里的 %* 再解析一遍，Go 默认的 msvcrt 转义挡不住引号里的元字符
			// （见 win_cmdline.go），所以命令行自己拼（configureShimCommandLine），参数含换行 / NUL 时启动直接失败。
			cmd := taskEnvScrubbedCmd(newSysCmd(ctx, "cmd.exe", append([]string{"/c", resolved}, args...)...))
			configureShimCommandLine(cmd)
			return cmd
		case strings.HasSuffix(low, ".ps1"):
			return taskEnvScrubbedCmd(newSysCmd(ctx, "powershell", append([]string{"-NoProfile", "-File", resolved}, args...)...))
		default:
			return taskEnvScrubbedCmd(newSysCmd(ctx, resolved, args...))
		}
	}
	return taskEnvScrubbedCmd(newSysCmd(ctx, resolved, args...))
}

// procTransport 是 adapter.Transport 的真实实现：包一个 agent headless 子进程的 stdio。
// 同时接 StderrPipe 缓存尾部 N 行 + goroutine 跑 cmd.Wait() 拿退出码，供 GAP-5 上行 session.error。
type procTransport struct {
	killGroup bool
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	lines     chan []byte
	closeOne  sync.Once

	stderrMu   sync.Mutex
	stderr     []string      // 环形缓存的 stderr 尾部行
	stderrDone chan struct{} // drainStderr 读尽 stderr 后 close；读 tail 须先等它（防截断竞态 [F1 GAP-5]）
	waited     chan struct{}
	exitErr    error       // cmd.Wait() 的结果（非 nil = 异常退出）
	closed     atomic.Bool // 是否被主动 Close（stop/kill/退出）；用于区分主动杀 vs 进程自己崩
}

// newProcTransportWithEnv starts a bounded background protocol probe with the
// caller's explicit child environment; credentials are never inherited implicitly.
func newProcTransportWithEnv(ctx context.Context, bin string, args []string, workspace string, childEnv []string, isolated ...bool) (*procTransport, error) {
	cmd := agentExecCmd(ctx, bin, args)
	group := len(isolated) > 0 && isolated[0]
	if group {
		setProcGroup(cmd)
	}
	if workspace != "" {
		cmd.Dir = workspace
	}
	if childEnv != nil {
		cmd.Env = append([]string(nil), childEnv...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// stderr 用手工 os.Pipe 而非 cmd.StderrPipe（[F1 GAP-5 根治·release CI 实锤]）：StderrPipe 的
	// 生命周期归 cmd.Wait 管——Wait 在子进程退出后**主动关读端**，与 drainStderr 并发时慢机上内核
	// 缓冲里未读完的 stderr 直接断流（崩溃末行丢失；本地快机 300 次跑不出、CI 2 核一击即中）。
	// 手工管道 Wait 不认识：子进程退出关写端 → 读端把缓冲读尽才 EOF，末行必达。孙进程继承写端
	// 会推迟 EOF——由监控侧 stderrDone 的 2s 逃生阈兜底（不挂死，B10 孤儿教训）。
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, err
	}
	// 父进程立即关写端副本：EOF 语义只跟子进程（及其后代）持有的写端走。
	_ = stderrW.Close()
	t := &procTransport{
		cmd:        cmd,
		killGroup:  group,
		stdin:      stdin,
		lines:      make(chan []byte, 64),
		stderrDone: make(chan struct{}),
		waited:     make(chan struct{}),
	}
	go t.readLoop(stdout)
	go t.drainStderr(stderrR)
	go func() {
		t.exitErr = cmd.Wait()
		close(t.waited)
	}()
	return t, nil
}

// drainStderr 持续读 stderr，环形保留尾部 stderrTailLines 行（供失败上报）。
// 读尽（含 stderr 为空 / scan 出错）后 close stderrDone：defer 保证**所有路径**都 close，
// 监控 goroutine 据此知道末行已 append 完整、可安全读 tail（防截断竞态 [F1 GAP-5]）。
func (t *procTransport) drainStderr(stderr io.ReadCloser) {
	defer close(t.stderrDone)
	defer func() { _ = stderr.Close() }() // 手工管道读端自管（不再由 cmd.Wait 代关）
	sc := bufio.NewScanner(stderr)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		t.stderrMu.Lock()
		t.stderr = append(t.stderr, line)
		if len(t.stderr) > stderrTailLines {
			t.stderr = t.stderr[len(t.stderr)-stderrTailLines:]
		}
		t.stderrMu.Unlock()
	}
}

// readLoop 用 json.Decoder 逐个解出 stdout 上的 JSON 值（容忍任意大小，含内联图片行）。
func (t *procTransport) readLoop(stdout io.Reader) {
	defer close(t.lines)
	dec := json.NewDecoder(stdout)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return
		}
		t.lines <- raw
	}
}

func (t *procTransport) Send(line []byte) error {
	if _, err := t.stdin.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

func (t *procTransport) Lines() <-chan []byte { return t.lines }

func (t *procTransport) Close() error {
	t.closeOne.Do(func() {
		t.closed.Store(true) // 标记主动关停：Wait 返回的 "killed" 不算异常崩溃，不上报 session.error
		_ = t.stdin.Close()
		if t.cmd.Process != nil {
			if t.killGroup {
				killProcGroup(t.cmd)
			} else {
				_ = t.cmd.Process.Kill()
			}
		}
	})
	return nil
}

// ProcSupervisor 管理本机的 agent 会话子进程生命周期。
type ProcSupervisor struct {
	emitTimed               func(wire.Frame, string) emitTiming
	diagSessions            atomic.Pointer[diagSessionState]
	convLink                *RelayLink
	runtimeCheck            runtimeSelfCheckCounts
	onACPModelsObserved     func(agent string, models []string)
	permissionStartFailures permissionStartFailures
	interjectFallback       func(wire.TermDeliver)

	shellsEnabled           atomic.Bool
	turnArbiters            map[string]*turnArbiter // p.mu; retained across resumed runIds
	loadSessionApps         func(context.Context, string) (wire.SessionAppsResponse, error)
	secretEligible          func(vendor, kind, purpose string) bool
	runtimeKeys             *runtimeKeys // same instance as RelayLink
	dshAskAnswer            func(sessionID, waitID string, optionIDs []string) error
	deliveryNow             func() time.Time  // immutable after construction; tests inject before admission
	promptOrder             sessionInputOrder // One per-PTY serializer, also shared by initial-prompt fallback.
	baselines               baselineLocks     // 会话基线（session_baseline.go）：每个会话一把锁
	inputNoticeMu           sync.Mutex
	inputNoticeAt           map[string]time.Time // 无 requestId 输入失败回执的限流：(会话, 原因) → 最近一次回出的时刻
	restartResumableProbe   func(context.Context) []string
	restartProbeMu          sync.Mutex
	restartProbeFlight      *restartProbeFlight
	nativeTelemetryFailures atomic.Uint64

	// kiteToolsMu pairs each Kite tools state change with its session.mcp_state frame.
	kiteToolsMu sync.Mutex

	// Per-supervisor read-only observations; separate from startup parameters and restore metadata.
	// Serialize only OpenCode effort timeout and readback publication.
	opencodeEffortMu    sync.Mutex
	opencodeEffortEmits map[string]*opencodeEffortEmission // state order under lock, emit outside it
	runtimeOptionsMu    sync.Mutex
	runtimeOptions      map[string]*sessionRunOptions
	// 对话中途换模型（term_switch_model.go）：每个会话同时只跑一次切换；做完的结果留着，重发同一个请求编号时原样回报，
	// 不再对 TUI 按一次键。
	switchMu     sync.Mutex
	switchActive map[string]string                   // 会话 → 正在跑的请求编号
	switchDone   map[string]wire.SessionSwitchResult // 会话 → 最近一次做完的结果
	// tuiBodies 是 tui-event 经 socket 交来的正文（只在内存里；事件文件里的记录不带正文），见 tui_event_socket.go。
	tuiBodies tuiEventBodies
	// backfillWaits 是 backfillResumeKey 的轮询间隔；nil = 用默认的 codexBackfillWaits（生产路径恒为 nil）。
	// 测试要缩短它就改自己这个 supervisor 的字段，不要改包级变量（包级变量被改写会与别的用例遗留的回扫协程构成数据竞争）。
	backfillWaits []time.Duration
	cfg           *Config
	emit          adapter.Emit
	// deltas 是 emit 前面那一层 turn.delta 正文过滤（密钥交付 ③，secret_delta.go）；会话移除时收掉它的那一路。
	deltas *secretDeltaFunnel
	// emitCritical persists P0 terminal outcomes before reporting success. RelayLink injects its
	// ACK-driven disk outbox; nil keeps isolated supervisor tests/backward embedding on the
	// historical synchronous callback semantics.
	emitCritical func(wire.Frame) bool
	// emitBestEffort 是终态持久化超时之后的尽力通道：不落盘，只把这一帧交给当前连接。
	// RelayLink 注入普通上行队列；nil 时回落到 emit（测试/旧嵌入）。
	emitBestEffort func(wire.Frame)
	// awaitSessionStarted durably reserves session.started and waits until relay confirms the
	// session has been applied and is routable. Production RelayLink injects it; nil preserves
	// isolated supervisor tests that use an in-memory emit callback.
	awaitSessionStarted func(context.Context, wire.Frame, time.Duration) error
	// resolveSessionStarted durably releases the held started record only after the child is in the
	// supervisor map (and, for TUI, its restore record is on disk). It is also used after a durable
	// compensating done on post-ACK spawn failure.
	commitSessionStarted func(string)
	cancelSessionStarted func(string)
	// starting 是「已决定起、还没登记」的会话（持 p.mu）：spawnPTYSession 在发 session.started 之前放进来，
	// registerSessionLocked 登记时拿掉，起不来也会拿掉。送达靠它分清「还在起」和「已经没了」（C21 R1）。
	starting map[string]*startingSession
	// sessionSettled 在一个会话「在起」状态结束（登记成功或起不来）后调用，叫醒该会话挂着的送达队列。
	sessionSettled func(string)
	// emitBinary 把一条已编码好的二进制 PTY 帧写进当前 relay 连接。仅 cfg.TermBinary
	// 开 + RelayLink 注入时非 nil；PTY 输出据此走二进制子流（去 base64），nil/未开时回落 base64 JSON。
	emitBinary func([]byte)
	// binaryFallback 运行时二进制子流回落标志：RelayLink 检测到二进制
	// 帧被中间盒/代理强断（连上即 1006/reset 秒断连续 N 次）时置位 → binaryTermEnabled() 转 false、
	// emitOutput 逐 chunk 改走 base64 文本帧绕过中间盒。atomic：会话 goroutine（emitOutput）读、Run
	// goroutine 写，无 race。不持久化（仅本 run 有效，daemon 重启重新以二进制探测、网络恢复可自愈）。
	binaryFallback atomic.Bool
	fetch          BlobFetcher
	// archiveUpload 把一段脱敏 + gzip 后的会话 jsonl 经出站 HTTPS 上行 relay 归档。
	// 仅 RelayLink 注入时非 nil；nil（单测 / 无 link）时归档静默跳过。
	archiveUpload ArchiveUploader
	// recordUpload 把会话记录上行 relay；nil 时由 relay 补算兜底。
	recordUpload RecordUploader
	log          *zap.Logger
	ctx          context.Context

	// state 持久化本机现存 TUI 会话集，供 daemon 重启后重挂续接。
	// 始终非 nil（NewProcSupervisor 构造）；定位不到配置目录时其内部 path 为空、所有操作 no-op。
	state *sessionStateStore
	// buildCache is enabled only for configs with a persistent root. Each Codex PTY holds a lease
	// for its whole process lifetime, making periodic whole-generation cleanup safe.
	buildCache *agentBuildCache

	// draining 标记「daemon 自更新强制清理在途」：CloseAllForUpgrade 在
	// p.mu 下置位后再快照会话集，此后 StartAgent / spawn* 拒起新会话——堵住「快照后、os.Exit 前被 dispatch
	// 的新 SessionStart 造出既没被杀也没进 kill 快照的新孤儿」。与 spawn 的 map 写共用 p.mu 序列化：新会话
	// 要么先入表进快照被强杀、要么见 draining 被拒并自杀，无漏网。atomic 供 StartAgent 顶的快路径无锁读。
	draining atomic.Bool

	// panelClaims 登记「codex rollout 路径 → 正在 tail 它的 sessionID」。正常路径已由
	// native ID / 进程唯一 origin 精确绑定；该表只在上游产出重复/损坏身份时作最后一道 fail-closed 防线，
	// 禁止两个 Kite 会话消费同一文件。零值可用（sync.Map），tail goroutine 退出时自释放。
	panelClaims sync.Map

	// sessWG 计数「真 TUI 会话收尾 goroutine」：spawnPTYSession 起收尾 goroutine 前
	// Add、收尾（含 markEnded/remove 持久化动作）完毕 Done。CloseAll 据此**先等收尾落完再 clearRunning**——
	// 否则 clearRunning 与 markEnded 竞态，被杀会话的持久记录「随机消失或随机保留」。
	sessWG sync.WaitGroup

	mu                           sync.Mutex
	sessions                     map[string]adapter.Session
	resumeRuns                   map[string]*resumeRun // guarded by mu, one pending run per session
	finishingRuns                map[string]sessionMeta
	finishResumeStartReservation func(*resumeRun, wire.SessionDone) bool
	// sessMeta 记每个存活会话的起始参数：9C 重启式切 effort 时
	// 用同一套参数（换 effort + 带 --resume）重起子进程，保持 daemon 会话 id 不变。
	sessMeta map[string]sessionMeta
	// endedOnRestore 记本次启动 RestoreTUISessions 里「诚实标结束、不重挂」的会话集：
	// claude/opencode 等 resume 不恢复上下文的 vendor 重启后不重生空白顶原 id（红线 G1），诚实标结束——但它们
	// 不 spawn、不进 sessions/RunningSessions，对 relay「人间蒸发」。daemon (重)连 hello 经 Hello.EndedSessions
	// 上报本集，供 relay reconcile 对这些 sid 直接 Done(ended_no_resume)、绕过 replacedLive 保守守门（否则秒重连
	// 被当幽灵挂起卡 SuspendTTL 30min）。p.mu 护；新子进程登记时清除旧结束报告；每次 hello 重发剩余集（relay 幂等收敛）。
	endedOnRestore     []string
	restorePrepareOnce sync.Once
	// sessActivity 记每个存活会话最近一次「字节活跃」时刻（unix nano），供升级避让门判活跃。
	// 判活跃**不能**用「sessions map 非空」——用户保留的静默会话可能长期存在，会令避让门永久卡住
	// （饿死 + 版本漂移）。改用**活跃窗口**：spawn 时以 now() 种子创建（未写的 atomic 读作 epoch-0=永久
	// 空闲，会把新生 / 9C 重生会话瞬时误判空闲），PTY 输出 / 输入触点各存 now()，teardown 删除。指针在 spawn 时
	// 交给 ptySession（bindActivity）以便热路径无锁更新。持 p.mu 读写；热路径经该指针 atomic 无锁。
	sessActivity map[string]*atomic.Int64

	// onSessionClosed 会话真结束（Run 收尾）时的回调：RelayLink 注入，用于「会话
	// 关闭 → 机器可能转空闲 → 若有在途避让升级则立即复检落地」，不必干等 UpgradeDeferPoll 轮询。nil 安全。
	onSessionClosed func()
	// Wakes a confirmed drain restart even after its spawn gate has closed.
	onSessionClosedWake func()

	// mcpSocket / mcpDaemonBin —— kite MCP server 注入的运行时参数：RelayLink 起本机
	// MCP socket 成功后经 SetMCPEndpoint 注入。mcpSocket 非空时 spawnPTYSession 按 vendor 注入指向 stdio 桥的
	// 临时/项目级 MCP 配置（不写用户全局、不注入 key）。两者空 = 未起 MCP / 显式关 → 不注入（诚实降级）。
	// 仅 NewRelayLink 启动早期写一次、之后只读，无并发。
	mcpSocket    string
	mcpDaemonBin string
	// mcpIdentities 是 MCP socket 端点同一份会话身份凭据表（牵线 SEC-MCPID）：起会话时在这里签发
	// 一次性密钥交给桥，端点据此核对 hello。nil = 不签发（未起 MCP / 测试桩）。启动期 set-once。
	mcpIdentities *mcpIdentityRegistry

	// daemonBin 是当前 daemon 可执行绝对路径，供每会话官方 hook/notify 调起 `tui-event`。与 MCPInject
	// 正交：用户关闭 MCP 工具注入时，turn 完成提醒仍须可用。NewRelayLink 启动早期只写一次。
	daemonBin string
	// captureTurnGeneration 由 RelayLink 注入：真 TUI 原生完成信号出现时立即捕获当前 generation，
	// 避免短仲裁窗期间用户已开启下一轮后，旧完成误带新代际。启动期 set-once，之后并发只读。
	captureTurnGeneration func(string) string
	// turnDoneSeen 是真 TUI 完成旁路的 per-session 去重状态（p.mu 护）；会话收尾同步删除。
	turnDoneSeen map[string]*tuiCompletionDedupe
	// tuiBlocked 是 vendor 原生 permission/input 生命周期归一化出的当前等待态（p.mu 护）。完成事件的
	// 短仲裁窗读取它，保证 blocked 与 turn.done 互斥；用户输入/会话收尾清除。
	tuiBlocked map[string]tuiBlockedState
	// tuiOutcomeLatches 给每个存活 TUI 会话一把独立的 outcome 线性化锁。blocked claim 与
	// turn.done 的最终判定→可靠 outbox append 共用它，因而不会在最后一次 blocked 检查之后再穿入
	// 一条矛盾的等待态。锁内不持 p.mu 做磁盘 I/O，其他会话不受慢 fsync 牵连；会话收尾只从 map
	// 摘除，已接纳 completion goroutine 持有的指针仍可完成 revalidate/退出屏障。
	tuiOutcomeLatches map[string]*tuiOutcomeLatch
	// tuiClosing marks the short Wait→final-scan drain. The process has exited, but a vendor hook
	// may already have written its completion file just before the watcher poll. During this grace
	// terminalEnding does not reject new observations; after final scan it closes and pending
	// arbitration must drain before session.done.
	tuiClosing map[string]bool

	// plugins 与链接是同一份插件集（会话的生态工具入口在这里登记）；没有链接的单测为 nil，各处 nil 安全。
	plugins *daemonPluginSet
}

// sessionMeta 是重起一个会话子进程所需的参数快照（9C 切 effort 用）。
type sessionMeta struct {
	// nativeTimersOff：relay 要求关掉 Claude 自带的定时工具（ScheduleWakeup、CronCreate），改用云鸢的托管观察与定时器。
	// 只在新建与续接时由 relay 带下，不落盘；spawnPTYSession 把它翻成同一个 --settings 里的 permissions.deny。
	nativeTimersOff  bool
	run              *resumeRun
	finished         chan struct{}
	resumeSnapshot   *dshStateDoc
	convShapes       map[string]wire.ConvShape // guarded by ProcSupervisor.mu
	syncState        string
	syncObservedAtMs int64
	startDeadline    time.Time // ephemeral ACP startup budget, never persisted
	resumed          *bool
	readyEmitted     bool
	// readyDue: this run's spawn path will emit session.ready. Until it has, native turn opens
	// wait in heldNativeTurns so relay never sees a turn before ready (guarded by ProcSupervisor.mu).
	readyDue        bool
	heldNativeTurns []heldNativeTurn
	lifecycleRunID  string // captured for this process, never read back from a later incarnation

	requestID   string
	agent       string
	vendor      string
	workspace   string
	model       string
	launchModel string // original ACP model value from a saved DSH session
	effort      string
	// permissionMode —— 机器级「各 agent 默认权限档」的档位串（vendor 专属，已经 StartAgent 按
	// ttySpec.permissionModes 白名单校验）：spawnPTYSession 据此翻成该 vendor 的启动参数 / 注入环境。
	// 空 = 原生默认；未知档在入口拒绝，attended 委派显式收窄且不继承用户自动档。
	permissionMode   wire.PermissionMode
	permissionSource string
	// permissionResolve：这次续接按新建规则解析了权限档，session.started 要带上它的来由。
	permissionResolve  bool
	permissionFallback *wire.UnappliedDetail
	permissionVersion  string
	sandboxFingerprint string
	transport          wire.SessionTransport
	ephemeralEnv       map[string]string
	// appMCP / appEnv —— 生态互联「连接云鸢」的工具面与凭据。
	// 起进程后立即从元数据清除——凭据只活在子进程环境里，恢复会话须重新向 relay 取。
	appMCPSkipped     []string
	appMCPLoaded      bool
	appMCPUnavailable bool
	appMCP            *wire.AppMCPAccess
	appEnv            map[string]string
	// kind 标记会话类别：wire.SessionKindShell=远端原生 shell 终端；空=agent 会话。
	// spawnPTYSession 据此在 session.started 上报 Kind，web 据此把 shell 格与 agent 格视觉区分。
	kind string
	// archiveID 是该会话归档定位用的 agent 原生 transcript id：
	// claude = 起进程钉死的 --session-id uuid（= ~/.claude/projects/<encode(cwd)>/<id>.jsonl 文件名）。
	// 空 = 无可定位 transcript（codex/opencode M1 暂不归档 / 该 vendor 不可钉 id）。
	archiveID string
	// startedBy 标记发起本会话的 account：relay 在 SessionStart.StartedBy 权威填入，
	// daemon **不解读、仅原样回流**到 SessionStarted.StartedBy，使 relay 落 Session.StartedBy 贯穿创建→归档。
	startedBy string
	// action* 是 relay 签发的行动中心会话绑定。daemon 不据此授权，只把它原样回流；
	// relay 在接受 session.started 时以持久项目图重新校验 owner / role / attempt。
	actionProjectID   string
	actionWorkOrderID string
	actionRole        wire.ActionRole
	actionAttempt     uint32
	// purpose 同 action*：relay 签发、daemon **不解读、仅原样回流**。
	// relay 收到回流值仍会再核一次身份——daemon 这一侧不是权威。
	purpose     string
	toolProfile string
	// mcpConfigPath 是本会话注入的临时 MCP 配置文件路径（仅 claude --mcp-config 有）：
	// 会话结束由收尾 goroutine 删掉，保证「临时/项目级注入、会话结束清理、绝不残留污染」。空 = 无临时文件。
	mcpConfigPath        string
	mcpConfigDir         string
	permissionConfigPath string // temporary Codex permission or workspace-trust profile; never persisted
	// mcpIdentity 是本会话 MCP 桥的身份凭据（牵线 SEC-MCPID）：会话进程退出 / spawn 失败时作废。
	// 密钥原文不进 meta（只存哈希句柄），也不进持久化的恢复记录。
	mcpIdentity *mcpIdentity
	// releaseHub 注销本会话这次登记的生态工具入口（只删自己那一份）；没登记时为 nil。
	releaseHub func()
	// completion* 是真 TUI turn 完成旁路的每会话私有资产：临时目录在会话
	// 收尾 RemoveAll；event file/token 由官方 hooks 写、watcher 读。
	completionTempPath    string
	completionEventFile   string
	completionToken       string
	completionContextFile string // claude 状态栏旁听写上下文用量的文件
	// completionWatch owns the source cursors shared by the signal watcher and the synchronous
	// Wait→session.done final scan. Keeping one state object prevents a delayed watcher from being
	// the only observer of a Kimi journal written immediately before exit.
	completionWatch *tuiCompletionWatchState
	// kiteToolsInjected：起这把子进程时确实把云鸢工具面（kite MCP 桥）装进去了。mcpState 是 OpenCode 2.x
	// 插件读回的各注入 server 连接状态；两者合起来才能判「该有却没接上」。
	kiteToolsInjected bool
	mcpState          map[string]string
	// kiteToolsState 是云鸢工具此刻接没接上（nil = 还没判定）：首次列出工具记 true；首轮结束仍没列出、
	// ACP 等不到连接、启动参数被拒记 false。经 session.mcp_state 报给 relay，hello 时随存活状态重报。
	kiteToolsState *bool
	// agentLocale 是起会话时 relay 带下的智能体语言，签发 MCP 身份时交给它。
	agentLocale string
	unapplied   []wire.UnappliedDetail
	// ocStandalone：这一把 opencode 子进程按 2.x 形态起（带 --standalone）。它决定 resumeKey 不再回扫
	// （改取插件交回的会话 id）。每次 spawn 重新判定，不随 meta 拷贝沿用。
	ocStandalone bool
	// effortState / effortEffective：OpenCode 2.x 插件读回的深度确认进度与实际档位。
	// 只记这一把子进程的事实；每次 spawn 重新判定，不随 meta 拷贝沿用。
	effortState         string
	effortEffective     string
	effortStateSource   string // plugin final result vs daemon fallback (for local readback verification)
	effortDeadlineArmed bool   // this process has observed its first submitted prompt / plugin attempt
	// cols/rows —— 起会话时 web 传入的终端真实尺寸（[残影修·出生即对宽度]）：让 PTY 出生即对宽度，免去
	// 「80×24 兜底 → 挂载后 resize 校正」的初始宽度跳变（残影根因）。0 = 未提供，spawnPTYSession 回落 80×24。
	// 切 effort 重启沿用（newMeta := meta 拷贝），重挂用起始尺寸作种子、其后 term.resize 仍会校正。
	cols uint16
	rows uint16
	// initialPrompt 在 PTY 就绪后写入首条用户输入。
	keyPlan            runtimeKeyPlan
	initialPrompt      string
	initialDeliveryID  string
	initialAttachments []wire.DeliverAttachment
	// initialPromptClass：首条 prompt 是云鸢替用户送入的话时的类别（wire.ConvClass*），空 = 用户自己写的。
	initialPromptClass string
	// autoRestore distinguishes daemon-start replay from an interactive start. It may wait across
	// an arbitrarily long relay outage; user-triggered starts retain a bounded failure timeout.
	autoRestore bool
	// spawnedAt —— 本会话子进程 spawn 时刻：Codex 用它只收窄 origin 精确匹配时的日期目录，
	// OpenCode/Kimi 仍用作各自回扫下界。零值 = 无安全扫描基准（宁漏不误归）。
	spawnedAt time.Time
	// codexOrigin is the process-unique CODEX_INTERNAL_ORIGINATOR_OVERRIDE injected before spawn.
	// Codex persists it in session_meta.originator; new rollout discovery requires an exact match.
	// It is runtime-only because reconnects already have the persisted native archiveID.
	codexOrigin string
}

func (p *ProcSupervisor) setSessionSyncState(sessionID, state string, atMs int64) {
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	if !ok || p.sessions[sessionID] == nil || atMs <= meta.syncObservedAtMs {
		p.mu.Unlock()
		return
	}
	meta.syncState, meta.syncObservedAtMs = state, atMs
	p.sessMeta[sessionID] = meta
	p.mu.Unlock()
	frame, err := wire.NewFrame(wire.TypeSessionSyncState, wire.SessionSyncState{SessionID: sessionID, State: state, ObservedAtMs: atMs})
	if err == nil && p.emit != nil {
		p.emit(frame)
	}
}

// clampDim 把 web 传入的终端维度（int，web 可控）收敛成安全 uint16：非正 / 越界回 0（→ spawnPTYSession 回落
// 80×24），否则原值。防负数 / 溢出 / 病态大尺寸经 pty.StartWithSize 传进内核 TIOCSWINSZ。
func clampDim(v int) uint16 {
	if v <= 0 || v > 1000 {
		return 0
	}
	return uint16(v)
}

// NewProcSupervisor 构建子进程监管。
func NewProcSupervisor(ctx context.Context, cfg *Config, emit adapter.Emit, fetch BlobFetcher, log *zap.Logger) *ProcSupervisor {
	deltas := newSecretDeltaFunnel(emit) // turn.delta 正文先过密钥交付的流式过滤 ③（secret_delta.go）
	p := &ProcSupervisor{
		cfg:                     cfg,
		emit:                    deltas.emitter(),
		deltas:                  deltas,
		fetch:                   fetch,
		log:                     log,
		ctx:                     ctx,
		state:                   newSessionStateStore(),
		sessions:                make(map[string]adapter.Session),
		sessMeta:                make(map[string]sessionMeta),
		sessActivity:            make(map[string]*atomic.Int64),
		resumeRuns:              make(map[string]*resumeRun),
		finishingRuns:           make(map[string]sessionMeta),
		turnDoneSeen:            make(map[string]*tuiCompletionDedupe),
		tuiBlocked:              make(map[string]tuiBlockedState),
		tuiOutcomeLatches:       make(map[string]*tuiOutcomeLatch),
		tuiClosing:              make(map[string]bool),
		permissionStartFailures: permissionStartFailures{cache: &agentModelsCache{data: agentModelsFile{Agents: make(map[string]agentModelsRecord)}}},
	}
	if cfg != nil && cfg.BuildCacheDir != "" {
		p.buildCache = newAgentBuildCache(agentBuildCacheOptions{
			Root: cfg.BuildCacheDir, MaxBytes: cfg.BuildCacheMaxBytes, MaxAge: cfg.BuildCacheMaxAge,
			CheckInterval: cfg.BuildCacheCheckInterval,
		}, log)
		p.buildCache.start(ctx)
	}
	p.startRuntimeSelfCheck(ctx, log)
	return p
}

// SetOnSessionClosed 注入「会话真结束」回调：RelayLink 装上后，任一会话收尾即
// 触发一次复检——若有在途避让升级且机器已转空闲，立即落地，不必等 UpgradeDeferPoll 轮询。nil = 无回调。
func (p *ProcSupervisor) SetOnSessionClosed(fn func()) { p.onSessionClosed = fn }

// SetMCPEndpoint 注入 kite MCP server 运行时参数：RelayLink 起本机 MCP socket 成功后
// 调，令 spawnPTYSession 起真 TUI 时按 vendor 注入指向 stdio 桥的临时/项目级 MCP 配置。空 socket = 不注入。
func (p *ProcSupervisor) SetMCPEndpoint(socket, daemonBin string) {
	p.mcpSocket = socket
	p.mcpDaemonBin = daemonBin
}

// SetMCPIdentities 注入 MCP 端点的会话身份凭据表（牵线 SEC-MCPID），与 SetMCPEndpoint 同时机调用。
func (p *ProcSupervisor) SetMCPIdentities(reg *mcpIdentityRegistry) {
	p.mcpIdentities = reg
	if reg != nil {
		reg.onListed = func(ident *mcpIdentity) { p.noteKiteToolsAttached(ident.sessionID, ident, true) }
	}
}

// SetDaemonExecutable 注入当前 daemon 可执行路径，供真 TUI 生命周期 hook 调起短命 tui-event 子命令。
func (p *ProcSupervisor) SetDaemonExecutable(path string) { p.daemonBin = path }

// noteSessionClosed 在一把会话真结束（收尾 goroutine 已把它从 map 删掉）时触发 onSessionClosed
// 机器可能转空闲 → 有在途避让升级则立即复检落地。仅 removed（清的是自己这把、
// 非 9C 重启换 sess）且非升级清理在途（draining 时已在升级、复检无意义 / 会重入 handleUpgrade）才触发。
func (p *ProcSupervisor) noteSessionClosed(removed bool) {
	if removed && p.onSessionClosedWake != nil {
		p.onSessionClosedWake()
	}
	if !removed || p.onSessionClosed == nil || p.draining.Load() {
		return
	}
	p.onSessionClosed()
}

// activityBindable 是「可接住活跃计时指针、热路径无锁更新」的会话：ptySession 实现之。
// spawn 时 supervisor 把 sessActivity 的 *atomic.Int64 交给它，其 emitOutput / WriteInput 直接 Store now()。
type activityBindable interface{ bindActivity(*atomic.Int64) }

// awaitInputProbe 是「能自报是否停在 await-input 态（原生 permission / 菜单 / 提问提示）」的会话
// ptySession 实现之（按需扫屏尾菜单）。避让门据此把字节静默但在等用户输入的会话
// 显式判忙——否则 claude 停在权限提示（不可 resume）超窗口会被误判空闲杀掉、丢不可恢复的上下文。
type awaitInputProbe interface{ awaitingInput() bool }

// awaitInputDetailProbe 在 awaitingInput 之上多返回等待内容的简短摘要（菜单 prompt），供
// session.blocked 的通知文案透出「agent 在等什么」。ptySession 实现；无探测器 vendor 恒空。
type awaitInputDetailProbe interface {
	awaitInputDetail() (blocked bool, prompt string)
}

// runtimeEndedProbe 报告底层进程已退出并完成 Wait，但 supervisor 收尾 goroutine 尚未来得及把对象从 map
// 摘除。PTY 的 session.done 在这个窄窗已上报 relay；升级/hello 若仍把 map 残项算 running，会出现
// relay/web 已 ended、daemon 却 deferred-active-session 的分叉。仅实现者明确报 true 才排除，未知会话
// 保守按存活处理（shell/await-input 安全边界不放宽）。
type runtimeEndedProbe interface{ runtimeEnded() bool }

// terminalEndingProbe closes the arbitration race before session.done. A PTY sets this as soon as
// Wait returns, before the durable session.done enqueue; delayed completion timers must stand down
// even while the session object is still present in the supervisor map.
type terminalEndingProbe interface{ terminalEnding() bool }

// registerSessionLocked 登记一个刚起来的会话（持 p.mu）。所有承载都经这里登记，不要直接写 p.sessions。
func (p *ProcSupervisor) registerSessionLocked(sessionID string, sess adapter.Session, meta sessionMeta) {
	// A successful spawn begins a new lifecycle for this ID. Restore-time ended
	// reports belong to the previous child and must stop being advertised now.
	kept := p.endedOnRestore[:0]
	for _, endedID := range p.endedOnRestore {
		if endedID != sessionID {
			kept = append(kept, endedID)
		}
	}
	p.endedOnRestore = kept
	p.sessions[sessionID] = sess
	p.sessMeta[sessionID] = meta
	delete(p.starting, sessionID) // 登记与「不再在起」同一把锁，送达不会看到两边都没有的缝
	p.seedActivityLocked(sessionID, sess)
}

// seedActivityLocked 在 spawn 登记会话时（持 p.mu）以 now 种子创建活跃计时并交给会话。
// 必须 now() 种子：未写的 atomic 读作 epoch-0=永久空闲，会把刚起 / 9C 重生的会话瞬时误判空闲被避让门放过（该杀反不杀）。
func (p *ProcSupervisor) seedActivityLocked(sessionID string, sess adapter.Session) {
	act := &atomic.Int64{}
	act.Store(timeNow().UnixNano())
	p.sessActivity[sessionID] = act
	if b, ok := sess.(activityBindable); ok {
		b.bindActivity(act)
	}
}

// ActiveSessions 返回此刻判为「活跃」的会话 ID（升级避让门判据）。判活跃三条任一：
//   - **shell 会话硬阻断**（kind=shell）：跑安静的长构建 / 部署时零字节输出，10m 后被误判空闲会连 PTY 进程组
//     一起杀掉正在跑的 build——只要存在任一 shell 会话就无条件计入活跃（无视活跃窗口，决策 #3）。
//   - **字节活跃**：term.output / input 触点在 grace 内有字节流动。
//   - **await-input 态判忙**：会话停在原生 permission / AskUserQuestion / plan-review 菜单（字节静默但在等
//     用户），按需扫屏尾识别（awaitInputProbe），显式计入活跃，不依赖字节窗口（仅有菜单探测器的 vendor=claude
//     生效；codex/opencode 可 resume，风险更低）。
//
// 先持 p.mu 快照会话集（含活跃指针 / kind），释锁后再做 await-input 按需扫屏（Snapshot 取 emuMu，不在 p.mu 下
// 嵌套持锁）。空闲返回 nil。
func (p *ProcSupervisor) ActiveSessions(grace time.Duration) []string {
	blockers := p.ActiveBlockers(grace)
	if len(blockers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(blockers))
	for _, b := range blockers {
		ids = append(ids, b.SessionID)
	}
	return ids
}

// ActiveBlockers 是 ActiveSessions 的结构化形态：每个拦住自更新的会话带上拦它的原因
// （shell / active / awaiting_input）。心跳上报与升级避让门读的都是这一份。
func (p *ProcSupervisor) ActiveBlockers(grace time.Duration) []wire.UpgradeBlocker {
	cutoff := timeNow().Add(-grace).UnixNano()
	type cand struct {
		id   string
		act  *atomic.Int64
		kind string
		sess adapter.Session
	}
	p.mu.Lock()
	cands := make([]cand, 0, len(p.sessions))
	diag := diagSessionState{Live: len(p.sessions), Starting: len(p.starting)}
	var starting []string
	for id := range p.starting {
		starting = append(starting, id)
	}
	for id, s := range p.sessions {
		if p.starting[id] != nil {
			continue
		}
		switch session := s.(type) {
		case *ptySession:
			if session.convProj != nil {
				diag.projectionItemsMax = max(diag.projectionItemsMax, session.convProj.ItemCount())
			}
		case *acpSession:
			if session.proj != nil {
				diag.projectionItemsMax = max(diag.projectionItemsMax, session.proj.ItemCount())
			}
		}
		cands = append(cands, cand{id: id, act: p.sessActivity[id], kind: p.sessMeta[id].kind, sess: s})
	}
	p.diagSessions.Store(&diag)
	p.mu.Unlock()

	var active []wire.UpgradeBlocker
	for _, id := range starting {
		active = append(active, wire.UpgradeBlocker{SessionID: id, Reason: wire.UpgradeBlockerActive})
	}
	for _, c := range cands {
		if ended, ok := c.sess.(runtimeEndedProbe); ok && ended.runtimeEnded() {
			continue
		}
		if s, ok := c.sess.(*acpSession); ok {
			if phaseUpgradeDSHBusy(s) {
				active = append(active, wire.UpgradeBlocker{SessionID: c.id, Reason: wire.UpgradeBlockerActive})
			}
			continue
		}
		switch {
		case c.kind == wire.SessionKindShell:
			busy, known := true, false
			if p, ok := c.sess.(interface{ foregroundBusy() (bool, bool) }); ok {
				busy, known = p.foregroundBusy()
			}
			if !known || busy || c.act != nil && c.act.Load() >= cutoff {
				active = append(active, wire.UpgradeBlocker{SessionID: c.id, Reason: wire.UpgradeBlockerShell})
			}
		case c.act != nil && c.act.Load() >= cutoff: // 字节活跃：grace 内有输出 / 输入
			active = append(active, wire.UpgradeBlocker{SessionID: c.id, Reason: wire.UpgradeBlockerActive})
		default:
			if aw, ok := c.sess.(awaitInputProbe); ok && aw.awaitingInput() { // await-input 态判忙
				active = append(active, wire.UpgradeBlocker{SessionID: c.id, Reason: wire.UpgradeBlockerAwaitingInput})
			}
		}
	}
	sort.Slice(active, func(a, b int) bool { return active[a].SessionID < active[b].SessionID })
	return active
}

// SetBinaryEmitter 注入二进制 PTY 帧发射器：RelayLink 在 cfg.TermBinary 开时装上，
// ptySession.emitOutput 据此把 PTY 字节走二进制子流（去 base64）。不调（nil）= 回落 base64 JSON。
func (p *ProcSupervisor) SetBinaryEmitter(fn func([]byte)) {
	p.emitBinary = fn
}

// SetTurnGenerationCapture 注入真 TUI 完成信号的 generation 捕获器。旧 relay/独立 supervisor
// 不注入时为 nil，turn.done 保持缺省字段，向后兼容。
func (p *ProcSupervisor) SetTurnGenerationCapture(fn func(string) string) {
	p.captureTurnGeneration = fn
}

// SetCriticalEmitter injects the durable terminal-event path. It is set once during RelayLink
// construction, before any session can start.
func (p *ProcSupervisor) SetCriticalEmitter(fn func(wire.Frame) bool) {
	p.emitCritical = fn
}

// SetBestEffortEmitter injects the non-durable fallback used only when a terminal outcome
// cannot be persisted within its limit. Set once during RelayLink construction.
func (p *ProcSupervisor) SetBestEffortEmitter(fn func(wire.Frame)) {
	p.emitBestEffort = fn
}

func (p *ProcSupervisor) SetSessionStartedBarrier(fn func(context.Context, wire.Frame, time.Duration) error) {
	p.awaitSessionStarted = fn
}

// SetSessionSettled 注册「会话在起状态结束」的回调（登记成功或起不来都会调，不持任何锁）。
func (p *ProcSupervisor) SetSessionSettled(fn func(string)) { p.sessionSettled = fn }

type startingSession struct {
	count int
	runID string
}

// markStarting 把会话记进「在起」集合，返回结束时要调的收尾函数：幂等，拿掉这一份记录并叫醒送达队列。
// 同一会话可以被几处同时记（恢复帧一到就记、spawn 里再记；重复的恢复请求也各记一份），所以按份计数：
// 一份收尾不会把还没结束的另一份提前摘掉。会话登记时整条摘除（见 registerSessionLocked）。
func (p *ProcSupervisor) markStarting(sessionID string) func() {
	return p.markStartingRun(sessionID, "")
}

func (p *ProcSupervisor) markStartingRun(sessionID, runID string) (settle func()) {
	p.mu.Lock()
	if p.starting == nil {
		p.starting = make(map[string]*startingSession)
	}
	start := p.starting[sessionID]
	if start == nil {
		start = &startingSession{}
		p.starting[sessionID] = start
	}
	if runID != "" {
		start.runID = runID
	}
	start.count++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if p.starting[sessionID] == start {
				start.count--
				if start.count == 0 {
					delete(p.starting, sessionID)
				}
			}
			p.mu.Unlock()
			if p.sessionSettled != nil {
				p.sessionSettled(sessionID)
			}
		})
	}
}

func (p *ProcSupervisor) SetSessionStartedResolvers(commit, cancel func(string)) {
	p.commitSessionStarted = commit
	p.cancelSessionStarted = cancel
}

func (p *ProcSupervisor) emitTerminal(frame wire.Frame) bool {
	if p.emitCritical != nil {
		return p.emitCritical(frame)
	}
	if p.emit == nil {
		return false
	}
	p.emit(frame)
	return true
}

func (p *ProcSupervisor) reserveAndAwaitSessionStarted(frame wire.Frame, timeout time.Duration) error {
	return p.reserveAndAwaitSessionStartedContext(p.ctx, frame, timeout)
}

func (p *ProcSupervisor) reserveAndAwaitSessionStartedContext(ctx context.Context, frame wire.Frame, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.awaitSessionStarted != nil {
		return p.awaitSessionStarted(ctx, frame, timeout)
	}
	if p.emit == nil {
		return errors.New("session.started emitter is unavailable")
	}
	p.emit(frame)
	return nil
}

func (p *ProcSupervisor) sessionStartedFrame(sessionID string, meta sessionMeta, tui bool) (wire.Frame, error) {
	p.runtimeOptionsMu.Lock()
	state := p.runtimeOptions[sessionID]
	var observed *wire.RuntimeOptions
	if state != nil {
		observed = wire.CopyRuntimeOptionsForAgent(&state.options, state.vendor)
	}
	p.runtimeOptionsMu.Unlock()
	var unapplied []string
	for _, detail := range meta.unapplied {
		if !slices.Contains(unapplied, detail.Code) {
			unapplied = append(unapplied, detail.Code)
		}
	}
	return wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{
		UnappliedOptions:  unapplied,
		UnappliedDetails:  meta.unapplied,
		AwaitReady:        true,
		Resumed:           meta.resumed,
		RequestID:         meta.requestID,
		InitialDeliveryID: meta.initialDeliveryID,
		SessionID:         sessionID,
		RunID:             meta.lifecycleRunID,
		MachineID:         p.cfg.MachineID,
		Agent:             meta.agent,
		Vendor:            meta.vendor,
		Workspace:         meta.workspace,
		RuntimeOptions:    observed,
		Effort:            effortAfterEnvOverride(meta.vendor, meta.effort),
		Model:             startedModel(meta, tui),
		EffortState:       meta.effortState,
		ToolsAttached:     sessionToolsAttached(meta),
		MCPState:          cloneMCPState(meta.mcpState),
		TUI:               tui,
		SecretEligible:    meta.mcpIdentity.isSecretEligible(),
		SecretReason:      meta.mcpIdentity.SecretIneligibleReason(),
		PermissionMode:    string(meta.permissionMode),
		Kind:              meta.kind,
		StartedBy:         meta.startedBy,
		Transport:         meta.transport,
		ActionProjectID:   meta.actionProjectID,
		ActionWorkOrderID: meta.actionWorkOrderID,
		ActionRole:        meta.actionRole,
		ActionAttempt:     meta.actionAttempt,
		Purpose:           meta.purpose,
		WorkspaceRemote:   workspaceRemoteOf(meta.workspace),
	})
}

// startedModel 是 session.started 里回报的模型：只有真 TUI 这条路（模型真实拼进了启动参数）才报，
// 其余承载不报——这个字段说的是事实，不是请求。
func startedModel(meta sessionMeta, tui bool) string {
	if meta.kind == wire.SessionKindShell {
		return ""
	}
	if tui || agentUsesACP(meta.vendor, meta.transport) {
		return meta.model
	}
	return ""
}

// startModelDecision 决定带了 model 的起会话请求能不能起：返回空 = 可以；"model_unsupported" = 这条承载上
// 模型不会生效，明确拒起（不静默丢弃、不假装成功）。没带 model 总是放行。
func startModelDecision(cfg *Config, vendor string, transport wire.SessionTransport, model string) string {
	if strings.TrimSpace(model) == "" {
		return ""
	}
	if agentUsesACP(wire.VendorOf(vendor), transport) {
		return "" // model is applied through ACP and must be echoed before registration.
	}
	if transport != wire.SessionTransportACP && cfg != nil {
		return ""
	}
	return "model_unsupported"
}

func (p *ProcSupervisor) rejectSessionStart(requestID, sessionID, runID, code, message, stderrTail string) {
	p.emitSessionErrorForRequest(requestID, sessionID, code, message, stderrTail)
	if frame, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{
		SessionID: sessionID, RunID: runID, Code: code, Message: message,
	}); err == nil {
		p.emit(frame)
	}
	if p.cancelSessionStarted != nil {
		p.cancelSessionStarted(sessionID)
	}
}

// SetArchiveUploader 注入会话归档上行器：RelayLink 在 cfg.Archive 开时装上，
// 会话结束 archiveSession 据此把脱敏 gzip jsonl 经出站 HTTPS POST 到 relay。不调（nil）= 不归档。
func (p *ProcSupervisor) SetArchiveUploader(fn ArchiveUploader) {
	p.archiveUpload = fn
}

// SetRecordUploader 注入会话记录上行器：归档成功后把同一对话的结构化记录上行 relay。
// 不调（nil）= 不上行，由 relay 的补算任务兜底（降级而不是失败）。
func (p *ProcSupervisor) SetRecordUploader(fn RecordUploader) {
	p.recordUpload = fn
}

// RecordUploader 把一段已 gzip 的会话记录经出站 HTTPS 上行 relay。
type RecordUploader func(sessionID string, gzData []byte) error

// binaryTermEnabled 报告本 daemon 是否启用二进制 PTY 子流（开关开 + 发射器已注入 + 未运行时回落）。
// 运行时回落置位后恒 false → emitOutput 走 base64，绕过杀二进制帧的中间盒。
func (p *ProcSupervisor) binaryTermEnabled() bool {
	return p.cfg != nil && p.cfg.TermBinary && p.emitBinary != nil && !p.binaryFallback.Load()
}

// setBinaryFallback 置/清运行时二进制子流回落：RelayLink 检测到二进制帧被
// 中间盒强断时置 true → 此后 emitOutput 走 base64、caps 不再声明 term.binary。atomic 写，跨 goroutine 安全。
func (p *ProcSupervisor) setBinaryFallback(on bool) { p.binaryFallback.Store(on) }

// binaryFallbackActive 报告是否已运行时回落（供 RelayLink.caps 决定是否声明 term.binary，保持与
// emitOutput 路由一致）。
func (p *ProcSupervisor) binaryFallbackActive() bool { return p.binaryFallback.Load() }

// menuDetectEnabled 报告本 daemon 是否开启真 TUI 菜单旁路探测（仿 binaryTermEnabled）。
// 仅总开关开时探测；具体某会话还要其 vendor 的 ttySpec.menuDetect 非 nil（claude 才有）。
func (p *ProcSupervisor) menuDetectEnabled() bool {
	return p.cfg != nil && p.cfg.MenuDetect
}

// emitSessionError reports a session error using the shared startup diagnostic boundary.
func (p *ProcSupervisor) emitSessionError(sessionID, code, message, stderrTail string) {
	p.emitSessionErrorForRequest("", sessionID, code, message, stderrTail)
}

func (p *ProcSupervisor) emitSessionErrorForRequest(requestID, sessionID, code, message, stderrTail string, retryAfter ...*int) {
	if code == "permission_mode_cli_unsupported" {
		if p.log != nil {
			p.log.Warn("权限启动前检失败", zap.String("diagnostic", message), zap.String("stderr", stderrTail))
		}
		message = "The selected permissions are unavailable on this computer"
		stderrTail = ""
	}
	var retryAfterSeconds *int
	if len(retryAfter) > 0 && retryAfter[0] != nil && *retryAfter[0] > 0 {
		seconds := *retryAfter[0]
		retryAfterSeconds = &seconds
	}
	var detail *wire.LaunchFlagRefusalDetail
	if code == launchFlagRefused {
		detail = &wire.LaunchFlagRefusalDetail{Arg: message}
	}
	f, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{
		RequestID:         requestID,
		SessionID:         sessionID,
		MachineID:         p.cfg.MachineID,
		Code:              code,
		Message:           message,
		StderrTail:        stderrTail,
		RetryAfterSeconds: retryAfterSeconds,
		Detail:            detail,
	})
	if err != nil {
		return
	}
	p.emit(f)
}

// validateWorkspace 起进程前硬校验工作区：
// 必须绝对路径 + 存在 + 是目录可访问；不通过 fail-fast（避免子进程落到 system32 / 报错路径）。
func validateWorkspace(ws string) error {
	_, err := canonicalWorkspacePath(ws)
	return err
}

// StartAgent 按下行 session.start 命令起一个 agent 会话子进程，登记并 emit session.started。
// 按请求选择工作区和模型。通过 wire.VendorSpecByName 检查智能体是否受支持。
//
// 失败路径全部 emit session.error 回 web：未注册 agent、
// 工作区非法、子进程 / serve 起不来——真机问题可自诊断，不再静默。
func (p *ProcSupervisor) StartAgent(cmd wire.SessionStart) (string, error) {
	return p.startAgentAt(cmd, time.Now())
}

func (p *ProcSupervisor) startAgentAt(cmd wire.SessionStart, receivedAt time.Time) (string, error) {
	var modeErr error
	cmd, modeErr = containerSessionStart(p.cfg, cmd)
	if modeErr != nil {
		p.emitSessionErrorForRequest(cmd.RequestID, "", modeErr.Error(), "", "")
		return "", modeErr
	}

	// 自更新清理在途：快路径拒起——避免为一个即将被强杀 / 无处存活的会话白起子进程。
	// airtight 保证由 spawn* 插入点的 draining 复检兜（见 spawnSession / spawnPTYSession），此处只是省事快挡。
	if p.draining.Load() {
		p.emitSessionErrorForRequest(cmd.RequestID, "", "upgrade_draining", errUpgradeDraining.Error(), "")
		return "", errUpgradeDraining
	}
	// shell 终端：远端机器原生登录 shell 进 PTY，与 agent 会话分流。先于 vendor/adapter
	// 校验（shell 无 adapter），且过本机物理闸 AllowShell——这是 RCE 防线的 daemon 侧一道（relay 侧另有
	// owner-only + scope + 审计）。
	if cmd.Kind == wire.SessionKindShell {
		return p.startShell(cmd)
	}
	if id, custom := strings.CutPrefix(cmd.Agent, "custom:"); custom {
		return p.startCustomAgent(cmd, id)
	}

	agent := cmd.Agent
	if agent == "" {
		agent = legacyDefaultAgent
	}
	vendor := wire.VendorOf(agent)
	if needsACPUpgradeNotice(vendor) && cmd.Transport != wire.SessionTransportACP {
		p.emitSessionErrorForRequest(cmd.RequestID, "", wire.DSHUpdateRequired, "请更新云鸢后重试", "")
		return "", errors.New(wire.DSHUpdateRequired)
	}
	if usesPlanKey(vendor) && !p.runtimeKeys.platformGatewayActive(vendor) {
		if reason := runtimePlanReason(runtimePlan(cmd.KeySource, cmd.KeyVersion)); reason != "" {
			code := runtimeUnavailable(reason).Code
			p.emitSessionErrorForRequest(cmd.RequestID, "", code, "", "")
			return "", &runtimeKeyUnavailable{Reason: reason}
		}
	}
	transport := cmd.Transport
	if transport == "" {
		transport = wire.SessionTransportPTY
	}
	if !transport.Valid() || (transport == wire.SessionTransportACP && !agentUsesACP(vendor, transport)) {
		p.emitSessionErrorForRequest(cmd.RequestID, "", "transport_unsupported",
			fmt.Sprintf("agent %q 不支持会话承载 %q", agent, transport), "")
		return "", fmt.Errorf("daemon: vendor %q 不支持 transport %q", vendor, transport)
	}

	// 会话准入使用唯一的 vendor 支持表，不依赖旧 adapter 注册。
	if _, ok := wire.VendorSpecByName(vendor); !ok {
		p.log.Warn("未注册的 agent vendor，拒起会话（不冒充 claude）",
			zap.String("agent", agent), zap.String("vendor", vendor))
		p.emitSessionErrorForRequest(cmd.RequestID, "", "unsupported_agent",
			fmt.Sprintf("未支持的 agent %q（vendor=%q 不在支持表）", agent, vendor), "")
		return "", fmt.Errorf("daemon: 未支持的 agent %q（vendor %q 未注册）", agent, vendor)
	}

	// 本机可选起会话硬闸（defense-in-depth）：KITE_DAEMON_AGENTS 非空时仅放行列表内 vendor。
	// 默认空 = 不加闸（真正授权门在 relay 侧 scope A）。探测(I)恒为 S 全集、不受此闸影响。
	// 旧 install 写死的历史默认种子已在 LoadConfig 一次性迁移，走到这里的
	// 都是显式收窄——文案须可操作（web 直显 daemon 消息，用户照做即可解）。
	if !p.cfg.AgentAllowedLocally(vendor) {
		p.log.Warn("本机硬闸拒起会话（KITE_DAEMON_AGENTS 显式收窄未含该 vendor）",
			zap.String("agent", agent), zap.String("vendor", vendor))
		p.emitSessionErrorForRequest(cmd.RequestID, "", "agent_not_allowed_local",
			fmt.Sprintf("该机 daemon 配置显式收窄了 KITE_DAEMON_AGENTS，未含 agent %q（vendor=%q）。"+
				"如需放行：在该机 daemon 配置文件（daemon.env）把它加入 KITE_DAEMON_AGENTS，"+
				"或清空该行取消本机硬闸（放行范围仍由网页「机器设置→可驱动智能体」控制），改后重启接入程序。",
				agent, vendor), "")
		return "", fmt.Errorf("daemon: 本机未放行 agent %q（vendor %q）", agent, vendor)
	}

	workspace := cmd.Workspace
	if workspace == "" {
		workspace = p.cfg.Workspace
	}

	// 起进程前硬校验工作区：不存在 / 非绝对 / 不可访问 → fail-fast + 上报。
	canonicalWorkspace, err := canonicalWorkspaceForCommand(workspace, cmd.WorkspacePolicy)
	if err != nil {
		p.log.Warn("工作区校验失败，拒起会话", zap.String("ws", workspace), zap.Error(err))
		p.emitSessionErrorForRequest(cmd.RequestID, "", "workspace_invalid", "工作区无效："+err.Error(), "")
		return "", fmt.Errorf("daemon: %w", err)
	}
	workspace = canonicalWorkspace

	// 解析该 vendor 的 bin/args + model 回落。
	spec := p.cfg.AgentSpecFor(vendor)
	bin, sandbox := p.permissionStartFailures.sandboxFS.orSystem().sandboxLaunchBin(vendor, spec.Bin)
	spec.Bin = bin
	if spec.Bin == "" && !isManagedAgentVendor(vendor) {
		p.emitSessionErrorForRequest(cmd.RequestID, "", "no_bin",
			fmt.Sprintf("vendor %q 未配置可执行（KITE_DAEMON_<VENDOR>_BIN）", vendor), "")
		return "", fmt.Errorf("daemon: vendor %q 无 bin 配置", vendor)
	}
	// PTY 只认本次明确选择；ACP 使用自己的配置回落。
	if code := startModelDecision(p.cfg, vendor, transport, cmd.Model); code != "" {
		p.emitSessionErrorForRequest(cmd.RequestID, "", code,
			fmt.Sprintf("%s 在这台机器当前的会话方式下不能指定模型", agent), "")
		return "", fmt.Errorf("daemon: vendor %q 当前承载不支持指定模型", vendor)
	}
	model := sessionModel(p.cfg, vendor, transport, cmd.Model)
	// PTY 的深度只认本次会话明确选择。
	// 真 TUI 进 PTY 这条路只认 session.start 里明确给的深度，不回落 KITE_DAEMON_EFFORT：
	// 深度现在真的会拼进启动参数，而 relay 给出的「智能体默认」必须真是智能体默认，回显才可信。
	effort := sessionEffort(p.cfg, vendor, transport, cmd.Effort)

	permission, err := p.resolveStartPermission(p.ctx, spec, vendor, transport, cmd.PermissionMode, workspace, sandbox.fingerprint)
	if err != nil {
		p.emitSessionErrorForRequest(cmd.RequestID, "", permission.errorCode, err.Error(), "")
		return "", err
	}
	row, _ := rowFor(vendor)
	genericACP := acpRoute(row, transport) && row.acp.startManaged == nil
	if cmd.Purpose == wire.SessionPurposeAutomation {
		cap := automationCapsFor(vendor)
		attended := genericACP && (permission.mode == wire.PermissionModeAttended ||
			(permission.mode == "default" && len(row.acp.permissions) == 0 && row.nativeApproval != nativeApprovalNoPrompt))
		if !genericACP || cap == nil || cap.Carrier != "acp" || cmd.ToolProfile != wire.ToolProfileBot ||
			!attended {
			p.emitSessionErrorForRequest(cmd.RequestID, "", "bot_agent_unsupported", "", "")
			return "", errors.New("bot_agent_unsupported")
		}
		cmd.AppMCP, cmd.AppEnv = nil, nil
	} else {
		cmd.ToolProfile = ""
	}
	if !genericACP {

		// Check login before spawning the terminal so interactive setup can report an actionable error.
		// 该机该 vendor 未订阅登录 → 不静默起一个未登录终端，而是 emit session.error 明确该去那台机登录。
		// 无人值守的一次性调用使用独立入口，不经过此处。
		if st := probeVendorLogin(vendor, workspace); !st.loggedIn {
			p.log.Warn("该机 vendor 未订阅登录，拒起真 TUI（不静默起未登录终端）",
				zap.String("agent", agent), zap.String("vendor", vendor))
			p.emitSessionErrorForRequest(cmd.RequestID, "", "agent_not_logged_in",
				fmt.Sprintf("该机 %s 未登录，%s", agent, st.hint), "")
			return "", fmt.Errorf("daemon: 该机 %s 未登录", vendor)
		}
	}

	// A session id participates in a cross-machine relay namespace and is also the identity bound
	// to the durable started barrier. Keep the full UUID entropy: the old eight-hex suffix was only
	// 32 bits and a collision could make a legitimate start wait forever on another session.
	sessionID := "s_" + uuid.NewString()
	if cmd.RequestedSessionID != "" {
		if !validRequestedSessionID(cmd.RequestedSessionID) {
			p.emitSessionErrorForRequest(cmd.RequestID, "", "session_id_invalid", "预分配 sessionId 格式无效", "")
			return "", errors.New("daemon: invalid requested session id")
		}
		sessionID = cmd.RequestedSessionID
	}
	var providerKey string
	if genericACP {
		providerKey = row.acp.keyEnv
	}
	ephemeralEnv, err := validateEphemeralEnv(cmd.EphemeralEnv, providerKey)
	if err != nil {
		p.emitSessionErrorForRequest(cmd.RequestID, "", "ephemeral_env_invalid", "每会话凭据注入无效", "")
		return "", err
	}
	// lifecycleRunID：relay 为这次启动分配的 runId，session.started 必须原样回带；漏了 relay 会把
	// 这次启动当成别的生命周期丢掉，会话无法启动。
	meta := sessionMeta{lifecycleRunID: cmd.RunID, requestID: cmd.RequestID, agent: agent, vendor: vendor, workspace: workspace, model: model, effort: effort, startedBy: cmd.StartedBy,
		nativeTimersOff:    cmd.NativeTimers == wire.NativeTimersOff,
		permissionMode:     permission.mode,
		permissionSource:   permission.source,
		permissionFallback: permission.detail,
		permissionVersion:  permission.version,
		sandboxFingerprint: sandbox.fingerprint,
		transport:          transport,
		actionProjectID:    cmd.ActionProjectID,
		actionWorkOrderID:  cmd.ActionWorkOrderID,
		actionRole:         cmd.ActionRole,
		agentLocale:        cmd.AgentLocale,
		actionAttempt:      cmd.ActionAttempt,
		purpose:            cmd.Purpose,
		toolProfile:        cmd.ToolProfile,
		ephemeralEnv:       ephemeralEnv,
		appMCP:             cmd.AppMCP,
		appMCPLoaded:       true, appMCPUnavailable: cmd.AppMCPUnavailable,
		appEnv: cmd.AppEnv,
		cols:   clampDim(cmd.Cols), rows: clampDim(cmd.Rows),
		keyPlan: runtimePlan(cmd.KeySource, cmd.KeyVersion), initialPrompt: cmd.InitialPrompt, initialPromptClass: cmd.InitialPromptClass, initialDeliveryID: cmd.InitialDeliveryID, initialAttachments: cmd.InitialAttachments}
	if budget := startBudget(vendor); budget != 0 {
		meta.startDeadline = receivedAt.Add(budget)
	}
	if err := p.bindArbiterStart(sessionID, vendor, cmd); err != nil {
		return "", err
	}
	if err := p.spawnSession(sessionID, spec, meta, "" /*resumeID*/, true /*emitStarted*/); err != nil {
		return "", err
	}
	return sessionID, nil
}

type permissionReach uint8

const (
	permissionGuarded permissionReach = iota + 1
	permissionEdits
	permissionAll
)

type nativeApprovalKind uint8

const (
	nativeApprovalUnknown nativeApprovalKind = iota
	nativeApprovalNoPrompt
	nativeApprovalAsks
)

type permissionDirection uint8

const (
	permissionNarrowing permissionDirection = iota + 1
	permissionRelaxing
)

func (row agentRow) permissionDirection(mode string) permissionDirection {
	if direction := row.direction[mode]; direction != 0 {
		return direction
	}
	if slices.Contains(wire.PermissionModeNarrowing, mode) {
		return permissionNarrowing
	}
	if slices.Contains(wire.PermissionModeRelaxing, mode) {
		return permissionRelaxing
	}
	return 0
}

func (row agentRow) permissionChain(genericACP bool) []wire.PermissionMode {
	if genericACP {
		return row.acp.factory
	}
	chain := make([]wire.PermissionMode, 0, len(row.tty.factoryPermissionChain))
	for _, mode := range row.tty.factoryPermissionChain {
		chain = append(chain, wire.PermissionMode(mode))
	}
	return chain
}

type permissionResolution struct {
	mode      wire.PermissionMode
	source    string
	detail    *wire.UnappliedDetail
	version   string
	errorCode string
}

func (p *ProcSupervisor) resolveStartPermission(ctx context.Context, spec AgentSpec, vendor string, transport wire.SessionTransport, requested wire.PermissionMode, workspace, fingerprint string) (permissionResolution, error) {
	mode := wire.PermissionMode(strings.TrimSpace(string(requested)))
	row, _ := rowFor(vendor)
	genericACP := acpRoute(row, transport) && row.acp.startManaged == nil
	native := permissionResolution{mode: "default", source: wire.RuntimePermissionAgentDefault}
	if mode == "default" {
		native.source = wire.RuntimePermissionMachine
		return native, nil
	}
	enabled := p.cfg.PermissionModeEnabled(vendor)
	mapped := func(candidate wire.PermissionMode) bool {
		ok, _ := permissionModeForTransport(row, vendor, candidate, transport)
		return ok
	}
	direction := row.permissionDirection(string(mode))
	unavailable := func(code, reason string) (permissionResolution, error) {
		if direction == permissionRelaxing || mode == "" {
			return permissionResolution{mode: "default", source: wire.RuntimePermissionFallback,
				detail: &wire.UnappliedDetail{Code: "permission", Reason: reason}}, nil
		}
		return permissionResolution{errorCode: code}, fmt.Errorf("%s cannot apply permission mode %q (%s)", vendor, mode, code)
	}
	if mode == "" && (!enabled || len(row.permissionChain(genericACP)) == 0) {
		return native, nil
	}
	if mode != "" && direction == 0 {
		return unavailable("permission_mode_invalid", "")
	}
	if !enabled {
		return unavailable("permission_mode_disabled", "")
	}
	if !mapped(mode) && mode != "" {
		if _, known := permissionModeForTransport(row, vendor, mode, transport); known {
			return unavailable("permission_mode_transport_unsupported", "not_supported")
		}
		if mode == wire.PermissionModeAttended && row.nativeApproval != nativeApprovalNoPrompt {
			native.source = wire.RuntimePermissionMachine
			return native, nil
		}
		return unavailable("permission_mode_unsupported", "not_supported")
	}
	_, version := launchBinVersion(ctx, spec.Bin, nil, workspace, "")
	failures := p.permissionStartFailures.withSandbox(fingerprint)
	preflight := func(candidate wire.PermissionMode) error {
		if genericACP {
			return preflightACPPermission(ctx, spec, row.acp, candidate, workspace)
		}
		return preflightPermissionMode(ctx, spec, vendor, candidate, workspace)
	}
	if mode == "" {
		selected := p.factoryPermissionMode(ctx, vendor, version, row.permissionChain(genericACP), mapped, preflight, failures)
		if selected == "" {
			return unavailable("permission_mode_cli_unsupported", "version_too_old")
		}
		return permissionResolution{mode: selected, source: wire.RuntimePermissionFactory, version: version}, nil
	}
	if failures.skip(vendor, version, string(mode)) {
		return unavailable("permission_mode_unsupported", "not_supported")
	}
	if err := preflight(mode); err != nil {
		if ctx.Err() != nil {
			return permissionResolution{errorCode: "permission_mode_unavailable"}, ctx.Err()
		}
		failures.record(vendor, version, string(mode), permissionPreflightFailure)
		return unavailable("permission_mode_cli_unsupported", "version_too_old")
	}
	return permissionResolution{mode: mode, source: wire.RuntimePermissionMachine, version: version}, nil
}

// resolveSwitchPermission 是换权限的续接与预检共用的解析：与新建对话同一套（含沙箱副本），
// 结果是退回默认的算没换成，不悄悄降档。返回的 spec 用来起进程。
func (p *ProcSupervisor) resolveSwitchPermission(ctx context.Context, vendor string, transport wire.SessionTransport, requested wire.PermissionMode, workspace string) (AgentSpec, permissionResolution, string, error) {
	spec := p.cfg.AgentSpecFor(vendor)
	bin, sandbox := p.permissionStartFailures.sandboxFS.orSystem().sandboxLaunchBin(vendor, spec.Bin)
	spec.Bin = bin
	permission, err := p.resolveStartPermission(ctx, spec, vendor, transport, requested, workspace, sandbox.fingerprint)
	if err == nil && permission.source == wire.RuntimePermissionFallback {
		permission.errorCode = "permission_mode_unavailable"
		err = fmt.Errorf("%s cannot apply permission mode %q", vendor, requested)
	}
	return spec, permission, sandbox.fingerprint, err
}

func (m *sessionMeta) applyResolvedPermission(permission permissionResolution, fingerprint string) {
	m.permissionResolve = true
	m.permissionMode, m.permissionSource = permission.mode, permission.source
	m.permissionVersion, m.sandboxFingerprint = permission.version, fingerprint
}

// The factory chain prefers guarded automation, then a permitted alternative for
// that vendor. Editions supplied by machine policy never advance this chain.
func (p *ProcSupervisor) factoryPermissionMode(ctx context.Context, vendor, version string, chain []wire.PermissionMode, mapped func(wire.PermissionMode) bool, preflight func(wire.PermissionMode) error, failures permissionStartFailures) wire.PermissionMode {
	for _, candidate := range chain {
		if !mapped(candidate) || failures.skip(vendor, version, string(candidate)) {
			continue
		}
		if err := preflight(candidate); err != nil {
			if ctx.Err() != nil {
				return "" // 预检被取消或超时，不能记成这一档不可用
			}
			failures.record(vendor, version, string(candidate), permissionPreflightFailure)
			p.log.Info("出厂默认审批档在本机不可用，顺延下一档",
				zap.String("vendor", vendor), zap.String("mode", string(candidate)), zap.Error(err))
			continue
		}
		return candidate
	}
	return ""
}

func permissionModeForTransport(row agentRow, vendor string, mode wire.PermissionMode, transport wire.SessionTransport) (mapped, known bool) {
	_, _, tty := permissionSpecFor(vendor).permissionArgs(string(mode))
	if row.acp == nil || row.acp.startManaged != nil {
		return tty, tty
	}
	_, acp := row.acp.permissions[mode]
	if transport == wire.SessionTransportACP {
		return acp, tty || acp
	}
	return tty, tty || acp
}

func agentAutoApproval(vendor, version string, failures permissionStartFailures, enabled bool) string {
	row, _ := rowFor(vendor)
	genericACP := row.acp != nil && row.acp.startManaged == nil
	if enabled {
		for _, mode := range row.permissionChain(genericACP) {
			if failures.skip(vendor, permissionCLIVersion(version), string(mode)) {
				continue
			}
			reach := row.tty.permissionModes[string(mode)].reach
			if genericACP {
				reach = row.acp.permissions[mode].reach
			}
			switch reach {
			case permissionAll:
				return "allow_all"
			case permissionGuarded, permissionEdits:
				return "auto"
			}
		}
	}
	switch row.nativeApproval {
	case nativeApprovalNoPrompt:
		return "native"
	case nativeApprovalAsks:
		return "ask"
	default:
		return ""
	}
}

func validRequestedSessionID(value string) bool {
	if !strings.HasPrefix(value, "s_") {
		return false
	}
	_, err := uuid.Parse(strings.TrimPrefix(value, "s_"))
	return err == nil
}

func validateEphemeralEnv(values map[string]string, providerKey string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	maxKeys := 2
	if providerKey != "" {
		maxKeys++
	}
	if len(values) > maxKeys {
		return nil, errors.New("daemon: ephemeral env key is not allowed")
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		if key != "DEERLIGHT_CONTEXT_TOKEN" && key != "DEERLIGHT_WRITE_TOKEN" && (providerKey == "" || key != providerKey) {
			return nil, errors.New("daemon: ephemeral env key is not allowed")
		}
		if value == "" || len(value) > 8192 || strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("daemon: invalid %s", key)
		}
		out[key] = value
	}
	return out, nil
}

// spawnSession 起一个会话子进程并登记（StartAgent 新建）。
//
//   - sessionID：daemon 侧会话 id。
//   - meta：起进程参数快照（agent/vendor/workspace/model/effort）；登记进 sessMeta。
//   - resumeID：保留调用签名；PTY 恢复使用 spawnPTYSession 的原生 resumeKey。
//   - emitStarted：是否 emit session.started。
func (p *ProcSupervisor) spawnSession(sessionID string, spec AgentSpec, meta sessionMeta, resumeID string, emitStarted bool) error {
	if needsACPUpgradeNotice(wire.VendorOf(meta.vendor)) && meta.transport != wire.SessionTransportACP {
		return errors.New(wire.DSHUpdateRequired)
	}
	p.forgetRuntimeObservation(sessionID)
	if meta.transport != wire.SessionTransportACP {
		if err := preflightPermissionMode(p.ctx, spec, meta.vendor, meta.permissionMode, meta.workspace); err != nil {
			if errors.Is(err, errOpencodeUndetermined) {
				p.emitSessionErrorForRequest(meta.requestID, sessionID, opencodeErrUndetermined, opencodeUndeterminedMessage, "")
				return fmt.Errorf("permission mode preflight before spawn: %w", err)
			}
			p.emitSessionErrorForRequest(meta.requestID, sessionID, "permission_mode_cli_unsupported", err.Error(), "")
			return fmt.Errorf("permission mode preflight before spawn: %w", err)
		}
	}
	if agentUsesACP(meta.vendor, meta.transport) {
		// An ACP startup failure is terminal because PTY cannot restore its session state.
		if err := p.spawnACPSession(sessionID, spec, meta, false, emitStarted); err != nil {
			if errors.Is(err, errACPPermissionUnsupported) {
				p.emitSessionErrorForRequest(meta.requestID, "", errACPPermissionUnsupported.Error(), "", "")
				return err
			}
			if errors.Is(err, errRuntimeMarkerFailed) {
				p.emitSessionErrorForRequest(meta.requestID, sessionID, "runtime_marker_failed", "", "")
				return err
			}
			code := "acp_required"
			message := err.Error()
			if row, _ := rowFor(meta.vendor); row.acp != nil && row.acp.startManaged == nil {
				var rpcErr *acp.Error
				if errors.Is(err, errKiteToolsNotConnected) {
					code = errKiteToolsNotConnected.Error()
				} else if errors.As(err, &rpcErr) && rpcErr.Code == -32000 {
					code = "agent_login_required"
				} else {
					code = "handshake_failed"
				}
			} else {
				message = agenttext.T(agenttext.ZH, "acp.managed_start_failed", agenttext.P{"error": err})
			}
			var keyErr *runtimeKeyUnavailable
			if errors.As(err, &keyErr) {
				code = keyErr.sessionErrorCode()
				// Key acquisition fails before session.started: route by request/machine,
				// since the allocated session ID has not been registered at the relay.
				p.emitSessionErrorForRequest(meta.requestID, "", code, "", "", keyErr.RetryAfterSeconds)
				return err
			}
			p.emitSessionErrorForRequest(meta.requestID, sessionID, code, message, "")
			return err
		}
		return nil
	}
	// Remaining interactive vendors always use PTY.
	return p.spawnPTYSession(sessionID, spec, meta, emitStarted, "", meta.cols, meta.rows)
}

// codexProcessEnvironment removes any origin inherited from the daemon and optionally adds the
// process-unique binding for a session-producing Codex child. An empty origin is intentionally
// fail-closed: probes may run, but their output can never be claimed as a Kite session rollout.
func codexProcessEnvironment(base []string, origin string) []string {
	out := envWithout(withoutDeerlightTaskEnv(base), codexOriginEnv)
	if strings.TrimSpace(origin) == "" {
		return out
	}
	return envWith(out, map[string]string{codexOriginEnv: origin})
}

// Prompt 把 prompt 路由到对应会话；先把附件的 dataRef 回取成内联（大图走引用）。
//
// B7 取图失败不静默：web 已乐观追加带缩略图的 user 行，若 daemon 回取
// blob 失败仍照发只剩文本，用户会**以为图已发**。故 fetch 失败时**整条 prompt 拒发** +
// emit session.error，让 web 显式提示「图片回取失败，未发送」——不再静默丢图。
func (p *ProcSupervisor) Prompt(cmd wire.SessionPrompt) error {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	if sess == nil {
		return nil
	}
	resolved, err := p.resolveAttachments(cmd.Attachments)
	if err != nil {
		p.log.Warn("回取附件失败，拒发 prompt（不静默丢图）",
			zap.String("session", cmd.SessionID), zap.Error(err))
		p.emitSessionError(cmd.SessionID, "attachment_fetch_failed",
			"图片回取失败，未发送："+err.Error(), "")
		return err
	}
	cmd.Attachments = resolved
	if ps, ok := sess.(*ptySession); ok {
		if cs := p.codexProtoOf(ps); cs != nil {
			return p.codexPromptTurn(ps, cs, cmd.Text, "") // 与终端 Prompt 一致：这条老通道只带正文
		}
	}
	if ts, ok := sess.(termSession); ok {
		// A submitted prompt is user input on a native TUI: it must open a new outcome
		// phase exactly like term.input / menu answers do. Without it, every native signal after the
		// first completed turn reused that turn's (generation, epoch) — native completion must retain the relay-issued generation — and a real Codex approval request was dropped as
		// "already completed", so nobody was told the member was waiting.
		return p.withTUIInputEpoch(cmd.SessionID, ts, func() error {
			err := ts.Prompt(cmd)
			if err == nil && cmd.Text != "" {
				p.armOpencodeEffortReadbackDeadline(cmd.SessionID, ts)
			}
			return err
		})
	}
	return sess.Prompt(cmd)
}

// resolveAttachments 把带 dataRef 的附件回取成内联 base64（inline 已有则原样保留）。
//
// B7：任一附件回取失败即返回错误（不再静默 continue 丢图），由调用方
// Prompt 据此拒发整条 prompt + 上报 session.error。
func (p *ProcSupervisor) resolveAttachments(in []wire.Attachment) ([]wire.Attachment, error) {
	if len(in) == 0 {
		return in, nil
	}
	out := make([]wire.Attachment, 0, len(in))
	for _, a := range in {
		if a.Inline == "" && a.DataRef != "" && p.fetch != nil {
			mime, b64, err := p.fetch(a.DataRef)
			if err != nil {
				return nil, fmt.Errorf("回取附件 %q 失败：%w", a.DataRef, err)
			}
			a.Inline = b64
			if a.Mime == "" {
				a.Mime = mime
			}
		}
		if a.Inline != "" {
			out = append(out, a)
		}
	}
	return out, nil
}

// Stop 只中断某会话当前 turn（会话存活、可续）。
func (p *ProcSupervisor) Stop(cmd wire.SessionStop) error {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	if sess == nil {
		return nil
	}
	err := sess.Stop()
	if ps, ok := sess.(*ptySession); ok && err == nil {
		p.settlePendingInterjects(ps, false, "")
	}
	return err
}

// errKillSessionNotFound：登记表里没有这个会话（回执用 session_not_found 码，与「有会话、关闭失败」区分）。
var errKillSessionNotFound = errors.New("session not found")
var errKillPermissionMode = errors.New("permission_mode_unavailable")

const (
	// The relay budgets 45 seconds for preflight, shutdown and delivery.
	permissionSwitchPreflightBudget = 15 * time.Second
	supersedeWaitBudget             = 20 * time.Second
)

var errKillResumeUnavailable = errors.New("resume_unavailable")

type resumeAbortCause struct{ code string }

func (e resumeAbortCause) Error() string { return e.code }

type resumeRun struct {
	sessionID, runID, requestID string
	ctx                         context.Context
	cancel                      context.CancelCauseFunc
	cancelled                   atomic.Bool
	reason                      atomic.Value
	terminalSent                atomic.Bool
	settled                     chan struct{}
	settleStarting              func()
	previous                    *resumeRun
	startDeliveryID             string
}

type resumeBarrierContextKey struct{}

func (run *resumeRun) abort(code string) {
	if !run.cancelled.Load() {
		run.reason.Store(code)
		run.cancelled.Store(true)
		run.cancel(resumeAbortCause{code: code})
	}
}

func (p *ProcSupervisor) registerResumeRun(cmd wire.SessionResume) (*resumeRun, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sid := cmd.SessionID
	previous := p.resumeRuns[sid]
	running := p.sessions[sid] != nil
	if previous != nil && (cmd.RunID == "" || previous.runID == cmd.RunID) ||
		running && (cmd.RunID == "" || p.sessMeta[sid].lifecycleRunID == cmd.RunID) {
		return nil, true
	}
	parent := p.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	run := &resumeRun{sessionID: sid, runID: cmd.RunID, requestID: cmd.RequestID,
		ctx: ctx, cancel: cancel, settled: make(chan struct{}), previous: previous}
	if previous != nil {
		previous.abort("run_superseded")
	}
	if p.resumeRuns == nil {
		p.resumeRuns = make(map[string]*resumeRun)
	}
	p.resumeRuns[sid] = run
	return run, false
}

func (p *ProcSupervisor) settleResumeRun(run *resumeRun) {
	if run.settleStarting != nil {
		run.settleStarting()
	}
	p.mu.Lock()
	if p.resumeRuns[run.sessionID] == run {
		delete(p.resumeRuns, run.sessionID)
	}
	close(run.settled)
	p.mu.Unlock()
	run.cancel(nil)
}

func (p *ProcSupervisor) waitForSupersededRun(run *resumeRun) bool {
	timer := time.NewTimer(supersedeWaitBudget)
	defer timer.Stop()
	wait := func(settled <-chan struct{}) bool {
		if settled == nil {
			return true
		}
		select {
		case <-settled:
			return true
		case <-timer.C:
			return false
		}
	}
	for previous := run.previous; previous != nil; previous = previous.previous {
		if !wait(previous.settled) {
			return false
		}
	}
	if run.cancelled.Load() {
		return true
	}
	p.mu.Lock()
	sess, meta := p.sessions[run.sessionID], p.sessMeta[run.sessionID]
	finishing := p.finishingRuns[run.sessionID]
	p.mu.Unlock()
	if sess != nil {
		if meta.finished == nil {
			return false
		}
		_ = p.killSession(run.sessionID, sess)
		if !wait(meta.finished) {
			return false
		}
	}
	return wait(finishing.finished)
}

func (p *ProcSupervisor) noteRunFinishingLocked(sid string, meta sessionMeta) {
	if meta.finished != nil {
		if p.finishingRuns == nil {
			p.finishingRuns = make(map[string]sessionMeta)
		}
		p.finishingRuns[sid] = meta
	}
}

func (p *ProcSupervisor) finishRunCleanup(sid string, meta sessionMeta) {
	if meta.finished == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finishingRuns[sid].finished == meta.finished {
		delete(p.finishingRuns, sid)
	}
	close(meta.finished)
}

func (p *ProcSupervisor) abortSessionStart(run *resumeRun, code string) {
	p.finishResumeRun(run, code, false, "", nil)
}

type resumeSpawnError struct {
	code  string
	cause error
}

func (e resumeSpawnError) Error() string { return e.cause.Error() }
func (e resumeSpawnError) Unwrap() error { return e.cause }

func (p *ProcSupervisor) finishResumeSpawnFailure(run *resumeRun, err error, message string) {
	var rejected sessionStartRejectedError
	var barrier startBarrierFailed
	var spawn resumeSpawnError
	switch {
	case run.cancelled.Load():
		p.abortSessionStart(run, "resume_cancelled")
	case errors.As(err, &rejected):
		p.abortSessionStart(run, "start_rejected")
	case errors.As(err, &barrier):
		run.startDeliveryID = barrier.deliveryID
		p.finishResumeRun(run, "start_barrier_cancelled", true, message, nil)
	case errors.As(err, &spawn):
		p.finishResumeRun(run, spawn.code, true, message, nil)
	default:
		p.finishResumeRun(run, "resume_failed", true, message, nil)
	}
}

func (p *ProcSupervisor) finishResumeRun(run *resumeRun, code string, withError bool, message string, retryAfter *int) {
	if !run.terminalSent.CompareAndSwap(false, true) {
		return
	}
	if run.cancelled.Load() {
		code, withError = run.reason.Load().(string), false
	}
	if run.runID == "" {
		if withError {
			p.emitSessionErrorForRequest(run.requestID, run.sessionID, code, message, "", retryAfter)
		}
		return
	}
	done := wire.SessionDone{SessionID: run.sessionID, RunID: run.runID, Code: code, Message: message}
	if record, ok, _ := p.dshResumeState(run.sessionID); ok {
		done.Resumable = acpStateResumable(record)
	} else if record, ok := p.state.get(run.sessionID); ok {
		done.Resumable = record.Ended && recordResumable(record)
	}
	if run.startDeliveryID != "" && p.finishResumeStartReservation != nil {
		p.finishResumeStartReservation(run, done)
	} else if frame, err := wire.NewFrame(wire.TypeSessionDone, done); err == nil {
		p.emit(frame) // RelayLink persists terminal frames and retries transient outbox failures.
	}
	if withError {
		if frame, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{
			RunID: run.runID, SessionID: run.sessionID, RequestID: run.requestID,
			Code: code, Message: message, RetryAfterSeconds: retryAfter,
		}); err == nil {
			p.emit(frame)
		}
	}
}

func resumeBarrierContext(ctx context.Context, run *resumeRun) context.Context {
	if run == nil || run.runID == "" {
		return ctx
	}
	return context.WithValue(ctx, resumeBarrierContextKey{}, run)
}

func (p *ProcSupervisor) PreflightPermissionSwitch(ctx context.Context, cmd wire.SessionKill) error {
	p.mu.Lock()
	sess, meta := p.sessions[cmd.SessionID], p.sessMeta[cmd.SessionID]
	p.mu.Unlock()
	if sess == nil || cmd.RunID != "" && meta.lifecycleRunID != cmd.RunID {
		return errKillSessionNotFound
	}
	if cmd.Reason != "permission_switch" || !validResumePermissionMode(meta.vendor, cmd.PreflightMode) {
		return errKillPermissionMode
	}
	if _, acp := sess.(*acpSession); acp {
		if _, ok, err := p.dshResumeState(cmd.SessionID); err != nil || !ok {
			return errKillResumeUnavailable
		}
	} else {
		record, ok := p.state.get(cmd.SessionID)
		if !ok || !recordResumable(record) || !probeVendorLogin(meta.vendor, meta.workspace).loggedIn {
			return errKillResumeUnavailable
		}
	}
	if cmd.PermissionResolve {
		transport := wire.SessionTransportPTY
		if _, acp := sess.(*acpSession); acp {
			transport = wire.SessionTransportACP
		}
		for _, mode := range []wire.PermissionMode{cmd.PreflightMode, cmd.FallbackMode} {
			if _, _, _, err := p.resolveSwitchPermission(ctx, meta.vendor, transport, mode, meta.workspace); err != nil || ctx.Err() != nil {
				return errKillPermissionMode
			}
		}
	} else {
		spec := p.cfg.AgentSpecFor(meta.vendor)
		for _, mode := range []wire.PermissionMode{cmd.PreflightMode, meta.permissionMode} {
			if ctx.Err() != nil || preflightPermissionModeFn(ctx, spec, meta.vendor, mode, meta.workspace) != nil {
				return errKillPermissionMode
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions[cmd.SessionID] != sess {
		return errKillSessionNotFound
	}
	return nil
}

// Kill handles a user close without a run ID and also cancels pending resumes.
func (p *ProcSupervisor) Kill(cmd wire.SessionKill) error {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	run := p.resumeRuns[cmd.SessionID]
	if run != nil {
		run.abort("resume_cancelled")
	}
	p.mu.Unlock()
	if sess == nil {
		if run != nil {
			return nil
		}
		return fmt.Errorf("session %s: %w", cmd.SessionID, errKillSessionNotFound)
	}
	return p.killSession(cmd.SessionID, sess)
}

func (p *ProcSupervisor) KillRun(cmd wire.SessionKill) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	if p.sessMeta[cmd.SessionID].lifecycleRunID != cmd.RunID {
		sess = nil
	}
	if run := p.resumeRuns[cmd.SessionID]; sess == nil && run != nil && run.runID == cmd.RunID {
		run.abort("resume_cancelled")
	}
	p.mu.Unlock()
	if sess != nil {
		if err := p.killSession(cmd.SessionID, sess); err != nil {
			p.log.Warn("关闭指定运行失败", zap.String("session", cmd.SessionID), zap.String("run", cmd.RunID), zap.Error(err))
		}
	}
}

func (p *ProcSupervisor) killSession(sessionID string, sess adapter.Session) error {
	// 用户的关闭意图先落本机记录：收尾 goroutine 可能卡在退出链路上迟迟不标结束，
	// 之后任何一次重启都不该把这条已关闭的对话重新拉起（shell 无恢复语义，仍由收尾删记录）。
	if p.state != nil {
		if rec, ok := p.state.get(sessionID); ok && wire.VendorOf(rec.Vendor) != "shell" {
			p.state.markEnded(sessionID, false)
		}
	}
	// Close 关 transport → Run 读循环结束 → goroutine 自行从 map 删除并 emit session.done。
	err := sess.Close()
	// 收不完就强杀，再收不完就弃置 Run。阈值在这里取一次快照：看门 goroutine 运行中不读可改写的包级变量。
	go p.watchKill(sessionID, sess, killWatchTimings{force: killForceAfter, abandon: killAbandonAfter, poll: killWatchPoll})
	return err
}

// 关闭看门的阈值（测试可以注入，只在 Kill 起看门时读一次）：关闭后 killForceAfter 还在登记表里就强杀，
// 再过 killAbandonAfter 还在就弃置 Run。
var (
	killForceAfter   = 8 * time.Second
	killAbandonAfter = 2 * time.Second
	killWatchPoll    = 200 * time.Millisecond
)

// runAbandoner 是能在 Run 卡住时由外部收尾的会话（ptySession）。
type runAbandoner interface{ AbandonRun(reason string) }

// killWatchTimings 是一次看门的阈值快照。
type killWatchTimings struct{ force, abandon, poll time.Duration }

// watchKill 看着一把已收下关闭的会话：Run 自己收完（登记表里已经不是这把）就退出；否则先强杀，
// 强杀后仍收不完就弃置 Run，由 daemon 自己报结束并从登记表移除（I-C2c）。
func (p *ProcSupervisor) watchKill(id string, sess adapter.Session, tm killWatchTimings) {
	start := time.Now()
	var forcedAt time.Time
	tick := time.NewTicker(tm.poll)
	defer tick.Stop()
	var done <-chan struct{}
	if p.ctx != nil {
		done = p.ctx.Done()
	}
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		p.mu.Lock()
		still := p.sessions[id] == sess
		p.mu.Unlock()
		if !still {
			return
		}
		if forcedAt.IsZero() {
			if time.Since(start) >= tm.force {
				p.log.Warn("关闭后会话迟迟没收完，强杀", zap.String("session", id))
				forceKillSession(sess)
				forcedAt = time.Now()
			}
			continue
		}
		if time.Since(forcedAt) >= tm.abandon {
			if ab, ok := sess.(runAbandoner); ok {
				ab.AbandonRun("kill_stuck")
			}
			return
		}
	}
}

// Resolve 把审批决定派给会话（按 reqId；未知请求被各会话幂等忽略）。
func (p *ProcSupervisor) Resolve(cmd wire.PermissionResponse) error {
	p.mu.Lock()
	sessions := make([]adapter.Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.Unlock()
	for _, s := range sessions {
		_ = s.Resolve(cmd)
	}
	return nil
}

// AnswerQuestion 把 AskUserQuestion 回答派给会话（按 reqId，未知被各会话幂等忽略）。
func (p *ProcSupervisor) AnswerQuestion(cmd wire.QuestionAnswer) error {
	p.mu.Lock()
	sessions := make([]adapter.Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.Unlock()
	for _, s := range sessions {
		_ = s.AnswerQuestion(cmd)
	}
	return nil
}

// CloseAll 关停全部会话（杀进程）——daemon 退出时清场。
//
// 杀进程 = 用户/运维明确要清掉本机**运行态**会话（ShutdownMode=kill）→ 清运行态续接持久化：
// 下次启动不该把刚被主动杀掉的运行会话又重挂回来。**但保留已终结（Ended）记录**——
// 那是用户「关闭但未归档」的会话，「关 daemon 再开」后仍要能点「恢复会话」，不该被烧掉可恢复窗口。
// 对照 CloseAllGraceful 保留全部持久化（留给重启透明续跑）。
func (p *ProcSupervisor) CloseAll() {
	p.mu.Lock()
	for _, s := range p.sessions {
		_ = s.Close()
	}
	p.mu.Unlock()
	{
		// 先等收尾 goroutine 落完持久化动作（markEnded / shell remove）再 clearRunning——
		// 否则二者竞态：clearRunning 先跑会把仍标运行态的记录整删、markEnded 随后 no-op（记录随机消失）；反序
		// 则记录标 Ended 保留。确定性收口为后者：被 CloseAll 杀掉的会话与单会话 kill 同口径（markEnded(
		// cleanExit=false) → Ended 记录保留，RestoreTUISessions 不重挂、可恢复性按 vendor 资格如实判），
		// clearRunning 只清真「收尾没跑到」的运行态遗留（如 spawn 半途的残留）。有界等待、不无限阻塞退出：
		// 超时（SIGTERM 3s 宽限 + SIGKILL 兜底后仍未收尾的极端慢退）按旧语义直接清（诚实取舍：该窗内个别
		// 记录仍可能被清，不可恢复但绝不冒充）。
		waitGroupTimeout(&p.sessWG, closeAllSettleTimeout)
		p.state.clearRunning() // 只清运行态遗留，保 Ended 可恢复记录（与自动重挂开关无关）
	}
}

// closeAllSettleTimeout 是 CloseAll 等收尾 goroutine 的上界：覆盖 Close 的 SIGTERM 3s 宽限 + SIGKILL 兜底
// 后的 reap / 持久化，留余量又不拖慢 daemon 退出。
const closeAllSettleTimeout = 5 * time.Second

func (p *ProcSupervisor) closeForSnapshot(ctx context.Context, budget time.Duration) []string {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	p.mu.Lock()
	p.draining.Store(true)
	sessions := make([]adapter.Session, 0, len(p.sessions))
	for _, session := range p.sessions {
		sessions = append(sessions, session)
	}
	p.mu.Unlock()
	for _, session := range sessions {
		if ctx.Err() != nil {
			return p.RunningSessionIDs()
		}
		go func(session adapter.Session) { _ = session.Close() }(session)
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		remaining := p.RunningSessionIDs()
		if len(remaining) == 0 {
			return remaining
		}
		select {
		case <-ctx.Done():
			return p.RunningSessionIDs()
		case <-tick.C:
		}
	}
}

// waitGroupTimeout 有界等待一个 WaitGroup；返回是否在时限内等到。
func waitGroupTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// forceKiller 是「支持同步强杀进程组/树」的会话：真 TUI 会话（ptySession）
// 实现之（Unix `kill(-pid,SIGKILL)` / Windows `TerminateJobObject`）；headless 会话不实现 → 回落 best-effort
// Close（可能残留孙进程孤儿，由 relay 对账兜 fleet 视图，见 B.5）。
type forceKiller interface{ ForceKill() error }

// forceKillSession 同步强杀一把会话：forceKiller 走组杀/树杀，否则回落 best-effort Close。
// CloseAllForUpgrade 与 draining 拒新会话共用。
func forceKillSession(sess adapter.Session) {
	if fk, ok := sess.(forceKiller); ok {
		_ = fk.ForceKill()
	} else {
		_ = sess.Close()
	}
}

// CloseAllForUpgrade 是 daemon 自更新退出前的**同步强制清理**：对每个会话走
// 同步 SIGKILL 组杀 / TerminateJobObject 树杀，闭合「os.Exit 后 PTY 子进程 reparent 到 init/systemd
// 继续存活」的孤儿窗口。返回被清理的会话数。
//
// 与 CloseAll 的三处关键区别：
//   - **同步强杀**：走 forceKiller.ForceKill 直发 SIGKILL/TerminateJobObject，不像 Close 把 SIGKILL 兜底
//     推进等 3s 宽限的 goroutine（那 goroutine 会被随即的 os.Exit 摧毁 → 孤儿依旧）。
//   - **绝不清 p.state**：升级后新 daemon 靠持久化重挂 codex（真续接 resume 记录不能删；claude/opencode 的
//     诚实收口交 RestoreTUISessions 的 per-vendor carve-out，不在此清）。CloseAll 会 state.clear()。
//   - **draining 闸拒新会话**（B.6）：置 draining=true 后再快照——与 spawn 的 map 写在同一把 p.mu 下序列化，
//     堵住「快照后、os.Exit 前被 dispatch 的新 SessionStart 造出漏网新孤儿」。
func (p *ProcSupervisor) CloseAllForUpgrade() int {
	p.mu.Lock()
	p.draining.Store(true) // 必须在快照前、且在 p.mu 下：与 spawn 插入互斥，快照后无漏网新会话（B.6）
	victims := make([]adapter.Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		victims = append(victims, s)
	}
	p.mu.Unlock()
	for _, s := range victims {
		forceKillSession(s)
	}
	// **不清 p.state**：留给 RestoreTUISessions 的 per-vendor carve-out（codex 真续、claude/opencode 诚实结束）。
	return len(victims)
}

// CloseAllGraceful 优雅停：只 interrupt 各会话当前 turn 保活、
// **不杀进程**——daemon 重启 / 断连时让本机 claude 子进程活着，重连凭持久化 sessionId 续接。
//
// ⚠ 真机待核验（headless 路径）：interrupt(Stop) 能否真保活续接依赖 claude --print 的 control_request
// 中断语义（见 adapter/claudecode.go ⚠ 注）。代码先落 graceful 分支，后再定「保活续接」是否真成立。
//
// ⚠ TUI 路径：此处 Stop 对 ptySession = 写 Esc 仅中断当前 turn，**不构成「保活续接」**——
// daemon 进程一退，它持有的 ptmx 关闭 → 子进程收 SIGHUP 退出，TUI 会话随之结束（短暂断连可经 term.snapshot
// ring 重放，但 daemon/客户机重启的真续接是 backlog「TUI 会话扛重启续接」，本里程碑不含）。
func (p *ProcSupervisor) CloseAllGraceful() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		_ = s.Stop() // interrupt 当前 turn，保进程存活（对照 CloseAll 的 s.Close 杀进程）
	}
}

// RunningSessionIDs 返回本机此刻仍存活的会话 ID 列表。
//
// daemon (重)连 hello 时把它上报给 relay 做 reconcile（库里仍 Running 但不在此列表的 = daemon
// 重启后真没了的僵尸，relay 落 Done(daemon_restart)）。
//
// **永不返回 nil**（即便零会话也回 `[]string{}`）：配合 Hello.HasRunningSessions=true，让 relay 能区分
// 「daemon 报了零会话（清零，可 reconcile）」与「旧 daemon 没报（无信息，跳过 reconcile）」——否则
// JSON omitempty 把空 slice 抹成缺省，relay 误判没信息而漏杀僵尸（防误杀 / 防漏杀双向）。
func (p *ProcSupervisor) RunningSessionIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runningSessionIDsLocked()
}

func (p *ProcSupervisor) runningSessionIDsLocked() []string {
	out := make([]string, 0, len(p.sessions))
	for id, sess := range p.sessions {
		if ended, ok := sess.(runtimeEndedProbe); ok && ended.runtimeEnded() {
			continue
		}
		out = append(out, id)
	}
	return out
}

// helloSessionRuns snapshots starting and registered sessions under one lock.
// Registration moves a run between the two sets while holding the same lock.
func (p *ProcSupervisor) helloSessionRuns() (running []string, runs, starting []wire.RunningRun) {
	p.mu.Lock()
	defer p.mu.Unlock()
	running = p.runningSessionIDsLocked()
	for _, id := range running {
		meta := p.sessMeta[id]
		if meta.lifecycleRunID != "" {
			runs = append(runs, wire.RunningRun{SessionID: id, RunID: meta.lifecycleRunID, Ready: meta.readyEmitted})
		}
	}
	for id, start := range p.starting {
		if start.runID != "" {
			starting = append(starting, wire.RunningRun{SessionID: id, RunID: start.runID})
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].SessionID < runs[j].SessionID })
	sort.Slice(starting, func(i, j int) bool { return starting[i].SessionID < starting[j].SessionID })
	return running, runs, starting
}

// EndedSessionIDs 返回本机持久层中所有已结束会话 + 本次 restore 刚诚实结束的集合。
// 后者原先是唯一来源，但 OOMPolicy=stop 会在 daemon 真退出前先走 CloseAll、把 Codex 记录标 Ended；新进程
// restore 对既有 Ended 直接 skip，若不从持久层补齐，快速重连会被 relay ghost guard 一直挂起到 TTL。
// relay 按 machineID 守门且对已 Ended 幂等，故重复上报历史窗口内的本机 Ended 是安全的。
func (p *ProcSupervisor) EndedSessionIDs() []string {
	records := p.state.loadAll()
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := make(map[string]struct{}, len(p.endedOnRestore)+len(records))
	out := make([]string, 0, len(p.endedOnRestore)+len(records))
	for _, id := range p.endedOnRestore {
		if id == "" {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, record := range records {
		if !record.Ended || record.SessionID == "" {
			continue
		}
		if _, exists := seen[record.SessionID]; exists {
			continue
		}
		seen[record.SessionID] = struct{}{}
		out = append(out, record.SessionID)
	}
	return out
}

// ── 能力探测────────────────────────────────────────

// probeOneAgent 探一个 vendor：resolveAgentBin 解析（LookPath → per-vendor 已知落点兜底）+ `<bin> --version`
// （context 超时保护）。返回的 AgentInfo 始终带 Name/Vendor；探到则 Installed=true 并填 Path（绝对路径）/Version。
func probeOneAgent(ctx context.Context, vendor string, bins []string) wire.AgentInfo {
	started := time.Now()
	check := &journey.AgentCheck{Agent: vendor, Lookup: "not_found", Wrapper: "unknown", Executable: "unknown", VersionStatus: "not_checked", Authentication: "unknown"}
	defer func() { check.DurationMS = min(time.Since(started).Milliseconds(), 120000) }()
	info := wire.AgentInfo{
		Name: vendor, Vendor: wire.VendorOf(vendor), Installed: false, Diagnostic: check,
		// 工具面装不装得上、能不能当领队，与「装没装这个 CLI」都无关，各自如实报。
		ReportChannel: agentReportChannel(vendor),
		LeadCapable:   agentLeadCapable(vendor),
	}
	// 安装表里的每一家都带上静态安装事实（SelfInstall / 锁定版本 / 当前状态）；
	// 之后无论走受管入口还是 PATH，都只补 Installed / Version，不覆盖这几个字段。
	applyManagedInstallState(&info)
	if isManagedAgentVendor(vendor) {
		vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		owner, err := managedRuntimeCommand(vctx, vendor, "--version")
		if err != nil {
			if isSelfRuntime(wire.VendorOf(vendor)) {
				return info // DS-T23：DSH 不回落 PATH
			}
			// 其余各家：受管那份此刻起不来，就如实按电脑上自己装的那份探（下面的 PATH 探测）。
			return probeAgentOnPath(ctx, info, vendor, bins)
		}
		defer func() { _ = owner.closeResolutionLock() }()
		info.InstallSource = wire.AgentInstallSourceManaged
		info.Installed = true
		info.Path = owner.launch.Exe
		if len(owner.launch.Prefix) > 0 {
			info.Path = owner.launch.Prefix[0]
		}
		check.Found = true
		check.Lookup = "known_location"
		check.Wrapper = "native"
		out, err := owner.Output()
		check.VersionStatus = "failed"
		if errors.Is(vctx.Err(), context.DeadlineExceeded) {
			check.VersionStatus = "timeout"
		}
		if errors.Is(err, os.ErrPermission) {
			check.Executable = "no"
		}
		if err == nil {
			check.Executable = "yes"
			check.VersionStatus = "ok"
			check.Version = journey.Version(string(out))
			info.Version = firstLine(string(out))
		}
		info.Models, info.Efforts = probeAgentRunOptions(ctx, vendor, "")
		info.DefaultModel, info.DefaultEffort = readAgentDefaults(vendor)
		info.Conversation = probeConversationSupport(vendor, info.Version)
		return info
	}
	return probeAgentOnPath(ctx, info, vendor, bins)
}

// probeAgentOnPath 是 PATH（及各家已知落点）上的探测：探到的就是用户自己装的那一份。
func probeAgentOnPath(ctx context.Context, info wire.AgentInfo, vendor string, bins []string) wire.AgentInfo {
	check := info.Diagnostic
	for _, bin := range bins {
		resolved, ok := resolveAgentBin(bin)
		if !ok {
			continue
		}
		info.Installed = true
		info.Path = resolved
		info.InstallSource = wire.AgentInstallSourceSelf
		check.Found = true
		check.Lookup = "known_location"
		if _, err := exec.LookPath(bin); err == nil {
			check.Lookup = "path"
		}
		check.Wrapper = "native"
		if runtime.GOOS == "windows" {
			switch strings.ToLower(filepath.Ext(resolved)) {
			case ".exe":
				check.Wrapper = "exe"
			case ".cmd", ".bat":
				check.Wrapper = "cmd"
			case ".ps1":
				check.Wrapper = "ps1"
			default:
				check.Wrapper = "unknown"
			}
		}
		// 跑 `<bin> --version` 取版本（3s 超时；复用上面已解析的 resolved，免再解析一次）。
		vctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		versionCmd := agentExecCmdResolved(vctx, resolved, []string{"--version"})
		configureShimCommandLine(versionCmd)
		out, verr := versionCmd.Output()
		timedOut := errors.Is(vctx.Err(), context.DeadlineExceeded)
		cancel()
		check.VersionStatus = "failed"
		if timedOut {
			check.VersionStatus = "timeout"
		}
		if errors.Is(verr, os.ErrPermission) {
			check.Executable = "no"
		}
		if verr == nil {
			check.Executable = "yes"
			check.VersionStatus = "ok"
			check.Version = journey.Version(string(out))
			info.Version = firstLine(string(out))
		}
		// 顺手问一句「你能选哪些模型、哪些思考深度」：同样只跑 --help，
		// 不消耗额度。给不出清单的家留空——界面据此如实说，不编下拉。
		applyOpencodeFeatures(ctx, &info, resolved)
		applyAgentLoginStatus(&info)
		info.Models, info.Efforts = probeAgentRunOptions(ctx, vendor, resolved)
		// OpenCode 2.x 的深度按模型给，扁平 Efforts 对这个厂商没有意义（设计 C49）。
		// 只在能力判定为 yes 时读；判不出一个字都不跑，1.x 也没有这条接口。
		if probe := modelEffortsOnProbe(wire.VendorOf(vendor)); probe != nil {
			probe(ctx, resolved, &info)
		}
		info.DefaultModel, info.DefaultEffort = readAgentDefaults(vendor)
		info.Conversation = probeConversationSupport(vendor, info.Version)
		return info
	}
	return info
}

func probeConversationSupport(vendor, version string) *wire.ConvSupport {
	support := convproj.VendorSupport(wire.VendorOf(vendor), version)
	row, _ := rowFor(vendor)
	for _, note := range row.verified {
		if note.capability == "conv-page" && note.level == verifyReal {
			support.Features = append(support.Features, wire.ConvFeaturePageV1)
			break
		}
	}
	return &support
}

// agentProbeFunc 是能力探针签名。生产始终使用 ProbeAgents；RelayLink 保留不可导出的注入点，
// 仅让 PATH 重扫回归测试用 synthetic bin 隔离 runner 上真实安装的 CLI 与已知落点兜底。
type agentDiscoveryFunc func(context.Context, string, []string) wire.AgentInfo

type AgentDiscoveryFunc = agentDiscoveryFunc

type agentProbeFunc func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo

func agentPermissionModes(vendor string) []string {
	row, _ := rowFor(vendor)
	if row.acp != nil && row.acp.startManaged == nil {
		modes := []string{"default"}
		for mode := range row.acp.permissions {
			modes = append(modes, string(mode))
		}
		sort.Strings(modes)
		return slices.Compact(modes)
	}
	spec := permissionSpecFor(vendor)
	modes := make([]string, 0, len(spec.permissionModes))
	for mode := range spec.permissionModes {
		modes = append(modes, mode)
	}
	sort.Strings(modes)
	return modes
}

// ProbeAgents 探测本机 agent 能力（I 集合）。allow 为空 = 探 **S 全集**（wire.SupportedVendors，
// 顺序稳定且包括 Trae。探测始终覆盖 Kite 支持的全部智能体，
// **不再被 KITE_DAEMON_AGENTS 收窄**。「本机已装(I)」是客观事实，与「用户允许(A)」彻底解耦：
// 装了但未允许的 vendor 也如实探到、上报，A 只在 relay 起会话时放行。
//
// allow 非空仅供测试隔离 / 高安部署显式收窄探测范围；未知 vendor 仍如实上报「未安装」（诚实可见）。
func ProbeAgents(ctx context.Context, allow []string, discover agentDiscoveryFunc) []wire.AgentInfo {
	type target struct {
		name string
		bins []string
	}
	var targets []target
	seen := make(map[string]bool)
	add := func(name string, bins []string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		targets = append(targets, target{name: name, bins: platformAgentBins(name, bins, runtime.GOOS)})
	}
	if len(allow) == 0 {
		for _, s := range wire.SupportedVendors {
			add(s.Name, s.Bins)
		}
	} else {
		for _, v := range allow {
			key := strings.ToLower(strings.TrimSpace(v))
			if key == "" {
				continue
			}
			if s, ok := wire.VendorSpecByName(key); ok {
				add(s.Name, s.Bins)
			} else {
				add(key, []string{key})
			}
		}
	}
	out := make([]wire.AgentInfo, 0, len(targets))
	for _, t := range targets {
		info := discover(ctx, t.name, t.bins)
		if info.Caps == nil {
			projectAgentCaps(t.name, &info)
		}
		out = append(out, info)
	}
	return markDSRAgentCapabilities(markReadinessCapability(out))
}

func agentPermissionModeInfo(vendor string, row agentRow, modes []string) []wire.PermissionModeInfo {
	result := make([]wire.PermissionModeInfo, 0, len(modes))
	if row.acp != nil && row.acp.startManaged == nil {
		for _, mode := range modes {
			form := row.acp.permissions[wire.PermissionMode(mode)]
			result = append(result, wire.PermissionModeInfo{
				Mode: mode, Kind: form.kind, Native: form.native, Limits: slices.Clone(form.limits),
			})
		}
		return result
	}
	spec := permissionSpecFor(vendor)
	for _, mode := range modes {
		form := spec.permissionModes[mode]
		result = append(result, wire.PermissionModeInfo{
			Mode: mode, Kind: form.kind, Native: form.native, Limits: slices.Clone(form.limits),
		})
	}
	return result
}

func projectAccountCaps(vendor string, account accountSpec) (*wire.AgentQuotaCap, *wire.AgentSayHiCap) {
	quota := &wire.AgentQuotaCap{Read: wire.AgentQuotaReadNo, Reason: account.quotaReason}
	if account.quota != nil {
		quota.Read, quota.Reason = wire.AgentQuotaReadYes, ""
	} else if quota.Reason == "" {
		quota.Reason = wire.AgentQuotaReasonNotExported
	}
	hi := &wire.AgentSayHiCap{Offered: account.sayHi != nil, Reason: account.sayHiReason}
	if !hi.Offered && wire.OneShotTaskVendor(vendor) {
		hi.Reason = wire.AgentSayHiReasonOneShot
	}
	return quota, hi
}

func projectAgentCaps(vendor string, info *wire.AgentInfo) {
	if row, ok := rowFor(vendor); ok {
		status := "quiet"
		resume := row.tty.canResume()
		switch {
		case row.acp != nil && row.acp.startManaged == nil:
			status = "full"
			resume = resume || row.acp.resume != acpResumeNone
		case len(row.tty.convSignalSources) != 0:
			status = "full"
		case row.tty.hooks.style != 0 || row.tty.outcomeShape == shapeKimiJournal:
			status = "basic"
		}
		phaseShape := wire.AgentPhaseShapeGeneric
		if row.headless != nil && row.headless.phaseShape != "" {
			phaseShape = row.headless.phaseShape
		}
		sendNowMode := wire.SendNowNone
		switch {
		case row.carrier == carrierCodexProto:
			sendNowMode = wire.SendNowJoin
		case row.tty.joinsRunningTurn:
			sendNowMode = wire.SendNowTerminalQueue
		case row.acp != nil:
			sendNowMode = row.acp.sendNowAt(info.Version)
		}
		opaqueBackground, nativeSelectionCopy := row.tty.opaqueBackground, row.tty.nativeSelectionCopy
		var resumeKeepsContext *bool
		if row.acp != nil && row.acp.resume != acpResumeNone {
			keeps := true
			resumeKeepsContext = &keeps
		} else if row.tty.canResume() {
			keeps := row.tty.resumeRestoresContext
			resumeKeepsContext = &keeps
		}
		modes := agentPermissionModes(vendor)
		quota, sayHi := projectAccountCaps(vendor, row.account)
		info.Caps = &wire.AgentCaps{
			Automation:          automationCapsFor(vendor),
			SendNowMode:         sendNowMode,
			ResumeKeepsContext:  resumeKeepsContext,
			OpaqueBackground:    &opaqueBackground,
			NativeSelectionCopy: &nativeSelectionCopy,
			Login:               row.loginCommand,
			PermissionModeInfo:  agentPermissionModeInfo(vendor, row, modes),
			Quota:               quota,
			SayHi:               sayHi,
			PhaseShape:          phaseShape,
			ReadOnlyWork:        row.readOnlyWork,
			PerModelEfforts:     row.perModelEfforts || acpModelsHandshake(vendor),
			Dispatchable:        info.ReportChannel == wire.ReportChannelReady,
			Resume:              resume,
			JoinRunningTurn:     sendNowMode == wire.SendNowJoin || sendNowMode == wire.SendNowTerminalQueue,
			Status:              status,
			PermissionModes:     modes,
			AutoApproval:        agentAutoApproval(vendor, info.Version, permissionStartFailures{}, true),
			NativeNoPrompt:      row.nativeApproval == nativeApprovalNoPrompt,
			UnattendedWrite:     row.headless != nil && row.headless.unattendedWrite,
			ImageGenerate:       row.imageGenerate,
			SecretDelivery:      row.secretDeliveryOpen(runtime.GOOS),
			SecretModes:         row.secretModesFor(vendor, runtime.GOOS, secretDeliveryVersion(vendor, opencodeFeatures{Version: firstLine(info.Version)})),
			ACP:                 row.acp != nil,
		}
	}
}

// firstLine 取多行输出的首行并裁空白（--version 常只一行，防意外多行污染）。
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// sessionWorkspace 返回存活会话的工作目录（已规范化）；没有这个会话返回 false。
func (p *ProcSupervisor) sessionWorkspace(sessionID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	meta, ok := p.sessMeta[sessionID]
	if !ok || meta.workspace == "" {
		return "", false
	}
	return meta.workspace, true
}

// heldNativeTurn is a native turn open that arrived before session.ready, with the run it
// belongs to.
type heldNativeTurn struct {
	promptID, source string
	atMs             int64
	runID            string
}

// emitSessionReady runs only after the child is registered and can accept input.
func (p *ProcSupervisor) emitSessionReady(sessionID string, meta sessionMeta) {
	f, err := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: sessionID, RunID: meta.lifecycleRunID, RequestID: meta.requestID})
	if err == nil && p.emit != nil {
		p.mu.Lock()
		if current, ok := p.sessMeta[sessionID]; ok && current.lifecycleRunID == meta.lifecycleRunID {
			current.readyEmitted = true
			p.sessMeta[sessionID] = current
		}
		p.mu.Unlock()
		p.emit(f)
	} else if err != nil && p.log != nil {
		p.log.Warn("session.ready could not be built; releasing held native turns", zap.String("sessionId", sessionID), zap.Error(err))
	}
	// Ready is in the outbox, or can never be: open the turns that arrived before it, in their
	// order. The gate stays closed until the replay is done, so a turn that arrives meanwhile
	// queues behind them instead of overtaking them.
	for {
		p.mu.Lock()
		current, ok := p.sessMeta[sessionID]
		if !ok || current.lifecycleRunID != meta.lifecycleRunID {
			p.mu.Unlock()
			return
		}
		held := current.heldNativeTurns
		current.heldNativeTurns = nil
		if len(held) == 0 {
			current.readyDue = false
		}
		p.sessMeta[sessionID] = current
		p.mu.Unlock()
		if len(held) == 0 {
			return
		}
		for _, turn := range held {
			p.openHeldNativeTurn(sessionID, turn)
		}
	}
}
