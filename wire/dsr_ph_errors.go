package wire

const (
	DSRErrorAgentProcessExited = "agent_process_exited"
	DSRErrorDaemonReplaced     = "daemon_replaced"
	DSRErrorDaemonUpgrading    = "daemon_upgrading"
	DSRErrorCancelled          = "cancelled"
	DSRErrorStopUnconfirmed    = "stop_unconfirmed"
	DSRErrorStartFailed        = "start_failed"
	DSRErrorClosed             = "closed"
	DSRErrorSessionEnded       = "session_ended"
	// DSRErrorModelNotAvailableForAccount —— 模型服务明确说「这个账号用不了这个模型」。
	// codex 按原话前缀 `The '<model>' model is not supported when using Codex with` 识别；
	// 与 agent_error 的区别是这一条能告诉用户该换模型 / 查订阅，不吞掉真实原因。
	DSRErrorModelNotAvailableForAccount = "model_not_available_for_account"
)

func dsrPHErrors() []string {
	return []string{DSRErrorAgentProcessExited, DSRErrorDaemonReplaced, DSRErrorDaemonUpgrading, DSRErrorCancelled, DSRErrorStopUnconfirmed, DSRErrorStartFailed, DSRErrorClosed, DSRErrorSessionEnded, DSRErrorModelNotAvailableForAccount}
}
