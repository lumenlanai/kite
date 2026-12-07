package ext

import (
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// DelegatedTask 是一次跨机委派的一等对象。
type DelegatedTask struct {
	ID            string    `json:"id"`
	Owner         string    `json:"-"` // 归属 account（owner 边界，不下发）
	OriginKind    string    `json:"originKind"`
	OriginID      string    `json:"originId"` // agent: 发起机 machineId；console: actor
	TargetMachine string    `json:"targetMachine"`
	TargetAgent   string    `json:"targetAgent,omitempty"`
	Action        string    `json:"action"`  // wire.RemoteActionExec / RemoteActionAgent
	Mode          string    `json:"mode"`    // quick / attended（A1 只 quick）
	Summary       string    `json:"summary"` // 命令 / prompt 摘要（截断，不存全文）
	Status        string    `json:"status"`
	Result        string    `json:"result,omitempty"`
	Error         string    `json:"error,omitempty"`
	ReqID         string    `json:"-"`                   // 关联的跨机 reqId（quick 回投 Complete 用；不下发）
	SessionID     string    `json:"sessionId,omitempty"` // attended：关联的目标机会话 id（控制台据此打开实时终端）
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// SessionArchive 是一条会话归档索引（对应 session_archives 表）。
// 内容（jsonl/md/meta）在 OSS，本结构只是「这条归档存在 + 归谁 + 三对象 Key + 状态」的可查索引。
type SessionArchive struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	AccountID string `json:"accountId"`
	MachineID string `json:"machineId"`
	// MachineName —— 归档创建时由 relay 从 registry 解析的机器显示名（DisplayName||Hostname，[修真机反馈]）。
	// 归档是历史记录、自包含：机器日后重接入换 id / 被撤，web 仍直接显此名而非裸 machineId。空=旧归档（未存）。
	MachineName   string     `json:"machineName,omitempty"`
	Title         string     `json:"title"`
	Vendor        string     `json:"vendor"`
	Workspace     string     `json:"workspace"`
	KeyJSONL      string     `json:"-"` // OSS Key 不外泄给 web（防越权直构造）
	KeyMD         string     `json:"-"`
	KeyMeta       string     `json:"-"`
	Status        string     `json:"status"` // archived / deleted
	StorageStatus string     `json:"storageStatus"`
	Redacted      bool       `json:"redacted"`
	RawSize       int64      `json:"rawSize"`
	ArchivedAt    time.Time  `json:"archivedAt"`
	DeletedAt     *time.Time `json:"-"`
	// DigestedAt —— 这条归档**什么时候被纳入记忆**的。
	// 归档接口带回该字段供归档页展示。
	// 空值表示归档尚未纳入记忆。
	DigestedAt *time.Time `json:"digestedAt,omitempty"`
}

type DigestTeamProposal struct {
	Layer              MemoryLayer `json:"layer"`
	Kind               string      `json:"kind"`
	Title              string      `json:"title,omitempty"`
	Purpose            string      `json:"purpose,omitempty"`
	Content            string      `json:"content"`
	EvidenceArchiveIDs []string    `json:"evidenceArchiveIds"`
}

type MemoryLayer string

type AppRun struct {
	ImageKeys       []string          `json:"-"`
	CallbackBody    json.RawMessage   `json:"-"`
	CallbackEnc     []byte            `json:"-"`
	CallbackAckAt   *time.Time        `json:"-"`
	TicketExpiresAt time.Time         `json:"-"`
	SiteTaken       bool              `json:"-"`
	AwayCount       int               `json:"-"`
	RunID           string            `json:"runId"`
	Owner           string            `json:"-"`
	WorkID          string            `json:"-"`
	QuoteID         string            `json:"-"`
	RequestHash     string            `json:"-"`
	MachineID       string            `json:"-"`
	MachineName     string            `json:"machineName"`
	Kind            string            `json:"-"`
	Agent           string            `json:"-"`
	AgentVersion    string            `json:"-"`
	State           string            `json:"state"`
	Step            string            `json:"step"`
	EndCode         string            `json:"endCode"`
	Phase           string            `json:"phase"`
	PhaseAt         *time.Time        `json:"phaseAt"`
	Steps           []wire.AppRunStep `json:"steps"`
	MachineAway     bool              `json:"machineAway"`
	AwaySince       *time.Time        `json:"-"`
	CreatedAt       time.Time         `json:"-"`
	FinishedAt      *time.Time        `json:"-"`
	Images          int               `json:"-"`
	Revision        uint64            `json:"-"`
}

// Clone makes the mutable payload of an app run independent of its stored copy.
func (v AppRun) Clone() AppRun {
	v.ImageKeys = append([]string{}, v.ImageKeys...)
	v.CallbackEnc = append([]byte(nil), v.CallbackEnc...)
	v.CallbackBody = append(json.RawMessage(nil), v.CallbackBody...)
	v.Steps = append([]wire.AppRunStep{}, v.Steps...)
	return v
}
