package daemon

import (
	"context"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

func probeClaudeAgentAccount() agentAccountResult {
	for _, path := range claudeStateFiles(homeDir()) {
		state, ok := readClaudeAccountState(path)
		if !ok {
			continue
		}
		identity := strings.TrimSpace(state.OAuthAccount.AccountUUID)
		if identity == "" {
			identity = strings.ToLower(strings.TrimSpace(state.OAuthAccount.EmailAddress))
		}
		return agentAccountResult{
			status:             wire.AgentAccountStatusDetected,
			accountFingerprint: agentAccountFingerprint("claude-code", identity),
			accountLabel:       maskedAgentAccountLabel(state.OAuthAccount.EmailAddress), scopeConfidence: "verified",
		}
	}
	login := probeVendorLogin("claude-code", "")
	if !login.loggedIn {
		return accountFailure(wire.AgentAccountStatusNotLoggedIn, "not_logged_in", "Claude Code 尚未登录")
	}
	return agentAccountResult{status: wire.AgentAccountStatusDetected, scopeConfidence: "machine"}
}

func probeClaudeAgentQuota(ctx context.Context, spec AgentSpec, open quotaPTYFactory) quotaProbeResult {
	return probeTTYAgentQuota(ctx, spec, quotaTTYContract{
		agent:  "claude-code",
		vendor: "Claude Code", readyMarkers: []string{"claude code"},
		prepare: prepareClaudeQuotaPTY,
		parse:   parseClaudeQuotaScreen,
	}, open)
}

func probeClaudeAccountForRow(context.Context, AgentSpec) agentAccountResult {
	return probeClaudeAgentAccount()
}
