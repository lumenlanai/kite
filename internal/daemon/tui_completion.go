package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 此文件从交互式 CLI 的结构化记录读取对话轮次的完成状态。
//
// PTY 镜像刻意不解析 agent 协议，因此普通 turn 完成不会自然产生 wire.TypeTurnDone。这里逐 vendor
// 注入其官方生命周期回调（Codex notify / Claude、Qoder、Copilot hooks / OpenCode plugin），把回调
// 写进每会话私有事件文件。Kimi 增量消费官方 journal；Trae 无公开临时回调，保持零注入。
// supervisor 只在会话仍存活、vendor 匹配时消费，统一翻成 turn.done，复用 relay 既有完成推送。
//
// 事件文件而非 MCP socket有两个刻意边界：
//   - 完成提醒不依赖 KITE_DAEMON_MCP_INJECT（用户关工具注入，提醒仍应工作）；
//   - 普通文件 I/O 在 Unix / Windows ConPTY 都成立，不把 Windows 排除在支持全集之外。

const (
	tuiHookExitGrace = 200 * time.Millisecond
	// 完成回调到达后留一个很短的仲裁窗：permission/input 回调若与 Stop/idle 近乎同时到达，blocked
	// 必须胜出，不能先推“完成”再推“等你”。完成来源仍是 vendor 原生生命周期事件，不靠静默猜测。
	tuiOutcomeArbitrationWindow = 500 * time.Millisecond
	tuiEventMaxPayloadBytes     = 1 << 20
	// Claude/Qoder Stop 没有 per-turn id；重复 hook 通常在毫秒级，窗口只挡近邻重投，不能吞掉用户
	// 紧接着发起、且最终文案恰好相同的下一轮。
	tuiUnstableDedupeWindow = 2 * time.Second
	tuiStableDedupeLimit    = 64
)

type tuiHookStyle uint8

const (
	hookSettingsArg tuiHookStyle = iota + 1
	hookPluginDir
	hookOpenCodePlugin
)

type tuiHookSpec struct {
	style         tuiHookStyle
	events        tuiHookEvents
	skipInjection bool
}

type tuiHookEvents struct {
	stop              string
	notification      string
	authOK            string
	blockedPermission string
	blockedQuestion   string
	preCompact        string
	stopFailure       string
	promptSubmit      string
}

type tuiOutcomeShape uint8

const (
	shapeClaude tuiOutcomeShape = iota + 1
	shapeCopilot
	shapeOpenCode
	shapeKimiJournal
)

type completionInjectResult struct {
	args        []string
	env         []string
	cleanupPath string
	eventFile   string
	eventToken  string
	// contextFile 是 Claude Code 状态栏记录上下文用量的路径，见 statusline_tap.go。空值表示未挂载。
	contextFile string
	// ownerLockErr 非空 = 这个目录没拿到所有者锁（owner.lock 已删），回收器只会按「遗弃很久」处理它；
	// 调用方要记一条日志，提醒本身不受影响。
	ownerLockErr error
}

// tuiCompletionRecord 是 hook 子进程写给当前 daemon 的最小记录。token 防同用户下误串文件；真正的
// session/vendor 归属不信任子进程输入，而由持有该文件的 supervisor watcher 钉死。
type tuiCompletionRecord struct {
	ConvPart   json.RawMessage `json:"-"`
	ConvSignal *convSignal     `json:"convSignal,omitempty"`
	ModelStop  *wire.ModelStop `json:"modelStop,omitempty"`
	// Ask 是提问的题面（只走 socket 进内存，不落事件文件，见 stripTUIEventBody）。
	Ask *convAsk `json:"ask,omitempty"`
	// ToolCall 是等批准的工具与参数，同样只走 socket。
	ToolCall     *convToolCall `json:"toolCall,omitempty"`
	Token        string        `json:"token"`
	Outcome      string        `json:"outcome"`
	EventID      string        `json:"eventId"`
	StableID     bool          `json:"stableId,omitempty"`
	Code         string        `json:"code,omitempty"`
	Tool         string        `json:"tool,omitempty"`
	Source       string        `json:"source,omitempty"`
	ObservedAtMs int64         `json:"observedAtMs"`
	PromptID     string        `json:"promptId,omitempty"`
	// ThreadID 是 codex notify 载荷里的 thread-id：多智能体版本里子线程（含 guardian 审批）的 turn
	// 完成也会触发同一 notify 钩子，daemon 用它对照根线程 id（archiveID）丢弃非根线程事件。
	ThreadID string `json:"threadId,omitempty"`
	// Message 是该 outcome 的简短人类可读摘要：completed=本轮收尾文本（如 codex last-assistant-message /
	// kimi 末条 text part），blocked=等待内容（菜单 prompt / hook message）。写入前已过 tuiSummaryText
	// （单行、去控制字符、有界），relay 展示/推送前再过 redact + 更短截断（与归档双层脱敏同模型）。
	Message string `json:"message,omitempty"`
	// 模型服务明确拒绝该账号使用模型时，Model 保存模型名，Detail 保存原始诊断。
	// Detail 只放该行、有界；网页放进「详情」折叠并截前 200 字，relay 不拼文案。
	Model  string `json:"model,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Background 记录轮次结束后仍在运行的后台工作，来自 Claude Code Stop 的 background_tasks。
	Background []wire.BackgroundTask `json:"background,omitempty"`
	// PermissionMode 是 Claude Code Stop 载荷里一轮结束时的权限档（它自己的叫法）。
	PermissionMode string `json:"permissionMode,omitempty"`
	// NativeSessionID 只在 Outcome=="native-session" 时有值：OpenCode 2.x 插件交回的根会话 id，
	// 直接作为这个云鸢会话的 resumeKey（2.x 不再跑 `session list`）。
	NativeSessionID string `json:"nativeSessionId,omitempty"`
	// MCP 只在 Outcome=="mcp" 时有值：注入的各个 MCP server 读回的连接状态（名字 → 状态词）。
	MCP map[string]string `json:"mcp,omitempty"`
	// Effort* 只在 Outcome=="effort" 时有值：OpenCode 2.x 插件对启动深度的确认结果。
	EffortState     string `json:"effortState,omitempty"`
	EffortRequested string `json:"effortRequested,omitempty"`
	EffortEffective string `json:"effortEffective,omitempty"`
}

// tuiSummaryMaxRunes 是写进事件文件/ wire 帧的摘要上限（relay 展示侧还会截更短）。
const tuiSummaryMaxRunes = 400

// tuiToolNameMaxRunes keeps untrusted vendor-provided tool labels bounded before they enter
// session.blocked. Relay applies the same rule again before notification delivery.
const tuiToolNameMaxRunes = 64

// tuiSummaryText 把 vendor 载荷/屏面里的文本收成单行有界摘要：压缩全部空白（含换行）、剔除其余
// 控制字符、先遮再按 rune 截断（E4）。截断宁早不宁晚：本机事件文件与 wire 帧都不该携带无界正文。
func tuiSummaryText(raw string, maxRunes int) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.Join(fields, " "))
	// 先遮再截：值跨在切点上时，截下来的前半截出口守卫认不出来。
	clean, _ = secretEgressGuard().String(clean)
	runes := []rune(clean)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return clean
}

func tuiToolName(raw string) string {
	clean := tuiSummaryText(raw, tuiToolNameMaxRunes)
	if clean == "" && strings.TrimSpace(raw) != "" {
		return "operation"
	}
	return clean
}

type tuiCompletionDedupe struct {
	stableOrder []string
	stableSeen  map[string]struct{}
	unstableID  string
	unstableAt  time.Time
	// pending is only an arbitration/in-flight reservation. It is deliberately distinct from
	// stableSeen/unstableID: a completion is not consumed until its turn.done is durably in the
	// terminal outbox (or the blocked arbiter explicitly dismisses it).
	pending map[string]struct{}
	changed chan struct{}
}

type tuiBlockedState struct {
	tool    string
	source  string
	atMs    int64
	outcome tuiOutcomeToken
	// detail 是等待内容的简短摘要（菜单 prompt / hook message），仅随帧透出，不参与去重判定。
	detail string
}

type tuiOutcomeClaim uint8

const (
	tuiOutcomeUnclaimed tuiOutcomeClaim = iota
	tuiOutcomeBlocked
	tuiOutcomeCompleted
	tuiOutcomeClaimLimit = 256
)

// tuiOutcomeToken binds an observed native outcome to both the relay-issued turn generation and
// the local interaction phase inside that generation. The latter matters for menu/approval
// continuations: those inputs do not all carry a new relay generation, but an old completion that
// lost to "blocked" must not wake up after the user has already answered.
type tuiOutcomeToken struct {
	generation string
	epoch      uint64
}

// tuiOutcomeLatch is per session. Its mutex is the linearization point for blocked and completed
// claims. epoch is read/written only under ProcSupervisor.mu; claims/order are protected by mu.
// A token with an in-flight completion is pinned so bounded pruning cannot forget the claim that
// must arbitrate a long outbox outage.
type tuiOutcomeLatch struct {
	mu sync.Mutex

	epoch      uint64
	generation string
	// lastCompleted 记录最近一次已完成的原生轮次。同一标识完成后又收到一条
	// 不同的完成记录，说明智能体自己开启了新的一轮（例如 Claude Code 后台命令结束后自动续上）。
	lastCompleted  string
	lastStopPrompt string
	claims         map[tuiOutcomeToken]tuiOutcomeClaim
	order          []tuiOutcomeToken
	pinned         map[tuiOutcomeToken]int
}

func (l *tuiOutcomeLatch) pinLocked(token tuiOutcomeToken) {
	if l.pinned == nil {
		l.pinned = make(map[tuiOutcomeToken]int)
	}
	l.pinned[token]++
}

func (l *tuiOutcomeLatch) unpin(token tuiOutcomeToken) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.pinned[token] <= 1 {
		delete(l.pinned, token)
	} else {
		l.pinned[token]--
	}
	l.pruneLocked()
	l.mu.Unlock()
}

func (l *tuiOutcomeLatch) claimLocked(token tuiOutcomeToken, claim tuiOutcomeClaim) {
	if l.claims == nil {
		l.claims = make(map[tuiOutcomeToken]tuiOutcomeClaim)
	}
	if _, exists := l.claims[token]; !exists {
		l.order = append(l.order, token)
	}
	l.claims[token] = claim
	l.pruneLocked()
}

// releaseLocked relinquishes only the caller's tentative claim. Keeping an explicit unclaimed
// slot avoids growing order with one tombstone per failed fsync retry; bounded pruning will remove
// it after the in-flight completion unpins the token.
func (l *tuiOutcomeLatch) releaseLocked(token tuiOutcomeToken, claim tuiOutcomeClaim) {
	if l.claims[token] == claim {
		l.claims[token] = tuiOutcomeUnclaimed
	}
}

func (l *tuiOutcomeLatch) pruneLocked() {
	for len(l.claims) > tuiOutcomeClaimLimit {
		candidate := -1
		for i, token := range l.order {
			if _, exists := l.claims[token]; !exists {
				candidate = i
				break
			}
			if l.pinned[token] == 0 {
				candidate = i
				break
			}
		}
		if candidate < 0 {
			return
		}
		token := l.order[candidate]
		l.order = append(l.order[:candidate], l.order[candidate+1:]...)
		delete(l.claims, token)
	}
}

// tuiCompletionWatchState is the single cursor set for every structured completion source of one
// TUI process. The signal-driven watcher and the synchronous exit drain both call scan; mu makes those
// reads linearizable and, crucially, lets the exit path inspect Kimi without waiting for the
// watcher goroutine to be scheduled.
type tuiCompletionWatchState struct {
	watchMu      sync.Mutex
	watchStop    chan struct{}
	watchDone    chan struct{}
	watchStopped bool
	mu           sync.Mutex
	wake         chan struct{}
	output       chan struct{}
	// Override watcher creation and registration to exercise OS watch failures.
	newWatcher       func() (*fsnotify.Watcher, error)
	addWatch         func(*fsnotify.Watcher, string) error
	fallbackInterval time.Duration

	vendor          string
	eventFile       string
	token           string
	workspace       string
	spawnedAt       time.Time
	nativeSessionID string

	eventOffset int
	eventInfo   os.FileInfo

	// 仅在文件变更时读取 Claude Code 状态栏记录的上下文用量。
	contextFile string
	contextMod  time.Time

	kimiDir           string
	kimiJournal       string
	kimiOffset        int64
	kimiPartial       []byte
	kimiResumeJournal bool
}

func newTUICompletionWatchState(vendor, eventFile, token, workspace string, spawnedAt time.Time, nativeSessionID string) *tuiCompletionWatchState {
	state := &tuiCompletionWatchState{
		vendor: vendor, eventFile: eventFile, token: token,
		wake: make(chan struct{}, 1), output: make(chan struct{}, 1),
		workspace: workspace, spawnedAt: spawnedAt, nativeSessionID: nativeSessionID,
		kimiResumeJournal: nativeSessionID != "",
	}
	if ttySpecFor(vendor).outcomeShape == shapeKimiJournal && nativeSessionID != "" {
		// Establish the old-session boundary synchronously before the resumed process starts. An
		// existing journal starts at EOF. If the verified session directory exists but its journal
		// does not, offset zero is the boundary: every byte in a subsequently created file was written
		// after this snapshot and must remain visible even if the watcher never gets scheduled.
		state.kimiDir = kimiSessionByID(nativeSessionID, workspace)
		if state.kimiDir != "" {
			state.kimiJournal = kimiWireJournalPath(state.kimiDir)
			if state.kimiJournal != "" {
				if info, ok := kimiSessionRegularFile(state.kimiDir, state.kimiJournal); ok {
					state.kimiOffset = info.Size()
				}
			}
			state.kimiResumeJournal = false
		}
	}
	return state
}

// tuiCompletionEffort 是 OpenCode 2.x 完成插件需要的启动深度信息：请求的模型 / 档位，以及
// 这一把是不是续接（续接以会话库为准，不再切档）。其它 vendor 不用它。
type tuiCompletionEffort struct {
	ObserveFirstPrompt bool
	InterjectHook      bool
	Model              string
	Effort             string
	Resumed            bool
	StopFailure        bool // only after probing the executable used by this launch
	PermissionWait     bool // 确认框由授权钩子作答（permissionWaitEnabled）
}

// completionInjectArgsWith 为一把 agent TUI 创建私有完成通道，并按 vendor 返回临时注入，
// 同时带一份 OpenCode 能力判定：2.x 的完成回调是目录形态的新插件（配置键、事件名都与 1.x 不同），
// 1.x 与其它家逐字不变。所有落盘只在系统临时目录，目录 0700、文件 0600；cleanupPath 由会话收尾 RemoveAll。
func completionInjectArgsWith(vendor, daemonBin, sessionID string, oc opencodeFeatures, effort tuiCompletionEffort) (res completionInjectResult, err error) {
	vendor = wire.VendorOf(vendor)
	if daemonBin == "" || sessionID == "" || vendor == "" || vendor == "shell" {
		return res, nil
	}
	if !supportedCompletionVendor(vendor) {
		return res, nil
	}
	hook := agentRows[vendor].tty.hooks
	if hook.skipInjection {
		return res, nil
	}
	events := hook.events

	dir, err := os.MkdirTemp("", "kite-tui-completion-*")
	if err != nil {
		return res, fmt.Errorf("创建 TUI 完成事件临时目录: %w", err)
	}
	defer func() {
		if err != nil {
			releaseOwnerLock(dir)
			_ = os.RemoveAll(dir)
		}
	}()
	if err = os.Chmod(dir, 0o700); err != nil {
		return res, fmt.Errorf("收紧 TUI 完成事件目录权限: %w", err)
	}
	// 所有者标记：持有 dir/owner.lock 的排他锁直到会话收尾（崩溃时由内核释放），回收器据此认得
	// 「谁还在用」。尽力而为——拿不到锁只是这个目录退化为按遗弃时间回收，提醒本身不受影响；
	// 失败要带出去让调用方记日志，不吞。
	res.ownerLockErr = acquireOwnerLock(dir)

	res.cleanupPath = dir
	token, err := randomCompletionToken()
	if err != nil {
		return res, err
	}
	res.eventToken = token
	res.eventFile = filepath.Join(dir, "events.jsonl")
	f, err := os.OpenFile(res.eventFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return res, fmt.Errorf("创建 TUI 完成事件文件: %w", err)
	}
	if err = f.Close(); err != nil {
		return res, fmt.Errorf("关闭 TUI 完成事件文件: %w", err)
	}

	hookArgv := []string{
		daemonBin, "tui-event",
		"--event-file", res.eventFile,
		"--token", token,
		"--vendor", vendor,
	}
	withSignal := func(signal string) []string {
		return append(append([]string{}, hookArgv...), "--signal", signal)
	}

	switch hook.style {
	case hookSettingsArg:
		// 三家当前 CLI 都支持 --settings 内联 JSON + Stop command hook；后续 spawn 会把 Claude/CodeBuddy
		// 既有 review allowlist 与本 settings 深合并成一个 --settings，避免重复 flag 覆盖。
		hooks := map[string]any{
			events.stop: []any{commandHookGroup(withSignal("completed"), "")},
		}
		if events.notification != "" {
			// Notification 只在真实 UI 已经向人发问时触发，比更早的权限判定 hook 更适合作为等待真值。
			hooks[events.notification] = []any{
				commandHookGroup(withSignal("blocked"), "permission_prompt|elicitation_dialog"),
				commandHookGroup(withSignal("active"), "elicitation_complete|elicitation_response"),
			}
			if events.authOK != "" {
				hooks[events.notification] = append(hooks[events.notification].([]any), commandHookGroup(withSignal("login-ok"), events.authOK))
				hooks[events.blockedPermission] = []any{commandHookGroup(withSignal("blocked"), "")}
				if effort.PermissionWait {
					hooks[events.blockedPermission] = []any{map[string]any{"hooks": []any{map[string]any{
						"type": "command", "command": hookCommand(withSignal("permission"), runtime.GOOS), "timeout": permissionHookTimeout,
					}}}}
				}
				hooks[events.preCompact] = []any{commandHookGroup(withSignal("compacting"), "")}
				hooks[events.blockedQuestion] = []any{commandHookGroup(withSignal("blocked"), "AskUserQuestion")}
				if effort.StopFailure {
					hooks[events.stopFailure] = []any{commandHookGroup(withSignal("failed"), "")}
				}
				if toolHooksSupported() {
					// 工具开始 / 结束的实时信号：对话页的「进行中」来自它（记录要等整条回复生成完才落盘）。
					// async 不进工具的关键路径；原有的几组一字不动。
					tool := withSignal("tool")
					hooks[events.blockedQuestion] = append(hooks[events.blockedQuestion].([]any), asyncCommandHookGroup(tool, "*", 2))
					hooks["PostToolUse"] = []any{asyncCommandHookGroup(tool, "*", 2)}
					hooks["PostToolUseFailure"] = []any{asyncCommandHookGroup(tool, "*", 2)}
				}
			}
		} else {
			// Qoder 当前公开的等待生命周期面是 PermissionRequest；空输出继续原生询问，Kite 不代决策。
			hooks[events.blockedPermission] = []any{commandHookGroup(withSignal("blocked"), "")}
		}
		if effort.ObserveFirstPrompt && events.promptSubmit != "" {
			hooks[events.promptSubmit] = []any{commandHookGroup(withSignal("prompt-submit"), "")}
		}
		if effort.InterjectHook {
			entry := map[string]any{"type": "command", "command": hookCommand(withSignal("interject-pull"), runtime.GOOS), "timeout": 5}
			prior, _ := hooks["PostToolUse"].([]any)
			hooks["PostToolUse"] = append(prior, map[string]any{"hooks": []any{entry}})
		}
		settings := map[string]any{"hooks": hooks}
		if events.authOK != "" && runtime.GOOS != "windows" {
			// 上下文用量来自 Claude Code 提供给状态栏命令的输入，tap 将同一份输入转发给用户的
			// 状态栏命令，显示不受影响（见 statusline_tap.go）。
			res.contextFile = filepath.Join(dir, "context.json")
			settings["statusLine"] = map[string]any{
				"type": "command", "command": hookCommand([]string{daemonBin, "statusline-tap", "--out", res.contextFile}, runtime.GOOS),
			}
		}
		data, e := json.Marshal(settings)
		if e != nil {
			return res, e
		}
		res.args = []string{"--settings", string(data)}
	case hookOpenCodePlugin:
		if oc.usesStandalone() {
			env, e := writeOpenCode2CompletionPlugin(dir, hookArgv, effort)
			if e != nil {
				err = e
				return res, err
			}
			res.env = env
			break
		}
		// OpenCode 官方 plugin event=session.idle；OPENCODE_CONFIG_CONTENT 逐次注入、不写全局。
		// Bun.spawn 用 argv 数组（无 shell 拼接），把结构化 event 写进 tui-event stdin。
		pluginPath := filepath.Join(dir, "kite-completion.js")
		plugin := openCodeCompletionPlugin(hookArgv)
		if err = os.WriteFile(pluginPath, []byte(plugin), 0o600); err != nil {
			return res, fmt.Errorf("写 OpenCode 完成插件: %w", err)
		}
		cfg := map[string]any{"plugin": []string{fileURL(pluginPath)}}
		data, e := json.Marshal(cfg)
		if e != nil {
			return res, e
		}
		res.env = []string{"OPENCODE_CONFIG_CONTENT=" + string(data)}
	case hookPluginDir:
		// Copilot CLI 的 --plugin-dir 是显式、临时、仅本进程加载；plugin 贡献 agentStop hook。
		manifest := map[string]any{
			"name": "kite-turn-complete", "version": "1.0.0", "hooks": "hooks.json",
		}
		hooks := map[string]any{
			"version": 1,
			"hooks": map[string]any{
				"agentStop": []any{map[string]any{
					"type":       "command",
					"bash":       hookCommand(withSignal("completed"), "linux"),
					"powershell": hookCommand(withSignal("completed"), "powershell"),
					"timeoutSec": 5,
				}},
				"notification": []any{map[string]any{
					"type":       "command",
					"matcher":    "permission_prompt|elicitation_dialog",
					"bash":       hookCommand(withSignal("blocked"), "linux"),
					"powershell": hookCommand(withSignal("blocked"), "powershell"),
					"timeoutSec": 5,
				}},
			},
		}
		if err = writeJSON0600(filepath.Join(dir, "plugin.json"), manifest); err != nil {
			return res, err
		}
		if err = writeJSON0600(filepath.Join(dir, "hooks.json"), hooks); err != nil {
			return res, err
		}
		res.args = []string{"--plugin-dir", dir}
	}
	return res, nil
}

func commandHookGroup(argv []string, matcher string) map[string]any {
	group := map[string]any{
		"hooks": []any{map[string]any{
			"type": "command", "command": hookCommand(argv, runtime.GOOS), "timeout": 5,
		}},
	}
	if matcher != "" {
		group["matcher"] = matcher
	}
	return group
}

// asyncCommandHookGroup 与 commandHookGroup 同构，但带 async 和调用方指定的超时；commandHookGroup 写死 5 s，不动。
func asyncCommandHookGroup(argv []string, matcher string, timeout int) map[string]any {
	group := map[string]any{
		"hooks": []any{map[string]any{
			"type": "command", "command": hookCommand(argv, runtime.GOOS), "timeout": timeout, "async": true,
		}},
	}
	if matcher != "" {
		group["matcher"] = matcher
	}
	return group
}

// toolHooksSupported：工具执行钩子在哪些系统上注册。Windows 的钩子经 powershell 包一层，
// 每次调用多出的开销要在 win-lab 上按阈值实测（CPU ≤ 300 ms 且 tool_use→tool_result 增量 ≤ 50 ms）才注册，
// 不达标就不注册、不宣称——实测前先不开。
func toolHooksSupported() bool { return runtime.GOOS != "windows" }

func supportedCompletionVendor(vendor string) bool {
	for _, spec := range wire.SupportedVendors {
		if spec.Vendor == vendor {
			return true
		}
	}
	return false
}

func randomCompletionToken() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("生成 TUI 完成事件 token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func writeJSON0600(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("写 TUI 完成注入配置 %s: %w", filepath.Base(path), err)
	}
	return nil
}

func fileURL(path string) string {
	p := filepath.ToSlash(path)
	if len(p) >= 2 && p[1] == ':' { // Windows drive path: C:/x → /C:/x
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func openCodeCompletionPlugin(hookArgv []string) string {
	args, _ := json.Marshal(hookArgv)
	return fmt.Sprintf(`const kiteArgv = %s
const roots = new Set()
const assistantCompleted = new Map()
const emittedCompleted = new Map()

const emitKiteOutcome = async (signal, event) => {
  const payload = JSON.stringify({ ...event, kiteObservedAt: Date.now() })
  const child = Bun.spawn([...kiteArgv, "--signal", signal], { stdin: "pipe", stdout: "ignore", stderr: "ignore" })
  child.stdin.write(payload)
  child.stdin.end()
  await child.exited
}

export const KiteTurnComplete = async () => ({
  event: async ({ event }) => {
    if ((event.type === "session.created" || event.type === "session.updated") && event.properties?.info) {
      const info = event.properties.info
      if (!info.parentID) roots.add(info.id)
	  else roots.delete(info.id)
      return
    }
	if (event.type === "session.deleted") {
	  const sessionID = event.properties?.info?.id || event.properties?.sessionID || ""
	  roots.delete(sessionID)
	  assistantCompleted.delete(sessionID)
	  emittedCompleted.delete(sessionID)
	  return
	}
    if (event.type === "message.updated") {
      const info = event.properties?.info
      if (info?.role === "assistant" && info.time?.completed) assistantCompleted.set(info.sessionID, info.time.completed)
      return
    }
	if (event.type === "permission.asked" || event.type === "permission.replied") {
	  const sessionID = event.properties?.sessionID || ""
	  if (!roots.has(sessionID)) return
	  await emitKiteOutcome(event.type === "permission.asked" ? "blocked" : "active", event)
	  return
	}
    if (event.type !== "session.idle") return
    const sessionID = event.properties?.sessionID || ""
	if (!roots.has(sessionID)) return
	const completed = assistantCompleted.get(sessionID) || 0
	if (!completed || completed <= (emittedCompleted.get(sessionID) || 0)) return
	emittedCompleted.set(sessionID, completed)
	await emitKiteOutcome("completed", {
      ...event,
	  kiteAssistantCompletedAt: completed,
    })
  },
})
`, string(args))
}

// hookCommand 只拼 daemon 自己生成的固定 argv，不接用户文本。POSIX 用单引号；PowerShell 脚本用 call
// operator + 单引号（单引号本身翻倍）。Claude/Qoder 的 Windows command runner 未承诺是 PowerShell，
// 因而显式套 powershell.exe；Copilot 的专属 powershell 字段直接返回脚本。
func hookCommand(argv []string, goos string) string {
	if goos == "windows" || goos == "powershell" {
		parts := make([]string, 0, len(argv)+1)
		parts = append(parts, "&")
		for _, arg := range argv {
			parts = append(parts, "'"+strings.ReplaceAll(arg, "'", "''")+"'")
		}
		script := strings.Join(parts, " ")
		if goos == "powershell" {
			return script
		}
		return "powershell.exe -NoProfile -NonInteractive -EncodedCommand " + powershellEncodedCommand(script)
	}
	parts := make([]string, 0, len(argv))
	for _, arg := range argv {
		parts = append(parts, "'"+strings.ReplaceAll(arg, "'", `'"'"'`)+"'")
	}
	return strings.Join(parts, " ")
}

func powershellEncodedCommand(script string) string {
	units := utf16.Encode([]rune(script))
	raw := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], unit)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// mergeTUIInjectArgs 合并两组全局注入参数，重点把多个 --settings JSON 深合并为一个，避免 Claude
// 的 MCP review allowlist 与 Stop hook 互相覆盖。非 --settings 参数保持原顺序。
func mergeTUIInjectArgs(groups ...[]string) ([]string, error) {
	var out []string
	settings := map[string]any{}
	hasSettings := false
	for _, group := range groups {
		for i := 0; i < len(group); i++ {
			if group[i] != "--settings" || i+1 >= len(group) {
				out = append(out, group[i])
				continue
			}
			var next map[string]any
			if err := json.Unmarshal([]byte(group[i+1]), &next); err != nil {
				return nil, fmt.Errorf("解析注入 --settings: %w", err)
			}
			deepMergeJSON(settings, next)
			hasSettings = true
			i++
		}
	}
	if hasSettings {
		data, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		out = append(out, "--settings", string(data))
	}
	return out, nil
}

func deepMergeJSON(dst, src map[string]any) { deepMergeJSONAt(dst, src, "") }

// deepMergeJSONAt 多带一个路径：permissions.allow / permissions.deny 两个数组取并集（保留原有项），
// 其余键照旧「后者覆盖」。
func deepMergeJSONAt(dst, src map[string]any, path string) {
	for key, value := range src {
		if srcMap, ok := value.(map[string]any); ok {
			if dstMap, ok := dst[key].(map[string]any); ok {
				deepMergeJSONAt(dstMap, srcMap, path+"."+key)
				continue
			}
		}
		if srcList, ok := value.([]any); ok && path == ".permissions" && (key == "allow" || key == "deny") {
			if dstList, ok := dst[key].([]any); ok {
				merged := slices.Clone(dstList)
				for _, item := range srcList {
					if !slices.Contains(merged, item) {
						merged = append(merged, item)
					}
				}
				dst[key] = merged
				continue
			}
		}
		dst[key] = value
	}
}

// mergeTUIInjectEnv 把 OpenCode 的 MCP 与 completion 两份 OPENCODE_CONFIG_CONTENT 合成一个 JSON。
// 其它环境变量按 key 后者覆盖，避免 os/exec 收到重复 key 后行为随平台漂移。
// mergeTUIInjectEnvBestEffort 是合并失败时的兜底：非 OpenCode 的 key 后者覆盖；OPENCODE_CONFIG_CONTENT
// 只在两边都是合法 JSON 时深合并，任一边坏了就保留合法的另一边（都坏才丢），绝不原样追加成重复 key。
func mergeTUIInjectEnvBestEffort(groups ...[]string) []string {
	order := make([]string, 0)
	values := make(map[string]string)
	for _, group := range groups {
		for _, item := range group {
			key, value, ok := strings.Cut(item, "=")
			if !ok || key == "" {
				continue
			}
			if _, exists := values[key]; !exists {
				order = append(order, key)
			}
			if key == "OPENCODE_CONFIG_CONTENT" && values[key] != "" {
				var dst, src map[string]any
				if json.Unmarshal([]byte(values[key]), &dst) == nil && json.Unmarshal([]byte(value), &src) == nil {
					deepMergeJSON(dst, src)
					if data, err := json.Marshal(dst); err == nil {
						values[key] = string(data)
						continue
					}
				}
				if json.Valid([]byte(values[key])) {
					continue // 已有的是合法 JSON，坏的这份丢掉。
				}
				if json.Valid([]byte(value)) {
					values[key] = value
				}
				continue
			}
			values[key] = value
		}
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}

func mergeTUIInjectEnv(groups ...[]string) ([]string, error) {
	order := make([]string, 0)
	values := make(map[string]string)
	for _, group := range groups {
		for _, item := range group {
			key, value, ok := strings.Cut(item, "=")
			if !ok || key == "" {
				continue
			}
			if _, exists := values[key]; !exists {
				order = append(order, key)
			}
			if key == "OPENCODE_CONFIG_CONTENT" && values[key] != "" {
				var dst, src map[string]any
				if err := json.Unmarshal([]byte(values[key]), &dst); err != nil {
					return nil, err
				}
				if err := json.Unmarshal([]byte(value), &src); err != nil {
					return nil, err
				}
				deepMergeJSON(dst, src)
				data, err := json.Marshal(dst)
				if err != nil {
					return nil, err
				}
				values[key] = string(data)
				continue
			}
			values[key] = value
		}
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out, nil
}

// 钩子进程往 daemon 发的两路 socket 请求；包级变量只为测试能量出「两路并行」。
var (
	hookSendToolSignal   = sendToolSignal
	hookSendTUIEventBody = sendTUIEventBody
)

// runTUIEvent 是 vendor hook/notify 调起的短命子命令。它只接受官方事件形状、抽成最小记录后 append；
// daemon 暂不可用/事件形状未知均 fail-open 返回 0，绝不能因提醒旁路阻断 agent 正常收尾。
func runTUIEvent(args []string) int {
	fs := flag.NewFlagSet("tui-event", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	eventFile := fs.String("event-file", "", "当前 Kite TUI 会话的私有完成事件文件")
	token := fs.String("token", "", "当前完成事件文件的随机 token")
	vendor := fs.String("vendor", "", "agent vendor")
	signal := fs.String("signal", "completed", "completed / blocked / active / login-ok / tool / native-session / mcp / effort / effort-armed / bridge")
	if err := fs.Parse(args); err != nil || *eventFile == "" || *token == "" || *vendor == "" {
		return 0
	}
	if *signal == "tool" {
		return runToolSignal(*vendor)
	}
	if *signal == "interject-pull" {
		input := interjectPull{
			SessionID: os.Getenv(waitEventsSessionEnv), SessionKey: os.Getenv(mcpSessionKeyEnv), Token: *token,
		}
		if text := pullTUIInterject(os.Getenv(waitEventsSocketEnv), input); text != "" {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"hookSpecificOutput": map[string]string{
				"hookEventName": "PostToolUse", "additionalContext": text,
			}})
		}
		return 0
	}
	if *signal == "bridge" && ttySpecFor(*vendor).outcomeShape == shapeOpenCode {
		return runTUIBridge(os.Getenv(waitEventsSocketEnv), os.Getenv(waitEventsSessionEnv), os.Getenv(mcpSessionKeyEnv), *token, os.Stdin, os.Stdout)
	}

	var payload []byte
	if rest := fs.Args(); len(rest) == 1 {
		payload = []byte(rest[0]) // Codex notify 把 JSON 作为最后一个 argv 追加。
	} else if len(rest) > 1 {
		return 0
	} else {
		payload, _ = io.ReadAll(io.LimitReader(os.Stdin, tuiEventMaxPayloadBytes+1))
	}
	if len(payload) == 0 || len(payload) > tuiEventMaxPayloadBytes {
		return 0
	}
	if *signal == "conv-part" && ttySpecFor(*vendor).outcomeShape == shapeOpenCode {
		record := tuiCompletionRecord{EventID: "oc-conv", ConvPart: payload}
		_ = hookSendTUIEventBody(os.Getenv(waitEventsSocketEnv), os.Getenv(waitEventsSessionEnv), os.Getenv(mcpSessionKeyEnv), *token, record)
		return 0 // structured content is socket-only; never append it to the event file
	}
	if *signal == "permission" {
		// 先请求接住、再照 blocked 原样走一遍：daemon 在原来的路径开卡之前就知道这一次已被接住。
		// 决定在最后写出；没接住时什么都不输出。
		hold := requestPermissionWait(os.Getenv(waitEventsSocketEnv), os.Getenv(waitEventsSessionEnv), os.Getenv(mcpSessionKeyEnv), *token, payload)
		defer hold.answer(os.Stdout)
		*signal = "blocked"
	}
	if *signal == "blocked" && carrierFor(*vendor) == carrierClaudeTx {
		// 等你批准的那个调用：工具名与入参交给对话投影，用来把「等批准」的动作从进行中层里让出来。
		// 它必须赶在批准菜单出现之前到 daemon（所以仍在这个同步钩子里发，不另起异步钩子——异步钩子的进程启动
		// 慢几十毫秒，会越过 150 ms 的发布延迟，等批准的工具先闪一下「执行中」），但和下面的正文往返并行，
		// 关键路径上只多出两者中较慢的那一个，不是两个相加。
		if sig, _, ok := parseToolSignal(bytes.NewReader(payload)); ok && sig.Event == convproj.ToolPermission {
			sig.ObservedAt = time.Now().UnixMilli()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = hookSendToolSignal(os.Getenv(waitEventsSocketEnv), os.Getenv(waitEventsSessionEnv), os.Getenv(mcpSessionKeyEnv), sig)
			}()
			defer func() { <-done }()
		}
	}
	record, ok := normalizeVendorOutcome(*vendor, *signal, payload)
	if !ok {
		return 0
	}
	record.Token = *token
	record.ObservedAtMs = time.Now().UnixMilli()
	// 正文（摘要、等待内容、后台任务简述）经本机 socket 交给 daemon，事件文件里只追加不带正文的记录；
	// socket 不通就只有不带正文的记录（见 tui_event_socket.go）。
	_ = hookSendTUIEventBody(os.Getenv(waitEventsSocketEnv), os.Getenv(waitEventsSessionEnv), os.Getenv(mcpSessionKeyEnv), *token, record)
	_ = appendTUICompletionRecord(*eventFile, stripTUIEventBody(record)) // fail-open：提醒失败不反向破坏 agent turn。
	return 0
}

// runTUIBridge 是 `tui-event --signal bridge`：OpenCode 2.x 插件的常驻桥。连上本机 socket
// 发问候帧，然后标准输入 → socket、socket → 标准输出双向对拷；任一端结束（OpenCode 退出关掉标准输入，或
// daemon 关掉连接）立即退出，不留下子进程。连不上同样直接退出，插件在下一个事件到来时重起。
func runTUIBridge(socket, sessionID, sessionKey, token string, stdin io.Reader, stdout io.Writer) int {
	if socket == "" || sessionID == "" || sessionKey == "" || token == "" {
		return 0
	}
	hello, err := json.Marshal(map[string]any{"kiteTUIBridge": map[string]string{
		"sessionId": sessionID, "sessionKey": sessionKey, "token": token,
	}})
	if err != nil {
		return 0
	}
	conn, err := net.DialTimeout("unix", socket, tuiEventSocketWait)
	if err != nil {
		return 0
	}
	defer conn.Close()
	if _, err := conn.Write(append(hello, '\n')); err != nil {
		return 0
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(stdout, conn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, stdin); done <- struct{}{} }()
	<-done
	return 0
}

// runToolSignal 是 `tui-event --signal tool`：流式读 stdin 的钩子载荷，取出信号交给 daemon。fail-open，永远返回 0。
func runToolSignal(vendor string) int {
	observedAt := time.Now().UnixMilli()
	sig, _, ok := parseToolSignal(os.Stdin)
	if !ok || carrierFor(vendor) != carrierClaudeTx {
		return 0
	}
	sig.ObservedAt = observedAt
	_ = sendToolSignal(os.Getenv(waitEventsSocketEnv), os.Getenv(waitEventsSessionEnv), os.Getenv(mcpSessionKeyEnv), sig)
	return 0
}

func normalizeVendorOutcome(vendor, signal string, payload []byte) (tuiCompletionRecord, bool) {
	vendor = wire.VendorOf(vendor)
	tty := agentRows[vendor].tty
	signal = strings.TrimSpace(signal)
	if signal == "prompt-submit" && tty.hooks.events.promptSubmit != "" {
		var event struct {
			HookEventName string `json:"hook_event_name"`
		}
		if json.Unmarshal(payload, &event) != nil || event.HookEventName != tty.hooks.events.promptSubmit {
			return tuiCompletionRecord{}, false
		}
		return tuiCompletionRecord{Outcome: signal, EventID: "prompt-submit", Source: "vendor-hook"}, true
	}
	if tty.hooks.events.authOK != "" && signal == "compacting" {
		var event struct {
			HookEventName string `json:"hook_event_name"`
			SessionID     string `json:"session_id"`
		}
		if json.Unmarshal(payload, &event) != nil || event.HookEventName != "PreCompact" || strings.TrimSpace(event.SessionID) == "" {
			return tuiCompletionRecord{}, false
		}
		digest := sha256.Sum256(bytes.TrimSpace(payload))
		return tuiCompletionRecord{Outcome: "compacting", EventID: "claude:compacting:" + hex.EncodeToString(digest[:]), Source: "vendor-hook"}, true
	}
	if signal == "blocked" || signal == "active" {
		return normalizeVendorWaitOutcome(vendor, signal, payload)
	}
	if tty.hooks.events.authOK != "" && signal == "login-ok" {
		var event struct {
			HookEventName    string `json:"hook_event_name"`
			NotificationType string `json:"notification_type"`
		}
		if json.Unmarshal(payload, &event) != nil || event.HookEventName != "Notification" || event.NotificationType != "auth_success" {
			return tuiCompletionRecord{}, false
		}
		return tuiCompletionRecord{Outcome: "login-ok", EventID: "claude:login-ok"}, true
	}
	if tty.outcomeShape == shapeOpenCode && (signal == "native-session" || signal == "mcp" || signal == "effort" || signal == "effort-armed") {
		return normalizeOpenCode2Aux(signal, payload)
	}
	if tty.hooks.events.authOK != "" && signal == "failed" {
		var event struct {
			PromptID             string          `json:"prompt_id"`
			HookEventName        string          `json:"hook_event_name"`
			SessionID            string          `json:"session_id"`
			Error                string          `json:"error"`
			ErrorDetails         json.RawMessage `json:"error_details"`
			LastAssistantMessage string          `json:"last_assistant_message"`
		}
		if json.Unmarshal(payload, &event) != nil || event.HookEventName != "StopFailure" || strings.TrimSpace(event.SessionID) == "" {
			return tuiCompletionRecord{}, false
		}
		detail := ""
		if len(event.ErrorDetails) > 0 && string(event.ErrorDetails) != "null" {
			if json.Unmarshal(event.ErrorDetails, &detail) != nil {
				detail = string(event.ErrorDetails)
			}
		}
		if detail == "" {
			detail = event.LastAssistantMessage
		}
		stop := classifyModelStop(vendor, modelStopRaw{Native: event.Error, Message: detail, At: time.Now().UTC().Format(time.RFC3339Nano)})
		digest := sha256.Sum256(bytes.TrimSpace(payload))
		return tuiCompletionRecord{Outcome: "completed", PromptID: event.PromptID, EventID: vendor + ":failure:" + hex.EncodeToString(digest[:]), Code: "completed", Message: tuiSummaryText(event.LastAssistantMessage, tuiSummaryMaxRunes), ModelStop: &stop}, true
	}
	if signal != "completed" {
		return tuiCompletionRecord{}, false
	}
	switch tty.outcomeShape {
	case shapeClaude:
		var event struct {
			PromptID      string `json:"prompt_id"`
			HookEventName string `json:"hook_event_name"`
			SessionID     string `json:"session_id"`
			// Claude Code 的 Stop 事件可提供 last_assistant_message。
			// 它就是本轮末条助手正文；transcript 旁路此刻往往还没读到这一轮，用它会滞后一轮
			//（真机：成员完成通知里写的是上一轮的回复）。缺省时仍由调用方回落到旁路。
			LastAssistantMessage string `json:"last_assistant_message"`
			PermissionMode       string `json:"permission_mode"`
			// Claude Code 2.1.291 的 Stop 事件可提供 background_tasks（id / type / status / description /
			// command）：这一轮结束时还在跑的后台命令与子代理。只取类型、状态与简述，命令原文不上行。
			BackgroundTasks []struct {
				Type        string `json:"type"`
				Status      string `json:"status"`
				Description string `json:"description"`
			} `json:"background_tasks"`
		}
		if json.Unmarshal(payload, &event) != nil || event.HookEventName != "Stop" || strings.TrimSpace(event.SessionID) == "" {
			return tuiCompletionRecord{}, false
		}
		var background []wire.BackgroundTask
		for _, task := range event.BackgroundTasks {
			if len(background) == 10 {
				break
			}
			background = append(background, wire.BackgroundTask{Type: tuiSummaryText(task.Type, 24), Status: tuiSummaryText(task.Status, 24), Description: tuiSummaryText(task.Description, 120)})
		}
		// Stop payload 没有 per-turn id；同一原始 payload 只在短窗去重，避免两轮恰好同文案被永久吞掉。
		digest := sha256.Sum256(bytes.TrimSpace(payload))
		return tuiCompletionRecord{Outcome: "completed", PromptID: event.PromptID, EventID: vendor + ":" + hex.EncodeToString(digest[:]), Code: "completed", Source: "vendor-hook",
			Message: tuiSummaryText(event.LastAssistantMessage, tuiSummaryMaxRunes), Background: background, PermissionMode: event.PermissionMode}, true
	case shapeCopilot:
		var event struct {
			SessionID  string          `json:"sessionId"`
			Timestamp  json.RawMessage `json:"timestamp"`
			StopReason string          `json:"stopReason"`
		}
		if json.Unmarshal(payload, &event) != nil || strings.TrimSpace(event.SessionID) == "" || event.StopReason != "end_turn" || len(event.Timestamp) == 0 {
			return tuiCompletionRecord{}, false
		}
		return tuiCompletionRecord{
			Outcome: "completed", EventID: "copilot:" + event.SessionID + ":" + string(event.Timestamp), StableID: true, Code: "completed",
		}, true
	case shapeOpenCode:
		if rec, handled, ok := normalizeOpenCode2Outcome("completed", payload); handled {
			return rec, ok
		}
		var event struct {
			Type       string `json:"type"`
			ObservedAt int64  `json:"kiteObservedAt"`
			Completed  int64  `json:"kiteAssistantCompletedAt"`
			Properties struct {
				SessionID string `json:"sessionID"`
			} `json:"properties"`
		}
		if json.Unmarshal(payload, &event) != nil || event.Type != "session.idle" || strings.TrimSpace(event.Properties.SessionID) == "" || event.ObservedAt <= 0 || event.Completed <= 0 {
			return tuiCompletionRecord{}, false
		}
		return tuiCompletionRecord{
			Outcome: "completed", EventID: "opencode:" + event.Properties.SessionID + ":" + strconv.FormatInt(event.Completed, 10), StableID: true, Code: "completed",
		}, true
	default:
		return tuiCompletionRecord{}, false
	}
}

// convQuestionHook 判断 Claude 的这次 hook 是不是原生提问面板。提问面板会在
// PreToolUse 之后紧接着再发一次 PermissionRequest，它不是审批，不能把提问信号
// 替换成 approval。
func convQuestionHook(hookEventName, toolName string) bool {
	return toolName == "AskUserQuestion" && (hookEventName == "PreToolUse" || hookEventName == "PermissionRequest")
}

// convClaudeBlockedProof 是 Claude 等待类 hook 能带给对话转义器的类型证明。类型只由带工具名的
// hook 决定，不按文案、不按通知：
//   - Notification 没有工具名。真机 2.1.303 上它在面板空闲约 6 秒后补发，tool 与 message 都是空，
//     只是对已显示面板的二次提醒，不是新阶段的开头，因此不带证明，已有信号原样保留；
//   - PermissionRequest(Bash) 带完整命令的摘要；
//   - AskUserQuestion 的两个 hook 都是提问；
//   - 其余带工具名的 PermissionRequest 是未验证的新审批，撤销上一份命令授权。
func convClaudeBlockedProof(hookEventName, toolName, command string) *convSignal {
	switch {
	case hookEventName == "Notification":
		return nil
	case hookEventName == "PermissionRequest" && toolName == "Bash":
		return convCommandSignal(command)
	case convQuestionHook(hookEventName, toolName):
		return &convSignal{Kind: "question", AskTool: true}
	case hookEventName == "PermissionRequest":
		return &convSignal{Kind: "approval", Hook: true}
	}
	return nil
}

func normalizeVendorWaitOutcome(vendor, signal string, payload []byte) (tuiCompletionRecord, bool) {
	tty := agentRows[vendor].tty
	digest := sha256.Sum256(bytes.TrimSpace(payload))
	record := tuiCompletionRecord{
		Outcome: signal, EventID: vendor + ":" + signal + ":" + hex.EncodeToString(digest[:]),
		Source: "vendor-hook",
	}
	switch tty.outcomeShape {
	case shapeClaude:
		var event struct {
			HookEventName    string          `json:"hook_event_name"`
			SessionID        string          `json:"session_id"`
			NotificationType string          `json:"notification_type"`
			ToolName         string          `json:"tool_name"`
			ToolUseID        string          `json:"tool_use_id"`
			Message          string          `json:"message"`
			RawInput         json.RawMessage `json:"tool_input"`
		}
		if json.Unmarshal(payload, &event) != nil || strings.TrimSpace(event.SessionID) == "" {
			return tuiCompletionRecord{}, false
		}
		if signal == "blocked" {
			valid := event.HookEventName == "PermissionRequest" || (tty.hooks.events.authOK != "" && event.HookEventName == "PreToolUse" && event.ToolName == "AskUserQuestion") ||
				(event.HookEventName == "Notification" && (event.NotificationType == "permission_prompt" || event.NotificationType == "elicitation_dialog"))
			if !valid {
				return tuiCompletionRecord{}, false
			}
			record.Tool = strings.TrimSpace(event.ToolName)
			if event.NotificationType == "elicitation_dialog" {
				record.Tool = "request_user_input"
			}
			// Claude Notification 载荷通常带人类可读 message（"Claude needs your permission to use Bash"）；
			// 没有时留空，relay 有回落文案。
			record.Message = tuiSummaryText(event.Message, tuiSummaryMaxRunes)
			if tty.hooks.events.authOK != "" {
				var input struct {
					Command   string          `json:"command"`
					Questions json.RawMessage `json:"questions"`
				}
				_ = json.Unmarshal(event.RawInput, &input) // 不是对象：当没有
				record.ConvSignal = convClaudeBlockedProof(event.HookEventName, event.ToolName, input.Command)
				if event.HookEventName == "PermissionRequest" && event.ToolName != "Bash" && !convQuestionHook(event.HookEventName, event.ToolName) {
					record.ToolCall = newConvToolCall(event.ToolName, event.RawInput)
				}
				if record.ConvSignal != nil && record.ConvSignal.Kind == "question" && event.HookEventName == "PreToolUse" {
					record.ConvSignal.ToolUseID = convBoundID(event.ToolUseID)
					record.Ask = newConvAsk(event.ToolUseID, input.Questions)
				}
			}
		} else if event.HookEventName != "Notification" ||
			(event.NotificationType != "elicitation_complete" && event.NotificationType != "elicitation_response") {
			return tuiCompletionRecord{}, false
		}
	case shapeCopilot:
		var event struct {
			SessionID              string          `json:"sessionId"`
			CompatSessionID        string          `json:"session_id"`
			Timestamp              json.RawMessage `json:"timestamp"`
			HookEventName          string          `json:"hookEventName"`
			CompatHookEventName    string          `json:"hook_event_name"`
			NotificationType       string          `json:"notificationType"`
			CompatNotificationType string          `json:"notification_type"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return tuiCompletionRecord{}, false
		}
		sessionID := firstNonEmpty(event.SessionID, event.CompatSessionID)
		hookEventName := firstNonEmpty(event.HookEventName, event.CompatHookEventName)
		notificationType := firstNonEmpty(event.NotificationType, event.CompatNotificationType)
		if signal != "blocked" || sessionID == "" || hookEventName != "Notification" ||
			(notificationType != "permission_prompt" && notificationType != "elicitation_dialog") {
			return tuiCompletionRecord{}, false
		}
		record.StableID = len(event.Timestamp) > 0
	case shapeOpenCode:
		if rec, handled, ok := normalizeOpenCode2Outcome(signal, payload); handled {
			return rec, ok
		}
		var event struct {
			Type       string `json:"type"`
			ObservedAt int64  `json:"kiteObservedAt"`
			Properties struct {
				SessionID  string `json:"sessionID"`
				Permission string `json:"permission"`
			} `json:"properties"`
		}
		want := "permission.asked"
		if signal == "active" {
			want = "permission.replied"
		}
		if json.Unmarshal(payload, &event) != nil || event.Type != want || event.ObservedAt <= 0 || strings.TrimSpace(event.Properties.SessionID) == "" {
			return tuiCompletionRecord{}, false
		}
		record.Tool = strings.TrimSpace(event.Properties.Permission)
		record.StableID = true
		record.EventID = vendor + ":" + signal + ":" + event.Properties.SessionID + ":" + strconv.FormatInt(event.ObservedAt, 10)
	default:
		return tuiCompletionRecord{}, false
	}
	return record, true
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func appendTUICompletionRecord(path string, record tuiCompletionRecord) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("TUI 完成事件文件非法")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data) > tuiEventMaxPayloadBytes {
		return fmt.Errorf("TUI 完成事件超过单条上限")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("TUI 完成事件文件已替换")
	}

	_, err = f.Write(append(data, '\n'))
	return err
}

// watchTUICompletion normally reads on OS notifications or durable cursor release. If the native
// watch fails, it keeps a cancellable low-frequency incremental scan for this session.
// Exact private-directory watches survive atomic file replacement and late file creation.
// Missing directories and unidentified Kimi sessions use the existing low-frequency scan.
func (p *ProcSupervisor) watchTUICompletion(sessionID string, sess termSession, state *tuiCompletionWatchState) {
	stop, done := state.beginWatching()
	if done == nil {
		return
	}
	// Registered first, closed last: stopWatching waits for native watcher/ticker cleanup below.
	defer close(done)
	newWatcher := state.newWatcher
	if newWatcher == nil {
		newWatcher = fsnotify.NewWatcher
	}
	watcher, err := newWatcher()
	var events <-chan fsnotify.Event
	var watchErrors <-chan error
	var fallback *time.Ticker
	var fallbackC <-chan time.Time
	degrade := func(cause error) {
		if fallback != nil {
			return
		}
		p.log.Warn("TUI 完成信号订阅不可用，降级为低频增量扫描", zap.String("session", sessionID), zap.Error(cause))
		if watcher != nil {
			closeCompletionWatcher(watcher)
			watcher = nil
		}
		events, watchErrors = nil, nil
		interval := state.fallbackInterval
		if interval <= 0 {
			interval = 5 * time.Second
		}
		// poll-ok: fsnotify is the primary signal; the incremental scan runs every 5s only after a watch failure.
		fallback = time.NewTicker(interval)
		fallbackC = fallback.C
	}
	// Recover transient errors, but stop native allocation and warning churn after
	// three rebuilds in a rolling minute. A quiet minute replenishes the budget.
	var rebuiltAt []time.Time
	rebuild := func(cause error) {
		now := time.Now()
		for len(rebuiltAt) > 0 && now.Sub(rebuiltAt[0]) >= time.Minute {
			rebuiltAt = rebuiltAt[1:]
		}
		if len(rebuiltAt) >= 3 {
			degrade(fmt.Errorf("native watch rebuild budget exhausted: %w", cause))
			return
		}
		rebuiltAt = append(rebuiltAt, now)
		if watcher != nil {
			closeCompletionWatcher(watcher)
			watcher = nil
		}
		events, watchErrors = nil, nil
		replacement, createErr := newWatcher()
		if createErr != nil {
			degrade(createErr)
			return
		}
		if addErr := state.watchDirectories(replacement); addErr != nil {
			closeCompletionWatcher(replacement)
			degrade(addErr)
			return
		}
		watcher = replacement
		events, watchErrors = watcher.Events, watcher.Errors
		p.log.Warn("TUI 完成信号订阅异常，已重建订阅", zap.String("session", sessionID), zap.Error(cause))
		// 旧订阅关闭到新订阅登记之间追加的完成记录没有事件可等，重建后按已读偏移补扫一次；
		// 偏移与事件号去重保证只补没读过的，同一条结束不会送两次。
		state.scan(p, sessionID)
	}
	if err != nil {
		degrade(err)
	} else {
		events, watchErrors = watcher.Events, watcher.Errors
	}
	defer func() {
		if watcher != nil {
			closeCompletionWatcher(watcher)
		}
		if fallback != nil {
			fallback.Stop()
		}
	}()
	refresh := func() {
		if watcher != nil {
			if err := state.watchDirectories(watcher); err != nil {
				rebuild(err)
			}
		}
	}
	refresh()
	state.scan(p, sessionID)
	refresh()
	// This timer measures quiet runtime (which has no file event) and reaps removed sessions.
	// It never reads or stats completion files.
	quiet := time.NewTicker(5 * time.Second)
	defer quiet.Stop()
	for {
		select {
		case <-stop:
			return
		case <-p.ctx.Done():
			return
		case <-quiet.C:
			if !p.tuiSessionStillCurrent(sessionID, sess) {
				return
			}
			p.observeMemberQuiet(sessionID, sess)
			continue
		case <-state.output:
			if ttySpecFor(state.vendor).outcomeShape == shapeKimiJournal {
				blocked, detail := false, ""
				if probe, ok := sess.(awaitInputDetailProbe); ok {
					blocked, detail = probe.awaitInputDetail()
				} else if probe, ok := sess.(awaitInputProbe); ok {
					blocked = probe.awaitingInput()
				}
				p.setTUIBlocked(sessionID, state.vendor, blocked, "approval_or_question", "kimi-menu", detail, 0)
			}
			continue
		case <-state.wake:
		case <-fallbackC:
		case event, ok := <-events:
			if !ok {
				rebuild(io.ErrUnexpectedEOF)
				break
			}
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
				continue
			}
			refresh()
			if !state.relevantFileEvent(event.Name) {
				continue
			}
		case err, ok := <-watchErrors:
			if !ok {
				err = io.ErrUnexpectedEOF
			}
			rebuild(err)
		}
		if !p.tuiSessionStillCurrent(sessionID, sess) {
			return
		}
		state.scan(p, sessionID)
		refresh()
	}
}

func (state *tuiCompletionWatchState) scan(p *ProcSupervisor, sessionID string) {
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.eventFile != "" {
		if info, err := os.Lstat(state.eventFile); err == nil && info.Mode().IsRegular() {
			if state.eventInfo != nil && !os.SameFile(state.eventInfo, info) {
				state.eventOffset = 0
			}
			state.eventInfo = info
		}
		state.eventOffset = p.consumeTUICompletionFile(sessionID, state.vendor, state.eventFile, state.token, state.eventOffset)
	}
	if state.contextFile != "" {
		if info, err := os.Stat(state.contextFile); err == nil && info.ModTime().After(state.contextMod) {

			if value, ok := readStatuslineUsageFile(state.contextFile); ok {
				if value.Window > 0 && value.Used >= 0 {
					p.reportContextUsage(sessionID, value.Used, value.Window)
				}
				p.observeInitialOptions(sessionID, value.Model, value.Effort, value.At)
				if value.NativeSessionID != "" && value.EstimatedUSD != nil {
					p.emitNativeUsage(wire.SessionUsage{SessionID: sessionID, NativeSessionID: value.NativeSessionID, EventID: "cost", Kind: "cost", Source: "claude.statusline", Model: value.Model, Effort: value.Effort, EstimatedUSD: value.EstimatedUSD, At: value.At})
				}
				state.contextMod = info.ModTime()
			}
		}
	}
	if ttySpecFor(state.vendor).outcomeShape == shapeKimiJournal {
		if state.kimiDir == "" {
			if state.nativeSessionID != "" {
				state.kimiDir = kimiSessionByID(state.nativeSessionID, state.workspace)
			} else {
				_, state.kimiDir = kimiLatestSession(state.spawnedAt, state.workspace)
			}
		}
		if state.kimiJournal == "" && state.kimiDir != "" {
			state.kimiJournal = kimiWireJournalPath(state.kimiDir)
			if state.kimiJournal != "" && state.kimiResumeJournal {
				// 重挂旧会话时从当前 EOF 开始，绝不把历史 turns 当本次新完成重放。
				if info, ok := kimiSessionRegularFile(state.kimiDir, state.kimiJournal); ok {
					state.kimiOffset = info.Size()
				}
				state.kimiResumeJournal = false
			}
		}
		for state.kimiJournal != "" {
			previousOffset := state.kimiOffset
			records, nextOffset, nextPartial := readKimiJournalIncrement(
				state.kimiDir, state.kimiJournal, state.kimiOffset, state.kimiPartial,
			)
			allConsumed := true
			for _, record := range records {
				if record.Outcome == "" || record.Outcome == "completed" {
					if !p.tuiCompletionConsumed(sessionID, record) {
						p.reportTUIOutcome(sessionID, state.vendor, record)
					}
					if !p.tuiCompletionConsumed(sessionID, record) {
						allConsumed = false
					}
				} else {
					p.reportTUIOutcome(sessionID, state.vendor, record)
				}
			}
			if allConsumed {
				// Like the private hook file, Kimi's journal cursor only crosses a completed
				// outcome after turn.done is durable. Otherwise retain both offset and prior
				// partial bytes so the exact chunk is retried next notification.
				state.kimiOffset, state.kimiPartial = nextOffset, nextPartial
			}
			if !allConsumed || nextOffset <= previousOffset {
				break
			}
		}
	}
}

func (p *ProcSupervisor) tuiSessionStillCurrent(sessionID string, sess termSession) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[sessionID] == sess
}

func (p *ProcSupervisor) consumeTUICompletionFile(sessionID, vendor, path, token string, offset int) int {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return offset
	}
	f, err := os.Open(path)
	if err != nil {
		return offset
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return offset
	}
	if offset < 0 || int64(offset) > info.Size() {
		offset = 0
	}
	if _, err = f.Seek(int64(offset), io.SeekStart); err != nil {
		return offset
	}
	reader := bufio.NewReader(f)
	safeOffset, lineOffset := offset, offset
	barrier := false
	for {
		var line []byte
		oversized := false
		for {
			chunk, readErr := reader.ReadSlice('\n')
			lineOffset += len(chunk)
			if !oversized && len(line)+len(chunk) <= tuiEventMaxPayloadBytes {
				line = append(line, chunk...)
			} else {
				oversized = true
				line = nil
			}
			if readErr == bufio.ErrBufferFull {
				continue
			}
			if readErr != nil {
				return safeOffset
			} // Partial last line is retried on the next write signal.
			break
		}
		lineEnd := lineOffset
		if oversized {
			if !barrier {
				safeOffset = lineEnd
			}
			continue
		}
		var record tuiCompletionRecord
		if json.Unmarshal(line, &record) != nil || record.Token != token || record.EventID == "" {
			if !barrier {
				safeOffset = lineEnd
			}
			continue
		}
		p.tuiBodies.fill(sessionID, &record)
		if record.Outcome == "" || record.Outcome == "completed" {
			if !p.tuiCompletionConsumed(sessionID, record) {
				p.reportTUIOutcome(sessionID, vendor, record)
			}
			if !p.tuiCompletionConsumed(sessionID, record) {
				barrier = true
				continue
			}
		} else {
			p.reportTUIOutcome(sessionID, vendor, record)
		}
		if !barrier {
			safeOffset = lineEnd
		}
	}
}

const firstTurnToolsTimeout = 60 * time.Second

func (p *ProcSupervisor) settleFirstTurnTools(sessionID string, ident *mcpIdentity, endAt int64) {
	if ident == nil {
		return
	}
	first := ident.firstPromptAt.Load()
	if first == 0 || endAt < first || !ident.firstPromptSettled.CompareAndSwap(false, true) {
		return
	}
	p.mu.Lock()
	current := p.sessMeta[sessionID].mcpIdentity == ident
	p.mu.Unlock()
	if !current {
		return
	}
	listed := time.Unix(0, ident.toolsListedAt.Load()).UnixMilli()
	if listed == 0 {
		// 首轮结束工具还没列出：这个会话现在用不了云鸢工具。之后列出时由 onListed 报回 true。
		p.noteKiteToolsAttached(sessionID, ident, false)
	} else if listed > first {
		p.log.Info("first_turn_tools_late", zap.String("session", sessionID), zap.Int64("delayMs", listed-first))
	}
}

func (p *ProcSupervisor) reportTUIOutcome(sessionID, vendor string, record tuiCompletionRecord) bool {
	p.mu.Lock()
	observed, _ := p.sessions[sessionID].(*ptySession)
	ident := p.sessMeta[sessionID].mcpIdentity
	p.mu.Unlock()
	if observed != nil {
		if len(observed.tty.programStatus.states) != 0 && record.Source == "vendor-hook" {
			observed.programStatus.noteHook(time.UnixMilli(record.ObservedAtMs), record.Outcome == "completed")
		}
		if observed.convHookObserver != nil {
			observed.convHookObserver(record)
		}
	}
	switch record.Outcome {
	case "prompt-submit":
		p.confirmEnterTurn(sessionID)
		if ident == nil || record.ObservedAtMs <= 0 || !ident.firstPromptAt.CompareAndSwap(0, record.ObservedAtMs) {
			return false
		}
		// Give deferred tools a full turn to connect, with a deadline for turns that stay active.
		deadline := time.UnixMilli(record.ObservedAtMs).Add(firstTurnToolsTimeout)
		ctx, cancel := context.WithDeadline(p.ctx, deadline)
		context.AfterFunc(ctx, func() {
			defer cancel()
			if ctx.Err() == context.DeadlineExceeded {
				p.settleFirstTurnTools(sessionID, ident, deadline.UnixMilli())
			}
		})
		return true
	case "compacting":
		p.confirmEnterTurn(sessionID)
		if observed != nil && carrierExact(observed.convVendor) == carrierClaudeTx && observed.convProj != nil {
			p.log.Info("claude compacting hook", zap.String("session", sessionID), zap.Int64("observedAt", record.ObservedAtMs))
			observed.convProj.ObserveCompacting("hook", record.ObservedAtMs)
			return true
		}
		return false
	case "blocked":
		if record.ConvSignal != nil {
			proof := *record.ConvSignal
			proof.eventID = record.EventID
			proof.ask = record.Ask
			proof.tool = record.ToolCall
			record.ConvSignal = &proof
		}
		return p.setTUIBlocked(sessionID, vendor, true, record.Tool, record.Source, record.Message, record.ObservedAtMs, record.ConvSignal)
	case "active":
		return p.setTUIBlocked(sessionID, vendor, false, "", record.Source, "", 0)
	case "login-ok":
		if observed == nil || carrierExact(observed.convVendor) != carrierClaudeTx || carrierFor(vendor) != carrierClaudeTx || record.ObservedAtMs <= 0 {
			return false
		}
		f, err := wire.NewFrame(wire.TypeSessionModelSignal, wire.SessionModelSignal{
			SessionID: sessionID, Vendor: wire.VendorOf(vendor), Signal: wire.ModelSignalLoginOK,
			At: time.UnixMilli(record.ObservedAtMs).UTC().Format(time.RFC3339Nano),
		})
		return err == nil && p.emitTerminal(f)
	case "", "completed":
		p.settleFirstTurnTools(sessionID, ident, record.ObservedAtMs)
		p.observeClaudeStopPermission(observed, vendor, record)
		return p.reportTUITurnDone(sessionID, vendor, record)
	case "native-session":
		changed := p.adoptNativeSessionID(sessionID, vendor, record.NativeSessionID)
		if observed != nil && observed.openCodeConv != nil {
			observed.acceptOpenCodeConv(record.NativeSessionID, nil, true)
		}
		return changed
	case "mcp":
		return p.noteInjectedMCPState(sessionID, vendor, record.MCP)
	case "effort-armed":
		return p.noteOpencodeEffortArmed(sessionID, vendor, record)
	case "effort":
		return p.noteOpencodeEffortState(sessionID, vendor, record)
	default:
		return false
	}
}

// tuiOutcomeLatchLocked returns the per-session arbiter. Caller holds p.mu. The map is lazily
// materialized for zero-value/custom test supervisors.
func (p *ProcSupervisor) tuiOutcomeLatchLocked(sessionID string) *tuiOutcomeLatch {
	if p.tuiOutcomeLatches == nil {
		p.tuiOutcomeLatches = make(map[string]*tuiOutcomeLatch)
	}
	latch := p.tuiOutcomeLatches[sessionID]
	if latch == nil {
		latch = &tuiOutcomeLatch{}
		p.tuiOutcomeLatches[sessionID] = latch
	}
	return latch
}

// tuiOutcomeTokenLocked captures the relay turn at native-signal time. Caller holds p.mu. Keep the
// last non-empty generation for the current local epoch: emitCritical consumes RelayLink.latestTurn
// only after fsync, but a second vendor callback for that same turn must still resolve to the
// already-completed claim instead of becoming a new `(empty, epoch)` outcome.
func (p *ProcSupervisor) tuiOutcomeTokenLocked(sessionID string, latch *tuiOutcomeLatch) tuiOutcomeToken {
	generation := ""
	if p.captureTurnGeneration != nil {
		generation = p.captureTurnGeneration(sessionID)
	}
	if generation != "" {
		latch.generation = generation
	} else {
		generation = latch.generation
	}
	return tuiOutcomeToken{generation: generation, epoch: latch.epoch}
}

func (p *ProcSupervisor) setTUIBlocked(sessionID, vendor string, blocked bool, tool, source, detail string, atMs int64, proofs ...*convSignal) bool {
	applied, _ := p.applyTUIBlocked(sessionID, vendor, blocked, tool, source, detail, atMs, proofs...)
	return applied
}

// applyTUIBlocked 是 setTUIBlocked 的本体；stale 表示取快照之后阶段已被推进，这次观察整条没有生效。
func (p *ProcSupervisor) applyTUIBlocked(sessionID, vendor string, blocked bool, tool, source, detail string, atMs int64, proofs ...*convSignal) (applied, stale bool) {
	vendor = wire.VendorOf(vendor)
	if blocked {
		tool = tuiToolName(tool)
	} else {
		tool = ""
	}
	// First take a signal-time snapshot without nesting the outcome mutex under p.mu. All final
	// mutations use outcome.mu→p.mu, so no path can invert the lock order while turn.done holds the
	// per-session latch across an outbox fsync.
	p.mu.Lock()
	sess := p.sessions[sessionID]
	meta, metaOK := p.sessMeta[sessionID]
	_, tuiOK := sess.(termSession)
	if sess == nil || !metaOK || !tuiOK || meta.kind == wire.SessionKindShell || wire.VendorOf(meta.vendor) != vendor {
		p.mu.Unlock()
		return false, false
	}
	observedSess := sess
	latch := p.tuiOutcomeLatchLocked(sessionID)
	token := p.tuiOutcomeTokenLocked(sessionID, latch)
	p.mu.Unlock()

	latch.mu.Lock()
	defer latch.mu.Unlock()
	p.mu.Lock()
	sess = p.sessions[sessionID]
	meta, metaOK = p.sessMeta[sessionID]
	_, tuiOK = sess.(termSession)
	if sess != observedSess || !metaOK || !tuiOK || meta.kind == wire.SessionKindShell ||
		wire.VendorOf(meta.vendor) != vendor {
		p.mu.Unlock()
		return false, false
	}
	// 授权钩子已经作答或收卡的那一次，它的 blocked 事件晚到就整条丢弃。
	if ps, ok := sess.(*ptySession); ok && blocked && len(proofs) > 0 && proofs[0] != nil && ps.takeDroppedPermission(proofs[0].eventID) {
		p.mu.Unlock()
		return false, false
	}
	// A successful user input / active transition that linearized after this signal moved epoch.
	// Do not let a stale blocked observation relight a prompt, or an old active observation clear a
	// newer blocked phase.
	if latch.epoch != token.epoch {
		p.mu.Unlock()
		return false, true
	}
	prev, had := p.tuiBlocked[sessionID]
	if source == "workspace-trust" && had && prev.source != source {
		p.mu.Unlock()
		return false, false
	}
	if blocked {
		tool, source = strings.TrimSpace(tool), strings.TrimSpace(source)
		if latch.claims[token] == tuiOutcomeCompleted {
			if carrierFor(vendor) == carrierClaudeTx && source == "vendor-hook" {
				latch.epoch++
				latch.generation = ""
				token = tuiOutcomeToken{epoch: latch.epoch}
			} else {
				p.mu.Unlock()
				return false, false // durable done already owns this exact turn/interaction phase
			}
		}
		if had && prev.outcome == token && prev.tool == tool && prev.source == source {
			if atMs > prev.atMs {
				prev.atMs = atMs
				p.tuiBlocked[sessionID] = prev
			}
			p.mu.Unlock()
			if ps, ok := sess.(*ptySession); ok && len(proofs) > 0 && proofs[0] != nil {
				ps.acceptConvSignal(vendor, blocked, tool, source, proofs)
			}
			return false, false
		}
		if p.tuiBlocked == nil {
			p.tuiBlocked = make(map[string]tuiBlockedState)
		}
		latch.claimLocked(token, tuiOutcomeBlocked)
		p.tuiBlocked[sessionID] = tuiBlockedState{tool: tool, source: source, atMs: atMs, outcome: token, detail: tuiSummaryText(detail, tuiSummaryMaxRunes)}
	} else {
		if !had {
			p.mu.Unlock()
			return false, false
		}
		p.clearTUIBlockedLocked(sessionID, latch)
	}
	p.mu.Unlock()
	if ps, ok := sess.(*ptySession); ok && trustedConvSignalSource(vendor, source) {
		ps.acceptConvSignal(vendor, blocked, tool, source, proofs)
	}
	f, err := wire.NewFrame(wire.TypeSessionBlocked, wire.SessionBlocked{
		SessionID: sessionID, Blocked: blocked, Tool: tool, Source: source,
		Detail: tuiSummaryText(detail, tuiSummaryMaxRunes),
	})
	if err != nil {
		return false, false
	}
	p.emit(f)
	p.log.Info("真 TUI 等待用户事件已归一化", zap.String("session", sessionID), zap.String("vendor", vendor),
		zap.Bool("blocked", blocked), zap.String("tool", tool), zap.String("source", source))
	return true, false
}

func (p *ProcSupervisor) clearTUIBlockedLocked(sessionID string, latch *tuiOutcomeLatch) {
	p.dropTUIBlockedLocked(sessionID)
	// A new epoch keeps the older blocked claim intact so earlier completions stay dismissed.
	latch.epoch++
	latch.generation = ""
}

// withTUIInputEpoch linearizes the actual input write with the local interaction epoch. Taking the
// latch only after WriteInput returns leaves a real gap: an old completion can fsync turn.done after
// the bytes reached the PTY but before the caller advances epoch. Here a successful write and
// epoch++ are one per-session critical section; a failed write changes neither state nor claims.
func (p *ProcSupervisor) withTUIInputEpoch(sessionID string, expected termSession, input func() error) error {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	meta, ok := p.sessMeta[sessionID]
	tui, tuiOK := sess.(termSession)
	if sess == nil || !tuiOK || (expected != nil && tui != expected) {
		p.mu.Unlock()
		return nil
	}
	// Some isolated supervisor tests/embedders register only the session object. Preserve their
	// historical input behavior; without session metadata there is no trustworthy vendor lifecycle
	// on which to build an outcome token.
	if !ok {
		p.mu.Unlock()
		if input != nil {
			return input()
		}
		return nil
	}
	if meta.kind == wire.SessionKindShell {
		p.mu.Unlock()
		if input != nil {
			return input()
		}
		return nil
	}
	latch := p.tuiOutcomeLatchLocked(sessionID)
	p.mu.Unlock()

	latch.mu.Lock()
	defer latch.mu.Unlock()
	p.mu.Lock()
	currentMeta, currentOK := p.sessMeta[sessionID]
	if !currentOK || p.sessions[sessionID] != sess || currentMeta.kind == wire.SessionKindShell ||
		wire.VendorOf(currentMeta.vendor) != wire.VendorOf(meta.vendor) {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	if input != nil {
		if err := input(); err != nil {
			return err
		}
	}

	p.mu.Lock()
	currentMeta, currentOK = p.sessMeta[sessionID]
	if !currentOK || p.sessions[sessionID] != sess || currentMeta.kind == wire.SessionKindShell ||
		wire.VendorOf(currentMeta.vendor) != wire.VendorOf(meta.vendor) {
		p.mu.Unlock()
		return nil
	}
	latch.epoch++
	latch.generation = ""
	had := p.dropTUIBlockedLocked(sessionID)
	p.mu.Unlock()
	if !had {
		return nil
	}
	if f, err := wire.NewFrame(wire.TypeSessionBlocked, wire.SessionBlocked{
		SessionID: sessionID, Blocked: false, Source: "user-input",
	}); err == nil && p.emit != nil {
		p.emit(f)
	}
	if p.log != nil {
		p.log.Info("真 TUI 等待用户事件已归一化", zap.String("session", sessionID),
			zap.String("vendor", wire.VendorOf(meta.vendor)), zap.Bool("blocked", false),
			zap.String("source", "user-input"))
	}
	return nil
}

func tuiCompletionKey(record tuiCompletionRecord) string {
	if record.StableID {
		return "stable:" + record.EventID
	}
	return "unstable:" + record.EventID
}

func (p *ProcSupervisor) tuiCompletionConsumed(sessionID string, record tuiCompletionRecord) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.turnDoneSeen[sessionID]
	if d == nil {
		return false
	}
	if record.StableID {
		_, ok := d.stableSeen[record.EventID]
		return ok
	}
	return d.unstableID == record.EventID && time.Since(d.unstableAt) <= tuiUnstableDedupeWindow
}

func (p *ProcSupervisor) pendingTUICompletionCount(sessionID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := p.turnDoneSeen[sessionID]; d != nil {
		return len(d.pending)
	}
	return 0
}

// tuiOutcomeDrainLimit 是 turn.done→session.done 屏障的总上限：到点仍没落定的
// 那几条不进这次 session.done（与弃置 Run 今天的结局相同），但不再无限挡住收尾。
const tuiOutcomeDrainLimit = 3 * time.Second

// awaitPendingTUIOutcomes is the turn.done→session.done barrier. Once a PTY Wait returns,
// reportTUITurnDone rejects new late sources, while outcomes already inside the arbitration window
// are allowed to finish and durably enqueue. Only then may session.done obtain the next SessionSeq.
func (p *ProcSupervisor) awaitPendingTUIOutcomes(sessionID string) bool {
	warn := time.NewTicker(tuiOutcomeArbitrationWindow + time.Second)
	defer warn.Stop()
	deadline := time.NewTimer(tuiOutcomeDrainLimit)
	defer deadline.Stop()
	for {
		p.mu.Lock()
		d := p.turnDoneSeen[sessionID]
		if d == nil || len(d.pending) == 0 {
			p.mu.Unlock()
			return true
		}
		if d.changed == nil {
			d.changed = make(chan struct{}, 1)
		}
		changed := d.changed
		p.mu.Unlock()
		select {
		case <-p.ctx.Done():
			return false
		case <-changed:
		case <-warn.C:
			p.log.Warn("等待 pending TUI 终态先于 session.done 持久化",
				zap.String("session", sessionID), zap.Int("pending", p.pendingTUICompletionCount(sessionID)))
		case <-deadline.C:
			p.log.Warn("等待 pending TUI 终态超时，先交 session.done",
				zap.String("session", sessionID), zap.Int("pending", p.pendingTUICompletionCount(sessionID)),
				zap.Duration("limit", tuiOutcomeDrainLimit))
			return true
		}
	}
}

// drainTUIOutcomesBeforeSessionDone closes the “file written, watcher not yet scheduled” exit race.
// Wait has already returned when called. We briefly keep completion admission open, explicitly
// scan the structured source at both edges, independently of watcher scheduling. Then admission
// closes atomically and awaitPending supplies the durable
// turn.done→session.done barrier.
func (p *ProcSupervisor) drainTUIOutcomesBeforeSessionDone(sessionID string) bool {
	p.mu.Lock()
	meta, ok := p.sessMeta[sessionID]
	needsGrace := ok && (meta.completionEventFile != "" || ttySpecFor(meta.vendor).outcomeShape == shapeKimiJournal)
	if needsGrace {
		if p.tuiClosing == nil {
			p.tuiClosing = make(map[string]bool)
		}
		p.tuiClosing[sessionID] = true
	}
	p.mu.Unlock()
	if !needsGrace {
		return p.awaitPendingTUIOutcomes(sessionID)
	}

	state := meta.completionWatch
	if state == nil {
		// Tests and sessions restored from pre-feature in-memory metadata may not carry the pointer.
		// Lazily materialize one; production spawn normally creates it before the child starts.
		state = newTUICompletionWatchState(
			meta.vendor, meta.completionEventFile, meta.completionToken,
			meta.workspace, meta.spawnedAt, "",
		)
		p.mu.Lock()
		if current, present := p.sessMeta[sessionID]; present && current.completionWatch == nil {
			current.completionWatch = state
			p.sessMeta[sessionID] = current
		} else if present {
			state = current.completionWatch
		}
		p.mu.Unlock()
	}
	state.scan(p, sessionID)
	// Keep the bounded hook flush/arbitration grace, but do not depend on the watcher: the second
	// synchronous scan below covers every source itself.
	grace := time.NewTimer(tuiHookExitGrace + tuiOutcomeArbitrationWindow)
	select {
	case <-p.ctx.Done():
		grace.Stop()
		p.mu.Lock()
		delete(p.tuiClosing, sessionID)
		p.mu.Unlock()
		return false
	case <-grace.C:
	}
	state.scan(p, sessionID)
	// Closing admission under the same mutex used by reportTUITurnDone means a reporter is either
	// fully pending before this delete or definitely rejected after it; no limbo window.
	p.mu.Lock()
	delete(p.tuiClosing, sessionID)
	p.mu.Unlock()
	return p.awaitPendingTUIOutcomes(sessionID)
}

func (p *ProcSupervisor) finishTUICompletion(sessionID string, record tuiCompletionRecord, consumed bool) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.turnDoneSeen[sessionID]
	if d == nil {
		return
	}
	delete(d.pending, tuiCompletionKey(record))
	if state := p.sessMeta[sessionID].completionWatch; state != nil {
		select {
		case state.wake <- struct{}{}:
		default:
		}
	}
	if d.changed != nil {
		select {
		case d.changed <- struct{}{}:
		default:
		}
	}
	if !consumed {
		return
	}
	if record.StableID {
		if _, exists := d.stableSeen[record.EventID]; exists {
			return
		}
		d.stableSeen[record.EventID] = struct{}{}
		d.stableOrder = append(d.stableOrder, record.EventID)
		if len(d.stableOrder) > tuiStableDedupeLimit {
			oldest := d.stableOrder[0]
			d.stableOrder = d.stableOrder[1:]
			delete(d.stableSeen, oldest)
		}
		return
	}
	d.unstableID, d.unstableAt = record.EventID, now
}

// openNativeTurn 根据现场原生提示词证据开轮；已有 relay 轮时由仲裁器吸收。
func (p *ProcSupervisor) openNativeTurn(sessionID, promptID string, atMs int64, source string) {
	p.mu.Lock()
	sess, meta := p.sessions[sessionID], p.sessMeta[sessionID]
	_, tui := sess.(termSession)
	if tui && meta.readyDue {
		meta.heldNativeTurns = append(meta.heldNativeTurns, heldNativeTurn{promptID: promptID, atMs: atMs, source: source, runID: meta.lifecycleRunID})
		p.sessMeta[sessionID] = meta
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	p.openNativeTurnNow(sessionID, tui, meta, promptID, atMs, source)
}

// openHeldNativeTurn replays a turn held before session.ready. A turn held for an earlier run
// of the same session is dropped: it must not open a turn in the run that replaced it.
func (p *ProcSupervisor) openHeldNativeTurn(sessionID string, turn heldNativeTurn) {
	p.mu.Lock()
	sess, meta := p.sessions[sessionID], p.sessMeta[sessionID]
	p.mu.Unlock()
	_, tui := sess.(termSession)
	if meta.lifecycleRunID != turn.runID {
		if p.log != nil {
			p.log.Warn("dropped a native turn held for an earlier run", zap.String("sessionId", sessionID),
				zap.String("heldRun", turn.runID), zap.String("currentRun", meta.lifecycleRunID))
		}
		return
	}
	p.openNativeTurnNow(sessionID, tui, meta, turn.promptID, turn.atMs, turn.source)
}

// openNativeTurnNow opens a native turn past the session.ready gate.
func (p *ProcSupervisor) openNativeTurnNow(sessionID string, tui bool, meta sessionMeta, promptID string, atMs int64, source string) {
	vendor := wire.VendorOf(meta.vendor)
	if !tui || meta.kind == wire.SessionKindShell ||
		(source != programStatusSource && carrierFor(vendor) != carrierClaudeTx && carrierFor(vendor) != carrierCodexProto) {
		return
	}
	a := p.sessionTurnArbiter(sessionID, vendor)
	var opened bool
	var err error
	if source == programStatusSource {
		// The status arbiter already accepted this ordered terminal transition.
		// A lazily created turn arbiter can have a later wall-clock watermark.
		runID := meta.lifecycleRunID
		if runID == "" {
			runID = a.currentRun()
		}
		_, opened, err = a.OpenNativeTurn(runID, promptID)
	} else {
		_, opened, err = a.OpenNative(a.currentRun(), promptID, atMs)
	}
	result := "already_open"
	switch {
	case err != nil:
		result = "error"
		if errors.Is(err, errArbiterHeldForUpgrade) {
			result = "held"
		}
	case opened:
		result = "opened"
	case promptID == "":
		result = "no_prompt"
	default:
		a.mu.Lock()
		if a.openGen == "" {
			result = "stale"
		}
		a.mu.Unlock()
	}
	nativeTurnOpens.WithLabelValues(vendor, source, result).Inc()
	if err != nil && p.log != nil {
		p.log.Warn("native turn opening failed", zap.String("source", source), zap.Error(err))
	}
}

func (p *ProcSupervisor) reportTUITurnDone(sessionID, vendor string, record tuiCompletionRecord) bool {
	vendor = wire.VendorOf(vendor)
	now := time.Now()
	p.mu.Lock()
	sess := p.sessions[sessionID]
	meta, metaOK := p.sessMeta[sessionID]
	_, tuiOK := sess.(termSession)
	if sess == nil || !metaOK || !tuiOK || meta.kind == wire.SessionKindShell || wire.VendorOf(meta.vendor) != vendor {
		p.mu.Unlock()
		return false
	}
	if carrierFor(vendor) == carrierCodexProto && record.ThreadID != "" {
		// Modern Codex identifies the emitting thread. Until the root archive id is known,
		// accepting it would turn subagent/guardian completions into root-session alerts.
		if meta.archiveID == "" {
			p.mu.Unlock()
			p.log.Debug("codex 根线程身份尚未就绪，保守丢弃 turn 完成提醒",
				zap.String("session", sessionID), zap.String("thread", record.ThreadID))
			return false
		}
		if record.ThreadID != meta.archiveID {
			p.mu.Unlock()
			p.log.Debug("丢弃 codex 子线程 turn 完成事件", zap.String("session", sessionID),
				zap.String("thread", record.ThreadID), zap.String("root", meta.archiveID))
			return false
		}
	}
	if ending, ok := sess.(terminalEndingProbe); ok && ending.terminalEnding() && !p.tuiClosing[sessionID] {
		// Wait has returned: session.done barrier is draining already-admitted outcomes. A new
		// late hook must not start behind it.
		p.mu.Unlock()
		return false
	}
	// Preserve the existing fast duplicate path: a repeated stable callback must not capture a
	// second generation while the first copy is already pending or committed.
	key := tuiCompletionKey(record)
	if d := p.turnDoneSeen[sessionID]; d != nil {
		if _, duplicate := d.pending[key]; duplicate {
			p.mu.Unlock()
			return false
		}
		if record.StableID {
			if _, duplicate := d.stableSeen[record.EventID]; duplicate {
				p.mu.Unlock()
				return false
			}
		} else if d.unstableID == record.EventID && now.Sub(d.unstableAt) <= tuiUnstableDedupeWindow {
			p.mu.Unlock()
			return false
		}
	}
	latch := p.tuiOutcomeLatchLocked(sessionID)
	// Capture the outcome identity at native-signal time. Later input opens a new phase,
	// but cannot revoke a completion already observed for this token.
	token := p.tuiOutcomeTokenLocked(sessionID, latch)
	p.mu.Unlock()

	arbiter := p.sessionTurnArbiter(sessionID, vendor)
	runID := arbiter.currentRun()

	// Admission itself uses the same per-session order as blocked/input. Revalidate after waiting so
	// a removed/replaced session cannot inherit a callback from the old lifecycle.
	latch.mu.Lock()
	p.mu.Lock()
	currentMeta, currentOK := p.sessMeta[sessionID]
	if p.sessions[sessionID] != sess || !currentOK || currentMeta.kind == wire.SessionKindShell ||
		wire.VendorOf(currentMeta.vendor) != vendor {
		p.mu.Unlock()
		latch.mu.Unlock()
		return false
	}
	if ending, ok := sess.(terminalEndingProbe); ok && ending.terminalEnding() && !p.tuiClosing[sessionID] {
		p.mu.Unlock()
		latch.mu.Unlock()
		return false
	}
	if carrierFor(vendor) == carrierClaudeTx && record.ModelStop != nil && record.PromptID != "" &&
		latch.epoch == token.epoch && latch.claims[token] == tuiOutcomeCompleted && latch.lastStopPrompt == record.PromptID {
		p.mu.Unlock()
		latch.mu.Unlock()
		p.finishTUICompletion(sessionID, record, true) // Advance the StopFailure file cursor.
		return false
	}
	d := p.turnDoneSeen[sessionID]
	if d == nil {
		d = &tuiCompletionDedupe{stableSeen: make(map[string]struct{}), pending: make(map[string]struct{})}
		if p.turnDoneSeen == nil { // 零值/定制单测构造的 ProcSupervisor 也不因旁路 panic。
			p.turnDoneSeen = make(map[string]*tuiCompletionDedupe)
		}
		p.turnDoneSeen[sessionID] = d
	}
	if d.pending == nil {
		d.pending = make(map[string]struct{})
	}
	if _, duplicate := d.pending[key]; duplicate {
		p.mu.Unlock()
		latch.mu.Unlock()
		return false
	}
	if record.StableID {
		if _, duplicate := d.stableSeen[record.EventID]; duplicate {
			p.mu.Unlock()
			latch.mu.Unlock()
			return false
		}
	} else {
		if d.unstableID == record.EventID && now.Sub(d.unstableAt) <= tuiUnstableDedupeWindow {
			p.mu.Unlock()
			latch.mu.Unlock()
			return false
		}
	}
	// A Claude Stop observed after a vendor hook wait proves that wait has closed.
	blockedState, wasBlocked := p.tuiBlocked[sessionID]
	clearBlocked := carrierFor(vendor) == carrierClaudeTx && latch.epoch == token.epoch &&
		latch.claims[token] == tuiOutcomeBlocked && wasBlocked && blockedState.outcome == token &&
		blockedState.source == "vendor-hook" && record.Source == "vendor-hook" &&
		blockedState.atMs > 0 && record.ObservedAtMs > blockedState.atMs
	if clearBlocked {
		// The wait is over but the turn is not: this Stop still ends the turn that was waiting, so it
		// keeps that turn's generation. Without it the relay cannot match the completion to its turn.
		p.clearTUIBlockedLocked(sessionID, latch)
		latch.generation = token.generation
		token = tuiOutcomeToken{generation: token.generation, epoch: latch.epoch}
	}
	// Claude Code 的后台命令或子代理完成时，可能在没有新输入的情况下开启新一轮。
	// 那一轮的标识与上一轮相同，原先会被当成「同一轮的重复完成」丢掉——派发者就永远收不到它真正停下。
	// Claude Code 每轮只发一次 Stop；同一标识已完成后又来一条不同的 Stop，就是新的一轮：开新纪元照常上报。
	if carrierFor(vendor) == carrierClaudeTx && latch.epoch == token.epoch && latch.claims[token] == tuiOutcomeCompleted &&
		latch.lastCompleted != "" && latch.lastCompleted != record.EventID {
		latch.epoch++
		latch.generation = ""
		token = tuiOutcomeToken{epoch: latch.epoch}
	}
	d.pending[key] = struct{}{}
	latch.pinLocked(token)
	p.mu.Unlock()
	if clearBlocked {
		f, err := wire.NewFrame(wire.TypeSessionBlocked, wire.SessionBlocked{
			SessionID: sessionID, Blocked: false, Source: "turn-ended",
		})
		if err == nil {
			p.emit(f)
		}
		// Hold the latch through emission and projection so a newer wait can't be cleared by this Stop.
		if ps, ok := sess.(*ptySession); ok {
			ps.acceptConvSignal(vendor, false, "", "turn-ended", nil)
		}
	}
	latch.mu.Unlock()

	// 原生完成信号先登记去重，再经过短仲裁窗。窗口内/届时若进入等待用户态，blocked 胜出；
	// turn.done 不发，避免两种互斥 outcome 同时通知。窗口之后的最终复核、claim 与 outbox
	// append/fsync 都持有 latch；因此 blocked 只能明确排在 fsync 前或后，不能穿进中间。
	go func() {
		defer latch.unpin(token)
		wakeupTake := wakeupTakerFor(sess, vendor, record.PromptID) // 定时唤醒的记录跟着轮次走，任何出口都清掉
		defer wakeupTake()
		// Codex 返回账号无法使用模型时，以可查文案的结束码报告原因，
		// 并带出模型名与原生那一行（认不出的报错保持原样，仍走兜底文案）。
		applyModelUnavailableCode(&record)
		code := strings.TrimSpace(record.Code)
		if code == "" {
			code = "completed"
		}
		// 较旧的 claude / qoder Stop 钩子载荷不带摘要（codex 的完成事件、Claude Code 2.1.x 的 Stop 才有）。
		// 缺摘要时从 transcript 旁路读到的末条助手正文补上——否则 relay 收到的就是一条只会说
		// 「一轮已完成」的空洞通知，那种提醒没有意义（用户 2026-07-24 反馈，relay 侧已改为不发）。
		message := record.Message
		if strings.TrimSpace(message) == "" && code != "cancelled" { // 用户自己打断的一轮不补摘要，也就不提醒
			message = p.sessionLastAssistantText(sessionID)
		}
		generation, err := arbiter.captureNativeCompletion(runID, record.EventID, token.generation, record.StableID)
		if err != nil {
			if p.log != nil {
				p.log.Error("native turn generation failed", zap.Error(err))
			}
			p.finishTUICompletion(sessionID, record, false)
			return
		}
		kind := FactTurnSucceeded
		if code == "cancelled" {
			kind = FactTurnInterrupted
		}
		if record.ModelStop != nil || strings.HasPrefix(code, "agent_") {
			kind = FactTurnFailed
		}
		source := "vendor"
		if record.Source == programStatusSource {
			source = programStatusSource
		}
		candidate := Fact{SessionID: sessionID, RunID: runID, Generation: generation,
			Kind: kind, Source: source, Code: code, Text: message, At: time.UnixMilli(record.ObservedAtMs),
			Completion: &TurnCompletionFact{Background: record.Background, ModelStop: record.ModelStop, Model: record.Model, Detail: record.Detail}}
		if record.ObservedAtMs <= 0 {
			candidate.At = time.Time{}
		}

		timer := time.NewTimer(tuiOutcomeArbitrationWindow)
		defer timer.Stop()
		select {
		case <-p.ctx.Done():
			p.finishTUICompletion(sessionID, record, false)
			return
		case <-timer.C:
		}
		candidate.Completion.WakeupPending = wakeupTake() && kind == FactTurnSucceeded // 钩子早已到达；读不到就照旧按 idle 报
		for {
			latch.mu.Lock()
			p.mu.Lock()
			current := p.sessions[sessionID]
			currentMeta, currentOK := p.sessMeta[sessionID]
			blockedState, hasBlocked := p.tuiBlocked[sessionID]
			sameEpoch := latch.epoch == token.epoch
			blocked := hasBlocked && blockedState.outcome == token
			stale := current != sess || !currentOK || currentMeta.kind == wire.SessionKindShell ||
				wire.VendorOf(currentMeta.vendor) != vendor
			claim := latch.claims[token]
			p.mu.Unlock()

			if stale || claim == tuiOutcomeBlocked || claim == tuiOutcomeCompleted || blocked {
				if blocked && claim == tuiOutcomeUnclaimed {
					latch.claimLocked(token, tuiOutcomeBlocked)
				}
				latch.mu.Unlock()
				// A real blocked outcome or another native completion owns this
				// phase. Resolve the source record so it cannot wake up in a later epoch.
				arbiter.abandonPendingCompletion(candidate)
				p.finishTUICompletion(sessionID, record, true)
				return
			}
			// Claude 旧版无 Notification 时仍有屏尾菜单兜底。 The latch prevents input from
			// changing epoch between this probe and the claim.
			inputBlocked := false
			if aw, ok := current.(awaitInputProbe); sameEpoch && ok {
				inputBlocked = aw.awaitingInput()
				if ps, ok := current.(*ptySession); ok && carrierFor(vendor) == carrierCodexProto {
					// codex 的等待态只认协议的 activeFlags，不读屏。
					if cs := ps.codexProto.Load(); cs != nil {
						inputBlocked = cs.waiting()
					} else {
						inputBlocked = false
					}
				}
			}
			if inputBlocked {
				latch.claimLocked(token, tuiOutcomeBlocked)
				latch.mu.Unlock()
				arbiter.abandonPendingCompletion(candidate)
				p.finishTUICompletion(sessionID, record, true)
				return
			}

			latch.claimLocked(token, tuiOutcomeCompleted)
			if arbiter.observeOrCommitted(candidate, record.PromptID) {
				if sameEpoch {
					latch.lastCompleted = record.EventID
					latch.lastStopPrompt = ""
					if record.ModelStop != nil {
						latch.lastStopPrompt = record.PromptID
					}
				}
				if ps, ok := current.(*ptySession); sameEpoch && ok {
					ps.convSignal.Store(nil)
					ps.memberWorking.Store(false)
				}
				// emitTerminal returns true only after the reliable outbox append and fsync. Keep
				// the completed claim immutable before releasing latch, so a blocked observer that
				// was waiting on this exact critical section must stand down.
				latch.mu.Unlock()
				p.finishTUICompletion(sessionID, record, true)
				if ps, ok := current.(*ptySession); ok {
					p.dropEnterTurn(ps, generation)
					if sameEpoch {
						p.settlePendingInterjects(ps, false, "")
					}
				}
				if p.log != nil {
					p.log.Info("真 TUI turn 完成事件已归一化", zap.String("session", sessionID), zap.String("vendor", vendor))
				}
				return
			}

			// A failed append did not consume a SessionSeq or generation. Release the tentative
			// claim before backing off: a blocked signal/input can now win, or this callback can
			// reclaim and retry if the phase is still active.
			latch.releaseLocked(token, tuiOutcomeCompleted)
			latch.mu.Unlock()
			retry := time.NewTimer(200 * time.Millisecond)
			select {
			case <-p.ctx.Done():
				retry.Stop()
				p.finishTUICompletion(sessionID, record, false)
				return
			case <-retry.C:
			}
		}
	}()
	return true
}
