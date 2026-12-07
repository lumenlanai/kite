package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type agentKeyRequest struct {
	Agent          string `json:"agent"`
	Intent         string `json:"intent,omitempty"`
	Reason         string `json:"reason,omitempty"`
	MachineID      string `json:"machineId,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

func agentKeyHash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func agentKeyCurrentTarget(answer ext.AgentKeyAnswer) agentKeyTarget {
	if answer.KeyVersion == nil || keyAccount(answer).State == "A0" {
		return agentKeyTarget{}
	}
	id := answer.KeyVersion.BindingID
	return agentKeyTarget{BindingID: &id, AuthSeq: answer.KeyVersion.VaultVersion}
}

func equalKeyVersion(a, b *wire.AgentKeyVersion) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

type agentKeyTarget struct {
	BindingID *string `json:"bindingId"`
	AuthSeq   uint64  `json:"authSeq"`
}

type agentKeyReceipt struct {
	Status     string `json:"status"`
	DecisionID string `json:"decisionId,omitempty"`
}

type agentKeyInvocation struct {
	Caller string
	Digest string
	Target agentKeyTarget
	Reply  agentKeyReceipt
}

type agentKeyRequestReply struct {
	Status     string `json:"status"`
	DecisionID string `json:"decisionId,omitempty"`
	State      any    `json:"state"`
}

// retryAgentKeyResult：accepted 只表示「重试请求已受理」（电脑收到并跑完了这一次读取），不表示领取成功。
// 领取失败时 accepted=true 并带具体失败码；请求本身没送达（离线、探测占线、超时）才是 accepted=false。
func retryAgentKeyResult(response wire.AgentRunOptionsResponse, refused string) map[string]any {
	if refused != "" {
		return map[string]any{"accepted": false, "coalesced": false, "code": refused}
	}
	out := map[string]any{"accepted": true, "coalesced": false}
	if response.Code != "" {
		out["code"] = response.Code
	}
	return out
}

const runtimeTicketTimeout = ext.RuntimeTicketTimeout

const runtimeReleaseFrameTimeout = ext.RuntimeReleaseFrameTimeout

const runtimeHTTPTimeout = ext.RuntimeHTTPTimeout

const runtimeCardLifetime = 24 * time.Hour

type agentKeyStopRequest struct {
	BindingID   string `json:"bindingId"`
	AuthSeq     uint64 `json:"authSeq"` // accepted from old pages, never used as authority
	OperationID string `json:"operationId"`
}
