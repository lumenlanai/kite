package adapter

import "github.com/lumenlanai/kite/wire"

// Session 是一个被驱动的 agent 会话。daemon 的 ProcSupervisor 持有若干 Session。
type Session interface {
	// ID 返回会话标识。
	ID() string
	// Run 在独立 goroutine 中运行，直到会话关闭。
	Run()
	// Prompt 向 agent 注入一句 prompt（可带截图附件）。
	Prompt(p wire.SessionPrompt) error
	// Resolve 回应一条挂起的权限请求（allow/deny 沿管子回到 agent）。
	Resolve(r wire.PermissionResponse) error
	// AnswerQuestion 回应一条挂起的 AskUserQuestion 交互提问：
	// 由支持此交互的承载处理用户选择。
	AnswerQuestion(a wire.QuestionAnswer) error
	// Stop 只中断当前 turn（发 interrupt，不杀进程）——会话存活、可接下一句 prompt。
	Stop() error
	// Close 终结会话：interrupt + 关闭 transport（杀子进程）。不可续。
	Close() error
}
