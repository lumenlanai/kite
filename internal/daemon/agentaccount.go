package daemon

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

type agentAccountResult struct {
	identityType       string
	planType           string
	status             wire.AgentAccountStatus
	accountFingerprint string
	accountLabel       string
	scopeConfidence    string
	errorCode          string
	message            string
}

type codexAccountReadResult struct {
	Account            json.RawMessage `json:"account"`
	RequiresOpenAIAuth bool            `json:"requiresOpenaiAuth"`
}

type codexAccountIdentity struct {
	Type     string  `json:"type"`
	PlanType string  `json:"planType"`
	Email    *string `json:"email"`
}

type claudeAccountState struct {
	OAuthAccount struct {
		AccountUUID  string `json:"accountUuid"`
		EmailAddress string `json:"emailAddress"`
	} `json:"oauthAccount"`
}

func readClaudeAccountState(path string) (claudeAccountState, bool) {
	f, err := os.Open(path)
	if err != nil {
		return claudeAccountState{}, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return claudeAccountState{}, false
	}
	var state claudeAccountState
	if json.Unmarshal(raw, &state) != nil {
		return claudeAccountState{}, false
	}
	return state, strings.TrimSpace(state.OAuthAccount.AccountUUID) != "" ||
		strings.TrimSpace(state.OAuthAccount.EmailAddress) != ""
}

func accountFailure(status wire.AgentAccountStatus, code, message string) agentAccountResult {
	return agentAccountResult{status: status, errorCode: code, message: message}
}

func accountFailureForError(ctx context.Context, code string, err error) agentAccountResult {
	quota := quotaFailureForError(ctx, code, err)
	status := wire.AgentAccountStatusUnavailable
	if quota.status == wire.AgentQuotaStatusNotLoggedIn {
		status = wire.AgentAccountStatusNotLoggedIn
	}
	return accountFailure(status, quota.errorCode, quota.message)
}

func accountFailureForRPC(rpcErr *quotaRPCError) agentAccountResult {
	quota := quotaFailureForRPC(rpcErr)
	status := wire.AgentAccountStatusUnavailable
	switch quota.status {
	case wire.AgentQuotaStatusUnsupported:
		status = wire.AgentAccountStatusUnsupported
	case wire.AgentQuotaStatusNotLoggedIn:
		status = wire.AgentAccountStatusNotLoggedIn
	}
	return accountFailure(status, quota.errorCode, quota.message)
}

func (s *agentQuotaService) getAccount(ctx context.Context, request wire.AgentAccountRequest) wire.AgentAccountResponse {
	vendor := wire.VendorOf(strings.TrimSpace(request.Vendor))
	if vendor == "" {
		vendor = wire.VendorOf(strings.TrimSpace(request.Agent))
	}
	spec := AgentSpec{Bin: vendor}
	if s != nil && s.cfg != nil {
		spec = s.cfg.AgentSpecFor(vendor)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, agentQuotaProbeTimeout)
	defer cancel()
	var result agentAccountResult
	if probe := accountProbeFor(vendor); probe != nil {
		result = probe(probeCtx, spec)
	} else {
		// 这些 CLI 没有稳定的跨机器账号标识。仍给用户一个可配置的机器局部执行身份，
		// 严格按 machine×agent 隔离，不把同 vendor 猜成同账号。
		result = agentAccountResult{status: wire.AgentAccountStatusDetected, scopeConfidence: "machine"}
	}
	if !result.status.Valid() {
		result = accountFailure(wire.AgentAccountStatusUnavailable, "invalid_probe_status", "账号探针返回了无效状态")
	}
	return wire.AgentAccountResponse{
		ReqID: request.ReqID, MachineID: request.MachineID, Agent: request.Agent, Vendor: request.Vendor,
		Status: result.status, AccountFingerprint: result.accountFingerprint, AccountLabel: result.accountLabel,
		ScopeConfidence: result.scopeConfidence, ErrorCode: result.errorCode, Message: result.message,
	}
}
