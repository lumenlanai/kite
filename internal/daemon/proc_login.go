package daemon

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 首启订阅登录态自检（红线 G1：不静默起一个未登录的真 TUI）。
//
// 交互会话使用本机订阅凭据，启动时不注入 API key，也不覆盖 HOME。
// 服务进程使用的 HOME 可能与登录终端不同。若它找不到该智能体的登录凭据，
// 直接起真 TUI 只会给网页用户一个起不来 / 卡在登录页的终端，看不出该去哪台机登录。
//
// 故起真 TUI **前**先探宿主该 vendor 是否已订阅登录：未登录 → 不静默起，而是 emit session.error 明确
// 「该机 <vendor> 未登录，请在该机先 <登录指令>」，让用户知道该去那台机登录。
//
// 探测基于**spawn 时实际继承的 HOME**（os.UserHomeDir / $HOME），与真 TUI 实际读的凭证路径一致——
// 服务态 HOME 不对时这里探到的「未登录」恰是真 TUI 也会遇到的状态，不会假阴/假阳（坑）。

// loginStatus 是某 vendor 在本机的订阅登录态探测结果。
type loginStatus struct {
	// loggedIn 报告该 vendor 是否已订阅登录（凭证文件存在 / 该家天然无需登录）。
	loggedIn bool
	// hint 是未登录时给用户的明确登录指令（如 `claude` 首次交互登录 / `opencode auth login`）。
	// loggedIn=true 时为空。
	hint string
}

// vendorCredentialFile 返回某 vendor 的订阅凭证文件**绝对路径**。
// 第二返回值 = 该家是否「有凭证文件可探」：opencode 可跑 free（无凭据也能起），返回 false（始终视为 OK）。
//   - claude-code：<configDir>/.credentials.json（configDir 尊重 CLAUDE_CONFIG_DIR）
//   - codex      ：<codexHome>/auth.json（codexHome 尊重 CODEX_HOME）
//   - opencode   ：可 free，无强制登录文件 → ("", false)
type agentLoginSpec struct {
	hint         loginHintText
	signedIn     func(string) bool
	reportStatus bool

	credentialDir  func(string) string
	credentialFile string
	apiKeyEnvs     []string
	settings       func(home, workspace string) []string
}

func vendorCredentialFile(vendor, home string) (path string, hasFile bool) {
	login := agentRows[vendor].tty.login
	if login.credentialDir == nil {
		return "", false
	}
	dir := login.credentialDir(home)
	if dir == "" {
		return "", true
	}
	return filepath.Join(dir, login.credentialFile), true
}

// vendorAPIKeyEnvs 返回某 vendor 从进程环境读取 API key 或鉴权令牌时使用的变量名。
// 非空变量表示已配置一种鉴权方式，例如直连 API key、第三方网关令牌或 Claude Code 的长期 OAuth 令牌。
//
// 关键：探测进程与真 TUI 同进程、ptyEnv() 完整继承 os.Environ()（proc_pty_common.go），故这里 os.Getenv
// 读到的就是真 TUI 将继承的同一份环境。实际鉴权由 CLI 完成。
func vendorAPIKeyEnvs(vendor string) []string {
	return agentRows[vendor].tty.login.apiKeyEnvs
}

// vendorSettingsFiles 返回可包含鉴权配置的文件绝对路径。
// 按用户级配置目录和本次会话工作区分别查找。
// 第三方「中转站」（baseURL 非官方、非 DeepSeek 的 Anthropic 兼容网关）用户最常把 `ANTHROPIC_BASE_URL` +
// token 配在 settings.json 的 `env` 块里（或用 `apiKeyHelper` 动态供 key）——既不进进程环境变量、
// 也不产生 OAuth `.credentials.json`。真实形态四路都要认：
//   - 用户级 <configDir>/settings.json / settings.local.json（configDir 尊重 CLAUDE_CONFIG_DIR）；
//   - 工作区级 <workspace>/.claude/settings.json / settings.local.json（按项目配置中转站很常见）。
//
// 第二返回值=该家是否有可解析文件。
func vendorSettingsFiles(vendor, home, workspace string) ([]string, bool) {
	settings := agentRows[vendor].tty.login.settings
	if settings == nil {
		return nil, false
	}
	return settings(home, workspace), true
}

func claudeAuthSettingsFiles(home, workspace string) (paths []string) {
	if dir := claudeConfigDir(home); dir != "" {
		paths = append(paths, filepath.Join(dir, "settings.json"), filepath.Join(dir, "settings.local.json"))
	}
	if workspace != "" {
		paths = append(paths,
			filepath.Join(workspace, ".claude", "settings.json"),
			filepath.Join(workspace, ".claude", "settings.local.json"))
	}
	return paths
}

// claudeStateFiles 返回 claude CLI 状态文件（`.claude.json`）候选绝对路径。
// 官方 OAuth 登录会把账号信息写进 `oauthAccount` 字段——macOS 上 OAuth 凭证存 **Keychain**、
// 根本不产生 `.credentials.json`，此前官方登录用户在 mac 上被误判未登录。设 CLAUDE_CONFIG_DIR 时
// 状态文件随目录走（<configDir>/.claude.json），默认 `~/.claude.json`——两处都探。
func claudeStateFiles(home string) []string {
	var paths []string
	if home != "" {
		paths = append(paths, filepath.Join(home, ".claude.json"))
	}
	if dir := claudeConfigDirOverride(); dir != "" {
		paths = append(paths, filepath.Join(dir, ".claude.json"))
	}
	return paths
}

// claudeStateDeclaresLogin 解析 `.claude.json`，`oauthAccount` 为非空对象 → 官方 OAuth 已登录。
// 容错：文件不存在 / JSON 坏 / 字段缺失或空 → false（不误放行）。
func claudeStateDeclaresLogin(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var s struct {
		OAuthAccount map[string]any `json:"oauthAccount"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return false
	}
	return len(s.OAuthAccount) > 0
}

// isKimiAnthropicEndpoint 报告 baseURL 是否指向 Kimi/Moonshot 官方 Anthropic 兼容端点。kimi 官方
// 文档明示该端点不支持 claude 内置 ToolSearch（必须 ENABLE_TOOL_SEARCH=false），否则 MCP 工具
// 对模型不可见（「claude 用 kimi api 识别不到 kite MCP」的最可疑根因）。
func isKimiAnthropicEndpoint(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "api.moonshot.cn" && host != "api.moonshot.ai" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return strings.TrimSuffix(u.EscapedPath(), "/") == "/anthropic"
}

// claudeSettingsDeclaresAuth 解析 claude settings.json，判断是否声明了可用鉴别路径：
//   - env.ANTHROPIC_API_KEY / env.ANTHROPIC_AUTH_TOKEN 非空（中转站 / 直连 key）；
//   - env.ANTHROPIC_BASE_URL 非空（明确走第三方网关——通常与同处声明的 token 配套，是「已配非默认登录」强信号）；
//   - apiKeyHelper 非空（用脚本动态提供 key）。
//
// 真 TUI 不覆盖 HOME（proc_pty.go），claude 自己会读同一份 settings.json 应用 `env` → 这里命中即真 TUI 也能起，
// 不假阴/假阳。容错：文件不存在 / JSON 坏 / 字段缺失 → false（不误放行）。
func claudeSettingsDeclaresAuth(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var s struct {
		Env          map[string]string `json:"env"`
		APIKeyHelper string            `json:"apiKeyHelper"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return false
	}
	if strings.TrimSpace(s.APIKeyHelper) != "" {
		return true
	}
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL"} {
		if strings.TrimSpace(s.Env[k]) != "" {
			return true
		}
	}
	return false
}

// vendorLoginHint 返回某 vendor 未登录时给用户的登录指令文案。
func vendorLoginHint(vendor string) string {
	switch agentRows[vendor].tty.login.hint {
	case loginHintClaudeCode:
		return "请在该机先运行 `claude` 完成首次交互登录，或在 `~/.claude/settings.json` 配置 API key / 第三方网关（中转站）"
	case loginHintCodex:
		return "请在该机先运行 `codex` 完成首次交互登录"
	case loginHintOpenCode:
		return "请在该机先运行 `opencode auth login` 登录"
	default:
		return "请在该机先完成该 agent 的登录"
	}
}

// homeDir 取 spawn 时实际继承的 HOME（与真 TUI startPTYSession 读凭证用的同一个）：
// os.UserHomeDir 优先（读 $HOME，Windows 读 USERPROFILE），取不到回落 $HOME。空则表示探不到、放行。
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return os.Getenv("HOME")
}

// probeVendorLogin 检查本机是否具备该智能体使用的订阅或其它鉴权凭据。
//
//   - 有凭证文件可探（claude/codex）：任一鉴权形态命中 → loggedIn=true；全不命中 → loggedIn=false + 登录 hint。
//   - 无凭证文件（opencode free / 未知 vendor）：始终 loggedIn=true（可 free 起，不拦）。
//   - HOME 探不到：保守放行（loggedIn=true）——宁可让真 TUI 自己暴露登录页，也不误拦一个其实能起的会话。
//
// workspace = 本次会话工作区（可空）：中转站按项目配置（<ws>/.claude/settings.json）也是真实鉴权形态，
// claude 起在该工作区时会读它——探测与真 TUI 同视角，不假阴。
func probeVendorLogin(vendor, workspace string) loginStatus {
	// 真 TUI 继承环境中的 API key 或鉴权令牌，这条路径无需本地登录文件。
	for _, k := range vendorAPIKeyEnvs(vendor) {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return loginStatus{loggedIn: true}
		}
	}
	home := homeDir()
	// settings.json 声明的 API key / 第三方网关（中转站）/ apiKeyHelper（[真机反馈：中转站用户开不了终端]）：
	// 用户级（configDir，尊重 CLAUDE_CONFIG_DIR）+ 工作区级。
	if paths, has := vendorSettingsFiles(vendor, home, workspace); has {
		for _, p := range paths {
			if claudeSettingsDeclaresAuth(p) {
				return loginStatus{loggedIn: true}
			}
		}
	}
	// `.claude.json` 的 oauthAccount = 官方 OAuth 已登录：macOS 官方登录凭证
	// 存 Keychain、无 .credentials.json，靠状态文件识别，否则 mac 官方登录用户被误判未登录。
	if signedIn := signedInByState(vendor); signedIn != nil && signedIn(home) {
		return loginStatus{loggedIn: true}
	}
	path, hasFile := vendorCredentialFile(vendor, home)
	if !hasFile {
		return loginStatus{loggedIn: true}
	}
	if path == "" {
		// 探不到 HOME/配置目录：不误拦（真 TUI 自己会暴露登录态）。
		return loginStatus{loggedIn: true}
	}
	if fileExistsNonEmpty(path) {
		return loginStatus{loggedIn: true}
	}
	return loginStatus{loggedIn: false, hint: vendorLoginHint(vendor)}
}

// fileExistsNonEmpty 报告路径存在且是非空常规文件（空凭证文件 = 未真正登录，不算已登录）。
func fileExistsNonEmpty(p string) bool {
	info, err := os.Stat(p)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Size() > 0
}

type loginHintText uint8

const (
	loginHintGeneric loginHintText = iota
	loginHintClaudeCode
	loginHintCodex
	loginHintOpenCode
)

func applyAgentLoginStatus(info *wire.AgentInfo) {
	if agentRows[wire.VendorOf(info.Vendor)].tty.login.reportStatus {
		info.AccountStatus = wire.AgentAccountStatusNotLoggedIn
		if probeVendorLogin(info.Vendor, "").loggedIn {
			info.AccountStatus = wire.AgentAccountStatusDetected
		}
	}
}
