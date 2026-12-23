package wire

// ModelStop.Class 取值。表里没有的错误一律归 unknown，永远不归 transient。
const (
	ModelStopClassGeneral     = "general"      // 容量、过载、限流、额度、账号受限：一律不自动续
	ModelStopClassTransient   = "transient"    // 单次流中断、连接断开：只有 codex 可按配置续
	ModelStopClassNeedsAction = "needs_action" // 上下文满、请求或模型不被接受：不续，要换做法
	ModelStopClassUnknown     = "unknown"
)

// ModelStop.Code 取值。
const (
	ModelStopCodeCapacity = "capacity"
	ModelStopCodeQuota    = "quota"
	ModelStopCodeAccount  = "account"
	ModelStopCodeLogin    = "login"
	ModelStopCodeStream   = "stream"
	ModelStopCodeContext  = "context"
	ModelStopCodeRequest  = "request"
	ModelStopCodeUnknown  = "unknown"
)
