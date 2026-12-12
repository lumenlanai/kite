package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

const (
	agentQuotaSuccessTTL    = 5 * time.Minute
	agentQuotaStaleMaxAge   = 30 * time.Minute
	agentQuotaForceCooldown = 30 * time.Second
	agentQuotaProbeTimeout  = 25 * time.Second
)

// quotaTransport 是 Codex app-server 只读探针所需的最小 stdio 面。生产复用 procTransport，
// 测试注入脚本 transport，借此锁死 RPC 顺序（initialize → initialized → account/rateLimits/read）。
type quotaTransport interface {
	Send([]byte) error
	Lines() <-chan []byte
	Close() error
}

type quotaTransportFactory func(ctx context.Context, bin string, args []string) (quotaTransport, error)

// agentQuotaProcessEnvironment 是结构化额度探针的完整子进程环境，不是在 daemon 环境上追加。
// HOME/config/keyring 路径保留以读取当前登录账号；网络与平台进程基础变量保证 CLI 可启动。
// 认证变量按 provider 单独开放，DATABASE_URL、云厂商密钥、relay HMAC 等无关 secret 不下传。
func agentQuotaProcessEnvironment(vendor string) []string {
	allowed := []string{
		"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC",
		"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME",
		"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
		"TMPDIR", "TMP", "TEMP", "TZ",
	}
	allowed = append(allowed, agentRows[strings.ToLower(strings.TrimSpace(vendor))].account.quotaProcessEnv...)
	allowSet := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allowSet[strings.ToUpper(key)] = struct{}{}
	}
	out := make([]string, 0, len(allowed)+4)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if _, ok := allowSet[strings.ToUpper(key)]; ok {
			out = append(out, entry)
		}
	}
	return envWith(out, map[string]string{
		"LANG": "C.UTF-8", "LANGUAGE": "C", "LC_ALL": "C.UTF-8", "LC_CTYPE": "C.UTF-8",
	})
}

// quotaProbeResult 只容纳对外白名单字段。provider 原始 JSON、账户、token、credits 等均不离开
// probeCodexAgentQuota 的栈帧。
type quotaProbeResult struct {
	status             wire.AgentQuotaStatus
	buckets            []wire.AgentQuotaBucket
	balances           []wire.AgentQuotaBalance
	accountFingerprint string
	accountLabel       string
	fetchedAtMs        int64
	stale              bool
	errorCode          string
	message            string
}

// agentQuotaProvider 是逐 CLI 的只读额度扩展点。只有经过 fixture 锁定、不会创建 agent turn 的
// provider 才能返回窗口；其它 vendor 必须显式注册 unsupported，而不是从会话 token 统计猜账户额度。
type agentQuotaProvider interface {
	Probe(context.Context, AgentSpec) quotaProbeResult
}

type agentQuotaProviderFunc func(context.Context, AgentSpec) quotaProbeResult

func (f agentQuotaProviderFunc) Probe(ctx context.Context, spec AgentSpec) quotaProbeResult {
	return f(ctx, spec)
}

type unsupportedAgentQuotaProvider struct {
	errorCode string
	message   string
}

func (p unsupportedAgentQuotaProvider) Probe(context.Context, AgentSpec) quotaProbeResult {
	return quotaFailure(wire.AgentQuotaStatusUnsupported, p.errorCode, p.message)
}

// quotaRPCMessage / quotaRPCError 是 app-server 一行消息的解码形态，与创作者运行共用 daemonext 那一份。
type quotaRPCError = daemonext.AgentRPCError

type quotaRPCMessage = daemonext.AgentRPCMessage

type codexRateLimitWindow struct {
	UsedPercent        *float64 `json:"usedPercent"`
	WindowDurationMins *int64   `json:"windowDurationMins"`
	ResetsAt           *int64   `json:"resetsAt"`
}

type codexRateLimitSnapshot struct {
	LimitID   *string               `json:"limitId"`
	LimitName *string               `json:"limitName"`
	Primary   *codexRateLimitWindow `json:"primary"`
	Secondary *codexRateLimitWindow `json:"secondary"`
}

type codexRateLimitsResult struct {
	AccountEmail        string                            `json:"accountEmail"`
	RateLimits          *codexRateLimitSnapshot           `json:"rateLimits"`
	RateLimitsByLimitID map[string]codexRateLimitSnapshot `json:"rateLimitsByLimitId"`
}

func maskedAgentAccountLabel(identity string) string {
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return ""
	}
	local, domain, hasDomain := strings.Cut(identity, "@")
	runes := []rune(local)
	if len(runes) == 0 {
		return ""
	}
	masked := string(runes[0]) + "***"
	if len(runes) > 1 {
		masked += string(runes[len(runes)-1])
	}
	if hasDomain && strings.TrimSpace(domain) != "" {
		return masked + "@" + strings.ToLower(strings.TrimSpace(domain))
	}
	return masked
}

func agentAccountFingerprint(vendor, identity string) string {
	vendor = strings.ToLower(strings.TrimSpace(vendor))
	identity = strings.ToLower(strings.TrimSpace(identity))
	if vendor == "" || identity == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("kite-account-v1\x00" + vendor + "\x00" + identity))
	return "v1_" + hex.EncodeToString(sum[:])
}

func sendQuotaRPC(transport quotaTransport, id int64, method string, params any) error {
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	return transport.Send(raw)
}

func sendQuotaRPCNotification(transport quotaTransport, method string, params any) error {
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	return transport.Send(raw)
}

var errQuotaProcessClosed = errors.New("codex quota app-server closed")

func waitQuotaRPC(ctx context.Context, lines <-chan []byte, wantID int64) (quotaRPCMessage, error) {
	for {
		select {
		case <-ctx.Done():
			return quotaRPCMessage{}, ctx.Err()
		case line, ok := <-lines:
			if !ok {
				return quotaRPCMessage{}, errQuotaProcessClosed
			}
			var message quotaRPCMessage
			if json.Unmarshal(line, &message) != nil {
				continue // stderr 不走本通道；无效 stdout/未知通知容错忽略，整体 timeout 兜底
			}
			var id int64
			if len(message.ID) == 0 || json.Unmarshal(message.ID, &id) != nil || id != wantID {
				continue // 忽略 notifications 与其它请求的响应
			}
			return message, nil
		}
	}
}

func quotaFailureForError(ctx context.Context, fallbackCode string, err error) quotaProbeResult {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return quotaFailure(wire.AgentQuotaStatusTimeout, "probe_timeout", "读取智能体额度超时")
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_canceled", "智能体额度读取已取消")
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, fallbackCode, "暂时无法读取 Codex 额度")
}

func quotaFailureForRPC(rpcErr *quotaRPCError) quotaProbeResult {
	if rpcErr == nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Codex 额度服务暂不可用")
	}
	message := strings.ToLower(rpcErr.Message)
	if rpcErr.Code == -32601 || strings.Contains(message, "method not found") || strings.Contains(message, "unknown method") {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "method_not_supported", "当前 Codex CLI 版本不支持额度读取")
	}
	for _, marker := range []string{"not logged in", "not authenticated", "unauthorized", "authentication required", "login required"} {
		if strings.Contains(message, marker) {
			return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Codex 尚未登录或当前认证方式不提供订阅额度")
		}
	}
	// 不透传 rpcErr.Message：上游错误可能含 email/token/内部 backend 文本。
	return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Codex 额度服务暂不可用")
}

func quotaFailure(status wire.AgentQuotaStatus, code, message string) quotaProbeResult {
	return quotaProbeResult{status: status, errorCode: code, message: message}
}

func normalizeCodexRateLimits(result codexRateLimitsResult) []wire.AgentQuotaBucket {
	keys := make([]string, 0, len(result.RateLimitsByLimitID))
	for key := range result.RateLimitsByLimitID {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	buckets := make([]wire.AgentQuotaBucket, 0, len(keys))
	for _, key := range keys {
		snapshot := result.RateLimitsByLimitID[key]
		if bucket, ok := normalizeCodexBucket(key, snapshot); ok {
			buckets = append(buckets, bucket)
		}
	}
	// 新版 multi-bucket 为空或全无窗口时，回落官方 backward-compatible 单 bucket 视图。
	if len(buckets) == 0 && result.RateLimits != nil {
		if bucket, ok := normalizeCodexBucket("", *result.RateLimits); ok {
			buckets = append(buckets, bucket)
		}
	}
	return buckets
}

func normalizeCodexBucket(key string, snapshot codexRateLimitSnapshot) (wire.AgentQuotaBucket, bool) {
	bucket := wire.AgentQuotaBucket{ID: safeQuotaLabel(key)}
	if snapshot.LimitID != nil && strings.TrimSpace(*snapshot.LimitID) != "" {
		bucket.ID = safeQuotaLabel(*snapshot.LimitID)
	}
	if snapshot.LimitName != nil {
		bucket.Name = safeQuotaLabel(*snapshot.LimitName)
	}
	if snapshot.Primary != nil {
		if window, ok := normalizeCodexWindow("primary", *snapshot.Primary); ok {
			bucket.Windows = append(bucket.Windows, window)
		}
	}
	if snapshot.Secondary != nil {
		if window, ok := normalizeCodexWindow("secondary", *snapshot.Secondary); ok {
			bucket.Windows = append(bucket.Windows, window)
		}
	}
	return bucket, len(bucket.Windows) > 0
}

func normalizeCodexWindow(source string, input codexRateLimitWindow) (wire.AgentQuotaWindow, bool) {
	// usedPercent 是 schema 唯一必填真值；字段缺失不能借 Go 零值冒充真实 0%。
	if input.UsedPercent == nil || math.IsNaN(*input.UsedPercent) || math.IsInf(*input.UsedPercent, 0) ||
		*input.UsedPercent < 0 || *input.UsedPercent > 100 {
		return wire.AgentQuotaWindow{}, false
	}
	window := wire.AgentQuotaWindow{Source: source, UsedPercent: *input.UsedPercent}
	if input.WindowDurationMins != nil && *input.WindowDurationMins > 0 {
		window.WindowDurationMins = *input.WindowDurationMins
	}
	if input.ResetsAt != nil && *input.ResetsAt > 0 {
		window.ResetsAt = *input.ResetsAt
	}
	return window, true
}

// safeQuotaLabel 给 provider 的展示名/limitId 一个小上界，避免异常响应扩张控制帧；它不接纳
// 账户字段，且不会把被截断原文写日志。
func safeQuotaLabel(value string) string {
	value = strings.TrimSpace(value)
	const maxRunes = 128
	if utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxRunes])
}

type quotaCacheEntry struct {
	result   quotaProbeResult
	storedAt time.Time
}

type quotaReadPolicy int

const (
	quotaReadAuto quotaReadPolicy = iota
	quotaReadCostly
	quotaReadManual
)

type quotaRecentEntry struct {
	result   quotaProbeResult
	storedAt time.Time
}

type quotaFlight struct {
	done   chan struct{}
	result quotaProbeResult
}

type agentQuotaService struct {
	cfg *Config
	// providers 覆盖 wire.SupportedVendors 全集；map 构造后生产只读，测试可在并发启动前替换 fake。
	providers map[string]agentQuotaProvider

	mu        sync.Mutex
	cache     map[string]quotaCacheEntry
	recent    map[string]quotaRecentEntry
	flights   map[string]*quotaFlight
	lastForce map[string]time.Time

	now           func() time.Time
	successTTL    time.Duration
	staleMaxAge   time.Duration
	forceCooldown time.Duration
	timeout       time.Duration
}

func newAgentQuotaService(cfg *Config) *agentQuotaService {
	service := &agentQuotaService{
		cfg:           cfg,
		providers:     defaultAgentQuotaProviders(),
		cache:         make(map[string]quotaCacheEntry),
		recent:        make(map[string]quotaRecentEntry),
		flights:       make(map[string]*quotaFlight),
		lastForce:     make(map[string]time.Time),
		now:           time.Now,
		successTTL:    agentQuotaSuccessTTL,
		staleMaxAge:   agentQuotaStaleMaxAge,
		forceCooldown: agentQuotaForceCooldown,
		timeout:       agentQuotaProbeTimeout,
	}
	return service
}

// defaultAgentQuotaProviders 是当前经过验证的 provider matrix：
//   - Codex：官方 app-server account/rateLimits/read，只读且不创建 thread/turn；
//   - Claude Code：safe-mode 隔离 TTY，只发送官方 /usage 与 /exit，严格解析显式 used/remaining；
//   - Kimi Code：确认当前模型是 managed:kimi-code 后，只读官方 OAuth file，GET 官方 /usages；
//   - Qoder：空工具/空 settings sources/禁 hooks 的隔离 TTY，只发送官方 /usage 与 /exit，严格解析 credits；
//   - Copilot：官方 server JSON-RPC account.getQuota，只读 quotaSnapshots 且不创建 session/turn；
//   - Grok：ACP 扩展方法 x.ai/billing，只读，需 grok.com 账号登录；只用 API 密钥时如实回 grok_login_required；
//   - OpenCode：stats 是本机历史成本，官方 account usage endpoint 尚未发布且存在 BYOK/Zen/Go 多计费；
//   - Trae：多 provider/BYOK，CLI 没有稳定的 Trae 账户 quota export 契约。
//   - CodeBuddy：当前官方 CLI 尚无稳定的结构化账户 quota export 契约。
//   - DeepSeek Harness：CLI 只有 headless 任务执行入口，不导出任何账户额度；绝不用会话 token
//     统计去估一个「额度」冒充事实。
//
// 后续接入某家只替换其 provider，wire/cache/relay 权限链保持不变。
func defaultAgentQuotaProviders() map[string]agentQuotaProvider {
	providers := make(map[string]agentQuotaProvider)
	for vendor, row := range agentRows {
		if row.account.quota != nil {
			providers[vendor] = row.account.quota
			continue
		}
		code := row.account.quotaUnsupported
		if code == "" {
			continue
		}
		var message string
		switch code {
		case "opencode_account_quota_not_exported":
			message = "OpenCode 仅导出本机历史成本，尚无稳定的统一账户额度接口"
		case "trae_account_quota_not_exported":
			message = "Trae CLI 暂无稳定的账户订阅额度导出契约"
		case "codebuddy_account_quota_not_exported":
			message = "CodeBuddy Code 暂无稳定的账户订阅额度导出契约"
		case "deepseek_account_quota_not_exported":
			message = "DeepSeek Harness 没有可读取的账户额度，用量请在 DeepSeek 开放平台查看"
		case "acp_account_quota_not_exported":
			message = "This agent does not report account quota"
		}
		providers[vendor] = unsupportedAgentQuotaProvider{errorCode: code, message: message}
	}
	return providers
}

// get 合并同 vendor 的并发读取。daemon 一次只对应一台机器，故 key=vendor 已等价于
// machine×vendor；relay/web 仍按 machine×vendor 缓存与展示。
func (s *agentQuotaService) get(ctx context.Context, request wire.AgentQuotaRequest) wire.AgentQuotaResponse {
	vendor := wire.VendorOf(strings.TrimSpace(request.Vendor))
	if vendor == "" {
		vendor = wire.VendorOf(strings.TrimSpace(request.Agent))
	}
	provider, ok := s.providers[vendor]
	if !ok || provider == nil {
		return quotaResponse(request, quotaFailure(
			wire.AgentQuotaStatusUnsupported, "vendor_unsupported", "当前智能体暂不支持结构化额度读取"), false)
	}
	key := vendor
	now := s.now()
	policy := agentRows[vendor].account.quotaReadPolicy
	if policy != quotaReadAuto {
		request.Force = request.Force && request.Trigger == "user"
	}

	s.mu.Lock()
	if policy == quotaReadManual && !request.Force {
		cached, found := s.cache[key]
		s.mu.Unlock()
		if age := now.Sub(cached.storedAt); found && age <= s.staleMaxAge {
			result := cloneQuotaResult(cached.result)
			if age > s.successTTL {
				result = quotaFailure(wire.AgentQuotaStatusUnavailable, "refresh_on_request", "Refresh quota on request")
				result.buckets = cloneQuotaBuckets(cached.result.buckets)
				result.balances = append([]wire.AgentQuotaBalance(nil), cached.result.balances...)
				result.fetchedAtMs = cached.result.fetchedAtMs
				result.stale = true
			}
			return quotaResponse(request, result, true)
		}
		return quotaResponse(request, quotaFailure(wire.AgentQuotaStatusUnavailable, "refresh_on_request", "Refresh quota on request"), false)
	}
	if flight := s.flights[key]; flight != nil {
		if request.Force {
			s.lastForce[key] = now
		}
		s.mu.Unlock()
		return s.waitFlight(ctx, request, flight)
	}
	if request.Force {
		if last := s.lastForce[key]; !last.IsZero() && now.Sub(last) < s.forceCooldown {
			if recent, ok := s.recent[key]; ok {
				result := cloneQuotaResult(recent.result)
				// A failed force may have retained the previous success as stale truth just before
				// its hard lifetime elapsed. The force cooldown must not extend that lifetime by
				// another window: once the underlying success is too old, return the same honest
				// failure without the obsolete account buckets.
				if result.status != wire.AgentQuotaStatusOK && (len(result.buckets) > 0 || len(result.balances) > 0) {
					cached, hasCached := s.cache[key]
					if !hasCached || s.staleMaxAge <= 0 || now.Sub(cached.storedAt) >= s.staleMaxAge {
						delete(s.cache, key)
						result.buckets, result.balances = nil, nil
						result.fetchedAtMs = 0
						result.stale = false
						s.recent[key] = quotaRecentEntry{result: cloneQuotaResult(result), storedAt: recent.storedAt}
					}
				}
				s.mu.Unlock()
				return quotaResponse(request, result, true)
			}
			if cached, ok := s.cache[key]; ok {
				result := cloneQuotaResult(cached.result)
				s.mu.Unlock()
				return quotaResponse(request, result, true)
			}
		}
		s.lastForce[key] = now
	} else if cached, ok := s.cache[key]; ok && now.Sub(cached.storedAt) < s.successTTL {
		result := cloneQuotaResult(cached.result)
		s.mu.Unlock()
		return quotaResponse(request, result, true)
	}
	if !request.Force && policy == quotaReadCostly {
		if recent, ok := s.recent[key]; ok && now.Sub(recent.storedAt) < s.successTTL {
			result := cloneQuotaResult(recent.result)
			if cached := s.cache[key]; result.stale && now.Sub(cached.storedAt) >= s.staleMaxAge {
				result.buckets, result.balances, result.fetchedAtMs, result.stale = nil, nil, 0, false
			}
			s.mu.Unlock()
			return quotaResponse(request, result, true)
		}
	}

	flight := &quotaFlight{done: make(chan struct{})}
	s.flights[key] = flight
	previous, hasPrevious := s.cache[key]
	s.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.timeout)
	spec := AgentSpec{Bin: vendor}
	if s.cfg != nil {
		spec = s.cfg.AgentSpecFor(vendor)
	}
	result := provider.Probe(probeCtx, spec)
	cancel()
	if !result.status.Valid() {
		result = quotaFailure(wire.AgentQuotaStatusUnavailable, "invalid_probe_status", "额度探针返回了无效状态")
	}
	if result.status != wire.AgentQuotaStatusOK {
		zap.L().Info("额度读取失败", zap.String("vendor", vendor), zap.String("errorCode", result.errorCode))
	}
	if result.status == wire.AgentQuotaStatusNotLoggedIn {
		// 身份已失效是账户边界：即使 provider bug 错带窗口，也不能让旧/无主账号真值
		// 穿过 service cache。只有后续一次真实成功才能重新建立可展示额度。
		result.buckets, result.balances = nil, nil
		result.fetchedAtMs = 0
		result.stale = false
		result.accountFingerprint = ""
		result.accountLabel = ""
	}
	completedAt := s.now()
	if result.status == wire.AgentQuotaStatusOK {
		result.fetchedAtMs = completedAt.UnixMilli()
		result.stale = false
	} else if hasPrevious && result.status != wire.AgentQuotaStatusNotLoggedIn &&
		s.staleMaxAge > 0 && completedAt.Sub(previous.storedAt) < s.staleMaxAge {
		// 失败不抹真值：状态仍如实是本次失败，窗口/采集时刻来自上次成功并显式 stale。
		result.buckets = cloneQuotaBuckets(previous.result.buckets)
		result.balances = append([]wire.AgentQuotaBalance(nil), previous.result.balances...)
		result.fetchedAtMs = previous.result.fetchedAtMs
		result.stale = true
	}

	s.mu.Lock()
	if result.status == wire.AgentQuotaStatusOK {
		s.cache[key] = quotaCacheEntry{result: cloneQuotaResult(result), storedAt: completedAt}
	} else if result.status == wire.AgentQuotaStatusNotLoggedIn ||
		(hasPrevious && (s.staleMaxAge <= 0 || completedAt.Sub(previous.storedAt) >= s.staleMaxAge)) {
		// 明确登出意味着账户身份已经失效；超过 stale 上限也不再保留旧账号真值。
		delete(s.cache, key)
	}
	s.recent[key] = quotaRecentEntry{result: cloneQuotaResult(result), storedAt: completedAt}
	flight.result = cloneQuotaResult(result)
	delete(s.flights, key)
	close(flight.done)
	s.mu.Unlock()
	return quotaResponse(request, result, false)
}

func (s *agentQuotaService) waitFlight(ctx context.Context, request wire.AgentQuotaRequest, flight *quotaFlight) wire.AgentQuotaResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-flight.done:
		return quotaResponse(request, cloneQuotaResult(flight.result), false)
	case <-ctx.Done():
		return quotaResponse(request, quotaFailureForError(ctx, "probe_canceled", ctx.Err()), false)
	}
}

func quotaResponse(request wire.AgentQuotaRequest, result quotaProbeResult, cached bool) wire.AgentQuotaResponse {
	return wire.AgentQuotaResponse{
		ReqID:              request.ReqID,
		SessionID:          request.SessionID,
		MachineID:          request.MachineID,
		Agent:              request.Agent,
		Vendor:             request.Vendor,
		Status:             result.status,
		FetchedAtMs:        result.fetchedAtMs,
		Cached:             cached,
		Stale:              result.stale,
		Buckets:            cloneQuotaBuckets(result.buckets),
		Balances:           append([]wire.AgentQuotaBalance(nil), result.balances...),
		AccountFingerprint: result.accountFingerprint,
		AccountLabel:       result.accountLabel,
		ErrorCode:          result.errorCode,
		Message:            result.message,
	}
}

func cloneQuotaResult(input quotaProbeResult) quotaProbeResult {
	input.buckets = cloneQuotaBuckets(input.buckets)
	input.balances = append([]wire.AgentQuotaBalance(nil), input.balances...)
	return input
}

func cloneQuotaBuckets(input []wire.AgentQuotaBucket) []wire.AgentQuotaBucket {
	if input == nil {
		return nil
	}
	output := make([]wire.AgentQuotaBucket, len(input))
	for i := range input {
		output[i] = input[i]
		output[i].Windows = append([]wire.AgentQuotaWindow(nil), input[i].Windows...)
	}
	return output
}
