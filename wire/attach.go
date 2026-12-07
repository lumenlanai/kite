package wire

import "time"

// attach.go —— 「接入其他机」接管会话 wire 帧。
//
// 定位：当前会话的 agent **不迁移**，经 kite 接管另一台**自有**机器的 shell/agent 做验证。
// 接入的**控制面**（建立/接手-交还/断开/审批）走 relay 侧 HTTP（复用 guardedFetch + 操作密码门 +
// requireOpPassword，同授权中心 setDelegation 范式），**不新开 WS 控制帧**；镜像面复用既有
// term.output/term.input（观察路 = 起一个真 shell/agent PTY 会话，PiP 只读镜像）。
//
// 本文件只声明 **R6「agent 主动请求接入」** 需要的三条帧——这是唯一需要 daemon↔relay 链路的部分：
//   - attach.request（daemon→relay，上行）：当前会话 agent 调 request_attach 主动请求接入某机；
//     relay owner 强校验 + R3 分享机禁裸 shell 后**生成一条待审批接入请求**（不自动放行），推给 owner web。
//   - attach.request.result（relay→relay 侧回投 daemon）：告知 agent 请求已受理（pending，待用户在控制台批）
//     / 被拒（denied，越权 / R3）/ 出错。
//   - attach.pending-new（relay→web，下行推送）：新接入请求待审批 → 定向推给发起 owner 的在线 web
//     （授权中心红点乐观 +1，真态以 REST GET /v1/attach/requests 为准，同 authz.pending-new 三段式红线）。
//   - attach.closed（relay→web，下行推送）：接入被收回 / TTL 到期 / 远端断开 → web 拆除对应 PiP。
//
// 红线：OriginMachineID / OriginActor 是 daemon 自报，relay 一律**以认证连接登记身份为准**、绝不用于
// 授权判定（仅审计留证）。接入目标机与发起机 owner 一致强校验（同 remote.* 帧）。
const (
	// TypeAttachRequest —— 当前会话 agent 主动请求接入某自有机（daemon→relay）。
	TypeAttachRequest Type = "attach.request"
	// TypeAttachRequestResult —— relay 对接入请求的受理结论回投发起 daemon（relay→daemon）。
	TypeAttachRequestResult Type = "attach.request.result"
	// TypeAttachPendingNew —— 新接入请求待审批，定向推给发起 owner 的在线 web（relay→web）。
	TypeAttachPendingNew Type = "attach.pending-new"
	// TypeAttachClosed —— 接入被收回 / 到期 / 远端断开，推给 web 拆 PiP（relay→web）。
	TypeAttachClosed Type = "attach.closed"
	// TypeAttachRequestResolved —— 待审批接入请求已终结（过期 / 被批 / 被拒），定向推给 owner 在线 web
	// 让各端弹卡 + 授权中心列表即时出队、不留幽灵卡（relay→web）。
	TypeAttachRequestResolved Type = "attach.request.resolved"
)

// ── 接入方式 / 目标 / 请求受理结论（跨语言稳定字符串）──
const (
	AttachModeTool    = "tool"    // 注入执行工具：无镜像会话，agent 用 run_remote_shell/agent，自有机 grant 自动放行
	AttachModeObserve = "observe" // 接管观察：起镜像 PTY 会话（shell/agent），PiP 只读镜像 + 接手/交还

	AttachKindShell = "shell" // 接管目标 = 裸 shell（分享机禁）
	AttachKindAgent = "agent" // 接管目标 = 编码 agent（受目标机 ALLOW_SHELL + scope 约束）

	// 接入请求受理结论（attach.request.result.status）。
	AttachStatusPending           = "pending"            // 已受理、生成待审批（用户去控制台批准后即建立接入）
	AttachStatusAlreadyAuthorized = "already-authorized" // 已有 fleet unlock / 点对点委派覆盖，无需再申请
	AttachStatusDenied            = "denied"             // 越权（owner 不一致）/ R3 分享机禁裸 shell → 硬拒
	AttachStatusError             = "error"              // 目标离线 / 内部错误
)

// AttachRequest —— agent 主动请求接入某自有机（daemon→relay）。
// Mode/Kind/Root/Agent 与 web 接入弹框同语义；relay 据此建待审批请求（用户批准后按此建立接入）。
type AttachRequest struct {
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"` // daemon 自报，relay 不信（以连接登记为准）
	TargetMachineID string `json:"targetMachineId"`
	OriginActor     string `json:"originActor,omitempty"` // 不可信，仅审计留证
	Mode            string `json:"mode"`                  // tool | observe
	Kind            string `json:"kind"`                  // shell | agent
	Root            string `json:"root,omitempty"`        // 授权目录（活动根 + 执行边界）
	Agent           string `json:"agent,omitempty"`       // kind=agent 时指定 agent；空=目标机默认
	Reason          string `json:"reason,omitempty"`      // agent 说明请求缘由（展示给用户，不参与授权）
}

// AttachRequestResult —— relay 对接入请求的受理结论，回投发起 daemon（relay→daemon）。
type AttachRequestResult struct {
	ReqID     string `json:"reqId"`
	Status    string `json:"status"` // pending | already-authorized | denied | error
	RequestID string `json:"requestId,omitempty"`
	Error     string `json:"error,omitempty"`
}

// AttachPendingReq —— 待审批接入请求的展示态（web 推送 + REST 列表同形，camelCase 对前端契约）。
type AttachPendingReq struct {
	ID            string     `json:"id"`
	OriginMachine string     `json:"originMachine"`
	TargetMachine string     `json:"targetMachine"`
	Mode          string     `json:"mode"`
	Kind          string     `json:"kind"`
	Root          string     `json:"root,omitempty"`
	Agent         string     `json:"agent,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"` // nil = 永不过期（TTL<=0）；web 据此倒计时 + 到期自判失效
}

// AttachRequestResolved —— 一条待审批接入请求已终结（relay→web）：web 据 ID 从弹卡
// 队列 + 授权中心列表出队。他端处理（另一端批/拒）或过期时定向推 owner，各端即时收口不留幽灵卡。
type AttachRequestResolved struct {
	ID     string `json:"id"`
	Reason string `json:"reason"` // expired | approved | rejected
}

// AttachClosed —— 接入被收回 / 到期 / 远端断开（relay→web）：web 据 MirrorSessionID 拆对应 PiP。
type AttachClosed struct {
	AttachID        string `json:"attachId"`
	MirrorSessionID string `json:"mirrorSessionId,omitempty"`
	Reason          string `json:"reason,omitempty"` // revoked | expired | machine_offline
}
