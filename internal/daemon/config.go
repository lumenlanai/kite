package daemon

import (
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/lib/configenv"
	"github.com/lumenlanai/kite/wire"
)

// AgentSpec 是某 vendor 的可执行 + 附加参数。
// Bin 走 PATH 查找（Windows 经 agentExecCmd 的 .cmd/LookPath 兜底）；ExtraArgs 是该家
// 协议的可选附加参数，拼在 adapter 各自的固定参数模板之后。运行时注入、**禁硬编码**（[D7]）。
type AgentSpec struct {
	Bin       string
	ExtraArgs []string
}

type Config struct {
	MCPEgress        bool
	ContainerPurpose string
	ContainerChannel string
	ContainerID      string
	ContainerMode    bool
	RelayURL         string // relay 的 WSS 接入地址，例如 wss://kite.example.com/v1/daemon/connect。
	Token            string // per-machine 接入 token（keyring 优先、env 兜底；空=走设备授权自取）
	MachineID        string // 本机标识
	Hostname         string // 主机名（默认取 os.Hostname）
	// Fingerprint 本机稳定指纹（stableMachineFingerprint）：relay 据 hash(owner+指纹)
	// 派生同机恒等 machine_id。空=env 未显式给，ensureCredentials 会在 enroll 前现算填充。
	Fingerprint string
	Agents      []string // 可选本机允许集：入册时 relay 侧 A 的初始种子 + 可选起会话硬闸；空(默认)=不限。不再收窄探测口径（探测恒 S 全集）
	Workspace   string   // 默认工作区
	// WorktreeRoot is the additional local root for archive uploads.
	WorktreeRoot string
	// PermissionModeAgents is the per-vendor rollback switch for enhanced permission mappings.
	// LoadConfig always marks it configured; direct zero-value test configs preserve legacy allow-all.
	PermissionModeAgents           []string
	PermissionModeAgentsConfigured bool

	// LegacyAgentsMigrated —— 本次启动把 conf 文件里旧 install 脚本写死的
	// KITE_DAEMON_AGENTS 历史默认种子（claude / claude,codex,opencode）识别为遗留物并迁移：
	// 文件该行改写为空值 + 永久标记注释；改写失败则本次运行内存忽略（Agents 置空、不加硬闸）。
	// LoadConfig 时 logger 尚未建，main 据此字段在拿到 logger 后如实记日志。
	LegacyAgentsMigrated bool
	// LegacyAgentsRewriteErr —— 迁移改写 conf 失败原因（空=改写成功或无迁移）。失败不致命：
	// 本次运行已内存忽略遗留值，下次启动重试改写。
	LegacyAgentsRewriteErr string

	// AgentBins 是 vendor（规范厂商串，wire.VendorOf）→ AgentSpec 的多 bin 配置
	// （单一 ClaudeBin → map）。各 vendor 默认裸名（claude/codex/opencode），
	// 经 KITE_DAEMON_<VENDOR>_BIN / _ARGS 覆盖。
	AgentBins map[string]AgentSpec

	// ClaudeBin 保留向后兼容（KITE_DAEMON_CLAUDE_BIN）；已并入 AgentBins["claude-code"].Bin，
	// 旧调用点 / 测试仍可读此字段。
	ClaudeBin string // claude 可执行路径（默认 "claude"，PATH 查找）
	Model     string // 可选：指定模型
	// Effort —— 可选默认 reasoning effort 档（low/medium/high/xhigh/max）。
	// 会话未指定 effort 时回落此值；空=不带 `--effort` flag（claude 用其内置默认）。
	Effort string

	// TUIMode retains the legacy environment value for a startup warning.
	// Interactive sessions always use PTY; DeepSeek has an explicit ACP route.
	TUIMode string

	// TUIResume —— 是否在 daemon 重启后凭本地持久化**自动重挂运行中**的 TUI 会话。
	// **默认 on（[修 #13]）**：daemon 重启后重挂**上次真在跑的**会话并重发 session.started，配合 relay 的
	// 「挂起·可重连」中间态把离线会话从 suspended 拉回 running——这是「离线后会话不再误显已结束、能上线
	// 重连」的关键一环。这里只恢复用户自己起过的会话，不会在上线时自动新建会话；旧 AUTOSTART 配置已退役。
	// 各 vendor 续接实况如实不冒充（红线 G1）：codex/opencode 走真原生 resume 续上下文；claude TUI 不在 kill 时
	// 落盘、`--resume` 找不到会话 → 起空白新 TUI、**上下文不续**（保会话槽活、终端可继续用，web 据 vendor=claude
	// 显「历史可能未续接」诚实提示）。
	TUIResume bool

	// BuildCacheDir is a dedicated persistent cache root opened to Codex with --add-dir. The
	// workspace-write sandbox keeps HOME caches read-only; without this narrow root, coding tasks
	// commonly retry Go/pnpm builds under /tmp, which may be memory-backed tmpfs. HOME remains
	// untouched so subscription credentials and user configuration keep their native locations.
	BuildCacheDir           string
	BuildCacheMaxBytes      int64
	BuildCacheMaxAge        time.Duration
	BuildCacheCheckInterval time.Duration

	// AllowShell —— 本机是否开放「远端原生 shell 终端」能力。
	//
	// shell = 该机 daemon 运行用户的任意 RCE，比 agent 更危险（agent 至少受其自身审批约束，raw shell
	// 无任何约束）。故**默认 off**：未显式 KITE_DAEMON_ALLOW_SHELL=1/true 的机器，收到 kind=shell 的
	// session.start 一律**拒起 + emit session.error**「该机未开放 shell 终端」（红线 G1 诚实拒绝、绝不静默
	// 起一个无声的 RCE 通道）。机器 owner 在该机配置里显式开启，才把这台机交给能登录 web 的人。
	//
	// 注意分层：本字段是「这台机愿不愿意开 shell」（daemon 侧物理闸）；relay 侧另有 owner-only + scope
	// 另有用户授权、范围与审计约束。两个条件都要满足。本机开关由 KITE_DAEMON_ALLOW_SHELL 注入。
	AllowShell bool

	// TermBinary —— 本机 PTY 字节是否走二进制子流。
	//
	// 默认 **on**（去 base64 ~33% 膨胀 + JSON 信封、省带宽与编解码 CPU）：daemon 在 hello.Caps 声明 term.binary，
	// PTY 输出/输入走 websocket.BinaryMessage 紧凑帧、绕 4MB 单帧顶撞。relay 据两端协商择路、任一端不支持自动回落
	// base64——旧 daemon 不声明 cap、或显式 KITE_DAEMON_TERM_BINARY=0/false 关闭时，PTY 走 base64 over JSON
	// term.output（既有安全回退路、零回归）。经 KITE_DAEMON_TERM_BINARY 注入。
	TermBinary bool

	// WSCompression —— daemon↔relay 长连是否协商 permessage-deflate 写压缩。**默认 on**：
	// 压 daemon→relay 上行终端镜像（省 relay 入向 + 本机上行带宽）。协商成才生效（relay 侧同开），中间盒不
	// 支持则回落不压（无破坏）。经 KITE_DAEMON_WS_COMPRESSION 注入、逃生口可关。
	WSCompression bool

	// Archive —— 会话结束后是否捕获 claude 原生 jsonl transcript 上行归档。
	//
	// 默认开启。归档使用户和已连接的文档应用可以回看该设备上的会话。
	// 开时会话 done/kill → 定位 ~/.claude/projects/<encode(cwd)>/<钉死的 session-id>.jsonl → **本机脱敏**
	// （密钥/token/密码）→ 体积闸 + gzip → 经出站 HTTPS 上行 relay（relay 二次脱敏校验 + 落 OSS）。
	// 隐私靠脱敏 + 本开关 + 账号侧删除权三层兜底（非默认关 opt-in）。显式 KITE_DAEMON_ARCHIVE=0
	// 为 0 时停止读取和上传 transcript。Claude 与 Codex 的归档
	// 走原生 transcript 文件（jsonl / rollout），opencode/qoder/copilot/trae 走 emu 明文 termstream 兜底；
	// shell 会话不归档。经 KITE_DAEMON_ARCHIVE 注入。
	Archive bool

	// MenuDetect —— 是否开启真 TUI 选项菜单 / Codex 待答问题旁路探测（daemon→web term.menu chips）。
	//
	// 默认 **on**（用户决定全量打开；此前灰度默认关）：探测器读屏幕模型快照尾、识别 vendor 官方
	// 结构化菜单 → 上报 term.menu，web 渲大号 chips、MCP 列表带 waiting.menu。识别不出一律不报、回落
	// 虚拟键条 / 按键应答（红线 G1 诚实降级）。可滚动菜单只认得出屏上可见的那一窗。KITE_DAEMON_MENU_DETECT=0
	// 可关。当前 Claude/Kimi 有探测器（ttySpec.menuDetect），其余 vendor 即便开着也回落键条。
	MenuDetect bool

	// MCPInject —— 起真 TUI 时是否注入 kite MCP server（三工具跨机委派）。
	//
	// 默认 **on**：daemon 起本机 MCP unix socket（零入站口、仅本用户 0600），并在起 agent 真 TUI 时按 vendor
	// 注入**临时/项目级** MCP 配置指向 `kite-daemon mcp-stdio` 桥——绝不写用户全局配置（~/.claude.json 等）、
	// 绝不注入 key、绝不覆盖 HOME（订阅计费红线）。让本机 agent 拥有 list_machines / run_remote_shell /
	// run_remote_agent 三工具触发跨机委派。KITE_DAEMON_MCP_INJECT=0/false 显式关（不起 socket、不注入）。
	MCPInject bool

	// BlockedProbe —— 会话阻塞信号周期探测。
	//
	// 默认 **on**：周期（10s）对 Claude 会话扫屏尾菜单（awaitingInput 活性）+ transcript 尾未配对
	// tool_use（语义），翻转时上行 session.blocked 点亮「等待中」灯。区别于 MenuDetect（emit term.menu
	// chips 到 web，默认 off）——本探测只上报布尔阻塞态 + 工具名，不下发菜单内容。仅 claude 生效
	// （Kimi 由会话 outcome watcher 实时扫官方菜单；其余无信号时诚实不报）。KITE_DAEMON_BLOCKED_PROBE=0
	// 显式关闭此 Claude 周期兜底（生产逃生口）。
	BlockedProbe bool

	// ── 生态设备授权：首启无 token 时凭 account 身份入册换 per-machine token ──
	enrollment daemonext.AccountEnrollmentConfig

	// 重连采用带抖动的指数退避。
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	Heartbeat    time.Duration

	// ShutdownMode：daemon 退出 / 断连时如何处置本机会话子进程。
	//   "kill"（默认）   —— CloseAll 杀光本机 agent 子进程（旧行为）。
	//   "graceful"      —— 只 interrupt 当前 turn 保活、不杀进程，重连凭持久化 sessionId 续接
	//                      （真机待核验 interrupt 保活语义）。
	ShutdownMode string

	// ── 自更新升级避让 / 防饿死──────────────────────────
	//
	// 背景：自更新替换二进制后 os.Exit 重启会孤儿化正在运行的会话（PTY 子进程 reparent 到 init/systemd）。
	// 设计 B（增量 1）已用同步强制清理闭合孤儿窗口；本组开关落地设计 A（有活跃会话则避让升级、空闲才落地，
	// 整体消除「升级撞正在干活的会话」这一最常见形态）+ 设计 C（防饿死：时间 cap + 逃生口）。

	// UpgradeDeferWhileActive —— 有活跃会话时避让升级。默认 **true**。
	// 置 false 立即回到今天的行为（拿到帧即升、不避让）——紧急回滚开关。
	UpgradeDeferWhileActive bool

	// UpgradeIdleGrace —— 判「空闲」的字节静默窗口。默认 **10m**：
	// 会话 term.output/input 触点超此时长无字节流动即视作空闲可升级（await-input 态 / shell 会话另有显式
	// 判忙覆盖，不靠此窗口）。普通静默思考超 10m 视作空闲可接受（决策 #1）。
	UpgradeIdleGrace time.Duration

	// UpgradeDeferPoll —— 避让期重试轮询间隔。默认 **5m**：避让在途时定时复检
	// 「是否已空闲 → 落地升级」。relay 通常只在(重)连时下发升级，不轮询——故 daemon 侧须自己定时重试，否则
	// 稳定长连的忙机永远等不到下一次下发。
	UpgradeDeferPoll time.Duration

	// UpgradeMaxDefer —— 避让上限（starvation cap）。默认 **24h**：
	// 首次避让起累计超此时长仍未空闲 → 逃生口强制落地（先 UpgradeGrace 预告 + 诚实 flush 终态 done，再同步
	// 强制清理）。持久化到 selfupdate defer-marker，daemon/systemd 重启后 re-arm、计时延续（否则永不触发）。
	UpgradeMaxDefer time.Duration

	// UpgradeGrace —— cap 逃生前的预告宽限。默认 **30m**：
	// 距 cap 剩 UpgradeGrace 时进入「宽限窗」→ emit upgrade-imminent 机器级横幅（只读预告非否决权），
	// 用户可主动提前结束会话让升级落地；到 cap 即强制。claude 不可 resume，预告不得承诺「稍后恢复」。
	UpgradeGrace time.Duration

	// UpgradeForcedGrace —— 强制路径（用户 Force 按钮 / MaxDeferSeconds=0 安全版）的短宽限（[决策 #4]）。
	// 默认 **60s**：无长时避让预告的强制落地也给一段短暂预告窗（emit upgrade-forced，用户尽快保存），
	// 而非瞬时强杀。cap 耗尽路径已有 30m 预告，此宽限主要护「立即升级 / 安全强制」两条无长预告的路。
	UpgradeForcedGrace time.Duration

	// ReleaseEntries —— 本机登记的发布脚本入口（入口名 → 绝对路径，牵线 D2）。relay 下发 job.start 时只能按
	// 名字选，路径永远取自这里；空 = 本机不是发布机，不声明 release-job 能力。经 KITE_DAEMON_RELEASE_ENTRIES
	// 注入，格式是以逗号分隔的入口名与绝对路径对。
	ReleaseEntries map[string]string
	// ReleaseCheckoutRoot —— 专用发布 checkout 的根目录：登记入口必须位于其内（不得指向开发 checkout）。
	// KITE_DAEMON_RELEASE_CHECKOUT_ROOT 注入，缺省 <主目录>/release。
	ReleaseCheckoutRoot string
	// ReleaseIgnoredAllow —— 发布 checkout 里允许存在的被忽略路径白名单（相对路径，如 node_modules）。
	// 发布前的「工作树干净」检查连被忽略的文件也算，只有这里写明的路径可豁免；仓内 .gitignore / info/exclude 不起作用。
	// KITE_DAEMON_RELEASE_IGNORED_ALLOW 注入，缺省为空。
	ReleaseIgnoredAllow []string
	// ReleaseJobsDir —— 发布任务目录根（stdout / 事件 / 退出码）。空 = 取 conf 目录下的 release-jobs。
	ReleaseJobsDir string
	// ReleaseJobEnv —— 额外透传给发布单元的环境变量名（在内置白名单之外），KITE_DAEMON_RELEASE_ENV 注入。
	ReleaseJobEnv []string
}

// GracefulShutdown 报告退出 / 断连时是否走优雅停（不杀本机 agent 子进程）。
func (c *Config) GracefulShutdown() bool {
	return strings.EqualFold(strings.TrimSpace(c.ShutdownMode), "graceful")
}

// warnLegacyTUIMode runs once at daemon startup, never per session.
func (c *Config) warnLegacyTUIMode(log *zap.Logger) {
	switch strings.ToLower(strings.TrimSpace(c.TUIMode)) {
	case "", "on", "all", "1", "true":
		return
	}
	log.Warn("KITE_DAEMON_TUI_MODE 已失效，交互会话使用 PTY", zap.String("value", c.TUIMode))
}

// AgentSpecFor 取某 vendor 的 AgentSpec。
// 未配置（AgentBins nil 或缺该 vendor）时回落裸 vendor 名作 Bin（PATH 查找），不返回空。
func (c *Config) AgentSpecFor(vendor string) AgentSpec {
	if spec, ok := c.AgentBins[vendor]; ok {
		spec.Bin = preferredRunnableAgentBin(vendor, spec.Bin)
		return spec
	}
	// 兜底：claude-code 用向后兼容字段 ClaudeBin，其余用裸 vendor 名。
	if row, ok := agentRows[vendor]; ok && row.carrier == carrierClaudeTx && c.ClaudeBin != "" {
		return AgentSpec{Bin: preferredRunnableAgentBin(vendor, c.ClaudeBin)}
	}
	if row, ok := rowFor(vendor); ok && row.acp != nil && row.acp.startManaged == nil {
		if spec, known := wire.VendorSpecByName(vendor); known && len(spec.Bins) > 0 {
			return AgentSpec{Bin: preferredRunnableAgentBin(vendor, spec.Bins[0])}
		}
	}
	return AgentSpec{Bin: preferredRunnableAgentBin(vendor, vendor)}
}

// AgentAllowedLocally 报告本机起会话硬闸是否放行该 vendor（defense-in-depth）：
//   - cfg.Agents 空（默认）→ 不加闸，恒放行（真正的授权门在 relay 侧 scope A）。
//   - cfg.Agents 非空（高安部署显式 KITE_DAEMON_AGENTS）→ 仅列表内 vendor 放行，按归一化厂商串比对。
//
// 探测（I）不受此影响——探测恒为 S 全集，此闸只挡「起会话」，与「探到什么」正交。
func (c *Config) AgentAllowedLocally(vendor string) bool {
	if len(c.Agents) == 0 {
		return true
	}
	want := wire.VendorOf(vendor)
	for _, a := range c.Agents {
		if wire.VendorOf(a) == want {
			return true
		}
	}
	return false
}

func (c *Config) PermissionModeEnabled(vendor string) bool {
	if c == nil || !c.PermissionModeAgentsConfigured {
		return true
	}
	vendor = wire.VendorOf(vendor)
	for _, allowed := range c.PermissionModeAgents {
		if wire.VendorOf(allowed) == vendor {
			return true
		}
	}
	return false
}

// LoadConfig 从环境变量构建并校验 daemon 配置。
//
// token 不再强制必填：keyring 优先、env 兜底——设备授权可在首启时自取。
// 仅 RelayURL 仍必填（无 relay 地址无从接入）。MachineID 可空（入册时 relay 分配 / keyring 留存）。
func LoadConfig() (*Config, error) { return loadConfig(true) }

func loadConfig(includeToken bool) (*Config, error) {
	// 配置文件 env 注入：优先显式 KITE_DAEMON_CONF_FILE（systemd / launchd 传），未设则回落
	// install 脚本固定写入的默认路径（见 defaultConfFile）。有了默认发现，登录自启（HKCU Run /
	// 计划任务）才能跑**裸 exe**、不必在自启命令行里塞 conf 路径（也免了 cmd /c 包裹的黑窗闪烁）。
	confPath := os.Getenv("KITE_DAEMON_CONF_FILE")
	if confPath == "" {
		confPath = defaultConfFile()
	}
	// 遗留 KITE_DAEMON_AGENTS 种子一次性迁移：须在 loadEnvFile 之前动文件，
	// 否则遗留值先被注入进程 env。真实进程 env 显式设值（systemd Environment / 手动 export）
	// 属有意收窄，照旧尊重——这里先记住「env 是否本就显式设了」。
	_, agentsExplicitEnv := os.LookupEnv("KITE_DAEMON_AGENTS")
	legacyAgentsSeed, agentsRewriteErr := migrateLegacyAgentsSeed(confPath)
	loadEnvFileFiltered(confPath, !includeToken)
	buildCacheDir, err := resolveAgentBuildCacheDir(env("KITE_DAEMON_BUILD_CACHE_DIR", ""))
	if err != nil {
		return nil, err
	}
	worktreeRoot, err := resolveDossierWorktreeRoot(env("KITE_DAEMON_WORKTREE_ROOT", ""))
	if err != nil {
		return nil, err
	}
	releaseCheckoutRoot := resolveReleaseCheckoutRoot(env("KITE_DAEMON_RELEASE_CHECKOUT_ROOT", ""))
	releaseEntries, err := parseReleaseEntries(env("KITE_DAEMON_RELEASE_ENTRIES", ""), releaseCheckoutRoot)
	if err != nil {
		return nil, err
	}
	if len(releaseEntries) > 0 && releaseCheckoutRoot == "" {
		return nil, fmt.Errorf("KITE_DAEMON_RELEASE_ENTRIES 已配置，但无法确定专用发布目录（请设绝对路径的 KITE_DAEMON_RELEASE_CHECKOUT_ROOT）")
	}
	releaseIgnoredAllow, err := parseReleaseIgnoredAllow(env("KITE_DAEMON_RELEASE_IGNORED_ALLOW", ""))
	if err != nil {
		return nil, err
	}

	host, _ := os.Hostname()
	mcpEgress := env("KITE_DAEMON_MCP_EGRESS", "on")
	if mcpEgress != "on" && mcpEgress != "off" {
		return nil, fmt.Errorf("KITE_DAEMON_MCP_EGRESS must be on or off")
	}
	cfg := &Config{
		MCPEgress:   mcpEgress == "on",
		RelayURL:    env("KITE_DAEMON_RELAY_URL", ""),
		Token:       "",
		MachineID:   env("KITE_DAEMON_MACHINE_ID", ""),
		Hostname:    env("KITE_DAEMON_HOSTNAME", host),
		Fingerprint: env("KITE_DAEMON_FINGERPRINT", ""),
		// KITE_DAEMON_AGENTS 语义收窄：不再收窄「探测口径」（探测固定 S 全集，见 ProbeAgents），
		// 只作 ①入册时 relay 侧允许集(A)的初始种子 + ②可选本机起会话硬闸（AgentAllowedLocally）。
		// 默认空 = 不额外限制（A 初值不限、本机不加闸）；仅高安部署显式收窄。旧默认 "claude" 会误把 A 锁死成
		// 单一 vendor，故去掉。
		Agents:                         splitCSV(env("KITE_DAEMON_AGENTS", "")),
		ContainerPurpose:               env("KITE_DAEMON_CONTAINER_PURPOSE", "interactive"),
		ContainerChannel:               env("KITE_DAEMON_CONTAINER_CHANNEL", ""),
		ContainerID:                    env("KITE_DAEMON_CONTAINER_ID", ""),
		ContainerMode:                  envBool("KITE_DAEMON_CONTAINER", false),
		Workspace:                      env("KITE_DAEMON_WORKSPACE", ""),
		WorktreeRoot:                   worktreeRoot,
		PermissionModeAgents:           splitCSV(env("KITE_DAEMON_PERMISSION_MODE_AGENTS", defaultPermissionModeAgents)),
		PermissionModeAgentsConfigured: true,
		ClaudeBin:                      env("KITE_DAEMON_CLAUDE_BIN", legacyClaudeBin),
		Model:                          env("KITE_DAEMON_MODEL", ""),
		Effort:                         env("KITE_DAEMON_EFFORT", ""),
		TUIMode:                        env("KITE_DAEMON_TUI_MODE", ""),
		TUIResume:                      envBool("KITE_DAEMON_TUI_RESUME", true), // [修 #13] 默认 on：重启重挂上次在跑的会话、配合 relay 挂起态拉回 running
		BuildCacheDir:                  buildCacheDir,
		BuildCacheMaxBytes:             envPositiveInt64("KITE_DAEMON_BUILD_CACHE_MAX_GB", 10) << 30,
		BuildCacheMaxAge:               envDuration("KITE_DAEMON_BUILD_CACHE_MAX_AGE", 720*time.Hour),
		BuildCacheCheckInterval:        envDuration("KITE_DAEMON_BUILD_CACHE_CHECK_INTERVAL", 6*time.Hour),
		// 二进制 PTY 子流默认 on（去 base64 膨胀/省 CPU）；KITE_DAEMON_TERM_BINARY=0/false 显式关回落 base64。
		TermBinary:    envBool("KITE_DAEMON_TERM_BINARY", true),
		WSCompression: envBool("KITE_DAEMON_WS_COMPRESSION", true),
		Archive:       envBool("KITE_DAEMON_ARCHIVE", true), // 默认开：会话结束捕获 claude jsonl 归档
		// 真 TUI 菜单旁路探测默认 off：灰度 claude 时置 1，识别结构化菜单上报 term.menu chips。
		MenuDetect: envBool("KITE_DAEMON_MENU_DETECT", true),
		// shell 终端默认 off、按机 opt-in（RCE 防线第一道，daemon 侧物理闸）。
		AllowShell: envBool("KITE_DAEMON_ALLOW_SHELL", false),
		// kite MCP server 注入默认 on：起真 TUI 时给 agent 跨机委派 + 评审工具面（临时配置、不污染全局）。
		MCPInject: envBool("KITE_DAEMON_MCP_INJECT", true),
		// 会话阻塞信号探测默认 on：claude 卡在原生提示时点亮「等待中」灯（翻转才发帧）。
		BlockedProbe: envBool("KITE_DAEMON_BLOCKED_PROBE", true),
		ReconnectMin: envDuration("KITE_DAEMON_RECONNECT_MIN", time.Second),
		ReconnectMax: envDuration("KITE_DAEMON_RECONNECT_MAX", 30*time.Second),
		Heartbeat:    envDuration("KITE_DAEMON_HEARTBEAT", 20*time.Second),
		ShutdownMode: env("KITE_DAEMON_SHUTDOWN_MODE", "kill"),
		// 升级避让 + 防饿死：默认避让有活跃会话的升级、空闲才落地；24h cap 逃生。
		UpgradeDeferWhileActive: envBool("KITE_DAEMON_UPGRADE_DEFER", true),
		UpgradeIdleGrace:        envDuration("KITE_DAEMON_UPGRADE_IDLE_GRACE", 10*time.Minute),
		UpgradeDeferPoll:        envDuration("KITE_DAEMON_UPGRADE_DEFER_POLL", 5*time.Minute),
		UpgradeMaxDefer:         envDuration("KITE_DAEMON_UPGRADE_MAX_DEFER", 24*time.Hour),
		UpgradeGrace:            envDuration("KITE_DAEMON_UPGRADE_GRACE", 30*time.Minute),
		UpgradeForcedGrace:      envDuration("KITE_DAEMON_UPGRADE_FORCED_GRACE", 60*time.Second),

		ReleaseEntries:      releaseEntries,
		ReleaseCheckoutRoot: releaseCheckoutRoot,
		ReleaseIgnoredAllow: releaseIgnoredAllow,
		ReleaseJobsDir:      strings.TrimSpace(env("KITE_DAEMON_RELEASE_JOBS_DIR", "")),
		ReleaseJobEnv:       splitCSV(env("KITE_DAEMON_RELEASE_ENV", "")),
	}
	// 遗留种子迁移收尾：改写成功时文件值已空、这里自然为 nil；改写失败时
	// loadEnvFile 已把遗留值注入 env → 内存忽略兜底（本次运行不加硬闸），下次启动重试改写。
	// env 本就显式设值的不动（loadEnvFile 语义 env 优先，splitCSV 读到的就是 env 值）。
	if legacyAgentsSeed {
		cfg.LegacyAgentsMigrated = true
		if agentsRewriteErr != nil {
			cfg.LegacyAgentsRewriteErr = agentsRewriteErr.Error()
		}
		if !agentsExplicitEnv {
			cfg.Agents = nil
		}
	}

	// 多 bin 配置：各 vendor 默认裸名，经 KITE_DAEMON_<VENDOR>_BIN/_ARGS 覆盖。
	// claude-code 的 Bin 与向后兼容字段 cfg.ClaudeBin 同源（KITE_DAEMON_CLAUDE_BIN）。
	cfg.AgentBins = loadAgentBins(cfg.ClaudeBin)

	// 服务进程的当前目录可能是 system32 或 `/`，不适合作为默认工作区。
	// 优先回落用户主目录；取不到再兜底 Getwd。
	if cfg.Workspace == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfg.Workspace = home
		} else if wd, e := os.Getwd(); e == nil {
			cfg.Workspace = wd
		}
	}

	ConfigureAccountEnrollment(cfg)
	if includeToken {
		cfg.Token = env("KITE_DAEMON_TOKEN", "")
	}

	if cfg.RelayURL == "" {
		return nil, fmt.Errorf("daemon 缺少必填配置: KITE_DAEMON_RELAY_URL")
	}
	if err := configureContainerMode(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func resolveAgentBuildCacheDir(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("resolve persistent Codex build cache: %w", err)
		}
		if base == "" {
			return "", errors.New("resolve persistent Codex build cache: empty user cache directory")
		}
		configured = filepath.Join(base, "kite-daemon", "build-cache")
	}
	if !filepath.IsAbs(configured) {
		return "", errors.New("KITE_DAEMON_BUILD_CACHE_DIR must be an absolute persistent path")
	}
	configured = filepath.Clean(configured)
	if withinPath(os.TempDir(), configured) {
		return "", fmt.Errorf("KITE_DAEMON_BUILD_CACHE_DIR must not be inside temporary directory %s", os.TempDir())
	}
	return configured, nil
}

func withinPath(root, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// loadAgentBins 构建 vendor → AgentSpec 多 bin 配置。
//
//	KITE_DAEMON_CLAUDE_BIN   / KITE_DAEMON_CLAUDE_ARGS    → claude-code
//	KITE_DAEMON_CODEX_BIN    / KITE_DAEMON_CODEX_ARGS     → codex
//	KITE_DAEMON_OPENCODE_BIN / KITE_DAEMON_OPENCODE_ARGS  → opencode
//
// 各 Bin 默认裸名（走 PATH 查找，Windows 经 agentExecCmd 的 .cmd/LookPath 兜底）；
// 默认无 ExtraArgs（协议固定参数在各 adapter 的 args 模板里）。claudeBin 透传向后兼容字段，
// 保证 KITE_DAEMON_CLAUDE_BIN 与 cfg.ClaudeBin 同源。
func loadAgentBins(claudeBin string) map[string]AgentSpec {
	agents := make(map[string]AgentSpec, len(wire.SupportedVendors))
	for _, spec := range wire.SupportedVendors {
		prefix := agentEnvironmentPrefix(spec.Name)
		defaultBin := spec.Name
		if len(spec.Bins) != 0 {
			defaultBin = spec.Bins[0]
		}
		bin := env(prefix+"_BIN", defaultBin)
		if row, ok := rowFor(spec.Vendor); ok && row.carrier == carrierClaudeTx {
			bin = claudeBin
		}
		agents[spec.Vendor] = AgentSpec{Bin: bin, ExtraArgs: splitArgs(env(prefix+"_ARGS", ""))}
	}
	return agents
}

func agentEnvironmentPrefix(name string) string {
	return "KITE_DAEMON_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// splitArgs 把空白分隔的参数串切成 slice（简单分词，不做 shell 引号解析——附加参数足够）。
func splitArgs(s string) []string {
	return strings.Fields(s)
}

// loginShellBin 探测本机用户的登录 shell：起 shell 终端时用它做 spawn 的 bin。
//
// 类 Unix 探测序：$SHELL（用户当前登录 shell）→ /etc/passwd 该用户行的登录 shell（服务态 $SHELL 可能不传）
// → /bin/sh 兜底。Windows 单独走 COMSPEC → powershell.exe。
// Windows 没有 /bin/sh，回退到该路径会导致 CreateProcess 失败。
// daemon 起 shell 会话即用它进 PTY（Windows 经 ConPTY）。
//
// 不注入凭据、不覆盖 HOME（同 agent TUI，ptyEnv 兜底）——shell 继承宿主环境是 RCE 本义，安全态靠
// 上层「默认 off + owner-only + scope + 审计」四道闸（见 config.AllowShell 注）。
func loginShellBin() string {
	return loginShellBinFor(runtime.GOOS, os.Getenv, passwdLoginShell)
}

// loginShellBinFor 是 loginShellBin 的纯函数内核（runtime.GOOS / env / passwd 全注入，便于单测）。
//
// Windows 分支**优先于 $SHELL**：Windows 上 $SHELL 常被 Git Bash 设成 Unix 风格路径
// （如 /usr/bin/bash），CreateProcess 未必认 → 直接回落 COMSPEC（通常是 cmd.exe），缺则 powershell.exe；
// 绝不回落 /bin/sh（Windows 无此文件，会 CreateProcess 找不到文件而起 shell 失败）。
// 类 Unix 路径行为不变：$SHELL → /etc/passwd 登录 shell → /bin/sh 兜底
// （passwdLoginShell 对 windows 返回 ""，故仅类 Unix 生效）。
func loginShellBinFor(goos string, getenv func(string) string, passwd func() string) string {
	if goos == "windows" {
		if c := strings.TrimSpace(getenv("COMSPEC")); c != "" {
			return c
		}
		return "powershell.exe"
	}
	if sh := strings.TrimSpace(getenv("SHELL")); sh != "" {
		return sh
	}
	if sh := passwd(); sh != "" {
		return sh
	}
	return "/bin/sh"
}

// passwdLoginShell 从 /etc/passwd 取当前 uid 对应行的登录 shell（$SHELL 未传时的兜底）。
// 读不到 / 解析不出返回空，由 loginShellBin 回落 /bin/sh。仅类 Unix 有意义（Windows 无 /etc/passwd）。
func passwdLoginShell() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	uid := os.Getuid()
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		// 格式：name:passwd:uid:gid:gecos:home:shell
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue
		}
		if f[2] == fmt.Sprint(uid) {
			if sh := strings.TrimSpace(f[6]); sh != "" {
				return sh
			}
		}
	}
	return ""
}

// defaultConfFile 返回 install 脚本固定写入的默认配置路径（KITE_DAEMON_CONF_FILE 未显式传时回落）。
// 与 install.ps1 / install.sh 的写入位置**逐字一致**：
//   - Windows：%LOCALAPPDATA%\Kite\daemon.env
//   - macOS  ：$HOME/Library/Application Support/Kite/daemon.env
//   - Linux  ：$XDG_CONFIG_HOME/kite/daemon.env（默认 $HOME/.config/kite/daemon.env）
//
// 取不到则回空（loadEnvFile 对空路径静默跳过）。纯回落：仅当 env 未显式给出时才用，不改既有显式行为。
func defaultConfFile() string {
	switch runtime.GOOS {
	case "windows":
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			return filepath.Join(la, "Kite", "daemon.env")
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "Library", "Application Support", "Kite", "daemon.env")
		}
	default: // linux 等：遵 XDG
		if x := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); x != "" {
			return filepath.Join(x, "kite", "daemon.env")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".config", "kite", "daemon.env")
		}
	}
	return ""
}

// legacyAgentsMigrationMarker 是遗留种子迁移写进 conf 的永久标记注释：
// 有它在，之后用户把 KITE_DAEMON_AGENTS 手改成任何值（哪怕恰好等于历史种子集合）都被尊重为
// 显式本机硬闸、不再迁移。逐字别改——改了会把已迁移的机器再迁一次。
const legacyAgentsMigrationMarker = "# [kite v0.5.8] 旧 install 默认 KITE_DAEMON_AGENTS 种子已迁移清空"

// isLegacyAgentsSeed 报告 vals（原始 CSV 切分值）归一化后是否恰等于某个历史默认种子集合。
// 恰等才算：自定义收窄（如 claude,codex）是有意的高安配置，不迁移、照旧生效。
func isLegacyAgentsSeed(vals []string) bool {
	got := make(map[string]bool, len(vals))
	for _, v := range vals {
		got[wire.VendorOf(v)] = true
	}
	for _, seed := range legacyAgentsSeeds {
		if len(got) != len(seed) {
			continue
		}
		match := true
		for _, s := range seed {
			if !got[s] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// migrateLegacyAgentsSeed 对 conf 文件里的遗留 KITE_DAEMON_AGENTS 种子做一次性迁移
// 首个生效的 KITE_DAEMON_AGENTS 行（与 loadEnvFile 首次注入语义一致）
// 值恰为历史默认种子集合、且文件无迁移标记时，把该行改写为标记注释 + 空值（原子写：同目录
// tmp+rename，权限保持，行尾保留）。
//
// 返回 legacy=true 表示识别出遗留种子——**无论改写成功与否**（改写失败由 LoadConfig 内存忽略
// 兜底，下次启动重试）。文件缺失 / 无该行 / 值非历史集合 / 已有标记 → (false, nil) 不动。
func migrateLegacyAgentsSeed(path string) (legacy bool, err error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return false, nil
	}
	data, rerr := os.ReadFile(path) //nolint:gosec // 路径由部署侧 install 脚本固定写入服务环境
	if rerr != nil {
		return false, nil
	}
	content := string(data)
	if strings.Contains(content, legacyAgentsMigrationMarker) {
		return false, nil
	}
	lines := strings.Split(content, "\n")
	idx := -1
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "KITE_DAEMON_AGENTS" {
			continue
		}
		// 与 loadEnvFile 同一解析口径（去首尾空白与引号）；只看首个生效行，后续重复行不生效。
		if isLegacyAgentsSeed(splitCSV(strings.Trim(strings.TrimSpace(v), `"'`))) {
			idx = i
		}
		break
	}
	if idx < 0 {
		return false, nil
	}
	eol := ""
	if strings.HasSuffix(lines[idx], "\r") {
		eol = "\r"
	}
	lines[idx] = legacyAgentsMigrationMarker +
		"（v0.5.7 起非空值=本机起会话硬闸，旧默认会挡住 copilot/qoder/trae 等新 vendor；" +
		"放行由网页「机器设置→可驱动智能体」控制，如需本机硬闸请在下行显式设值）。" + eol + "\n" +
		"KITE_DAEMON_AGENTS=" + eol
	return true, atomicRewriteFile(path, []byte(strings.Join(lines, "\n")))
}

// atomicRewriteFile 原子改写文件：同目录 tmp + rename（Windows 的 os.Rename 亦覆盖既有目标），
// 权限沿用原文件（取不到回落 0600）。绝不留半写状态——daemon.env 半写会让下次启动丢配置。
func atomicRewriteFile(path string, data []byte) error {
	mode := os.FileMode(0o600)
	if fi, serr := os.Stat(path); serr == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".daemon.env.migrate-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // rename 成功后 Remove 落空，无害
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// loadEnvFile 读取 KEY=VALUE 行格式的配置文件，注入未设置的环境变量（已设的 env 优先，不覆盖）。
// 文件不存在 / 路径空时静默跳过。用于服务运行态从 /etc/kite/daemon.env 等读配置。
func loadEnvFile(path string) {
	loadEnvFileFiltered(path, false)
}

// The daemon loads its connection token only after both startup locks are held.
func loadEnvFileFiltered(path string, omitToken bool) {
	for key, value := range daemonEnvFile(path) {
		if omitToken && key == "KITE_DAEMON_TOKEN" {
			continue
		}
		if _, set := os.LookupEnv(key); !set {
			_ = os.Setenv(key, value)
		}
	}
}

// daemonEnvFile yields installation settings in file order. A short command
// can select its edition without importing the rest into the environment.
func daemonEnvFile(path string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		data, err := os.ReadFile(strings.TrimSpace(path)) //nolint:gosec // installation configuration
		if err != nil {
			return
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, value, ok := strings.Cut(line, "=")
			key = strings.TrimSpace(key)
			if ok && key != "" && !yield(key, strings.Trim(strings.TrimSpace(value), `"'`)) {
				return
			}
		}
	}
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool { return configenv.Bool(key, def) }

func envDuration(key string, def time.Duration) time.Duration { return configenv.Duration(key, def) }

func envPositiveInt64(key string, def int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func splitCSV(s string) []string { return configenv.SplitCSV(s) }
