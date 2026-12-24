/** 命令类已在终端里开始运行（outcome=delivered 的原因，不是失败）。与 Go wire.DeliverReasonShellRunning 同值。 */
export const DELIVER_REASON_SHELL_RUNNING = 'shell_running'
/** 已交给智能体，在下一次工具调用结束或这一轮结束时读到（waiting 的原因）：可撤回、可强制送达。与 Go wire.WaitTool 同值。 */
export const DELIVER_REASON_WAITING_TOOL = 'waiting_tool'
/** 挂在 not_confirmed 上：对话刚启动，这段话可能稍后才出现在终端输入框里；先看终端，不直接重发。 */
export const DELIVER_REASON_START_UNCONFIRMED = 'start_unconfirmed'
