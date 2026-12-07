package wire

import "time"

// 委派任务 wire 帧（「委派任务一等对象」）。复用 web↔relay 既有 WS 连接，只加帧类型：
//   - delegation.updated —— 委派任务状态变更（创建 / 运行 / 完成 / 失败）时 relay 定向推给发起 owner 的在线 web
//     （「委派」列表乐观 upsert）。
//
// 红线（同 notify/authz 三段式）：列表 / 状态 **relay 权威、WS 仅加速**；真态永远以 REST GET /v1/delegations 为准，
// web 重连主动 refetch 纠 stale。
const (
	TypeDelegationUpdated Type = "delegation.updated"
)

// DelegationEvent 是 delegation.updated 帧载荷：一条委派任务的展示态（camelCase 对前端契约，不含 owner/reqId）。
type DelegationEvent struct {
	ID            string    `json:"id"`
	OriginKind    string    `json:"originKind"`
	OriginID      string    `json:"originId"`
	TargetMachine string    `json:"targetMachine"`
	TargetAgent   string    `json:"targetAgent,omitempty"`
	Action        string    `json:"action"`
	Mode          string    `json:"mode"`
	Summary       string    `json:"summary"`
	Status        string    `json:"status"`
	Result        string    `json:"result,omitempty"`
	Error         string    `json:"error,omitempty"`
	SessionID     string    `json:"sessionId,omitempty"` // attended：关联会话 id（控制台打开实时终端用）
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}
