package wire

// 智能体服务商的订阅额度是账户级数据，与 TurnDone.Usage 的单会话 token/cost 统计正交。
// 独立协议避免把「服务商未提供」误画成 token/额度 0，也便于 relay 对账户元数据施加更严格的
// machine-owner-only 可见性。
const (
	TypeAgentQuotaRequest  Type = "agent.quota.request"
	TypeAgentQuotaResponse Type = "agent.quota.response"

	// CapAgentQuota 表示 daemon 能识别 agent.quota.request 并必回一个诚实状态。relay 据此把
	// 在线旧 daemon（不支持）与机器离线区分开，不把未知帧静默吞掉后留给 web 猜超时。
	CapAgentQuota = "agent.quota"
)

// AgentQuotaStatus 是额度探针的有限状态集。服务商原始错误不得穿透 wire；daemon 只映射到
// 下列稳定状态 + 安全 errorCode/message。
type AgentQuotaStatus string

const (
	AgentQuotaStatusOK          AgentQuotaStatus = "ok"
	AgentQuotaStatusUnsupported AgentQuotaStatus = "unsupported"
	AgentQuotaStatusUnavailable AgentQuotaStatus = "unavailable"
	AgentQuotaStatusNotLoggedIn AgentQuotaStatus = "not_logged_in"
	AgentQuotaStatusTimeout     AgentQuotaStatus = "timeout"
)

// Valid 报告状态是否属于 wire 白名单；relay 对 daemon 上行也据此 fail-close。
func (s AgentQuotaStatus) Valid() bool {
	switch s {
	case AgentQuotaStatusOK,
		AgentQuotaStatusUnsupported,
		AgentQuotaStatusUnavailable,
		AgentQuotaStatusNotLoggedIn,
		AgentQuotaStatusTimeout:
		return true
	default:
		return false
	}
}

// AgentQuotaRequest 是 web→relay→daemon 的额度读取请求。
//
// 信任边界：web 只需给 ReqID/SessionID/Force；MachineID/Agent/Vendor 即使客户端自报，relay
// 也必须按 SessionID 对应的登记会话权威覆写。保留三个下游字段是为了 daemon 无需接触 relay
// 会话存储即可选择本机 provider。
type AgentQuotaRequest struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Vendor    string `json:"vendor,omitempty"`
	Force     bool   `json:"force,omitempty"`
	Trigger   string `json:"trigger,omitempty"`
}

// AgentQuotaWindow 是服务商返回的一个滚动窗口。窗口语义只取决于 WindowDurationMins；
// Source 仅保留 provider 内 primary/secondary 等相对位置，消费方不得将其硬编码成 5h/周。
// 缺失的 duration/reset 保持省略，不能补零冒充真值。Unlimited 为真时 UsedPercent
// 仅保留 wire 兼容零值，消费方必须显示“不限量”而非把它画成普通 0% 用量。
type AgentQuotaWindow struct {
	Source             string  `json:"source,omitempty"`
	WindowDurationMins int64   `json:"windowDurationMins,omitempty"`
	UsedPercent        float64 `json:"usedPercent"`
	ResetsAt           int64   `json:"resetsAt,omitempty"` // Unix seconds
	Unlimited          bool    `json:"unlimited,omitempty"`
}

// AgentQuotaBucket 保留 provider 的多额度桶；不同 limitId 的百分比不可合并。
type AgentQuotaBucket struct {
	ID      string             `json:"id,omitempty"`
	Name    string             `json:"name,omitempty"`
	Windows []AgentQuotaWindow `json:"windows"`
}

type AgentQuotaBalance struct {
	Currency  string `json:"currency"`
	Amount    string `json:"amount"`
	Exhausted bool   `json:"exhausted,omitempty"`
}

// AgentQuotaResponse 是 daemon→relay→web 的严格白名单响应。它刻意不含账户 email、token、
// credits/reset-credit ID 或 provider 原始 JSON。AccountFingerprint 是 daemon 从实际登录身份
// 派生的版本化 SHA-256 摘要，只用于同一 owner 内自动合并账号资源边界。失败时可同时携带上次成功 Buckets 并置 Stale，
// 让 UI 保留较早真值而不冒充本次刷新成功。
type AgentQuotaResponse struct {
	ReqID              string              `json:"reqId"`
	SessionID          string              `json:"sessionId"`
	MachineID          string              `json:"machineId,omitempty"`
	Agent              string              `json:"agent,omitempty"`
	Vendor             string              `json:"vendor,omitempty"`
	AccountFingerprint string              `json:"accountFingerprint,omitempty"`
	AccountLabel       string              `json:"accountLabel,omitempty"`
	Status             AgentQuotaStatus    `json:"status"`
	FetchedAtMs        int64               `json:"fetchedAtMs,omitempty"`
	Cached             bool                `json:"cached,omitempty"`
	Stale              bool                `json:"stale,omitempty"`
	Buckets            []AgentQuotaBucket  `json:"buckets,omitempty"`
	Balances           []AgentQuotaBalance `json:"balances,omitempty"`
	ErrorCode          string              `json:"errorCode,omitempty"`
	Message            string              `json:"message,omitempty"`
}

func (r AgentQuotaResponse) HasReading() bool {
	return len(r.Buckets) > 0 || len(r.Balances) > 0
}
