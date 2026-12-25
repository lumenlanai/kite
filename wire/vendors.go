package wire

import (
	"strings"

	"github.com/lumenlanai/kite/journey"
)

// ── vendor 单一真相源──────────────────────────────────
//
// kite「支持」哪些编码 agent（S 集合）此前散在 5 处、口径漂移：VendorOf 别名映射 /
// daemon agentVendors 探测表（曾缺 trae）/ config.loadAgentBins / adapter registry（曾缺
// trae）/ web KNOWN_AGENTS。本文件把「支持全集 + 每 vendor 的探测 bin / 归一化串 / 展示名 /
// 是否 TUI-only」收敛成唯一列表，daemon 探测与会话准入、relay 下发前端全部从此派生，
// 消除漂移（新增 vendor 只改这一处 + 各自的 adapter/spec 实现）。
//
// 三个正交概念的边界（别再混）：
//   - S 支持 = 本列表（产品能驱动的全集，只随发版变）。
//   - I 已装 = daemon 对 S 全集 LookPath 探测得出（客观事实）。
//   - A 允许 = relay MachineScope.Agents（客户网页授权，与探测解耦）。

// VendorSpec 描述一个受支持 vendor 的静态元信息（单一真相源的一行）。
type VendorSpec struct {
	Name    string   // 实例 / scope 名：web 展示、scope A、AgentInfo.Name 用。
	Vendor  string   // 归一化厂商串：会话准入 / loadAgentBins 的键、AgentInfo.Vendor（VendorOf 的结果）。
	Aliases []string // VendorOf 归一到 Vendor 的别名全集（含 Name 与 Vendor 本身）。
	Bins    []string // 探测候选 bin（按顺序 LookPath，命中即用）。
	Display string   // 前端展示名。
	TTYOnly bool     // 仅真 TUI（无 headless adapter）。
	// OneShotTask 标记「一次性任务执行」形态：起进程必须带上要做的事，做完打印结果即退出，
	// 不能在同一个会话里继续追问。这类 vendor **不能承接行动工单**——它没有交回工作报告的
	// 通道，派过去的工单只会一直空等。派发侧据此显式拒绝（见 relay spawnActionWorker）。
	OneShotTask bool
	HostedRun   bool // supports a hosted workspace run
	// ResumeLastPermission：续接已结束的对话时，沿用用户最后在终端里换成的权限档。
	ResumeLastPermission bool
	// ConvPageVerified is only for legacy relay ingress. Remove it when the minimum
	// supported daemon always reports CapConvPageV1.
	ConvPageVerified bool
	ModelLabel       func(string) string
	// 以下四项只管网页行首的智能体标识（会话列表里的 logo 与动作），不影响会话能力。
	Icon     string // web/public/icons/agents/<Icon>.svg 的文件名主干；空 = 用通用图标。
	IconMono bool   // 单色品牌标志：网页用遮罩按主题墨色上色。
	IconDark bool   // 另有深色主题版 <Icon>.dark.svg。
	Motion   string // hop | spin | sway | waddle | twinkle | bloom；空 = hop。
}

// VendorMotions 是 VendorSpec.Motion 允许的取值（网页按这六种动作循环播放）。
var VendorMotions = []string{"hop", "spin", "sway", "waddle", "twinkle", "bloom"}

// SupportedVendors 是 kite 支持的 vendor 全集（S），**顺序即前端展示顺序**（稳定）。
// 新增一等 vendor：在此加一行 + 补该 vendor 的 adapter / ttySpec / config bin 实现。
var SupportedVendors = []VendorSpec{
	{Name: "claude", Vendor: "claude-code", Aliases: []string{"claude", "claude-code"}, Bins: []string{"claude"}, Display: "Claude Code", TTYOnly: false, ResumeLastPermission: true, Icon: "claude-code", Motion: "bloom", ConvPageVerified: true, ModelLabel: claudeModelLabel},
	{Name: "codex", Vendor: "codex", Aliases: []string{"codex"}, Bins: []string{"codex"}, Display: "Codex", TTYOnly: false, Icon: "codex", IconMono: true, Motion: "spin", ConvPageVerified: true},
	{Name: "opencode", Vendor: "opencode", Aliases: []string{"opencode"}, Bins: []string{"opencode"}, Display: "OpenCode", TTYOnly: false, Icon: "opencode", IconMono: true, Motion: "hop", ConvPageVerified: true},
	// GitHub Copilot CLI（bin `copilot` / npm @github/copilot）。
	{Name: "copilot", Vendor: "copilot", Aliases: []string{"copilot", "github-copilot", "gh-copilot"}, Bins: []string{"copilot"}, Display: "GitHub Copilot CLI", TTYOnly: true, Motion: "waddle"},
	// Qoder CLI（bin `qodercli`，回落 `qoder`；CN 版 qoderclicn=通义灵码 Lingma 血统）。
	{Name: "qoder", Vendor: "qoder", Aliases: []string{"qoder", "qodercli", "qoder-cli", "qoderclicn"}, Bins: []string{"qodercli", "qoder", "qoderclicn"}, Display: "Qoder", TTYOnly: true, Motion: "hop"},
	// TRAE 官方 CLI。官方原生安装器同时创建
	// `trae-cli` / `traecli` / `trae-agent` / `ta` 四个入口，必须全部可探测，
	// 以兼容旧版安装器或用户只保留其中一个别名的机器。
	{Name: "trae", Vendor: "trae", Aliases: []string{"trae", "trae-agent", "trae-cli", "traecli", "traeagent", "ta", "traex"}, Bins: []string{"trae-cli", "traecli", "trae-agent", "ta", "traex"}, Display: "Trae", TTYOnly: true, Motion: "hop"},
	// Kimi Code CLI；K3 是用户侧模型选择，不是 vendor 名，不固化进 Kite。
	{Name: "kimi", Vendor: "kimi", Aliases: []string{"kimi", "kimi-code", "kimi-code-cli"}, Bins: []string{"kimi"}, Display: "Kimi Code", TTYOnly: true, Motion: "hop"},
	// 腾讯 CodeBuddy Code CLI；`cbc` 是官网登记的短别名，主探测名仍用 `codebuddy`。
	{Name: "codebuddy", Vendor: "codebuddy", Aliases: []string{"codebuddy", "codebuddy-code", "cbc"}, Bins: []string{"codebuddy", "cbc"}, Display: "CodeBuddy Code", TTYOnly: true, Motion: "waddle"},
	// DeepSeek Harness（npm @deepseek-ai/dsh，bin `dsh`）。
	// 追加在末尾：本列表顺序即前端展示顺序，插在中间会让存量用户的智能体列表整体错位。
	// TTYOnly 保留历史能力分类值；DSH 交互实际走 ACP，非 PTY。
	// OneShotTask 指无人值守 headless profile，一次运行后退出，与 ACP 对话承载分开。
	{Name: "deepseek", Vendor: "deepseek-harness", Aliases: []string{"deepseek", "deepseek-harness", "dsh"}, Bins: []string{"dsh"}, Display: "DeepSeek Harness", TTYOnly: true, OneShotTask: true, HostedRun: true, Icon: "deepseek-harness", Motion: "sway"},
	{Name: "agy", Vendor: "antigravity", Aliases: []string{"agy", "antigravity", "antigravity-cli"}, Bins: []string{"agy"}, Display: "Antigravity", TTYOnly: true, Icon: "antigravity", Motion: "hop"},
	{Name: "grok", Vendor: "grok", Aliases: []string{"grok"}, Bins: []string{"grok"}, Display: "Grok", TTYOnly: true, Motion: "spin"},
	{Name: "kiro", Vendor: "kiro", Aliases: []string{"kiro", "kiro-cli"}, Bins: []string{"kiro-cli"}, Display: "Kiro", TTYOnly: true, Motion: "hop"},
	{Name: "hermes", Vendor: "hermes", Aliases: []string{"hermes", "hermes-agent"}, Bins: []string{"hermes"}, Display: "Hermes", TTYOnly: true, Motion: "hop"},
	{Name: "prime-agent", Vendor: "prime-agent", Aliases: []string{"prime-agent"}, Bins: []string{"prime-agent"}, Display: "Prime Agent", TTYOnly: true, Motion: "hop"},
	{Name: "mcode", Vendor: "minimax-code", Aliases: []string{"mcode", "minimax-code"}, Bins: []string{"mcode"}, Display: "MiniMax Code", TTYOnly: true, Motion: "hop"},
	{Name: "command-code", Vendor: "command-code", Aliases: []string{"command-code", "cmd", "cmdc"}, Bins: []string{"cmd", "cmdc"}, Display: "Command Code", TTYOnly: true, Motion: "hop"},
	{Name: "devin", Vendor: "devin", Aliases: []string{"devin"}, Bins: []string{"devin"}, Display: "Devin", TTYOnly: true, Motion: "hop"},
	{Name: "qwen-code", Vendor: "qwen-code", Aliases: []string{"qwen", "qwen-code"}, Bins: []string{"qwen"}, Display: "Qwen Code", TTYOnly: true, Motion: "spin"},
	{Name: "openclaude", Vendor: "openclaude", Aliases: []string{"openclaude"}, Bins: []string{"openclaude"}, Display: "OpenClaude", TTYOnly: true, Motion: "hop"},
	{Name: "auggie", Vendor: "auggie", Aliases: []string{"auggie"}, Bins: []string{"auggie"}, Display: "Auggie", TTYOnly: true, Motion: "hop"},
	{Name: "amp", Vendor: "amp", Aliases: []string{"amp"}, Bins: []string{"amp"}, Display: "Amp", TTYOnly: true, Motion: "hop"},
	{Name: "vibe", Vendor: "mistral-vibe", Aliases: []string{"vibe", "mistral-vibe"}, Bins: []string{"vibe"}, Display: "Mistral Vibe", TTYOnly: true, Motion: "hop"},
	{Name: "mimo", Vendor: "mimo-code", Aliases: []string{"mimo", "mimo-code"}, Bins: []string{"mimo"}, Display: "MiMo Code", TTYOnly: true, Motion: "hop"},
	{Name: "pi", Vendor: "pi", Aliases: []string{"pi"}, Bins: []string{"pi"}, Display: "Pi", TTYOnly: true, Motion: "hop"},
	{Name: "autohand", Vendor: "autohand", Aliases: []string{"autohand", "autohand-cli"}, Bins: []string{"autohand"}, Display: "Autohand", TTYOnly: true, Motion: "hop"},
	{Name: "crush", Vendor: "crush", Aliases: []string{"crush"}, Bins: []string{"crush"}, Display: "Crush", TTYOnly: true, Motion: "hop"},
	{Name: "cline", Vendor: "cline", Aliases: []string{"cline"}, Bins: []string{"cline"}, Display: "Cline", TTYOnly: true, Motion: "hop"},
	{Name: "gemini", Vendor: "gemini-cli", Aliases: []string{"gemini", "gemini-cli"}, Bins: []string{"gemini"}, Display: "Gemini CLI", TTYOnly: true, Icon: "gemini-cli", Motion: "twinkle"},
	{Name: "ante", Vendor: "ante", Aliases: []string{"ante"}, Bins: []string{"ante"}, Display: "Ante", TTYOnly: true, Motion: "hop"},
	{Name: "openclaw", Vendor: "openclaw", Aliases: []string{"openclaw"}, Bins: []string{"openclaw"}, Display: "OpenClaw", TTYOnly: true, Motion: "hop"},
	{Name: "aider", Vendor: "aider", Aliases: []string{"aider", "aider-chat"}, Bins: []string{"aider"}, Display: "Aider", TTYOnly: true, Motion: "hop"},
	{Name: "goose", Vendor: "goose", Aliases: []string{"goose"}, Bins: []string{"goose"}, Display: "Goose", TTYOnly: true, Motion: "hop"},
	{Name: "kilo", Vendor: "kilo", Aliases: []string{"kilo", "kilo-code"}, Bins: []string{"kilo"}, Display: "Kilo Code", TTYOnly: true, Motion: "hop"},
	{Name: "omp", Vendor: "oh-my-pi", Aliases: []string{"omp", "oh-my-pi"}, Bins: []string{"omp"}, Display: "Oh My Pi", TTYOnly: true, Motion: "hop"},
	{Name: "droid", Vendor: "factory-droid", Aliases: []string{"droid", "factory-droid"}, Bins: []string{"droid"}, Display: "Factory Droid", TTYOnly: true, Motion: "hop"},
	{Name: "rovodev", Vendor: "rovo-dev", Aliases: []string{"rovodev", "rovo-dev"}, Bins: []string{"acli"}, Display: "Rovo Dev", TTYOnly: true, Motion: "hop"},
	{Name: "muse", Vendor: "muse", Aliases: []string{"muse", "muse-code"}, Bins: []string{"muse"}, Display: "Muse Code", TTYOnly: true, Motion: "hop"},
	{Name: "jcode", Vendor: "jcode", Aliases: []string{"jcode"}, Bins: []string{"jcode"}, Display: "J-Code", TTYOnly: true, Motion: "hop"},
	{Name: "freebuff", Vendor: "freebuff", Aliases: []string{"freebuff"}, Bins: []string{"freebuff"}, Display: "Freebuff", TTYOnly: true, Motion: "hop"},
}

// aliasToVendor 是 别名（含 Name / Vendor）→ 归一化厂商串 的查表（由 SupportedVendors 构建）。
func init() {
	for _, s := range SupportedVendors {
		journey.RegisterAgents(s.Name)
	}
}

var aliasToVendor = func() map[string]string {
	m := make(map[string]string)
	for _, s := range SupportedVendors {
		for _, a := range s.Aliases {
			m[strings.ToLower(strings.TrimSpace(a))] = s.Vendor
		}
	}
	return m
}()

// nameToSpec 是 Name / 别名 → VendorSpec 的查表（探测 / bin 解析用）。
var nameToSpec = func() map[string]VendorSpec {
	m := make(map[string]VendorSpec)
	for _, s := range SupportedVendors {
		m[strings.ToLower(s.Name)] = s
		for _, a := range s.Aliases {
			if _, ok := m[strings.ToLower(strings.TrimSpace(a))]; !ok {
				m[strings.ToLower(strings.TrimSpace(a))] = s
			}
		}
	}
	return m
}()

// SupportedVendorNames 返回 S 全集的实例名（按展示顺序）。
func SupportedVendorNames() []string {
	out := make([]string, 0, len(SupportedVendors))
	for _, s := range SupportedVendors {
		out = append(out, s.Name)
	}
	return out
}

// OneShotTaskVendor 判断某个 vendor / Name / 别名是否为一次性任务执行形态。
// 未登记的串一律返回 false：只有明确标注过的 vendor 才被当成一次性形态，避免误伤。
func OneShotTaskVendor(nameOrVendor string) bool {
	spec, ok := VendorSpecByName(nameOrVendor)
	return ok && spec.OneShotTask
}

// VendorSpecByName 按 Name / 别名查 VendorSpec（未知返回 false）。
func VendorSpecByName(name string) (VendorSpec, bool) {
	s, ok := nameToSpec[strings.ToLower(strings.TrimSpace(name))]
	return s, ok
}
