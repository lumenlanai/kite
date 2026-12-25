package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// agentSayHiProcessTimeout 是一次固定问候的 daemon 硬顶。provider 模型请求通常数秒完成；
// 超时后复用 remote-agent 已验证的进程组 TERM→KILL 收割，不让 CLI 拉起的子工具成为孤儿。
var agentSayHiProcessTimeout = 90 * time.Second

const (
	agentSayHiResultTTL       = 15 * time.Minute
	agentSayHiMaxConfig       = 1 << 20 // provider 配置/凭据上限；超大/非普通文件 fail closed。
	agentSayHiMaxCredential   = 64 << 10
	agentSayHiMaxResponse     = 256 << 10
	agentSayHiMaxToken        = 16 << 10
	agentSayHiFixedPrompt     = "hi"
	agentSayHiKimiManagedBase = "https://api.kimi.com/coding/v1"
	// Copilot 把空的 --available-tools= 归一成“未设置”（即全部工具）。非空且不存在的
	// allowlist 才会得到真正空集；配置/插件目录同时隔离，避免第三方注册同名工具。
	agentSayHiCopilotNoTools = "kite_say_hi_no_tools_7f4a93e1"
)

var (
	errSayHiCredentialUnavailable    = errors.New("say-hi credential unavailable")
	errSayHiUnsupportedConfiguration = errors.New("say-hi unsupported provider configuration")
)

type sayHiInvocation struct {
	bin            string
	args           []string
	env            []string
	dir            string
	safeConfigPath string // 仅供测试/审计安全配置的生命周期，不上行。
	httpRequest    *sayHiHTTPRequest
	// jsonResult 表示进程以 `--output-format json` 输出单个结果对象（Claude）。这类 CLI 在未登录 /
	// API 错误时退出码仍为 0，真值在 body 的 is_error——需解析结构位判定真成功，不能仅看退出码。
	jsonResult bool
	// managed 是由云鸢安装的那家的厂商串：它没有配置里的程序路径（bin 为空），按受管启动入口起。
	managed string
}

// sayHiHTTPRequest 是不经 agent runtime 的固定单轮请求。仅 Kimi Code 使用：其 next-gen
// `-p` 会强制 auto permission，无法作为“绝不执行工具”的安全边界，所以 Kite 直接请求当前
// provider，并且请求体根本不包含 tools。token 只存在于 daemon 内存，不进入 wire/log。
type sayHiHTTPRequest struct {
	method string
	url    string
	header http.Header
	body   []byte
}

type sayHiHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type sayHiExecutionResult struct {
	status    wire.AgentSayHiStatus
	errorCode wire.AgentSayHiErrorCode
}

type sayHiProvider func(tempDir string, spec AgentSpec) (sayHiInvocation, error)
type sayHiCommandFactory func(ctx context.Context, bin string, args []string) *exec.Cmd
type sayHiExecutor func(ctx context.Context, invocation sayHiInvocation) sayHiExecutionResult

type sayHiMemo struct {
	signature string
	done      chan struct{}
	response  wire.AgentSayHiResponse
	expiresAt time.Time
}

// agentSayHiService 是 daemon 本机的固定问候执行器。它与 ProcSupervisor/活动 PTY 完全分离：
// 每次只在 0700 临时目录起一个 provider-specific 短命进程，绝不向现有会话注入输入。
type agentSayHiService struct {
	cfg       *Config
	providers map[string]sayHiProvider
	command   sayHiCommandFactory
	execute   sayHiExecutor
	http      sayHiHTTPDoer

	// beforeStart 只供测试在进程启动前检查临时配置；生产恒 nil。
	beforeStart func(sayHiInvocation)

	mu   sync.Mutex
	memo map[string]*sayHiMemo // reqId 短期幂等 + 并发 singleflight
	now  func() time.Time
}

func newAgentSayHiService(cfg *Config) *agentSayHiService {
	if cfg == nil {
		cfg = &Config{}
	}
	s := &agentSayHiService{
		cfg:     cfg,
		command: agentExecCmd,
		http: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		memo: make(map[string]*sayHiMemo),
		now:  time.Now,
	}
	// claude-code 的 say-hi 已下线：`claude -p hi` 走 headless、被归类 API 计费（静默扣费隐患，见
	// claude issue #43333/#45572）+ 程序化订阅 OAuth 使用属 ToS 风控灰区 + 额度窗口本就是账户级、
	// 无需「发 hi 触发」。不注册 provider → validate() 对 claude-code 返回 AgentSayHiStatusUnsupported。
	s.providers = make(map[string]sayHiProvider)
	for vendor, row := range agentRows {
		if row.account.sayHi != nil {
			s.providers[vendor] = row.account.sayHi
		}
	}
	s.execute = s.executeInvocation
	return s
}

func (s *agentSayHiService) get(ctx context.Context, request wire.AgentSayHiRequest) wire.AgentSayHiResponse {
	request = normalizeAgentSayHiRequest(request)
	base := wire.AgentSayHiResponse{
		ReqID: request.ReqID, MachineID: request.MachineID, Agent: request.Agent,
		Vendor: request.Vendor, ScheduleDate: request.ScheduleDate,
	}
	if result, ok := s.validate(request); !ok {
		return finishSayHiResponse(base, result, s.now())
	}

	signature := sayHiRequestSignature(request)
	now := s.now()
	s.mu.Lock()
	for reqID, entry := range s.memo {
		if !entry.expiresAt.IsZero() && !entry.expiresAt.After(now) {
			delete(s.memo, reqID)
		}
	}
	if entry, exists := s.memo[request.ReqID]; exists {
		if entry.signature != signature {
			s.mu.Unlock()
			return finishSayHiResponse(base, sayHiExecutionResult{
				status: wire.AgentSayHiStatusFailed, errorCode: wire.AgentSayHiErrorInvalidRequest,
			}, s.now())
		}
		done := entry.done
		s.mu.Unlock()
		select {
		case <-done:
			return entry.response
		case <-ctx.Done():
			return finishSayHiResponse(base, sayHiExecutionResult{
				status: wire.AgentSayHiStatusTimeout, errorCode: wire.AgentSayHiErrorDeadlineExceeded,
			}, s.now())
		}
	}
	entry := &sayHiMemo{signature: signature, done: make(chan struct{})}
	s.memo[request.ReqID] = entry
	s.mu.Unlock()

	response := s.run(ctx, request, base)
	s.mu.Lock()
	entry.response = response
	entry.expiresAt = s.now().Add(agentSayHiResultTTL)
	close(entry.done)
	s.mu.Unlock()
	return response
}

func normalizeAgentSayHiRequest(request wire.AgentSayHiRequest) wire.AgentSayHiRequest {
	request.ReqID = strings.TrimSpace(request.ReqID)
	request.MachineID = strings.TrimSpace(request.MachineID)
	request.Agent = strings.ToLower(strings.TrimSpace(request.Agent))
	request.Vendor = strings.ToLower(strings.TrimSpace(request.Vendor))
	request.ScheduleDate = strings.TrimSpace(request.ScheduleDate)
	return request
}

func (s *agentSayHiService) validate(request wire.AgentSayHiRequest) (sayHiExecutionResult, bool) {
	invalid := sayHiExecutionResult{status: wire.AgentSayHiStatusFailed, errorCode: wire.AgentSayHiErrorInvalidRequest}
	if request.ReqID == "" || len(request.ReqID) > 160 || request.MachineID == "" || len(request.MachineID) > 160 ||
		request.Agent == "" || len(request.Agent) > 64 || request.Vendor == "" || len(request.Vendor) > 64 {
		return invalid, false
	}
	date, err := time.Parse("2006-01-02", request.ScheduleDate)
	if err != nil || date.Format("2006-01-02") != request.ScheduleDate {
		return invalid, false
	}
	if s.cfg.MachineID != "" && request.MachineID != s.cfg.MachineID {
		return invalid, false
	}
	spec, ok := wire.VendorSpecByName(request.Agent)
	if !ok {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnsupported, errorCode: wire.AgentSayHiErrorUnsupportedVendor,
		}, false
	}
	if request.Agent != spec.Name || request.Vendor != spec.Vendor {
		return invalid, false
	}
	if _, ok := s.providers[spec.Vendor]; !ok {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnsupported, errorCode: wire.AgentSayHiErrorUnsupportedVendor,
		}, false
	}
	return sayHiExecutionResult{}, true
}

func sayHiRequestSignature(request wire.AgentSayHiRequest) string {
	return request.MachineID + "\x00" + request.Agent + "\x00" + request.Vendor + "\x00" + request.ScheduleDate
}

func (s *agentSayHiService) run(
	ctx context.Context,
	request wire.AgentSayHiRequest,
	base wire.AgentSayHiResponse,
) wire.AgentSayHiResponse {
	tempDir, err := os.MkdirTemp("", "kite-say-hi-")
	if err != nil {
		return finishSayHiResponse(base, sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorTempWorkspace,
		}, s.now())
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	provider := s.providers[request.Vendor]
	invocation, err := provider(tempDir, s.cfg.AgentSpecFor(request.Vendor))
	if err != nil {
		if errors.Is(err, errSayHiUnsupportedConfiguration) {
			return finishSayHiResponse(base, sayHiExecutionResult{
				status: wire.AgentSayHiStatusUnsupported, errorCode: wire.AgentSayHiErrorUnsafeCLIVersion,
			}, s.now())
		}
		if errors.Is(err, errSayHiCredentialUnavailable) {
			return finishSayHiResponse(base, sayHiExecutionResult{
				status: wire.AgentSayHiStatusNotLoggedIn, errorCode: wire.AgentSayHiErrorAgentNotLoggedIn,
			}, s.now())
		}
		return finishSayHiResponse(base, sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorSafeConfig,
		}, s.now())
	}
	if invocation.bin == "" && invocation.httpRequest == nil && isManagedAgentVendor(request.Vendor) {
		invocation.managed = request.Vendor
	}
	result := s.execute(ctx, invocation)
	return finishSayHiResponse(base, result, s.now())
}

func finishSayHiResponse(
	base wire.AgentSayHiResponse,
	result sayHiExecutionResult,
	finishedAt time.Time,
) wire.AgentSayHiResponse {
	if !result.status.Valid() {
		result.status = wire.AgentSayHiStatusFailed
		result.errorCode = wire.AgentSayHiErrorProcessFailed
	}
	if !result.errorCode.Valid() {
		result.errorCode = wire.AgentSayHiErrorProcessFailed
	}
	if result.status == wire.AgentSayHiStatusSucceeded {
		result.errorCode = wire.AgentSayHiErrorNone
	}
	base.Status = result.status
	base.ErrorCode = result.errorCode
	base.FinishedAtMs = finishedAt.UnixMilli()
	return base
}

func (s *agentSayHiService) executeInvocation(ctx context.Context, invocation sayHiInvocation) sayHiExecutionResult {
	if s.beforeStart != nil {
		s.beforeStart(invocation)
	}
	if invocation.httpRequest != nil {
		return executeSayHiHTTPRequest(ctx, s.http, invocation.httpRequest)
	}
	var managed *managedCmd
	var cmd *exec.Cmd
	if invocation.managed != "" {
		var err error
		if managed, err = managedRuntimeCommand(ctx, invocation.managed, invocation.args...); err != nil {
			return sayHiExecutionResult{
				status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
			}
		}
		cmd = managed.Cmd
	} else {
		cmd = s.command(ctx, invocation.bin, invocation.args)
	}
	cmd.Dir = invocation.dir
	cmd.Env = append([]string(nil), invocation.env...)
	result := runCappedProcess(ctx, cmd, agentSayHiProcessTimeout, managed)
	return classifySayHiProcessResult(result, invocation.jsonResult)
}

func executeSayHiHTTPRequest(
	ctx context.Context,
	doer sayHiHTTPDoer,
	spec *sayHiHTTPRequest,
) sayHiExecutionResult {
	if doer == nil || spec == nil || spec.method == "" || spec.url == "" {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorSafeConfig,
		}
	}
	requestCtx, cancel := context.WithTimeout(ctx, agentSayHiProcessTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, spec.method, spec.url, bytes.NewReader(spec.body))
	if err != nil {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorSafeConfig,
		}
	}
	request.Header = spec.header.Clone()
	response, err := doer.Do(request)
	if err != nil {
		if errors.Is(requestCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return sayHiExecutionResult{
				status: wire.AgentSayHiStatusTimeout, errorCode: wire.AgentSayHiErrorDeadlineExceeded,
			}
		}
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
		}
	}
	if response == nil || response.Body == nil {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
		}
	}
	defer response.Body.Close()
	// 只读有限长度以便复用连接；正文无论成功失败都不解析、不记录、不上行。
	read, readErr := io.Copy(io.Discard, io.LimitReader(response.Body, agentSayHiMaxResponse+1))
	if readErr != nil || read > agentSayHiMaxResponse {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
		}
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return sayHiExecutionResult{status: wire.AgentSayHiStatusSucceeded}
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusNotLoggedIn, errorCode: wire.AgentSayHiErrorAgentNotLoggedIn,
		}
	case response.StatusCode == http.StatusTooManyRequests:
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusQuotaExhausted, errorCode: wire.AgentSayHiErrorQuotaExhausted,
		}
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed:
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnsupported, errorCode: wire.AgentSayHiErrorUnsafeCLIVersion,
		}
	case response.StatusCode >= 500:
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
		}
	default:
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusFailed, errorCode: wire.AgentSayHiErrorProcessFailed,
		}
	}
}

func classifySayHiProcessResult(result cappedProcResult, jsonResult bool) sayHiExecutionResult {
	if result.startErr != nil {
		var execErr *exec.Error
		if errors.Is(result.startErr, os.ErrNotExist) || errors.As(result.startErr, &execErr) {
			return sayHiExecutionResult{
				status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentNotInstalled,
			}
		}
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
		}
	}
	if result.timedOut {
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusTimeout, errorCode: wire.AgentSayHiErrorDeadlineExceeded,
		}
	}
	if result.exitCode == 0 {
		// Claude `--output-format json` 在未登录 / API 错误时退出码仍为 0，真值在 body 的 is_error：
		// 只看退出码会把「没问候到」谎报成 succeeded（reset 窗口用量未触发）。解析结构位判定真成功，
		// 失败则按 result/subtype 文本走同一关键词分类。只读 is_error/subtype/result 三个结构字段，
		// 绝不记录/上行模型正文。
		if jsonResult {
			if failed, diag := sayHiJSONResultError(result.stdout); failed {
				return classifySayHiFailureText(strings.ToLower(diag))
			}
		}
		return sayHiExecutionResult{status: wire.AgentSayHiStatusSucceeded}
	}

	// 非零退出：只在内存里按稳定关键词分类，原始输出随函数返回即丢弃，不进 response/log/audit。
	return classifySayHiFailureText(strings.ToLower(result.stdout + "\n" + result.stderr))
}

// sayHiJSONResultError 解析 Claude `--output-format json` 的单个结果对象，仅取 is_error/subtype/result
// 三个结构字段判定是否失败并回传供分类的诊断文本（不含也不返回模型正文；result 在错误路径是诸如
// "Not logged in · Please run /login" 的短诊断串）。解析不出可用 JSON 时保守按未失败对待，交回退出码语义。
func sayHiJSONResultError(stdout string) (failed bool, diag string) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return false, ""
	}
	var payload struct {
		IsError *bool  `json:"is_error"`
		Subtype string `json:"subtype"`
		Result  string `json:"result"`
	}
	if err := json.NewDecoder(strings.NewReader(trimmed)).Decode(&payload); err != nil {
		return false, ""
	}
	if payload.IsError == nil || !*payload.IsError {
		return false, ""
	}
	return true, payload.Result + " " + payload.Subtype
}

// classifySayHiFailureText 把已 lower 的诊断文本按稳定关键词映射到 say-hi 失败语义。
func classifySayHiFailureText(text string) sayHiExecutionResult {
	switch {
	case containsAny(text,
		"unknown option", "unknown flag", "unrecognized flag", "unrecognized option", "unrecognized argument",
		"unexpected argument", "no such option", "invalid option", "unknown feature"):
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnsupported, errorCode: wire.AgentSayHiErrorUnsafeCLIVersion,
		}
	case containsAny(text,
		"not logged in", "please login", "please log in", "authentication required", "unauthorized",
		"missing authentication", "sign in required", "not authenticated", "/login"):
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusNotLoggedIn, errorCode: wire.AgentSayHiErrorAgentNotLoggedIn,
		}
	case containsAny(text,
		"quota exhausted", "quota exceeded", "usage limit", "rate limit exceeded", "no credits", "credits remaining: 0"):
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusQuotaExhausted, errorCode: wire.AgentSayHiErrorQuotaExhausted,
		}
	case containsAny(text,
		"connection refused", "network is unreachable", "temporary failure", "service unavailable", "bad gateway"):
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusUnavailable, errorCode: wire.AgentSayHiErrorAgentUnavailable,
		}
	default:
		return sayHiExecutionResult{
			status: wire.AgentSayHiStatusFailed, errorCode: wire.AgentSayHiErrorProcessFailed,
		}
	}
}

func containsAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(value, candidate) {
			return true
		}
	}
	return false
}

func baseSayHiInvocation(tempDir string, spec AgentSpec, args []string) sayHiInvocation {
	return sayHiInvocation{
		bin: spec.Bin, args: append([]string(nil), args...), env: os.Environ(), dir: tempDir,
	}
}

func isolatedSayHiInvocation(tempDir string, spec AgentSpec, args []string) (sayHiInvocation, error) {
	home := filepath.Join(tempDir, "home")
	configHome := filepath.Join(home, ".config")
	dataHome := filepath.Join(home, ".local", "share")
	cacheHome := filepath.Join(home, ".cache")
	stateHome := filepath.Join(home, ".local", "state")
	appData := filepath.Join(home, "AppData", "Roaming")
	localAppData := filepath.Join(home, "AppData", "Local")
	for _, root := range []string{home, configHome, dataHome, cacheHome, stateHome, appData, localAppData} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return sayHiInvocation{}, err
		}
	}
	invocation := baseSayHiInvocation(tempDir, spec, args)
	// Provider subprocesses receive an allowlist, not the daemon's whole environment. This keeps
	// unrelated cloud/database/signing secrets out of a third-party CLI while preserving binary
	// lookup plus TLS/proxy/locale state. Provider auth/keyring variables are added per provider.
	invocation.env = sayHiBaseEnvironment()
	invocation.env = envWith(invocation.env, map[string]string{
		"HOME": home, "USERPROFILE": home,
		"XDG_CONFIG_HOME": configHome, "XDG_DATA_HOME": dataHome,
		"XDG_CACHE_HOME": cacheHome, "XDG_STATE_HOME": stateHome,
		"APPDATA": appData, "LOCALAPPDATA": localAppData,
	})
	return invocation, nil
}

func sayHiBaseEnvironment() []string {
	allowed := []string{
		"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ", "TERM",
		"TMPDIR", "TMP", "TEMP",
		// Test helper controls are inert in production (the provider binary never reads them).
		"KITE_SAY_HI_HELPER", "KITE_SAY_HI_HELPER_MODE", "KITE_SAY_HI_MARKER",
	}
	allowSet := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allowSet[strings.ToUpper(key)] = struct{}{}
	}
	out := make([]string, 0, len(allowed))
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if _, ok := allowSet[strings.ToUpper(key)]; ok {
			out = append(out, entry)
		}
	}
	return out
}

func inheritSayHiEnvironment(base []string, keys ...string) []string {
	values := make(map[string]string, len(keys))
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			values[key] = value
		}
	}
	return envWith(base, values)
}

func prepareCodexSayHi(tempDir string, spec AgentSpec) (sayHiInvocation, error) {
	codexHome := filepath.Join(tempDir, "codex-home")
	if err := os.Mkdir(codexHome, 0o700); err != nil {
		return sayHiInvocation{}, err
	}
	authPath, err := writeCodexSayHiAuth(codexHome)
	if err != nil {
		return sayHiInvocation{}, err
	}
	invocation, err := isolatedSayHiInvocation(tempDir, spec, []string{
		"exec", "--sandbox", "read-only", "--ephemeral", "--ignore-user-config", "--ignore-rules",
		"--disable", "hooks", "--disable", "plugins", "--disable", "remote_plugin",
		"--disable", "multi_agent", "--disable", "shell_tool", "--disable", "unified_exec",
		"--disable", "apps", "--disable", "browser_use", "--disable", "browser_use_external",
		"--disable", "computer_use", "--disable", "image_generation",
		"--skip-git-repo-check", "-C", tempDir, agentSayHiFixedPrompt,
	})
	if err != nil {
		return sayHiInvocation{}, err
	}
	invocation.env = envWithout(invocation.env, "OPENAI_API_KEY", "CODEX_ACCESS_TOKEN")
	invocation.env = envWith(invocation.env, map[string]string{"CODEX_HOME": codexHome})
	invocation.safeConfigPath = authPath
	return invocation, nil
}

func prepareQoderSayHi(tempDir string, spec AgentSpec) (sayHiInvocation, error) {
	qoderHome := filepath.Join(tempDir, "qoder-home")
	if err := os.Mkdir(qoderHome, 0o700); err != nil {
		return sayHiInvocation{}, err
	}
	invocation, err := isolatedSayHiInvocation(tempDir, spec, []string{
		"--print",
		"--output-format=json",
		"--tools=",
		"--permission-mode=dont_ask",
		"--strict-mcp-config",
		`--mcp-config={"mcpServers":{}}`,
		"--no-session-persistence",
		"--setting-sources", "",
		"--settings", `{"disableAllHooks":true}`,
		"--config-dir", qoderHome,
		"-w", tempDir,
		agentSayHiFixedPrompt,
	})
	if err != nil {
		return sayHiInvocation{}, err
	}
	invocation.env = envWith(invocation.env, map[string]string{
		"QODER_HOME": qoderHome, "QODER_CONFIG_DIR": qoderHome,
	})
	invocation.env = inheritSayHiEnvironment(invocation.env, "QODER_PERSONAL_ACCESS_TOKEN")
	return invocation, nil
}

type codexSayHiTokenSource struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
	AccountID   string `json:"account_id"`
}

type codexSayHiAuthSource struct {
	AuthMode string                 `json:"auth_mode"`
	APIKey   string                 `json:"OPENAI_API_KEY"`
	Tokens   *codexSayHiTokenSource `json:"tokens"`
}

func writeCodexSayHiAuth(destinationRoot string) (string, error) {
	sourcePath, err := codexAuthPath()
	if err != nil {
		return "", fmt.Errorf("%w: Codex auth path", errSayHiCredentialUnavailable)
	}
	var source codexSayHiAuthSource
	body, readErr := readRegularFileAtMost(sourcePath, agentSayHiMaxCredential)
	if readErr == nil {
		if err := json.Unmarshal(body, &source); err != nil {
			return "", fmt.Errorf("%w: malformed Codex auth", errSayHiCredentialUnavailable)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", fmt.Errorf("%w: unsafe Codex auth", errSayHiCredentialUnavailable)
	}
	if source.APIKey == "" {
		source.APIKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}

	mode := strings.ToLower(strings.TrimSpace(source.AuthMode))
	apiKeyAuth := func() (map[string]any, bool) {
		if !validSayHiSecret(source.APIKey) {
			return nil, false
		}
		return map[string]any{"auth_mode": "apikey", "OPENAI_API_KEY": source.APIKey}, true
	}
	chatGPTAuth := func() (map[string]any, bool) {
		if source.Tokens == nil || !validSayHiSecret(source.Tokens.IDToken) ||
			!validSayHiSecret(source.Tokens.AccessToken) || !validSayHiOptionalText(source.Tokens.AccountID, 512) {
			return nil, false
		}
		// Refresh tokens are rotating single-use credentials. The isolated run receives only the
		// current access/id/account tuple; an access token near expiry therefore fails harmlessly in
		// the temporary CODEX_HOME instead of advancing the user's real refresh chain.
		return map[string]any{
			"auth_mode": "chatgpt",
			"tokens": map[string]any{
				"id_token": source.Tokens.IDToken, "access_token": source.Tokens.AccessToken,
				"refresh_token": "", "account_id": emptyToNil(source.Tokens.AccountID),
			},
			"last_refresh": time.Now().UTC().Format(time.RFC3339Nano),
		}, true
	}

	var safe map[string]any
	var ok bool
	switch mode {
	case "apikey":
		safe, ok = apiKeyAuth()
	case "chatgpt":
		safe, ok = chatGPTAuth()
	case "":
		// Legacy files may omit auth_mode. Preserve their historical token-first selection, but
		// never cross-fallback when a current file explicitly selected an auth mode.
		if safe, ok = chatGPTAuth(); !ok {
			safe, ok = apiKeyAuth()
		}
	}
	if !ok {
		return "", errSayHiCredentialUnavailable
	}
	safeBody, err := json.Marshal(safe)
	if err != nil {
		return "", err
	}
	destination := filepath.Join(destinationRoot, "auth.json")
	if err := writePrivateFile(destination, safeBody); err != nil {
		return "", err
	}
	return destination, nil
}

func codexAuthPath() (string, error) {
	root := codexHomeDir(homeDir())
	if root == "" {
		return "", os.ErrNotExist
	}
	return filepath.Join(root, "auth.json"), nil
}

func stripJSONComments(body []byte) ([]byte, error) {
	out := append([]byte(nil), body...)
	inString := false
	escaped := false
	lineComment := false
	blockComment := false
	for i := 0; i < len(out); i++ {
		if lineComment {
			if out[i] == '\n' || out[i] == '\r' {
				lineComment = false
			} else {
				out[i] = ' '
			}
			continue
		}
		if blockComment {
			if i+1 < len(out) && out[i] == '*' && out[i+1] == '/' {
				out[i], out[i+1] = ' ', ' '
				i++
				blockComment = false
			} else if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
			continue
		}
		if inString {
			if escaped {
				escaped = false
			} else if out[i] == '\\' {
				escaped = true
			} else if out[i] == '"' {
				inString = false
			}
			continue
		}
		if out[i] == '"' {
			inString = true
			continue
		}
		if i+1 < len(out) && out[i] == '/' && out[i+1] == '/' {
			out[i], out[i+1] = ' ', ' '
			i++
			lineComment = true
			continue
		}
		if i+1 < len(out) && out[i] == '/' && out[i+1] == '*' {
			out[i], out[i+1] = ' ', ' '
			i++
			blockComment = true
		}
	}
	if blockComment || inString {
		return nil, fmt.Errorf("unterminated JSON token")
	}
	return out, nil
}

func validSayHiSecret(value string) bool {
	return value != "" && len(value) <= agentSayHiMaxToken && validSayHiOptionalText(value, agentSayHiMaxToken)
}

func validSayHiOptionalText(value string, maxLength int) bool {
	if len(value) > maxLength {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < 0x20 || value[index] == 0x7f {
			return false
		}
	}
	return true
}

func emptyToNil(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func readRegularFileAtMost(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > limit {
		return nil, fmt.Errorf("unsafe provider file")
	}
	file, err := os.Open(path) //nolint:gosec // provider 固定路径；Lstat 与 opened Stat 都拒绝非普通文件。
	if err != nil {
		return nil, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || openedInfo.Size() < 0 || openedInfo.Size() > limit ||
		!os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("unsafe provider file")
	}
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("unsafe provider file")
	}
	afterInfo, err := file.Stat()
	if err != nil || !os.SameFile(openedInfo, afterInfo) || afterInfo.Size() != openedInfo.Size() ||
		!afterInfo.ModTime().Equal(openedInfo.ModTime()) {
		return nil, fmt.Errorf("unsafe provider file")
	}
	return body, nil
}

func writePrivateFile(path string, body []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func envWith(base []string, values map[string]string) []string {
	out := append([]string(nil), base...)
	for key, value := range values {
		filtered := out[:0]
		for _, entry := range out {
			name, _, ok := strings.Cut(entry, "=")
			if !ok || !strings.EqualFold(name, key) {
				filtered = append(filtered, entry)
			}
		}
		out = append(filtered, key+"="+value)
	}
	return out
}

func envWithout(base []string, keys ...string) []string {
	remove := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		remove[strings.ToUpper(key)] = struct{}{}
	}
	out := make([]string, 0, len(base))
	for _, entry := range base {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			out = append(out, entry)
			continue
		}
		if _, excluded := remove[strings.ToUpper(name)]; !excluded {
			out = append(out, entry)
		}
	}
	return out
}
