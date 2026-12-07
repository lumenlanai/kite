package ext

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// FinalizationNotice controls whether the session owner receives a notice.
type FinalizationNotice bool

type LoopPhase string

type MachinePresence string

const (
	PresenceOfflineOnly MachinePresence = "offline_only"
	PresenceAllowOnline MachinePresence = "allow_online"
)

type ShellCloseAuditIntent struct {
	Key, SessionID, MachineID string
	Audit                     *ShellCloseAudit
}

type ShellCloseAudit struct {
	At            time.Time
	Actor, Detail string
}

type SessionNotice struct {
	Kind string    `json:"kind"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

type TaskMemberView struct {
	// Lane 仅投影仍可确认的分路关联，不回填历史快照。
	Lane          string         `json:"lane,omitempty"`
	SessionID     string         `json:"sessionId"`
	Role          string         `json:"role"`
	MachineID     string         `json:"machineId,omitempty"`
	MachineName   string         `json:"machineName,omitempty"`
	Agent         string         `json:"agent,omitempty"`
	Workspace     string         `json:"workspace,omitempty"`
	Title         string         `json:"title,omitempty"`
	Goal          string         `json:"goal,omitempty"`
	StartedAt     time.Time      `json:"startedAt"`
	EndedAt       *time.Time     `json:"endedAt,omitempty"`
	Running       bool           `json:"running"`
	SuspendedAt   *time.Time     `json:"suspendedAt,omitempty"`
	Waiting       bool           `json:"waiting,omitempty"`
	Resumable     bool           `json:"resumable,omitempty"`
	Removed       bool           `json:"removed,omitempty"`
	Tidying       bool           `json:"tidying,omitempty"`       // 结束行动时选了要收起，后台正在收起
	WaitingOnline bool           `json:"waitingOnline,omitempty"` // 选了要收起，但机器离线，上线后自动收起
	NotTidied     bool           `json:"notTidied,omitempty"`     // 选了要收起，收起结束后仍留在会话列表里（关闭或移除没成功）；只在后台收起结束后才有
	RemoveNow     bool           `json:"removeNow,omitempty"`     // 在等机器上线才收起，且是云鸢判为已结束、机器离线的：用户可以不等，现在移除
	LastNotice    *SessionNotice `json:"lastNotice,omitempty"`
	ArchiveID     string         `json:"archiveId,omitempty"`
}

type RestartReceipt struct {
	Key          string
	MachineID    string
	Result       wire.DaemonRestartResult
	Actor        string
	At           time.Time
	Audit        *AuditEntry
	AuditPending bool
}

type MachineRemovalRequest struct {
	ContainerRetirement bool
	Owner               string
	MachineID           string
	Presence            MachinePresence
	PreviewHash         string // 空 = 不比对（网页无票路径：预览与执行在同一把锁内）
	CardID              string // mr_… 卡执行时带
}

type AuditOrigin struct {
	IP  string
	UA  string
	Via string // 例如 "source=workbench_mcp credential=cred_x"；网页为空
}

type ActionBinding struct {
	Projects []ActionProjectBinding `json:"projects"`
}

type AttachRequestPending struct {
	ID            string
	Owner         string
	OriginMachine string
	TargetMachine string
	Mode          string
	Kind          string
	Root          string
	Agent         string
	Reason        string
	CreatedAt     time.Time
	TTL           time.Duration
}

type MachineScope struct {
	Agents     []string `json:"agents,omitempty"`     // 允许的 agent（空=不限）
	Workspaces []string `json:"workspaces,omitempty"` // 允许的工作区前缀（空=不限）
	// DefaultAgent —— 该机默认 agent（[B9 真机验反馈]）：委派/起会话未指定 agent 时的回落。
	// 权威落此（machine_tokens.scope 是 JSON 列，加字段免 migration）；空=未设 → 最终由 daemon 兜底 claude。
	DefaultAgent string `json:"defaultAgent,omitempty"`
	// DefaultWorkspace —— 用户在网页 / 智能体工具里为这台机器指定的默认工作目录。空=沿用机器自己上报的目录。
	// 权威落此（同 DefaultAgent，token scope JSON 加字段免 migration）。它是**配置**不是授权：必须落在 Workspaces
	// 白名单内才生效（白名单为空=不限）；之后白名单收窄到容不下它，就回落到机器上报的目录（见 resolveDefaultWorkspace）。
	DefaultWorkspace string `json:"defaultWorkspace,omitempty"`
	// AgentOrder —— owner 配置的 agent 展示顺序。只影响客户端呈现，不参与 scope 授权、默认回落或执行。
	// 权威随 token scope JSON 持久化，跨浏览器/设备从 fleet 快照恢复；空=按产品稳定顺序。
	AgentOrder []string `json:"agentOrder,omitempty"`
	// CloneRoot —— 这台机器上「取回来的项目放哪儿」。
	//
	// 解析工作目录走到第三步（目标机上还没有这个项目）时，仓库落在这个目录之下。
	// 空 = 未配：按该机已记住的工作区推断公共父目录，再兜底到目标机自己的默认根。
	// 权威落 token scope JSON（同 DefaultAgent，加字段免 migration）。
	//
	// 🔴 它是**配置**不是授权：写在这里不等于放宽 Workspaces 那道边界，落点仍要过
	// 目标机的工作区牢笼。授权范围之外的落点由目标机拒绝，不由这里放行。
	CloneRoot string `json:"cloneRoot,omitempty"`
	// AgentPermissions —— 该机「各 agent 默认权限档」（agent 实例名 → vendor 专属档位串）：
	// web 起会话时按选中 agent 取档随 session.start.permissionMode 下发，daemon 按 vendor 档位表
	// 翻成启动参数。relay 入库前与 daemon 启动前都按共享档位表校验；未知 vendor/mode
	// fail-closed 拒绝，不能静默折叠成更宽权限。空=未配（全原生默认）。
	AgentPermissions map[string]string `json:"agentPermissions,omitempty"`
}

type DossierActor struct {
	Kind string
	ID   string // 会话 / 凭据编号；用户本人可空
	// Confirmed：这次写入已经过用户确认（预览 → 确认）。定稿文件的改动、「定稿」本身都要它为真。
	Confirmed bool
	// MachineOK：凭据的机器范围；nil = 账号下全部机器。
	MachineOK func(machineID string) bool
}
