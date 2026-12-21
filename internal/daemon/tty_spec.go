package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// fileRefStyle 指定 AttachFile 如何将上传文件的绝对路径写入 PTY 输入行。
type fileRefStyle int

const (
	// fileRefBare 注入裸绝对路径 + 空格：claude / codex / opencode 的输入行都能直接识别文件路径
	// 并读取（M1 已实测 claude 裸路径注入 → Read 描述图成立）。注意 `@` 在多家 TUI 会触发**文件
	// 选择菜单**（交互式弹层），不能用于程序化注入，故默认裸路径。
	fileRefBare fileRefStyle = iota
	// fileRefAt 注入 "@"+绝对路径+空格：保留给「只认 @ 语法引用、裸路径不被识别」的 vendor。
	fileRefAt
)

// mcpInjectStyle 指定交互式 CLI 如何加载本地 MCP 服务。
// 三家 CLI 的 MCP 配置机制不同，差异**收敛进 ttySpec**（与中断键 / 文件引用同处），一处可改不散落。
type mcpInjectStyle int

const (
	// mcpInjectNone：该 vendor 无已核实的**临时/项目级**（不污染用户全局）MCP 注入契约 → 不注入
	// （诚实降级，红线 G1，不瞎编污染全局的路径）。copilot/qoder/trae/shell 落此。
	mcpInjectNone mcpInjectStyle = iota
	// mcpInjectClaudeConfigFile：Claude / CodeBuddy 用 `--mcp-config <临时文件>`
	// （含 {"mcpServers":{"kite":…}}）。
	// 临时文件、会话结束清理，**绝不写用户全局 ~/.claude.json**（真机 claude 2.1.x --help 核实）。
	// 不加 --strict-mcp-config：只**追加** kite server、保用户自有 MCP 配置照常可用。
	// 另用 --settings <内联 JSON> 放行服务的工具入口，见 mcpInjectArgs。
	mcpInjectClaudeConfigFile
	// mcpInjectCodexCLIOverride 用 -c mcp_servers.<name>.command=… 和
	// -c mcp_servers.<name>.args=[…] 注入服务，参数值按 TOML 解析。
	// codex mcp list 会列出注入项和已有服务。此方式不写 ~/.codex/config.toml。
	mcpInjectCodexCLIOverride
	// mcpInjectOpencodeEnvContent 用 OPENCODE_CONFIG_CONTENT 传入内联 JSON，
	// 其中 mcp 下的服务项包含 type=local、command 和 enabled。
	// 注入的服务与用户已有服务并存，单次调用的配置不写入磁盘。
	mcpInjectOpencodeEnvContent
	// mcpInjectJSONFlag passes a per-process JSON config by file path or inline.
	mcpInjectJSONFlag
	// A typed JSON array supplies stdio servers through a process-only setting.
	mcpInjectStdioListEnv
	mcpInjectPiExtension
)

type mcpJSONFlag struct {
	flag          string
	prefixArgs    []string
	filePrefix    string
	serverType    string
	listTools     bool
	inline        bool
	strict        bool
	envReferences bool
}

// shellInputStyle 是用户命令写进输入框的方式。
type shellInputStyle int

const (
	shellInputNone shellInputStyle = iota
	// shellInputPasteWhole：整段 `!命令` 与普通消息同一条写入路（括号粘贴，没开粘贴就逐字），输入框第一个字符是 ! 就自己
	// 切进命令模式，回车即运行。Claude Code 2.1.328 真机核实：整段粘贴与单键写 ! 再写命令都进命令模式；命令模式的输入框
	// 提示符是 ! 而不是 ❯，读回显时要认（tuiShellInputBox）。
	shellInputPasteWhole
)

type resumeKeyScan uint8

const (
	scanNone resumeKeyScan = iota
	scanCodexRollout
	scanOpenCode
	scanKimiState
)

// ttySpec 集中描述各交互式 CLI 在 PTY 中的行为差异。
//
// 转向后真 TUI 把 headless 三协议（claude stream-json / codex JSON-RPC / opencode HTTP+SSE）塌缩成
// 同一种 PTY 裸字节双工——三家共用 proc_pty.go 的 ptySession（输出泵 / 合批 / scrollback ring /
// resize / 生命周期全通用），vendor 差异只剩本结构这三项：
//   - baseArgs：裸启动固定前缀参数。三家裸跑即进交互 TUI（claude / codex / opencode 均无需子命令——
//     codex「no subcommand → forwarded to interactive CLI」、opencode「[project] → start tui [default]」），
//     故目前都空；保留扩展位（若某家后续需显式子命令）。拼在用户 ExtraArgs 之前。
//   - interruptBytes：Stop()「中断当前 turn、进程存活」写入 PTY 的控制字节。**TUI 原生 turn 中断 = Esc(0x1b)**，
//     非 Ctrl-C（各家自渲染「esc to interrupt」hint 为证）。Ctrl-C 语义按 vendor 不一（claude 单击中断/双击
//     退出；Codex 和 OpenCode 单次 Ctrl-C 就会退出会话，因此中断当前轮用
//     Esc、按 vendor 可配。
//   - interruptFlush：是否补发一次 Esc，让首个 Esc 离开输入缓冲。
//     **opencode 必须 true**：其 Go/Bubbletea TUI 把孤立的 ESC(0x1b) 字节挂起等后续字节判别是否 CSI 序列
//     （ESC-超时 ~50ms），单写一个 0x1b 永远不被当成「Esc 键」、turn 不中断；隔 >50ms 再写一个 Esc 会把前一个
//     冲成真实 Esc 键 → 中断生效、会话存活（实测 settle 增量 8KB→<300B、exited=false、可续）。**claude 必须 false**：
//     claude 双击 Esc = 进 rewind（回溯历史），多发会误触；其 TUI 单 Esc 即时中断（M3 已 effect 级实测）。
//     codex（Rust/ratatui）单 Esc 即时中断，false 即可。
//   - fileRef：AttachFile 注入上传文件路径的格式（见 fileRefStyle）。
type ttySpec struct {
	sandboxUserns bool
	askPanel      *askPanelForm
	panel         func([]byte) claudePanelResult
	switchSpec    *switchSpec

	hookInterject bool
	programStatus programStatusSpec

	// shellInput 是本 vendor 把用户命令（对话里的 `!命令`）写进输入框的方式；逐家真机核实后才登记，零值 = 不支持
	// （送达事务回 invalid_text，relay 已按 wire.ShellVendor 挡住，这是兜底）。新增一家只在这张表里加一项。
	shellInput shellInputStyle
	// remoteClipboard marks a TUI that needs the SSH compatibility signal to forward OSC52.
	remoteClipboard bool
	// eraseInputKeys 是「删掉输入框里这段文字」的按键（每字符一下）。当前三家都用退格；
	// 不同 CLI 的按键序列在此配置，供送达逻辑复用。
	eraseInputKeys []string
	// draftStashKey 是这一家「把输入框里的字原样收起来、之后能放回」的按键。逐家真机核实后才登记，
	// 核实记录写进该行 verified（capability "draft-stash"、level verifyReal），且只在有放回流程的承载
	// （carrierClaudeTx）上登记。零值 = 没核实：送达时输入框有字就等（waiting_draft），一个键都不按。
	draftStashKey  string
	baseArgs       []string
	baseArgsByOS   map[string][]string
	interruptBytes []byte
	interruptFlush bool
	fileRef        fileRefStyle

	// ── daemon 重启后的会话续接参数 ──
	//
	// dictatedIDArgs：首启时**主动指定原生 session id**的参数模板（占位 "{key}" 由 dictatedIDArgv 替换）。
	// 让 daemon 重启后能用同一 key resume。仅 claude 支持（`--session-id <uuid>`，须合法 UUID）；codex
	// （落盘文件名带 uuid、启动不可指定）/ opencode（自分配）留空——其 resumeKey 靠落盘后回扫获得。
	dictatedIDArgs []string
	// resumeArgs：重挂会话的参数模板（"{key}" 替换为 resumeKey）。
	//   - claude：["--resume","{key}"]（实测 TUI 不落盘、此路找不到会话，见 proc_resume.go 注；保留 plumbing）。
	//   - codex： ["resume","{key}"]（子命令；实测会话实时落盘、可重挂）。
	//   - opencode：["--session","{key}"]（实测落盘、可重挂）。
	// 空 = 该家无重挂能力（重起新会话、上下文不续，如实不冒充）。
	resumeArgs           []string
	resumeKeyScan        resumeKeyScan
	sessionArgsAfterBase bool

	// resumeRestoresContext 标记 daemon 能否在重启后恢复会话上下文。
	// Codex 实时落盘，支持用 codex resume <uuid> 恢复。
	// RestoreTUISessions 只自动重挂能够恢复上下文的 CLI，其他会话标为结束。
	// canResume 仅标记是否配置重挂参数，供主动恢复的路径使用。
	resumeRestoresContext bool
	opaqueBackground      bool
	nativeSelectionCopy   bool

	// menuDetect 只读取 ring 尾部的 PTY 字节，以识别 CLI 的结构化选项菜单。
	// 仅 claude-code 登记（菜单最规整）；codex/opencode/shell 留 nil → 无探测、回落 M1 虚拟键条。
	menuDetect menuDetectFn
	// menuDetectFull 比 menuDetect 多认提问面板里的自由输入 / Chat / 多选行：term.menu 帧与作答流程用它，
	// 留 nil 就用 menuDetect。
	menuDetectFull menuDetectFn

	// mcpInject 指定该 CLI 加载本地 Kite MCP 服务的方式。
	// 零值 mcpInjectNone = 不注入（该家无已核实的不污染全局的注入契约，诚实降级）。
	mcpInject            mcpInjectStyle
	mcpJSONFlag          mcpJSONFlag
	mcpEnvKey            string
	mcpFileFlag          string
	toolsReadyGate       bool // Only registered agents that require runtime evidence before dispatch.
	quietUsesVisibleText bool // Ignore cursor-only repaint frames when measuring activity.

	// mcpToolTimeoutEnv 和 mcpStartupTimeoutEnv 分别指定 MCP 工具调用和服务启动的超时变量名。
	// 两个变量都以毫秒为单位。
	//
	// 为什么必须注：领队的「等待收件箱」是一次长阻塞调用，客户端出厂默认的工具超时（claude 家默认远
	// 小于这个预算）会先一步判超时并放弃——用户看到的是领队莫名其妙自己重来一遍，daemon 与 relay 那边
	// 却还占着连接与等待器。把客户端超时抬到覆盖单次等待预算，双方对「多久算超时」才有同一个口径。
	//
	// 只登记官方文档载明的键；未核实的 vendor 留空（不瞎设环境变量）。
	mcpToolTimeoutEnv    []string
	mcpStartupTimeoutEnv []string

	// startupArgs 是本 vendor 起真 TUI 时**无条件**前置的全局启动参数（[F 批]）：与 mcpInject（仅 socket
	// 就绪时注）正交，用于跟具体会话无关的启动期姿态覆盖。当前仅 codex 用它抑制启动更新弹窗
	// （`-c check_for_update_on_startup=false`）——否则无人值守的 attended 委派会话可能被「有新版本」交互层
	// 卡住 / 吞掉初始 prompt（真机实测）。全局 `-c` 须置于任何原生子命令（如 codex resume）之前，故与 mcp
	// 注入参数一并前置。零值 = 无（claude/opencode/shell 不注）。
	startupArgs []string

	// Zero uses the terminal once the CLI is ready.
	initialPrompt initialPromptForm

	factoryPermissionChain []string
	reportChannelVerified  bool
	attachment             attachmentSpec
	modelForm              func(string) ttyLaunchInjection
	effortForm             func(string) ttyLaunchInjection
	login                  agentLoginSpec

	trustArgs         []string
	composerReady     composerReady
	joinsRunningTurn  bool
	hooks             tuiHookSpec
	outcomeShape      tuiOutcomeShape
	convSignalSources []string

	// Only the existing Claude trust behavior uses the user-wide state file.
	legacyWorkspaceTrust bool

	// promptEnterSettle 是正文写完到发出提交回车之间的停顿。
	// 它是启动参数不可用时的回退路（未核实的 vendor / 超长契约 / resume 后补发），也是网页端
	// 与 MCP 远程发消息的唯一路——那两条本来就没有「启动参数」可用。
	//
	// 为什么不能把正文和 \r 并进同一次 write：TUI 会按**字节到达节奏**判定「这是粘贴还是打字」。
	// 一大段正文紧跟一个 \r 落在同一个突发窗口内，\r 会被并进「粘贴」当**换行插入**、而不是提交
	// ——用户看到契约整段躺在输入框里、agent 一动不动（真机实见：codex 领队会话）。
	// 零值回落 defaultPromptEnterSettle；某家探测窗更长就在这张表里单独放大，改一处即可。
	promptEnterSettle time.Duration
	// Codex 单行也须明确粘贴，避免接收端积压后将紧邻回车当粘贴换行。
	// 仍服从会话当前 ?2004 状态；其它厂商保持原有单行字节。
	promptSingleLinePaste bool

	// permissionModes 是本 vendor「默认权限档」档→启动形态映射表（机器级「各 agent 默认权限档」设置）：
	// 用户在机器设置按 vendor 定制起会话默认权限档，daemon 起 TUI 时翻成该 vendor 的启动参数 / 注入环境
	// （档位串经 SessionStart.PermissionMode 到达，本表是 daemon 侧唯一权威映射）。各家权限类别不同、
	// 单独处理；无权限开关的 vendor 只登记 default/attended 空形态，不暴露自动档。
	permissionModes         map[string]permissionMode
	permissionArgsAfterBase bool
}

// permissionMode 是一个权限档位的启动形态：args 前置进 TUI argv（与 startupArgs 同位置，须在
// resume/--session 等子命令之前）；env 并入 mergeTUIInjectEnv 注入链（opencode 用
// OPENCODE_CONFIG_CONTENT 内联 JSON，与该 key 的既有 MCP/completion 注入深合并不互盖）。
// 两者皆空 = 原生默认——"default" 档显式注册成空形态，让 daemon 把它当已知档位（不 warn）。
type permissionMode struct {
	kind               string
	native             string
	limits             []string
	args               []string
	env                []string
	strictProjectTrust bool
	minVersion         string
	reach              permissionReach
}

// opencodePermissionAskJSON 是 opencode「全部询问」档的内联配置（无 CLI flag，只能
// OPENCODE_CONFIG_CONTENT 内联 JSON 注入；与 MCP/completion 的 OPENCODE_CONFIG_CONTENT 深合并）。
const opencodePermissionAskJSON = `{"permission":"ask"}`
const opencodePermissionAllowJSON = `{"permission":"allow"}`

// ── MCP 调用超时 ──
//
// mcpToolWaitBudget 是一次 MCP 工具调用可能合法阻塞的最长时间：领队「等待收件箱」的单次等待上限
// （relay 侧 actionInboxWaitMax = 10 分钟，工具调用还要叠上 relay 自己的响应余量）。客户端超时必须
// **大于**它，否则客户端先放弃、daemon 与 relay 继续空等——这正是「领队等着等着自己重来一遍」的根。
// mcpToolTimeoutSlack 给上行/下行传输与排队留余量。
const (
	mcpToolWaitBudget   = 10 * time.Minute
	mcpToolTimeoutSlack = time.Minute
	// mcpServerStartupTimeout 是客户端等待 kite MCP 桥启动的上限：桥是本机同一个二进制，
	// 冷启动很快，30 秒足够覆盖磁盘慢/杀软扫描，又不会在真起不来时让用户干等。
	mcpServerStartupTimeout = 30 * time.Second
)

// mcpToolTimeoutSeconds / mcpServerStartupTimeoutSeconds 是注入给客户端的秒值（codex 用秒）。
func mcpToolTimeoutSeconds() int { return int((mcpToolWaitBudget + mcpToolTimeoutSlack) / time.Second) }

func mcpServerStartupTimeoutSeconds() int { return int(mcpServerStartupTimeout / time.Second) }

// mcpTimeoutEnv 拼本 vendor 的超时环境变量（毫秒值）；该家没登记键就返回空（不注入）。
func (s ttySpec) mcpTimeoutEnv() []string {
	out := make([]string, 0, len(s.mcpToolTimeoutEnv)+len(s.mcpStartupTimeoutEnv))
	for _, key := range s.mcpToolTimeoutEnv {
		out = append(out, key+"="+strconv.Itoa(mcpToolTimeoutSeconds()*1000))
	}
	for _, key := range s.mcpStartupTimeoutEnv {
		out = append(out, key+"="+strconv.Itoa(mcpServerStartupTimeoutSeconds()*1000))
	}
	return out
}

// interruptFlushDelay 是 interruptFlush=true 时两次 Esc 写入之间的停顿——须 > Bubbletea 的 ESC 消歧
// 超时（约 50ms），因此取 80ms 留出余量。
const interruptFlushDelay = 80 * time.Millisecond

// 提交回车的停顿基线与 web/src/util/termDraft.ts 同步。
//   - default 80ms：够让 TUI 的输入去抖收敛、把随后的 \r 当独立提交键。
//   - codex 的消息不再敲进终端（走官方接口），不在这里登记。
const (
	defaultPromptEnterSettle = 80 * time.Millisecond
)

// enterSettle 取本 vendor 的提交回车停顿；零值回落基线（新 vendor 不必逐个登记）。
func (t ttySpec) enterSettle() time.Duration {
	if t.promptEnterSettle > 0 {
		return t.promptEnterSettle
	}
	return defaultPromptEnterSettle
}

// initialPromptArgMaxBytes 是「首条契约随 argv 送入」的长度上界，超界回落 PTY 注入路。
//
// Linux 的单参数硬上限是 128 KiB（MAX_ARG_STRLEN）。这里还要照顾：
//   - Windows CreateProcess 的命令行硬上限是 32767 **字符**，超了直接起不来；
//   - argv 会出现在本机进程列表里，契约越长越不该整段挂在那儿。
//
// 16 KiB 对真实契约有充足余量（当前领队契约约 1 KiB），换算成 UTF-8 中文也只到约 5.3K 字符，
// 离 Windows 上限还有一半空间。
const initialPromptArgMaxBytes = 16 * 1024

// initialPromptArgSeparator 在首条提示词之前结束选项解析。
//
// 首条提示词可能以连字符开头，例如 Markdown 列表。Claude Code 和 Codex
// 用 -- 将后续文本作为位置参数传给交互式 CLI，避免被解析成选项。
const initialPromptArgSeparator = "--"

// bareCommandWord 匹配「整条首句只是一个像子命令的英文词」。claude 在 `--` 之后仍会按第一个位置参数
// 分派子命令（`claude -- doctor` 实测跑的是 doctor），所以这类首句不能走 argv：`update` 会去升级 CLI、
// `mcp` 会进 MCP 管理。它们回落 PTY 注入路，原样作为一条消息送进去。子命令名都很短，超过 32 个字符
// 的单词不会撞上，照常走 argv。
var bareCommandWord = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)

type initialPromptTransport uint8

const (
	promptPTY initialPromptTransport = iota
	promptArgv
	promptFlag
)

type initialPromptForm struct {
	transport      initialPromptTransport
	separator      string
	flag           string
	standaloneOnly bool
}

func (t ttySpec) initialPromptArgv(text string, standalone bool) ([]string, bool) {
	if text == "" || len(text) > initialPromptArgMaxBytes || (t.initialPrompt.standaloneOnly && !standalone) {
		return nil, false
	}
	switch t.initialPrompt.transport {
	case promptArgv:
		if bareCommandWord.MatchString(strings.TrimSpace(text)) {
			return nil, false
		}
		if t.initialPrompt.separator != "" {
			return []string{t.initialPrompt.separator, text}, true
		}
		return []string{text}, true
	case promptFlag:
		return []string{t.initialPrompt.flag, text}, true
	case promptPTY:
		return nil, false
	default:
		return nil, false
	}
}

// 远端登录 shell 在 PTY 中运行，按 Ctrl-C 向前台进程发 SIGINT。
// 前台进程中断后，shell 回到提示符。
// PTY 也会透传在 shell 里启动的终端应用，例如 vim 或 top。
// PTY 裸字节双工对「里面跑什么」无感。无 flush（shell line discipline 直接把 0x03 转 SIGINT，
// 不像 Bubbletea 挂起 Esc）。fileRef 裸路径（shell 命令行直接吃绝对路径）。无 resume/dictateID
// （shell 无原生会话续接概念；daemon 重启即新 shell，不冒充续上历史）。
var shellTTYSpec = ttySpec{
	interruptBytes: []byte{0x03}, fileRef: fileRefBare,
	permissionModes: map[string]permissionMode{"default": {}},
}

// ttySpecFor 取某 vendor 的 ttySpec；未登记的 vendor 回落安全默认（Esc 中断 + 裸路径、无前缀参数）。
//
// 用 wire.VendorOf 归一化厂商别名后再查表，让保存为 claude 的旧记录
// 也能命中 claude-code 的规格并走同样的恢复判定。
func ttySpecFor(vendor string) ttySpec {
	if vendor == "shell" {
		return shellTTYSpec
	}
	if row, ok := rowFor(vendor); ok && row.carrierFor(agentFeatures{}) != carrierUnset {
		return row.tty
	}
	return defaultTTYSpec()
}

func defaultTTYSpec() ttySpec {
	return ttySpec{interruptBytes: []byte{0x1b}, fileRef: fileRefBare}
}

func (s ttySpec) launchBaseArgs() []string {
	if args, ok := s.baseArgsByOS[runtime.GOOS]; ok {
		return args
	}
	return s.baseArgs
}

// argv 拼真 TUI 裸启动的完整参数：固定前缀 baseArgs + 用户 ExtraArgs（拷贝，不改入参底层数组）。
func (s ttySpec) argv(extraArgs []string) []string {
	baseArgs := s.launchBaseArgs()
	out := make([]string, 0, len(baseArgs)+len(extraArgs))
	out = append(out, baseArgs...)
	out = append(out, extraArgs...)
	return out
}

// canDictateID 报告该 CLI 是否支持在初次启动时指定原生会话 ID。
func (s ttySpec) canDictateID() bool { return len(s.dictatedIDArgs) > 0 }

// dictatedIDArgv 拼「首启 + 指定原生 session id」的完整 argv：dictatedIDArgs（{key}→id）+ baseArgs + extraArgs。
// 仅 canDictateID 时有意义；否则等同 argv（不带 id 指定）。
func (s ttySpec) dictatedIDArgv(id string, extraArgs []string) []string {
	if !s.canDictateID() || id == "" {
		return s.argv(extraArgs)
	}
	return s.nativeSessionArgv(s.dictatedIDArgs, id, extraArgs)
}

// canResume 报告该 CLI 是否配置了重挂参数。
func (s ttySpec) canResume() bool { return len(s.resumeArgs) > 0 }

// resumeArgv 拼「重挂已有会话」的完整 argv：resumeArgs（{key}→resumeKey）+ baseArgs + extraArgs。
// 调用方须先确认 canResume() 且 key 非空（否则回落普通 argv 起新会话，上下文不续）。
func (s ttySpec) resumeArgv(key string, extraArgs []string) []string {
	if !s.canResume() || key == "" {
		return s.argv(extraArgs)
	}
	return s.nativeSessionArgv(s.resumeArgs, key, extraArgs)
}

func (s ttySpec) nativeSessionArgv(template []string, key string, extraArgs []string) []string {
	baseArgs := s.launchBaseArgs()
	sessionArgs := substKey(template, key)
	out := make([]string, 0, len(sessionArgs)+len(baseArgs)+len(extraArgs))
	if s.sessionArgsAfterBase {
		out = append(out, baseArgs...)
		out = append(out, sessionArgs...)
	} else {
		out = append(out, sessionArgs...)
		out = append(out, baseArgs...)
	}
	return append(out, extraArgs...)
}

// substKey 把模板里的 "{key}" 占位替换成 key（其余原样拷贝，不改入参底层数组）。
func substKey(tmpl []string, key string) []string {
	out := make([]string, len(tmpl))
	for i, a := range tmpl {
		if a == "{key}" {
			out[i] = key
		} else {
			out[i] = a
		}
	}
	return out
}

// permissionArgs 把机器级「各 agent 默认权限档」的档位串翻成该 vendor 起 TUI 的启动参数 /
// 注入环境（permissionModes 表查法，daemon 侧权威映射）。空档 = 未配置，按 "default" 档查
// （各 vendor 的 default 都是空形态=原生默认）。未知档位（该 vendor 无任何权限开关、表空）
// → ok=false，调用方必须拒绝；绝不能把解析/版本漂移静默折叠成另一权限姿态。
func (s ttySpec) permissionArgs(mode string) (args []string, env []string, ok bool) {
	if mode == "" {
		mode = "default"
	}
	m, ok := s.permissionModes[mode]
	if !ok {
		return nil, nil, false
	}
	return m.args, m.env, true
}

// mcpArgsResult 是一次 MCP 注入产出：拼进 TUI argv 的参数 + 追加进子进程环境的变量 + 需在会话结束
// 清理的临时文件路径（无则空）。
type mcpArgsResult struct {
	args        []string // 拼在 TUI argv 前的注入参数（--mcp-config <file> / -c mcp_servers.kite.*）
	env         []string // 追加进智能体进程环境的 KEY=VALUE（超时、opencode 内联配置；会话密钥由 spawnPTYSession 追加）
	cleanupPath string   // 会话结束须删的临时配置文件（Claude / CodeBuddy 有）
	cleanupDir  string   // Session-owned directory removed after the CLI exits.

}

type mcpServerCommand struct {
	name    string
	command string
	args    []string
	// env 只接受非机密桥代理与一次性会话身份密钥。spawnPTYSession 统一给智能体下发密钥：
	// Claude / CodeBuddy 子进程继承。
	// Codex 用 env_vars 按名继承；OpenCode 配置仅在进程环境。值绝不进 argv 或临时文件。
	// 其它凭据只通过 envVars 声明名字。
	env     map[string]string
	envVars []string
	// denyTools 写进同一个 --settings 的 permissions.deny（只对 Claude 的配置文件注入生效）。
	denyTools []string
}

// nativeTimerTools 是 Claude 自带的两个定时工具：开了托管观察与定时器的对话里关掉它们，等待都走云鸢。
var nativeTimerTools = []string{"ScheduleWakeup", "CronCreate"}

// Read-only tools are allowed individually by their canonical display names.
// Mutation and the generic call_tool entry always use the client's permission flow.
var autoAllowedToolNames = []string{
	"get_decision", "list_decisions", "list_member_events", "get_dispatch_policy",
	"list_releases", "get_release_gates", "get_release_status", "find_action",
	"get_action_resume_pack", "read_action_doc", "get_memory_overview", "search_memory",
	"list_machines", "check_workspace", "lookup_workspace", "list_workspaces", "check_host", "get_skill",
}

var kiteAutoAllowedTools = func() []string {
	out := make([]string, 0, len(autoAllowedToolNames))
	for _, name := range autoAllowedToolNames {
		out = append(out, sessiontools.DisplayName(name))
	}
	return append(out, "mcp__lumenlan__search_tools", "mcp__lumenlan__load_tools", "mcp__lumenlan__get_skill")
}()

// ttyJoinsRunningTurn 报告向忙碌的 TUI 提交消息时能否并入当前轮。
//
// Claude Code 接收输入后由 CLI 自己加入当前轮。
// Codex 不在这里：它的插话走官方接口（turn/steer），见 codex_proto_deliver.go。
// OpenCode 2.x：忙时回车默认是 steer，进它自己的收件箱、在下一个步骤边界收下，不打断当前一轮
// （OpenCode 2.2.6 在 Windows ConPTY 上以 session.inbox.enqueued 的 delivery=steer 回执确认）。
// 新增一家就在能力登记里补上实测记录。界面按钮按 daemon 上报的 sendNowMode 渲染。
func ttyJoinsRunningTurn(vendor string) bool {
	return ttySpecFor(vendor).joinsRunningTurn
}

// mcpInjectServers is the shared zero-global-write injection primitive used by the Kite MCP
// bridge and by every connected-app bridge. Credentials are never embedded here; a bridge reads
// its allowlisted token from the child process environment.
func (s ttySpec) mcpInjectServers(servers []mcpServerCommand) (mcpArgsResult, error) {
	if len(servers) == 0 {
		return mcpArgsResult{}, nil
	}
	for _, server := range servers {
		if !validMCPServerName(server.name) || server.command == "" || strings.ContainsRune(server.command, '\x00') {
			return mcpArgsResult{}, fmt.Errorf("invalid MCP server command")
		}
		for _, arg := range server.args {
			if strings.ContainsRune(arg, '\x00') {
				return mcpArgsResult{}, fmt.Errorf("invalid MCP server argument")
			}
		}
		for key, value := range server.env {
			if (key != daemonext.MCPBridgeProxyEnv && key != mcpSessionKeyEnv && key != daemonEditionEnv) || value == "" || strings.ContainsRune(value, '\x00') {
				return mcpArgsResult{}, fmt.Errorf("invalid MCP server environment")
			}
		}
		for _, key := range server.envVars {
			// 唯一合法的继承环境：生态互联连接自声明的凭据键
			// （已过 daemonext.ValidAppMCPTokenEnv 的形状 + 保留名双重校验，见 app_mcp.go）。
			if !daemonext.ValidAppMCPTokenEnv(key) {
				return mcpArgsResult{}, fmt.Errorf("invalid MCP server inherited environment")
			}
		}
	}
	injectEnv := s.mcpTimeoutEnv()
	switch s.mcpInject {
	case mcpInjectClaudeConfigFile, mcpInjectJSONFlag:
		// 写临时 --mcp-config 文件；只含命令/参数，不含凭据。
		// 落 os.CreateTemp（系统临时目录、0600、**不在 workspace / 不写用户全局**）；会话结束由调用方删。
		mcpServers := make(map[string]any, len(servers))
		allowedTools := make([]string, 0, len(servers))
		var deniedTools []string
		for _, server := range servers {
			entry := map[string]any{"command": server.command, "args": server.args}
			if s.mcpJSONFlag.serverType != "" {
				entry["type"] = s.mcpJSONFlag.serverType
			}
			if s.mcpJSONFlag.listTools {
				entry["tools"] = []string{"*"}
			}
			env := map[string]string{}
			for _, key := range []string{daemonEditionEnv, daemonext.MCPBridgeProxyEnv} {
				if value, ok := server.env[key]; ok && !s.mcpJSONFlag.inline {
					env[key] = value
				}
			}
			if s.mcpJSONFlag.envReferences && server.env[mcpSessionKeyEnv] != "" {
				env[mcpSessionKeyEnv] = "${" + mcpSessionKeyEnv + "}"
			}
			if len(env) > 0 {
				entry["env"] = env
			}
			mcpServers[server.name] = entry
			if server.name == mcpServerName && s.mcpInject == mcpInjectClaudeConfigFile {
				allowedTools = append(allowedTools, kiteAutoAllowedTools...)
				deniedTools = append(deniedTools, server.denyTools...)
			}
		}
		cfg := map[string]any{"mcpServers": mcpServers}
		if s.mcpJSONFlag.inline {
			cfg = mcpServers
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			return mcpArgsResult{}, err
		}
		if s.mcpJSONFlag.inline {
			return mcpArgsResult{args: []string{s.mcpJSONFlag.flag, string(data)}, env: injectEnv}, nil
		}
		f, err := os.CreateTemp("", "kite-mcp-*.json")
		if err != nil {
			return mcpArgsResult{}, err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return mcpArgsResult{}, err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(f.Name())
			return mcpArgsResult{}, err
		}
		args := []string{"--mcp-config", f.Name()}
		if s.mcpInject == mcpInjectJSONFlag {
			args = append(append([]string{}, s.mcpJSONFlag.prefixArgs...), s.mcpJSONFlag.flag, s.mcpJSONFlag.filePrefix+f.Name())
			if s.mcpJSONFlag.strict {
				args = append(args, "--strict-mcp-config")
			}
		}
		if len(allowedTools) > 0 {
			permissions := map[string]any{"allow": allowedTools}
			if len(deniedTools) > 0 {
				permissions["deny"] = deniedTools
			}
			settings, marshalErr := json.Marshal(map[string]any{"permissions": permissions})
			if marshalErr != nil {
				_ = os.Remove(f.Name())
				return mcpArgsResult{}, marshalErr
			}
			args = append(args, "--settings", string(settings))
		}
		return mcpArgsResult{args: args, env: injectEnv, cleanupPath: f.Name()}, nil
	case mcpInjectCodexCLIOverride:
		// 值按 TOML 解析。必须用 TOML literal string（单引号）：Windows npm shim 经 cmd.exe /c 启动，
		// 旧版 cmdQuote 会剥掉参数里的裸双引号，JSON/TOML basic string 因而从数组退化成一个 string；现在引号能原样过 cmd（见 win_cmdline.go），
		// 仍用 literal string 是因为它还会原样保留 Windows 反斜杠、少一层转义。零文件落盘、不写全局。
		args := make([]string, 0, len(servers)*4)
		for _, server := range servers {
			cmdVal, err := tomlLiteralString(server.command)
			if err != nil {
				return mcpArgsResult{}, err
			}
			argsVal, err := tomlLiteralArray(server.args)
			if err != nil {
				return mcpArgsResult{}, err
			}
			prefix := "mcp_servers." + server.name
			args = append(args, "-c", prefix+".command="+cmdVal, "-c", prefix+".args="+argsVal)
			// 启动 / 工具超时**无条件**注入（官方 config 键）。此前 startup_timeout_sec 只在该 server
			// 声明了继承环境时才注，等于绝大多数会话（含 kite 自己这一条）从来没拿到过超时配置：
			// codex 出厂的工具超时远小于领队单次等待预算，领队一等就被客户端判超时。
			args = append(args,
				"-c", prefix+".startup_timeout_sec="+strconv.Itoa(mcpServerStartupTimeoutSeconds()),
				"-c", prefix+".tool_timeout_sec="+strconv.Itoa(mcpToolTimeoutSeconds()),
			)
			var env []string
			for _, key := range []string{daemonEditionEnv, daemonext.MCPBridgeProxyEnv} {
				if value, ok := server.env[key]; ok {
					quoted, err := tomlLiteralString(value)
					if err != nil {
						return mcpArgsResult{}, err
					}
					env = append(env, key+"="+quoted)
				}
			}
			if len(env) > 0 {
				args = append(args, "-c", prefix+".env={"+strings.Join(env, ",")+"}")
			}
			// codex 的会话密钥不能写进 `-c …env={…}`（那会进 argv、被 ps 看到），改成按名继承：
			// 值在智能体进程环境里（spawnPTYSession 注入），这里只声明变量名。
			envVars := server.envVars
			if _, ok := server.env[mcpSessionKeyEnv]; ok {
				envVars = append(append([]string{}, envVars...), mcpSessionKeyEnv)
			}
			if len(envVars) > 0 {
				envVarsVal, envErr := tomlLiteralArray(envVars)
				if envErr != nil {
					return mcpArgsResult{}, envErr
				}
				args = append(args, "-c", prefix+".env_vars="+envVarsVal)
			}
		}
		return mcpArgsResult{args: args, env: injectEnv}, nil
	case mcpInjectOpencodeEnvContent:
		// OpenCode 通过 OPENCODE_CONFIG_CONTENT 加载单次调用的 MCP 配置。
		// 服务类型是 local，command 由 daemonBin 和桥接参数组成。
		mcpServers := make(map[string]any, len(servers))
		for _, server := range servers {
			cmd := append([]string{server.command}, server.args...)
			entry := map[string]any{"type": "local", "command": cmd, "enabled": true}
			if len(server.env) > 0 {
				entry["environment"] = server.env
			}
			mcpServers[server.name] = entry
		}
		cfg := map[string]any{"mcp": mcpServers}
		data, err := json.Marshal(cfg)
		if err != nil {
			return mcpArgsResult{}, err
		}
		return mcpArgsResult{env: append([]string{s.mcpEnvKey + "=" + string(data)}, injectEnv...)}, nil
	case mcpInjectStdioListEnv:
		entries := make([]map[string]any, 0, len(servers))
		for _, server := range servers {
			entry := map[string]any{
				"name": server.name, "transport": "stdio", "command": server.command,
				"args": append([]string{}, server.args...),
			}
			if len(server.env) > 0 {
				entry["env"] = server.env
			}
			entries = append(entries, entry)
		}
		data, err := json.Marshal(entries)
		if err != nil {
			return mcpArgsResult{}, err
		}
		return mcpArgsResult{env: append([]string{s.mcpEnvKey + "=" + string(data)}, injectEnv...)}, nil
	case mcpInjectPiExtension:
		return writePiMCPExtension(s.mcpFileFlag, servers)
	case mcpInjectNone:
		return mcpArgsResult{}, nil
	default:
		return mcpArgsResult{}, nil
	}
}

func validMCPServerName(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// tomlLiteralString 生成不含双引号的 TOML literal string，确保 Windows cmd.exe 分层后仍原样到达 Codex。
// 普通单引号路径走单行 literal；含一个/两个连续单引号时用 multiline literal。控制换行与三连单引号
// 无法在此命令行形态下无歧义表达，诚实拒绝注入（Codex 本体仍可启动，只缺 Kite MCP）。
func tomlLiteralString(value string) (string, error) {
	if strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("TOML literal string contains newline")
	}
	if !strings.Contains(value, "'") {
		return "'" + value + "'", nil
	}
	if strings.Contains(value, "'''") {
		return "", fmt.Errorf("TOML literal string contains triple apostrophe")
	}
	return "'''" + value + "'''", nil
}

func tomlLiteralArray(values []string) (string, error) {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		q, err := tomlLiteralString(value)
		if err != nil {
			return "", err
		}
		quoted = append(quoted, q)
	}
	return "[" + strings.Join(quoted, ",") + "]", nil
}

// interrupt 返回 Stop() 写入 PTY 的中断字节序列；未配置回落 Esc（防漏配把会话写死/误杀）。
func (s ttySpec) interrupt() []byte {
	if len(s.interruptBytes) == 0 {
		return []byte{0x1b}
	}
	return s.interruptBytes
}

// formatFileRef 把上传文件绝对路径格式化为注入 PTY 输入行的字符串（末尾留空格、**不回车**——
// 用户可补充说明后自行回车，与本地敲 TUI 同一交互）。
func (s ttySpec) formatFileRef(path string) string {
	if s.fileRef == fileRefAt {
		return "@" + path + " "
	}
	return path + " "
}

type askPanelForm struct {
	parse          func(string) (askPanel, bool)
	gone           func(string) bool
	previewNotFree bool
	singleQuestion bool
	proofFromDrive bool
	scrollback     bool
	fallback       askFallback
}
