// remote_file.go —— 跨机文件传输帧（「治根」）。
//
// 背景：agent 没有文件传输工具时，只能把文件内容 base64 内联进 run_remote_shell 的 command——
// 巨块进 codex TUI 渲染 → 进字节流 → 刷爆流控 → seq 缺口 → 残影（因果链①②③④）。
// 本组帧给文件传输一条真通道：**大内容走 OSS 预签名直连（会话作用域前缀），不进 relay、不进 PTY**；
// relay 只中转小控制帧（OSS key + 预签名 URL）。
//
// 发起机的 daemon 经 relay 授权并取得预签名地址，将请求路由到目标机
// daemon-B。授权走与 remote.exec/agent **同一套** dispatchRemoteWrite（sameOwner + 四粒度 Decide +
// park 等审批），不新开旁路；目标机沙箱 = resolveInWorkspace（越界拒），不因「是 agent 发起」放宽。
//
// 凭据红线：daemon **不持 OSS AK/SK**——一律用 relay 现铸的短 TTL 预签名 URL；OSS 未配时回退
// relay blob 中转（诚实受 relay maxBlobBytes 约束）。
//
// TS 侧镜像见 apps/kite-web/src/wire/events.ts（同源，改一处改两处；本文件新帧的镜像属 WS-D）。
package wire

import "time"

// Shared safety budgets: progress is allowed beyond the former 30-second cap.
// Control-plane waits must outlive the target transfer and its terminal reply.
const (
	FileTransferTimeout     = 10 * time.Minute
	FileTransferIdleTimeout = 2 * time.Minute
	FileTransferReplySlack  = 30 * time.Second

	// TypeRemoteFileXferSlotRequest/Response —— daemon 向 relay 申请**会话作用域**上传/下载槽
	// （relay 本地铸预签名 URL，不路由到别的 daemon、不过授权门——槽只落在发起机 owner 自己的
	// session-files 命名空间；真正的跨机写/读授权在 put/read 请求上过 dispatchRemoteWrite）。
	// daemon→relay→daemon（原路回投，按 reqId 关联）。
	TypeRemoteFileXferSlotRequest  Type = "remote.filexfer.slot.request"
	TypeRemoteFileXferSlotResponse Type = "remote.filexfer.slot.response"

	// TypeRemoteFilePutRequest/Response —— 跨机写文件（写类，过授权门）：发起机已把内容传到会话作用域
	// OSS 槽（或 relay blob），请求目标机拉取并沙箱落盘。relay 授权放行后为目标机铸预签名 GET（GetURL）
	// 一并路由；结果按 reqId 回投发起机。daemon→relay→daemon。
	TypeRemoteFilePutRequest  Type = "remote.file.put.request"
	TypeRemoteFilePutResponse Type = "remote.file.put.response"

	// TypeRemoteFileReadRequest/Response —— 跨机读文件（写类口径过授权门——它能把目标机 workspace 内
	// 任意文件搬走，比只读 list 敏感得多）：relay 授权放行后铸会话作用域上传槽（PutURL+OssKey）路由目标机；
	// 目标机沙箱读文件 → 上传 OSS（或 relay blob）→ 回 ossKey/size/digest；发起机再经 slot(down) 铸 GET 下载。
	TypeRemoteFileReadRequest  Type = "remote.file.read.request"
	TypeRemoteFileReadResponse Type = "remote.file.read.response"

	// TypeSessionFileEvent 经 relay 向网页发送会话临时文件的实时进度。
	// 一件临时文件的上/下行进度（transferring/done）或删除（deleted；name 空 + deleted = 本会话整体清空）。
	// relay 补 MachineID（以连接登记身份为准）并校验发射机与会话同 owner（防跨租向他人面板注噪）。
	TypeSessionFileEvent Type = "session.file.event"

	// TypeSessionFilesPurge —— 会话结束时 daemon 通知 relay 清本会话作用域 OSS 临时文件（daemon→relay，
	// 归档自动清）。挂在 emitDone（与 archiveOnDone 同一分派点）、不依赖归档开关；
	// daemon 崩 / 本帧丢失由 relay 侧周期 sweep（age>24h + 会话终态双判据）兜底，不泄漏。
	TypeSessionFilesPurge Type = "session.files.purge"
)

// ── 跨机文件传输动作（授权判定与审计的 action 维度，跨语言稳定字符串）──
const (
	RemoteActionFilePut  = "remote_file_put"  // 跨机写文件（写类，过门）
	RemoteActionFileRead = "remote_file_read" // 跨机读文件（写类口径过门，能搬走 workspace 内文件）
)

// ── 会话临时文件方向 / 状态（SessionFileEvent + slot direction，跨语言稳定）──
const (
	// SessionFileUp / SessionFileDown 既是 slot 申请的 direction（up=铸上传槽 / down=铸下载 GET），
	// 也是面板事件的方向标（up=文件上行进会话空间 / down=文件下行落到某机）。
	SessionFileUp   = "up"
	SessionFileDown = "down"

	SessionFileTransferring = "transferring"
	SessionFileDone         = "done"
	SessionFileDeleted      = "deleted"
)

// RemoteFileXferSlotRequest —— daemon 申请会话作用域传输槽。
// SessionID 是发起 agent 所在会话（MCP 桥 hello 绑定）；relay 校验其存在且属发起机同 owner。
type RemoteFileXferSlotRequest struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"` // daemon 自报，relay 以连接登记身份为准（仅留证）
	Direction string `json:"direction"`           // SessionFileUp（铸上传槽）| SessionFileDown（铸下载 GET）
	// OssKey 仅 down 时填：要铸 GET 的会话作用域 key。relay 强校验其落在本 owner 本会话的
	// session-files 前缀内（防经 relay 铸 URL 触达任意命名空间对象）。
	OssKey string `json:"ossKey,omitempty"`
}

// RemoteFileXferSlotResponse —— relay 回的槽信息。Mode=relay（OSS 未配）时无 URL，
// daemon 回退 relay blob 中转（上行 uploadToolBlobRaw / 下行 fetchBlob）。
type RemoteFileXferSlotResponse struct {
	ReqID  string `json:"reqId"`
	Mode   string `json:"mode,omitempty"` // FileModePresigned | FileModeRelay
	OssKey string `json:"ossKey,omitempty"`
	URL    string `json:"url,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RemoteFilePutRequest —— 发起机请求目标机拉取中转件并沙箱落盘（写类，过授权门）。
// Path 相对目标机默认工作区解析（绝对路径仅当落在工作区内时接受），沙箱 = resolveInWorkspace。
type RemoteFilePutRequest struct {
	ReqID           string           `json:"reqId"`
	OriginMachineID string           `json:"originMachineId,omitempty"` // daemon 自报，relay 以连接登记为准权威覆盖
	TargetMachineID string           `json:"targetMachineId"`
	OriginActor     string           `json:"originActor,omitempty"` // 不可信，仅审计留证
	SessionID       string           `json:"sessionId,omitempty"`   // 发起会话（会话作用域 key 校验 + 面板事件关联）
	Path            string           `json:"path"`                  // 目标机侧落盘路径（workspace 内）
	OssKey          string           `json:"ossKey,omitempty"`      // presigned：会话作用域 key；relay：blob dataRef
	GetURL          string           `json:"getUrl,omitempty"`      // relay→目标机补全：预签名 GET（presigned 模式）
	Size            int64            `json:"size,omitempty"`
	Digest          string           `json:"digest,omitempty"` // 内容 sha256-hex（发起 daemon 算），目标机到达即校、不符拒落盘
	Mode            string           `json:"mode,omitempty"`   // FileModePresigned | FileModeRelay
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// RemoteFilePutResponse —— 目标机落盘结果 / relay 侧诚实错误，回投发起机。
// Status 取 RemoteStatus*（ok / op_password_required / denied / rejected / error）。
type RemoteFilePutResponse struct {
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"`
	TargetMachineID string `json:"targetMachineId,omitempty"`
	Status          string `json:"status"`
	Path            string `json:"path,omitempty"`
	Error           string `json:"error,omitempty"`
}

// RemoteFileReadRequest —— 发起机请求读回目标机 workspace 内某文件（写类口径，过授权门）。
type RemoteFileReadRequest struct {
	ReqID           string           `json:"reqId"`
	OriginMachineID string           `json:"originMachineId,omitempty"` // daemon 自报，relay 权威覆盖
	TargetMachineID string           `json:"targetMachineId"`
	OriginActor     string           `json:"originActor,omitempty"` // 不可信，仅审计留证
	SessionID       string           `json:"sessionId,omitempty"`
	Path            string           `json:"path"`             // 目标机侧文件路径（workspace 内）
	PutURL          string           `json:"putUrl,omitempty"` // relay→目标机补全：预签名 PUT（presigned 模式）
	OssKey          string           `json:"ossKey,omitempty"` // relay 铸的会话作用域上传位 key
	Mode            string           `json:"mode,omitempty"`   // relay→目标机补全：FileModePresigned | FileModeRelay
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// RemoteFileReadResponse —— 目标机「字节已上传中转位」回执 / relay 侧诚实错误，回投发起机。
// presigned：OssKey 回显会话作用域 key（发起机再经 slot(down) 铸 GET）；relay：OssKey=blob dataRef。
type RemoteFileReadResponse struct {
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"`
	TargetMachineID string `json:"targetMachineId,omitempty"`
	Status          string `json:"status"`
	Name            string `json:"name,omitempty"`
	OssKey          string `json:"ossKey,omitempty"`
	Mode            string `json:"mode,omitempty"` // FileModePresigned | FileModeRelay（目标机回显实际所走）
	Size            int64  `json:"size,omitempty"`
	Digest          string `json:"digest,omitempty"` // 文件 sha256-hex（目标机算），发起机下载后校验
	Error           string `json:"error,omitempty"`
}

// SessionFileEvent —— 会话临时文件面板实时事件。
// Name 空 + Status=deleted 表示本会话临时文件整体清空（relay purge 后广播）。
type SessionFileEvent struct {
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"` // relay 以连接登记身份补全（daemon 自报不被信任）
	Name      string `json:"name,omitempty"`
	Direction string `json:"direction,omitempty"` // SessionFileUp | SessionFileDown
	Size      int64  `json:"size,omitempty"`
	Status    string `json:"status"`           // transferring | done | deleted
	Kind      string `json:"kind,omitempty"`   // 可选：image / pdf / html（复用 FilePreviewKind*，web 给缩略图分支）
	OssRef    string `json:"ossRef,omitempty"` // 可选：缩略图引用（本期不铸，预留）
	// At 是这件事发生的时刻。面板按它倒序、并在悬停时说出「什么时候传的」——
	// 在这之前面板只有到达顺序，回灌历史后连顺序都不成立。老 daemon 不填时 relay 补当前时刻。
	At time.Time `json:"at,omitempty"`
	// Peer 是这次传输的对端机器：发起侧填目标机、承接侧填发起机。一次传输在两端各记一条，
	// 面板据此把它们合成一行「A ⇄ B」，而不是上下行各占一行。
	// relay 不据此做任何授权判断——它只是给人看的一句话。
	Peer string `json:"peer,omitempty"`
}

// SessionFilesPurge —— 会话结束通知 relay 清该会话作用域 OSS 临时文件。
type SessionFilesPurge struct {
	SessionID string `json:"sessionId"`
}
