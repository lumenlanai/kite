package ext

import "github.com/lumenlanai/kite/wire"

// DispatchRequest 是一次派发请求里与分档有关的四个字段。
type DispatchRequest struct {
	Tier, Agent, Model, Effort, Scene string
}

// DispatchEffective 是解析后的生效配置。Model / Effort 为空 = 智能体自己的默认。
// Tier 是真正贡献了取值的那个分档的任务类型（没有分档参与时为空）。
type DispatchEffective struct {
	TierFallback *wire.TierFallback `json:"tierFallback,omitempty"`
	Agent        string             `json:"agent"`
	Model        string             `json:"model"`
	Effort       string             `json:"effort"`
	Source       string             `json:"source"`
	Tier         string             `json:"tier,omitempty"`
}

type MemorySearchArgs struct {
	Layers        []MemoryLayer `json:"-"`
	Repo          string        `json:"-"`
	IDs           []string      `json:"ids,omitempty"`
	Folder        string        `json:"folder,omitempty"`
	Scene         string        `json:"scene,omitempty"`
	Kind          string        `json:"kind,omitempty"`
	IncludeGlobal bool          `json:"includeGlobal,omitempty"`
	Depth         int           `json:"depth,omitempty"`
	IndexOnly     bool          `json:"indexOnly,omitempty"`
	Category      string        `json:"category,omitempty"`
	Query         string        `json:"query,omitempty"`
	ProjectID     string        `json:"projectId,omitempty"`
	// Sort：relevance（默认）/ recent（最近改过的）/
	// frequent（最常被读到的）/ created（最近记下的）。
	Sort            string `json:"sort,omitempty"`
	IncludeDisabled bool   `json:"includeDisabled,omitempty"`
	Limit           int    `json:"limit,omitempty"`
}

type TeamFileAudience string

const (
	TeamFileBrowser   TeamFileAudience = "browser"
	TeamFileWorkspace TeamFileAudience = "workspace"
)

// 三权分立：后台分账户分权——系统管理员（运维 / 公告 / 配置）、审计管理员（审计查询 / 导出 /
// 链校验）、安全管理员（step-up 策略 / 锁定阈值 / 密钥轮换触发等安全配置）。三类互不越权（审计管理员不能改
// 安全配置、系统管理员不能导审计），最小权限 + 职责分离，禁共享账户（审计可追溯到 JWT sub，已有）。
type Role string

const (
	RoleSystemAdmin   Role = "system"
	RoleAuditAdmin    Role = "audit"
	RoleSecurityAdmin Role = "security"
)

type TeamShareSuspendedReason string
