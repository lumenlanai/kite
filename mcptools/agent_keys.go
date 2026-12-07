package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	RequestAgentKey       = "kite_request_agent_key"
	GetAgentKeyStatus     = "kite_get_agent_key_status"
	RetryAgentKey         = "kite_retry_agent_key"
	StopAgentKey          = "kite_stop_agent_key"
	EventAgentKeyDecision = "agent_key.decision"
	EventAgentKeyState    = "agent_key.state"
)

func IsAgentKey(name string) bool {
	return name == RequestAgentKey || name == GetAgentKeyStatus || name == RetryAgentKey || name == StopAgentKey
}
func AgentKeyTools() []Tool {
	agent := map[string]any{"type": "string", "description": "Runtime agent name; currently deepseek. Other agents return unsupported without creating a card."}
	key := map[string]any{"type": "string", "maxLength": 160}
	object := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	return ArgumentTools([]Tool{
		{Name: RequestAgentKey, Description: "Ask the user to set up or replace the shared DeepSeek runtime key " + agenttext.T(agenttext.ZH, "eco.agent_key.form", nil) + ". Returns pending with decisionId, or terminal already_set/not_set/unsupported with current state and no card. Never ask for or return a key value. Read get_agent_key_status first; poll get_decision after every wait. Declined/expired/superseded never automatically create another card. Optional keys replay the original operation before deriving a new target.", Annotations: Mutating(), InputSchema: object(map[string]any{"agent": agent, "intent": map[string]any{"type": "string", "enum": []string{"setup", "replace"}}, "reason": map[string]any{"type": "string", "maxLength": 2000}, "idempotencyKey": key}, "agent", "intent")},
		{Name: GetAgentKeyStatus, Description: "Read runtime key binding, permitted operations and per-machine result codes. Metadata only; never returns a key. Authoritative after events or a completed/superseded decision.", Annotations: ReadOnly(), InputSchema: object(map[string]any{"agent": agent}, "agent")},
		{Name: RetryAgentKey, Description: "Retry runtime key acquisition and model probing on an owned computer. Calls within 30 seconds coalesce. accepted=true means the retry request was accepted and run on the computer, not that the key was acquired; when acquisition failed the result carries the specific failure code in code. accepted=false (with code) only when the request itself could not be delivered, e.g. the computer is offline. Returns accepted/coalesced/code; no user decision or key value.", Annotations: Mutating(), InputSchema: object(map[string]any{"agent": agent, "machineId": map[string]any{"type": "string"}, "idempotencyKey": key}, "agent", "machineId")},
		{Name: StopAgentKey, Description: "Create a stop decision for the user; this tool never stops a binding itself. The user confirms the exact captured binding and authSeq. Returns pending/decisionId or terminal not_set/unsupported. Do not stop then request a replacement.", Annotations: Mutating(), InputSchema: object(map[string]any{"agent": agent, "idempotencyKey": key}, "agent")},
	})
}
