package wire

// Agent say-hi 是用户显式 opt-in 的账户活动锚点。它与当前 TUI 会话完全正交：请求没有
// prompt/workspace/argv 等可控执行字段，daemon 只允许按 vendor 内建模板发送固定的 "hi"。
const (
	TypeAgentSayHiRequest  Type = "agent.say-hi.request"
	TypeAgentSayHiResponse Type = "agent.say-hi.response"

	// CapAgentSayHi 表示 daemon 能识别 say-hi 请求、以隔离的短命进程执行，并必回严格状态。
	// relay 必须据此拦住旧 daemon，不能把未知帧静默吞掉后把调度槽永久留在 claimed。
	CapAgentSayHi = "agent.say-hi"
)

// AgentSayHiStatus 是 daemon 对一次固定问候的有限结果集。provider 原始状态和错误文本不得
// 直接穿透 wire，以免账户、路径、token 或 CLI stderr 被 relay 持久化。
type AgentSayHiStatus string

const (
	AgentSayHiStatusSucceeded      AgentSayHiStatus = "succeeded"
	AgentSayHiStatusUnsupported    AgentSayHiStatus = "unsupported"
	AgentSayHiStatusUnavailable    AgentSayHiStatus = "unavailable"
	AgentSayHiStatusNotLoggedIn    AgentSayHiStatus = "not_logged_in"
	AgentSayHiStatusQuotaExhausted AgentSayHiStatus = "quota_exhausted"
	AgentSayHiStatusTimeout        AgentSayHiStatus = "timeout"
	AgentSayHiStatusFailed         AgentSayHiStatus = "failed"
)

// Valid 报告 status 是否属于跨版本稳定白名单。
func (s AgentSayHiStatus) Valid() bool {
	switch s {
	case AgentSayHiStatusSucceeded,
		AgentSayHiStatusUnsupported,
		AgentSayHiStatusUnavailable,
		AgentSayHiStatusNotLoggedIn,
		AgentSayHiStatusQuotaExhausted,
		AgentSayHiStatusTimeout,
		AgentSayHiStatusFailed:
		return true
	default:
		return false
	}
}

// AgentSayHiErrorCode 是可持久化、可展示的安全原因码。它刻意不含任意 message 字段；
// daemon 只在本机日志记录归类，不记录 provider 原始 stdout/stderr。
type AgentSayHiErrorCode string

const (
	AgentSayHiErrorNone              AgentSayHiErrorCode = ""
	AgentSayHiErrorInvalidRequest    AgentSayHiErrorCode = "invalid_request"
	AgentSayHiErrorUnsupportedVendor AgentSayHiErrorCode = "unsupported_vendor"
	AgentSayHiErrorUnsafeCLIVersion  AgentSayHiErrorCode = "unsafe_cli_version"
	AgentSayHiErrorAgentNotInstalled AgentSayHiErrorCode = "agent_not_installed"
	AgentSayHiErrorAgentUnavailable  AgentSayHiErrorCode = "agent_unavailable"
	AgentSayHiErrorAgentNotLoggedIn  AgentSayHiErrorCode = "agent_not_logged_in"
	AgentSayHiErrorQuotaExhausted    AgentSayHiErrorCode = "quota_exhausted"
	AgentSayHiErrorDeadlineExceeded  AgentSayHiErrorCode = "deadline_exceeded"
	AgentSayHiErrorTempWorkspace     AgentSayHiErrorCode = "temp_workspace_failed"
	AgentSayHiErrorSafeConfig        AgentSayHiErrorCode = "safe_config_failed"
	AgentSayHiErrorProcessFailed     AgentSayHiErrorCode = "process_failed"
)

// Valid 报告 errorCode 是否属于安全白名单。成功响应使用空串（None）。
func (c AgentSayHiErrorCode) Valid() bool {
	switch c {
	case AgentSayHiErrorNone,
		AgentSayHiErrorInvalidRequest,
		AgentSayHiErrorUnsupportedVendor,
		AgentSayHiErrorUnsafeCLIVersion,
		AgentSayHiErrorAgentNotInstalled,
		AgentSayHiErrorAgentUnavailable,
		AgentSayHiErrorAgentNotLoggedIn,
		AgentSayHiErrorQuotaExhausted,
		AgentSayHiErrorDeadlineExceeded,
		AgentSayHiErrorTempWorkspace,
		AgentSayHiErrorSafeConfig,
		AgentSayHiErrorProcessFailed:
		return true
	default:
		return false
	}
}

// AgentSayHiRequest 是 relay→daemon 的极窄固定命令。ScheduleDate 是计划时区下的
// YYYY-MM-DD，只用于 relay/daemon 幂等关联，不参与 argv。MachineID/Agent/Vendor 必须由 relay
// 从 owner 配置与目标 WS 连接权威生成；daemon 仍会做本机身份和 SupportedVendors 二次校验。
type AgentSayHiRequest struct {
	ReqID        string `json:"reqId"`
	MachineID    string `json:"machineId"`
	Agent        string `json:"agent"`
	Vendor       string `json:"vendor"`
	ScheduleDate string `json:"scheduleDate"`
}

// AgentSayHiResponse 不回传模型正文、stdout/stderr、账号或用户路径。MachineID 在 relay 收包后还须
// 以 WS 来源覆写/校验，防 daemon 自报身份混淆。
type AgentSayHiResponse struct {
	ReqID        string              `json:"reqId"`
	MachineID    string              `json:"machineId"`
	Agent        string              `json:"agent"`
	Vendor       string              `json:"vendor"`
	ScheduleDate string              `json:"scheduleDate"`
	Status       AgentSayHiStatus    `json:"status"`
	ErrorCode    AgentSayHiErrorCode `json:"errorCode,omitempty"`
	FinishedAtMs int64               `json:"finishedAtMs"`
}
