package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	grokQuotaBucketID   = "grok_credits"
	grokQuotaWeeklyType = "USAGE_PERIOD_TYPE_WEEKLY"
	// ACP 扩展方法带下划线前缀（2026-12-11 真机核实：x.ai/billing 回 -32601，_x.ai/billing 正常）。
	grokQuotaMethod = "_x.ai/billing"
)

func openGrokQuotaTransport(ctx context.Context, bin string, args []string) (quotaTransport, error) {
	return newProcTransportWithEnv(ctx, bin, args, "", agentQuotaProcessEnvironment("grok"))
}

// grokQuotaOpen 是测试替换点：生产起 `grok agent stdio`，测试换成脚本 transport。
var grokQuotaOpen quotaTransportFactory = openGrokQuotaTransport

// grokCent 是 Grok 计费里的金额字段（美分），线上是数字；容忍字符串形态的数字。
type grokCent struct {
	val float64
	ok  bool
}

func (c *grokCent) UnmarshalJSON(raw []byte) error {
	var wrapper struct {
		Val json.RawMessage `json:"val"`
	}
	if json.Unmarshal(raw, &wrapper) != nil || len(wrapper.Val) == 0 {
		return nil
	}
	text := strings.Trim(strings.TrimSpace(string(wrapper.Val)), `"`)
	if v, err := strconv.ParseFloat(text, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
		c.val, c.ok = v, true
	}
	return nil
}

type grokUsagePeriod struct {
	Type  string `json:"type"`
	Start string `json:"start"`
	End   string `json:"end"`
}

type grokBillingConfig struct {
	CreditUsagePercent *float64         `json:"creditUsagePercent"`
	CurrentPeriod      *grokUsagePeriod `json:"currentPeriod"`
	BillingPeriodEnd   string           `json:"billingPeriodEnd"`
	MonthlyLimit       *grokCent        `json:"monthlyLimit"`
	Used               *grokCent        `json:"used"`
	PrepaidBalance     *grokCent        `json:"prepaidBalance"`
}

// grokBillingResponse 只声明用到的键。Grok 自带界面兼容 {"result":{…}} 的再包一层，这里同样先取 result。
type grokBillingResponse struct {
	Result           json.RawMessage    `json:"result"`
	SubscriptionTier string             `json:"subscription_tier"`
	Config           *grokBillingConfig `json:"config"`
}

// probeGrokAgentQuota 起 `grok agent stdio`，initialize 之后只调一次只读的 _x.ai/billing：
// 不创建会话、不发提示、不传 XAI_API_KEY、不读 Grok 的鉴权文件（由 Grok 进程自己读）。
func probeGrokAgentQuota(ctx context.Context, spec AgentSpec) quotaProbeResult {
	transport, err := grokQuotaOpen(ctx, spec.Bin, []string{"agent", "stdio"})
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) || errors.Is(err, exec.ErrNotFound) {
			return quotaFailure(wire.AgentQuotaStatusUnavailable, "cli_not_found", "Grok CLI not found on this computer")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_start_failed", "Cannot start the Grok quota probe")
	}
	defer func() { _ = transport.Close() }()

	if err := sendQuotaRPC(transport, 1, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "kite-daemon", "version": buildOptions.Version},
	}); err != nil {
		return quotaFailureForGrokError(ctx, "probe_write_failed", err)
	}
	initResponse, err := waitQuotaRPC(ctx, transport.Lines(), 1)
	if err != nil {
		return quotaFailureForGrokError(ctx, "probe_connect_failed", err)
	}
	if initResponse.Error != nil {
		return quotaFailureForGrokRPC(initResponse.Error)
	}
	var initialized struct {
		ProtocolVersion int64 `json:"protocolVersion"`
	}
	if len(initResponse.Result) == 0 || json.Unmarshal(initResponse.Result, &initialized) != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Grok returned an unrecognized handshake")
	}
	if initialized.ProtocolVersion != 1 {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "protocol_not_supported", "This Grok CLI protocol version is not supported")
	}

	if err := sendQuotaRPC(transport, 2, grokQuotaMethod, map[string]any{}); err != nil {
		return quotaFailureForGrokError(ctx, "probe_write_failed", err)
	}
	response, err := waitQuotaRPC(ctx, transport.Lines(), 2)
	if err != nil {
		return quotaFailureForGrokError(ctx, "probe_read_failed", err)
	}
	if response.Error != nil {
		return quotaFailureForGrokRPC(response.Error)
	}
	var billing grokBillingResponse
	if len(response.Result) == 0 || json.Unmarshal(response.Result, &billing) != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Grok returned unrecognized quota data")
	}
	if billing.Config == nil && len(billing.Result) > 0 {
		inner := billing.Result
		billing = grokBillingResponse{}
		if json.Unmarshal(inner, &billing) != nil {
			return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Grok returned unrecognized quota data")
		}
	}
	buckets, balances := normalizeGrokBilling(billing)
	if len(buckets) == 0 && len(balances) == 0 {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "quota_not_returned", "The Grok account returned no verifiable quota data")
	}
	return quotaProbeResult{status: wire.AgentQuotaStatusOK, buckets: buckets, balances: balances}
}

func quotaFailureForGrokError(ctx context.Context, fallbackCode string, err error) quotaProbeResult {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return quotaFailure(wire.AgentQuotaStatusTimeout, "probe_timeout", "Reading Grok quota timed out")
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_canceled", "Grok quota read was canceled")
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, fallbackCode, "Grok quota is temporarily unreadable")
}

func quotaFailureForGrokRPC(rpcErr *quotaRPCError) quotaProbeResult {
	if rpcErr == nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Grok quota service is unavailable")
	}
	message := strings.ToLower(rpcErr.Message)
	if rpcErr.Code == -32601 || strings.Contains(message, "method not found") {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "method_not_supported", "This Grok CLI version does not support quota reads")
	}
	for _, marker := range []string{"authentication required", "grok login", "requires auth"} {
		if strings.Contains(message, marker) {
			return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "grok_login_required", "Grok is not signed in with a grok.com account")
		}
	}
	// 不透传 rpcErr.Message：上游错误可能含账号或内部文本。
	return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Grok quota service is unavailable")
}

// normalizeGrokBilling 把 Grok 计费映射成 wire 的窗口与余额；读不到的项不补零、不估算。
func normalizeGrokBilling(resp grokBillingResponse) ([]wire.AgentQuotaBucket, []wire.AgentQuotaBalance) {
	cfg := resp.Config
	if cfg == nil {
		return nil, nil
	}
	var buckets []wire.AgentQuotaBucket
	if percent, ok := grokUsedPercent(cfg); ok {
		window := wire.AgentQuotaWindow{Source: "billing_period", UsedPercent: percent}
		end := cfg.BillingPeriodEnd
		if period := cfg.CurrentPeriod; period != nil {
			if period.End != "" {
				end = period.End
			}
			if period.Type == grokQuotaWeeklyType {
				window.Source, window.WindowDurationMins = "weekly", 10080
			} else if start, err1 := time.Parse(time.RFC3339, period.Start); err1 == nil {
				if stop, err2 := time.Parse(time.RFC3339, period.End); err2 == nil && stop.After(start) {
					window.WindowDurationMins = int64(math.Round(stop.Sub(start).Minutes()))
				}
			}
		}
		if at, err := time.Parse(time.RFC3339, end); err == nil {
			window.ResetsAt = at.Unix()
		}
		buckets = append(buckets, wire.AgentQuotaBucket{ID: grokQuotaBucketID, Name: safeQuotaLabel(resp.SubscriptionTier), Windows: []wire.AgentQuotaWindow{window}})
	}
	var balances []wire.AgentQuotaBalance
	if cfg.PrepaidBalance != nil && cfg.PrepaidBalance.ok && cfg.PrepaidBalance.val > 0 {
		cents := int64(math.Round(cfg.PrepaidBalance.val))
		balances = append(balances, wire.AgentQuotaBalance{Currency: "USD", Amount: fmt.Sprintf("%d.%02d", cents/100, cents%100)})
	}
	return buckets, balances
}

// grokUsedPercent 优先取 creditUsagePercent；没有时用 已用 / 月度上限。NaN/Inf 当作读不到，结果夹在 0–100。
func grokUsedPercent(cfg *grokBillingConfig) (float64, bool) {
	var percent float64
	switch {
	case cfg.CreditUsagePercent != nil:
		percent = *cfg.CreditUsagePercent
	case cfg.Used != nil && cfg.Used.ok && cfg.MonthlyLimit != nil && cfg.MonthlyLimit.ok && cfg.MonthlyLimit.val > 0:
		percent = cfg.Used.val / cfg.MonthlyLimit.val * 100
	default:
		return 0, false
	}
	if math.IsNaN(percent) || math.IsInf(percent, 0) {
		return 0, false
	}
	return min(100, max(0, percent)), true
}
