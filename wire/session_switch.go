package wire

import "time"

// 定义对话中途换模型或思考深度的协议。
//
// relay 下发 session.switch-model，daemon 通过 PTY 的原生选择器或 ACP 配置完成切换，
// 并用 session.switch-result 报告结果。切换只对本会话生效。
// 状态机（排队 / 正在换 / 终态）在 relay：daemon 只报「这一次事务的结果」，不保存请求。

// CapSessionSwitchModel：daemon 会处理 session.switch-model 并回 session.switch-result。
// 旧 daemon 不声明，relay 据此不给这台机器开放换模型入口（switchModel.available=false），MCP 回 switch_unsupported。
const CapSessionSwitchModel = "session.switch-model.v1"

// CapACPSessionSwitch identifies daemons that report choices and persist applied selections
// for verified ACP vendors. Sessions that are not ready report session_busy, and a refusal
// from the ACP peer reports not_applied.
const CapACPSessionSwitch = "session.acp-switch.v1"

const (
	// TypeSessionSwitchModel：relay → daemon，换模型 / 深度。按 sessionId 路由到所属机器。
	TypeSessionSwitchModel Type = "session.switch-model"
	// TypeSessionSwitchResult：daemon → relay，一次切换事务的结果。
	TypeSessionSwitchResult Type = "session.switch-result"
)

// SwitchTxMax 是 daemon 侧切换事务的上限，从收到命令起算（含等可写）。
// relay 侧 applying 超时必须比它长出一段帧往返的余量（见 apps/kite-relay/session_switch.go）。
const SwitchTxMax = 30 * time.Second

// SwitchStepMax 是切换事务里单步等屏幕出现目标状态的上限。
const SwitchStepMax = 5 * time.Second

// SwitchModel 的 Outcome 取值（daemon 回报）。
const (
	SwitchOutcomeApplied     = "applied"     // 换上了
	SwitchOutcomePartial     = "partial"     // 模型换上了，深度没生效
	SwitchOutcomeNotApplied  = "not_applied" // 确认没换（选择器已收、没有切换回显）
	SwitchOutcomeUnconfirmed = "unconfirmed" // 认不出屏幕，或超时：不断言结果
)

// 切换失败原因码（relay 只回码，网页按码查文案并有兜底）。
const (
	SwitchReasonModelNotListed     = "model_not_listed"   // 选择器翻到底没有这个模型
	SwitchReasonEffortNotListed    = "effort_not_listed"  // 只换深度，档位不在清单里
	SwitchReasonMachineOffline     = "machine_offline"    // 排队时电脑掉线
	SwitchReasonSessionEnded       = "session_ended"      // 对话结束
	SwitchReasonSessionBusy        = "session_busy"       // 对话正在启动或收尾
	SwitchReasonNotApplied         = "not_applied"        // daemon 确认没换上，无具体原因
	SwitchReasonConfigUnprotected  = "config_unprotected" // 这一家的配置文件没能完整备份：为了不动它，一个键都没按
	SwitchReasonInputFailed        = "switch_input_failed"
	SwitchReasonCommandEchoMissing = "switch_command_echo_missing"
	SwitchReasonPickerUnavailable  = "switch_picker_unavailable"
	SwitchReasonEffortUnavailable  = "switch_effort_unavailable"
	SwitchReasonSwitchEchoMissing  = "switch_echo_missing"
)

// SessionSwitchModel 是 relay 给 daemon 的换模型命令。Model / Effort 至少一项非空。
type SessionSwitchModel struct {
	KeySource  AgentKeySource   `json:"keySource,omitempty"`
	KeyVersion *AgentKeyVersion `json:"keyVersion,omitempty"`
	SessionID  string           `json:"sessionId"`
	// RequestID 是 relay 切换槽里这个请求的编号，daemon 原样回在结果里。
	RequestID       string           `json:"requestId"`
	Model           string           `json:"model,omitempty"`
	Effort          string           `json:"effort,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// SessionSwitchResult 是 daemon 对一次切换事务的回报。
type SessionSwitchResult struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
	Outcome   string `json:"outcome"`
	// Reason 只在 not_applied 时可能有（SwitchReasonModelNotListed / SwitchReasonEffortNotListed）。
	Reason string `json:"reason,omitempty"`
	// Model / Effort 是事务读到的回显取值（可空）；快照仍以 session.runtime_options 为准。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// ClearEffort：新模型不能调深度，深度没生效（partial）。
	ClearEffort bool `json:"clearEffort,omitempty"`
	// ApprovalDowngraded：切换前是「自动」权限档，换后底栏落成手动。
	ApprovalDowngraded bool `json:"approvalDowngraded,omitempty"`
	// PersistedReverted：回显表明被存成了这台电脑的默认设置，daemon 已把配置文件还原。
	PersistedReverted bool `json:"persistedReverted,omitempty"`
}

// SwitchOutcomeValid 判 daemon 回报的 outcome 是否在词表内。
func SwitchOutcomeValid(outcome string) bool {
	switch outcome {
	case SwitchOutcomeApplied, SwitchOutcomePartial, SwitchOutcomeNotApplied, SwitchOutcomeUnconfirmed:
		return true
	}
	return false
}
