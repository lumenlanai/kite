package wire

// ── 本机在监听哪些端口──
//
// 用户要把一个调试页开出来看，第一件事是「这台机器上现在有什么在跑」。手输端口号是能用，
// 但每次都要先切回那台机器去看一眼——这一版要去掉的正是那种来回。
//
// 探针在宿主命名空间读取 LISTEN 状态。这里定义
// relay→daemon 的问法：请求带 reqId，响应按 reqId 回，与 agent.quota 同一形态。
const (
	TypeDebugPortsRequest  Type = "debug.ports.request"
	TypeDebugPortsResponse Type = "debug.ports.response"
)

// DebugPortsRequest 是 relay→daemon 的「列一下本机在监听的端口」。
type DebugPortsRequest struct {
	ReqID string `json:"reqId"`
}

// DebugPortsStatus 是这次探测的有限状态集。
//
// 「探不了」与「探到了但一个都没有」必须分得开：前者要告诉用户为什么（比如这台机器上
// 数端口的工具不在），后者是一句「现在没有在跑的调试页」。糊成一句会让用户以为功能坏了。
type DebugPortsStatus string

const (
	DebugPortsStatusOK          DebugPortsStatus = "ok"
	DebugPortsStatusUnavailable DebugPortsStatus = "unavailable"
)

// Valid 报告状态是否属于白名单；relay 对 daemon 上行 fail-close。
func (s DebugPortsStatus) Valid() bool {
	return s == DebugPortsStatusOK || s == DebugPortsStatusUnavailable
}

// DebugPort 是一个在监听的本机端口。
type DebugPort struct {
	Port int `json:"port"`
	// PID 与 Command 让用户认得出「哪个是我要看的那个」——一台开发机上同时开着五六个
	// dev server 是常态，只给端口号等于让人猜。
	PID     int    `json:"pid,omitempty"`
	Command string `json:"command,omitempty"`
}

// DebugPortsResponse 是 daemon→relay 的回答。
type DebugPortsResponse struct {
	ReqID  string           `json:"reqId"`
	Status DebugPortsStatus `json:"status"`
	Ports  []DebugPort      `json:"ports,omitempty"`
	// Note 是探不了时的原因（daemon 侧生成的稳定短语，不透传系统原始错误）。
	Note string `json:"note,omitempty"`
}

// CapDebugPorts 表示 daemon 认得 debug.ports.request 并必回一个诚实状态。
// 旧 daemon 不声明 → relay 立即回「版本过旧」，不发未知帧后让界面等超时。
const CapDebugPorts = "debug.ports"
