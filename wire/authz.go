package wire

import "time"

// 授权中心 wire 帧（「打破孤岛」）。复用 web↔relay 既有 WS 连接（终端字节那条），
// **只加帧类型、不新开连接**（同 notify.go 范式）。一条下行帧：
//   - authz.pending-new —— 撞门生成一个单事件待授权时，relay 定向推给发起 owner 的在线 web
//     （导航红点乐观 +1，web 端 useAuthzStore 直接插条目）。
//
// 红线（同 notify 三段式）：待授权计数 **DB / relay 权威、WS 仅加速**。authz.pending-new 只做乐观插入，
// 真计数永远以 REST GET /v1/authz/pending 为准；web 每次重连主动 refetch 纠 stale。
const (
	TypeAuthzPendingNew Type = "authz.pending-new"
)

// AuthzPendingEvent 是 authz.pending-new 帧载荷：一个单事件待授权的展示态（camelCase 对前端契约）。
// Command 为命令原文（remote_exec）/ prompt 原文（remote_agent）——单事件卡显示命令即对象（不截断）。
type AuthzPendingEvent struct {
	ID            string    `json:"id"`
	OriginMachine string    `json:"originMachine"`
	TargetMachine string    `json:"targetMachine"`
	Action        string    `json:"action"` // wire.RemoteActionExec / RemoteActionAgent
	Command       string    `json:"command"`
	CreatedAt     time.Time `json:"createdAt"`
}
