package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/lumenlanai/kite/wire"
)

const (
	kimiQuotaOfficialBaseURL    = "https://api.kimi.com/coding/v1"
	kimiQuotaConfigMaxBytes     = 1 << 20
	kimiQuotaCredentialMaxBytes = 64 << 10
	kimiQuotaResponseMaxBytes   = 256 << 10
	kimiQuotaTokenMaxBytes      = 16 << 10
)

type kimiQuotaHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type kimiQuotaProbeOptions struct {
	configPath           string
	credentialPath       string
	legacyConfigPath     string
	legacyCredentialPath string
	baseURL              string
	doer                 kimiQuotaHTTPDoer
	now                  func() time.Time
}

type kimiQuotaOAuthRef struct {
	Storage string `toml:"storage"`
	Key     string `toml:"key"`
}

type kimiQuotaProviderConfig struct {
	Type  string             `toml:"type"`
	OAuth *kimiQuotaOAuthRef `toml:"oauth"`
}

type kimiQuotaModelConfig struct {
	Provider string `toml:"provider"`
}

type kimiQuotaConfig struct {
	DefaultModel string                             `toml:"default_model"`
	Models       map[string]kimiQuotaModelConfig    `toml:"models"`
	Providers    map[string]kimiQuotaProviderConfig `toml:"providers"`
}

type kimiQuotaCredential struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	ExpiresAt    float64 `json:"expires_at"`
}

// probeKimiAgentQuota mirrors Kimi Code's official /usage implementation without starting an
// agent: resolve the currently selected managed:kimi-code model, read the OAuth access token from
// its documented credential file, then GET the fixed official managed-platform /usages endpoint.
// The credential is deliberately kept local to this stack frame and is never logged or returned.
func probeKimiAgentQuota(ctx context.Context, _ AgentSpec, provided *kimiQuotaProbeOptions) quotaProbeResult {
	options, failure := resolveKimiQuotaOptions(provided)
	if failure != nil {
		return *failure
	}

	credentialPath := options.credentialPath
	configBody, err := readKimiQuotaConfig(options.configPath)
	if errors.Is(err, os.ErrNotExist) && options.legacyConfigPath != "" && options.legacyCredentialPath != "" &&
		options.legacyConfigPath != options.configPath {
		// Next-generation Kimi Code owns the complete KIMI_CODE_HOME/~/.kimi-code data root. Only
		// when its config is absent may the older kimi-cli KIMI_SHARE_DIR/~/.kimi pair be consulted.
		// The fallback is an inseparable config+credential pair; a present current file (even BYOK or
		// malformed) always wins and must never be combined with stale auth from the other product.
		configBody, err = readKimiQuotaConfig(options.legacyConfigPath)
		credentialPath = options.legacyCredentialPath
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Kimi Code 尚未登录 managed 订阅账号")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "unsafe_config_file", "无法安全读取 Kimi Code 当前配置")
	}
	var config kimiQuotaConfig
	if err := toml.Unmarshal(configBody, &config); err != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_config", "Kimi Code 当前配置无法识别")
	}
	provider, managed := currentManagedKimiProvider(config)
	if !managed {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "kimi_managed_quota_only", "Kimi Code 仅能读取 managed 订阅额度，BYOK 不提供该额度接口")
	}
	if provider.OAuth == nil || strings.TrimSpace(provider.OAuth.Key) != "oauth/kimi-code" {
		return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Kimi Code managed 账号尚未完成 OAuth 登录")
	}
	storage := strings.ToLower(strings.TrimSpace(provider.OAuth.Storage))
	// Kite's read-only probe deliberately implements only Kimi's documented file backend. Treating
	// keyring as file-backed could pick up a stale JSON token that the selected config no longer uses.
	if storage != "" && storage != "file" {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "unsupported_credentials_storage", "Kimi Code OAuth 凭据存储方式暂不支持只读额度探针")
	}
	usageURL, trusted := kimiQuotaUsageURL(options.baseURL)
	if !trusted {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "kimi_untrusted_usage_origin", "Kimi Code 额度探针只向官方 managed 服务发送凭据")
	}

	credentialBody, err := readKimiQuotaCredential(credentialPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Kimi Code managed 账号尚未登录")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "unsafe_credentials_file", "无法安全读取 Kimi Code OAuth 凭据")
	}
	var credential kimiQuotaCredential
	if json.Unmarshal(credentialBody, &credential) != nil || !validKimiBearerToken(credential.AccessToken) ||
		math.IsNaN(credential.ExpiresAt) || math.IsInf(credential.ExpiresAt, 0) || credential.ExpiresAt < 0 {
		return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Kimi Code OAuth 凭据无效，请重新登录")
	}
	if credential.ExpiresAt > 0 && credential.ExpiresAt <= float64(options.now().Unix()) {
		// Kimi CLI can refresh here, but Kite must stay read-only. Never replicate refresh-token
		// rotation or mutate the shared credential file from an account-usage probe.
		if validKimiBearerToken(credential.RefreshToken) {
			return quotaFailure(wire.AgentQuotaStatusUnavailable, "credential_refresh_required",
				"Kimi Code 登录仍可续期；请先回到 Kimi Code 让它刷新凭据，额度随后自动更新")
		}
		return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Kimi Code OAuth 凭据已过期，请先在 Kimi Code 中重新登录")
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
	if err != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_request_failed", "无法构造 Kimi Code 额度请求")
	}
	request.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	request.Header.Set("Accept", "application/json")
	response, err := options.doer.Do(request)
	if err != nil {
		return quotaFailureForKimiHTTPError(ctx, err)
	}
	if response == nil || response.Body == nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Kimi Code 额度服务暂不可用")
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		// Continue below.
	case http.StatusUnauthorized:
		return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Kimi Code OAuth 登录已失效")
	case http.StatusForbidden:
		// A task worker's 403 is independent of this /usages request and is not evidence about
		// quota-probe authentication. If /usages itself returns 403, preserve the login boundary,
		// classify it only as temporarily unavailable, and never inspect or surface its body.
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_forbidden",
			"暂时无法读取 Kimi Code 额度，登录状态未受影响")
	case http.StatusNotFound:
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "kimi_usage_endpoint_not_available", "当前 Kimi Code managed 服务不提供额度读取")
	default:
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Kimi Code 额度服务暂不可用")
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, kimiQuotaResponseMaxBytes+1))
	if err != nil || len(body) > kimiQuotaResponseMaxBytes {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Kimi Code 返回了无法识别的额度数据")
	}
	var payload map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Kimi Code 返回了无法识别的额度数据")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Kimi Code 返回了无法识别的额度数据")
	}
	buckets := normalizeKimiQuotaPayload(payload, options.now())
	if len(buckets) == 0 {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "quota_not_returned", "当前 Kimi Code 账户未返回可用额度窗口")
	}
	return quotaProbeResult{status: wire.AgentQuotaStatusOK, buckets: buckets}
}

func resolveKimiQuotaOptions(provided *kimiQuotaProbeOptions) (kimiQuotaProbeOptions, *quotaProbeResult) {
	options := kimiQuotaProbeOptions{}
	if provided != nil {
		options = *provided
	}
	if options.configPath == "" || options.credentialPath == "" {
		codeDir, err := kimiQuotaCodeDir()
		if err != nil || codeDir == "" {
			failure := quotaFailure(wire.AgentQuotaStatusUnavailable, "share_path_unavailable", "无法定位 Kimi Code 当前配置与 OAuth 凭据")
			return options, &failure
		}
		if options.configPath == "" {
			options.configPath = filepath.Join(codeDir, "config.toml")
		}
		if options.credentialPath == "" {
			options.credentialPath = filepath.Join(codeDir, "credentials", "kimi-code.json")
		}
		legacyDir, legacyErr := kimiQuotaLegacyShareDir()
		if legacyErr != nil {
			failure := quotaFailure(wire.AgentQuotaStatusUnavailable, "config_path_unavailable", "无法定位旧版 kimi-cli 兼容配置")
			return options, &failure
		}
		if legacyDir != "" {
			options.legacyConfigPath = filepath.Join(legacyDir, "config.toml")
			options.legacyCredentialPath = filepath.Join(legacyDir, "credentials", "kimi-code.json")
		}
	}
	if options.configPath == "" {
		failure := quotaFailure(wire.AgentQuotaStatusUnavailable, "config_path_unavailable", "无法定位 Kimi Code 当前配置")
		return options, &failure
	}
	if options.baseURL == "" {
		options.baseURL = os.Getenv("KIMI_CODE_BASE_URL")
		if options.baseURL == "" {
			options.baseURL = kimiQuotaOfficialBaseURL
		}
	}
	if options.doer == nil {
		options.doer = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if options.now == nil {
		options.now = time.Now
	}
	return options, nil
}

func kimiQuotaCodeDir() (string, error) {
	if root := strings.TrimSpace(os.Getenv("KIMI_CODE_HOME")); root != "" {
		return root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if home == "" {
		return "", nil
	}
	return filepath.Join(home, ".kimi-code"), nil
}

func kimiQuotaLegacyShareDir() (string, error) {
	if root := strings.TrimSpace(os.Getenv("KIMI_SHARE_DIR")); root != "" {
		return root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if home == "" {
		return "", nil
	}
	return filepath.Join(home, ".kimi"), nil
}

func currentManagedKimiProvider(config kimiQuotaConfig) (kimiQuotaProviderConfig, bool) {
	modelKey := strings.TrimSpace(config.DefaultModel)
	model, ok := config.Models[modelKey]
	if !ok || strings.TrimSpace(model.Provider) != "managed:kimi-code" {
		return kimiQuotaProviderConfig{}, false
	}
	provider, ok := config.Providers["managed:kimi-code"]
	if !ok || strings.TrimSpace(provider.Type) != "kimi" {
		return kimiQuotaProviderConfig{}, false
	}
	return provider, true
}

func kimiQuotaUsageURL(base string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Host, "api.kimi.com") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.TrimRight(parsed.EscapedPath(), "/") != "/coding/v1" {
		return "", false
	}
	return kimiQuotaOfficialBaseURL + "/usages", true
}

func validKimiBearerToken(token string) bool {
	if len(token) == 0 || len(token) > kimiQuotaTokenMaxBytes {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return false
		}
	}
	return true
}

func readKimiQuotaCredential(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !safeKimiQuotaCredentialInfo(info) {
		return nil, fmt.Errorf("unsafe Kimi credential file")
	}
	file, err := os.Open(path) //nolint:gosec // fixed KIMI share credential path; identity is rechecked after open.
	if err != nil {
		return nil, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !safeKimiQuotaCredentialInfo(openedInfo) || !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("unsafe Kimi credential file")
	}
	body, err := io.ReadAll(io.LimitReader(file, kimiQuotaCredentialMaxBytes+1))
	if err != nil || len(body) == 0 || len(body) > kimiQuotaCredentialMaxBytes {
		return nil, fmt.Errorf("unsafe Kimi credential file")
	}
	afterInfo, err := file.Stat()
	if err != nil || !os.SameFile(openedInfo, afterInfo) || afterInfo.Size() != openedInfo.Size() ||
		!afterInfo.ModTime().Equal(openedInfo.ModTime()) || !safeKimiQuotaCredentialInfo(afterInfo) {
		return nil, fmt.Errorf("unsafe Kimi credential file")
	}
	return body, nil
}

func readKimiQuotaConfig(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > kimiQuotaConfigMaxBytes {
		return nil, fmt.Errorf("unsafe Kimi config file")
	}
	file, err := os.Open(path) //nolint:gosec // fixed Kimi share/legacy config path; identity is rechecked after open.
	if err != nil {
		return nil, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || openedInfo.Size() < 0 || openedInfo.Size() > kimiQuotaConfigMaxBytes || !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("unsafe Kimi config file")
	}
	body, err := io.ReadAll(io.LimitReader(file, kimiQuotaConfigMaxBytes+1))
	if err != nil || len(body) > kimiQuotaConfigMaxBytes {
		return nil, fmt.Errorf("unsafe Kimi config file")
	}
	afterInfo, err := file.Stat()
	if err != nil || !os.SameFile(openedInfo, afterInfo) || afterInfo.Size() != openedInfo.Size() || !afterInfo.ModTime().Equal(openedInfo.ModTime()) {
		return nil, fmt.Errorf("unsafe Kimi config file")
	}
	return body, nil
}

func normalizeKimiQuotaPayload(payload map[string]any, now time.Time) []wire.AgentQuotaBucket {
	windows := make([]wire.AgentQuotaWindow, 0, 3)
	if usage, ok := kimiQuotaMap(payload["usage"]); ok {
		if window, ok := normalizeKimiQuotaWindow(usage, nil, "weekly_limit", 7*24*60, now); ok {
			windows = append(windows, window)
		}
	}
	if rawLimits, ok := payload["limits"].([]any); ok {
		for index, raw := range rawLimits {
			item, ok := kimiQuotaMap(raw)
			if !ok {
				continue
			}
			detail, ok := kimiQuotaMap(item["detail"])
			if !ok {
				detail = item
			}
			windowConfig, _ := kimiQuotaMap(item["window"])
			duration := kimiQuotaDurationMins(windowConfig, item, detail)
			source := kimiQuotaWindowSource(duration, index)
			if window, ok := normalizeKimiQuotaWindow(detail, item, source, duration, now); ok {
				windows = append(windows, window)
			}
		}
	}
	if len(windows) == 0 {
		return nil
	}
	return []wire.AgentQuotaBucket{{ID: "kimi-code", Name: "Kimi Code", Windows: windows}}
}

func normalizeKimiQuotaWindow(detail, outer map[string]any, source string, duration int64, now time.Time) (wire.AgentQuotaWindow, bool) {
	limit, ok := kimiQuotaInt(detail["limit"])
	if !ok || limit <= 0 {
		return wire.AgentQuotaWindow{}, false
	}
	used, usedOK := kimiQuotaInt(detail["used"])
	if !usedOK {
		remaining, remainingOK := kimiQuotaInt(detail["remaining"])
		if !remainingOK || remaining < 0 || remaining > limit {
			return wire.AgentQuotaWindow{}, false
		}
		used = limit - remaining
	}
	if used < 0 || used > limit {
		return wire.AgentQuotaWindow{}, false
	}
	window := wire.AgentQuotaWindow{
		Source: source, WindowDurationMins: duration,
		UsedPercent: math.Round(float64(used)/float64(limit)*100*1_000_000) / 1_000_000,
	}
	if reset, ok := kimiQuotaResetAt(detail, now); ok {
		window.ResetsAt = reset
	} else if outer != nil {
		if reset, ok := kimiQuotaResetAt(outer, now); ok {
			window.ResetsAt = reset
		}
	}
	return window, true
}

func kimiQuotaMap(value any) (map[string]any, bool) {
	valueMap, ok := value.(map[string]any)
	return valueMap, ok
}

func kimiQuotaInt(value any) (int64, bool) {
	switch typed := value.(type) {
	case json.Number:
		parsed, err := strconv.ParseInt(string(typed), 10, 64)
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed, err == nil
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || typed != math.Trunc(typed) || typed < math.MinInt64 || typed > math.MaxInt64 {
			return 0, false
		}
		return int64(typed), true
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	default:
		return 0, false
	}
}

func kimiQuotaDurationMins(maps ...map[string]any) int64 {
	for _, values := range maps {
		if values == nil {
			continue
		}
		duration, ok := kimiQuotaInt(values["duration"])
		if !ok || duration <= 0 {
			continue
		}
		unit := strings.ToUpper(strings.TrimSpace(fmt.Sprint(values["timeUnit"])))
		switch {
		case strings.Contains(unit, "MINUTE"):
			return duration
		case strings.Contains(unit, "HOUR") && duration <= math.MaxInt64/60:
			return duration * 60
		case strings.Contains(unit, "DAY") && duration <= math.MaxInt64/(24*60):
			return duration * 24 * 60
		case strings.Contains(unit, "SECOND") && duration%60 == 0:
			return duration / 60
		}
	}
	return 0
}

func kimiQuotaWindowSource(duration int64, index int) string {
	switch duration {
	case 5 * 60:
		return "5h_limit"
	case 7 * 24 * 60:
		return "weekly_limit"
	}
	if duration > 0 && duration%60 == 0 {
		return strconv.FormatInt(duration/60, 10) + "h_limit"
	}
	return "limit_" + strconv.Itoa(index+1)
}

func kimiQuotaResetAt(values map[string]any, now time.Time) (int64, bool) {
	for _, key := range []string{"reset_at", "resetAt", "reset_time", "resetTime"} {
		value, ok := values[key]
		if !ok {
			continue
		}
		if unix, ok := kimiQuotaInt(value); ok {
			if unix > 1_000_000_000_000 {
				unix /= 1000
			}
			return unix, unix > 0
		}
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(fmt.Sprint(value))); err == nil {
			return parsed.Unix(), true
		}
	}
	for _, key := range []string{"reset_in", "resetIn", "ttl"} {
		if seconds, ok := kimiQuotaInt(values[key]); ok && seconds > 0 {
			nowUnix := now.Unix()
			if nowUnix >= 0 && seconds <= math.MaxInt64-nowUnix {
				return nowUnix + seconds, true
			}
		}
	}
	return 0, false
}

func quotaFailureForKimiHTTPError(ctx context.Context, err error) quotaProbeResult {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return quotaFailure(wire.AgentQuotaStatusTimeout, "probe_timeout", "读取 Kimi Code 额度超时")
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_canceled", "Kimi Code 额度读取已取消")
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Kimi Code 额度服务暂不可用")
}
