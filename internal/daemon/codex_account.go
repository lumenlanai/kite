package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

func openCodexQuotaTransport(ctx context.Context, bin string, args []string) (quotaTransport, error) {
	return newProcTransportWithEnv(ctx, bin, args, "", agentQuotaProcessEnvironment("codex"))
}

// probeCodexAgentAccount 使用官方 account/read；它不读取额度、不创建 thread/turn，也不刷新 token。
func probeCodexAgentAccount(ctx context.Context, spec AgentSpec, open quotaTransportFactory) agentAccountResult {
	if open == nil {
		open = openCodexQuotaTransport
	}
	transport, err := open(ctx, spec.Bin, []string{"app-server", "--stdio"})
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) || errors.Is(err, exec.ErrNotFound) {
			return accountFailure(wire.AgentAccountStatusUnavailable, "cli_not_found", "本机未找到 Codex CLI")
		}
		return accountFailure(wire.AgentAccountStatusUnavailable, "probe_start_failed", "无法启动 Codex 账号探针")
	}
	defer func() { _ = transport.Close() }()

	if err := sendQuotaRPC(transport, 1, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "kite-daemon", "version": buildOptions.Version},
		"capabilities": map[string]any{"experimentalApi": true},
	}); err != nil {
		return accountFailureForError(ctx, "probe_write_failed", err)
	}
	initResponse, err := waitQuotaRPC(ctx, transport.Lines(), 1)
	if err != nil {
		return accountFailureForError(ctx, "probe_initialize_failed", err)
	}
	if initResponse.Error != nil {
		return accountFailureForRPC(initResponse.Error)
	}
	if err := sendQuotaRPCNotification(transport, "initialized", map[string]any{}); err != nil {
		return accountFailureForError(ctx, "probe_write_failed", err)
	}
	if err := sendQuotaRPC(transport, 2, "account/read", map[string]any{"refreshToken": false}); err != nil {
		return accountFailureForError(ctx, "probe_write_failed", err)
	}
	response, err := waitQuotaRPC(ctx, transport.Lines(), 2)
	if err != nil {
		return accountFailureForError(ctx, "probe_read_failed", err)
	}
	if response.Error != nil {
		return accountFailureForRPC(response.Error)
	}
	var result codexAccountReadResult
	if len(response.Result) == 0 || json.Unmarshal(response.Result, &result) != nil {
		return accountFailure(wire.AgentAccountStatusUnavailable, "malformed_response", "Codex 返回了无法识别的账号数据")
	}
	if len(result.Account) == 0 || string(result.Account) == "null" {
		if result.RequiresOpenAIAuth {
			return accountFailure(wire.AgentAccountStatusNotLoggedIn, "not_logged_in", "Codex 尚未登录")
		}
		return agentAccountResult{status: wire.AgentAccountStatusDetected, scopeConfidence: "machine"}
	}
	var identity codexAccountIdentity
	if json.Unmarshal(result.Account, &identity) != nil || strings.TrimSpace(identity.Type) == "" {
		return accountFailure(wire.AgentAccountStatusUnavailable, "malformed_response", "Codex 返回了无法识别的账号数据")
	}
	if identity.Email != nil && strings.TrimSpace(*identity.Email) != "" {
		return agentAccountResult{
			identityType: identity.Type, planType: identity.PlanType,
			status:             wire.AgentAccountStatusDetected,
			accountFingerprint: agentAccountFingerprint("codex", *identity.Email),
			accountLabel:       maskedAgentAccountLabel(*identity.Email), scopeConfidence: "verified",
		}
	}
	// API key / Bedrock 等认证形态没有可安全合并的账号标识；确认可用，但必须按机器隔离。
	return agentAccountResult{status: wire.AgentAccountStatusDetected, scopeConfidence: "machine", identityType: identity.Type, planType: identity.PlanType}
}

// probeCodexAgentQuota 启动一条独立、短命、只读 Codex app-server。它不构造 CodexSession，
// 因为后者在 initialize 响应后会自动 thread/start；这里 initialize 成功后只允许读取账户额度。
func probeCodexAgentQuota(ctx context.Context, spec AgentSpec, open quotaTransportFactory) quotaProbeResult {
	if open == nil {
		open = openCodexQuotaTransport
	}
	// 额度属于 Codex 当前默认登录账号。会话 ExtraArgs 可能含 --profile/--model/--sandbox 等
	// agent 运行参数；它们既不属于 app-server 子命令参数，也可能把额度切到另一个配置身份，
	// 因而 quota 探针只复用用户配置的 bin，不透传 ExtraArgs。
	args := []string{"app-server", "--stdio"}
	transport, err := open(ctx, spec.Bin, args)
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) || errors.Is(err, exec.ErrNotFound) {
			return quotaFailure(wire.AgentQuotaStatusUnavailable, "cli_not_found", "本机未找到 Codex CLI")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_start_failed", "无法启动 Codex 额度探针")
	}
	defer func() { _ = transport.Close() }()

	if err := sendQuotaRPC(transport, 1, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "kite-daemon",
			"version": buildOptions.Version,
		},
		"capabilities": map[string]any{"experimentalApi": true},
	}); err != nil {
		return quotaFailureForError(ctx, "probe_write_failed", err)
	}
	initResponse, err := waitQuotaRPC(ctx, transport.Lines(), 1)
	if err != nil {
		return quotaFailureForError(ctx, "probe_initialize_failed", err)
	}
	if initResponse.Error != nil {
		return quotaFailureForRPC(initResponse.Error)
	}
	// Codex app-server 的完整握手要求 initialize response 后由 client 发送无 id 的
	// initialized notification；在此之前调用 rateLimits/read 会被官方服务拒绝为 Not initialized。
	if err := sendQuotaRPCNotification(transport, "initialized", map[string]any{}); err != nil {
		return quotaFailureForError(ctx, "probe_write_failed", err)
	}

	if err := sendQuotaRPC(transport, 2, "account/rateLimits/read", nil); err != nil {
		return quotaFailureForError(ctx, "probe_write_failed", err)
	}
	response, err := waitQuotaRPC(ctx, transport.Lines(), 2)
	if err != nil {
		return quotaFailureForError(ctx, "probe_read_failed", err)
	}
	if response.Error != nil {
		return quotaFailureForRPC(response.Error)
	}

	var result codexRateLimitsResult
	if len(response.Result) == 0 || json.Unmarshal(response.Result, &result) != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Codex 返回了无法识别的额度数据")
	}
	buckets := normalizeCodexRateLimits(result)
	if len(buckets) == 0 {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "quota_not_returned", "当前 Codex 账户未返回额度窗口")
	}
	return quotaProbeResult{
		status: wire.AgentQuotaStatusOK, buckets: buckets,
		accountFingerprint: agentAccountFingerprint("codex", result.AccountEmail),
		accountLabel:       maskedAgentAccountLabel(result.AccountEmail),
	}
}

func probeCodexAccountForRow(ctx context.Context, spec AgentSpec) agentAccountResult {
	return probeCodexAgentAccount(ctx, spec, openCodexQuotaTransport)
}
