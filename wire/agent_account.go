package wire

// 账号发现与额度读取是两条独立能力。部分 CLI 能可靠说明“当前以哪个账号运行”，却没有额度接口；
// 反过来，额度接口 schema 漂移也不应让一个仍然有效的登录账号从设置页消失。
const (
	TypeAgentAccountRequest  Type = "agent.account.request"
	TypeAgentAccountResponse Type = "agent.account.response"
	CapAgentAccount               = "agent.account"
)

type AgentAccountStatus string

const (
	AgentAccountStatusDetected    AgentAccountStatus = "detected"
	AgentAccountStatusNotLoggedIn AgentAccountStatus = "not_logged_in"
	AgentAccountStatusUnsupported AgentAccountStatus = "unsupported"
	AgentAccountStatusUnavailable AgentAccountStatus = "unavailable"
)

func (s AgentAccountStatus) Valid() bool {
	switch s {
	case AgentAccountStatusDetected, AgentAccountStatusNotLoggedIn,
		AgentAccountStatusUnsupported, AgentAccountStatusUnavailable:
		return true
	default:
		return false
	}
}

type AgentAccountRequest struct {
	ReqID     string `json:"reqId"`
	MachineID string `json:"machineId,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Vendor    string `json:"vendor,omitempty"`
}

// ScopeConfidence=verified 表示 fingerprint 来自实际账号标识，可在同一 owner 的多台机器间合并；
// machine 表示 CLI 只能确认当前执行身份可用，Relay 必须按 machine×agent 隔离，绝不能按 vendor 合并。
type AgentAccountResponse struct {
	ReqID              string             `json:"reqId"`
	MachineID          string             `json:"machineId,omitempty"`
	Agent              string             `json:"agent,omitempty"`
	Vendor             string             `json:"vendor,omitempty"`
	Status             AgentAccountStatus `json:"status"`
	AccountFingerprint string             `json:"accountFingerprint,omitempty"`
	AccountLabel       string             `json:"accountLabel,omitempty"`
	ScopeConfidence    string             `json:"scopeConfidence,omitempty"`
	ErrorCode          string             `json:"errorCode,omitempty"`
	Message            string             `json:"message,omitempty"`
}
