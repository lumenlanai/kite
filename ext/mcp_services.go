package ext

import (
	"context"
	"errors"
)

type MCPScopeKind string // "user" | "team" | "org"
type MCPScope struct {
	Active         bool
	TeamID         string
	Services       []string            // 对该成员可见的组织/团队层服务 id
	Grants         map[string][]string // 服务 id → 已单独获准的工具
	Revoked        map[string][]string // 服务 id → 授权已撤销的工具（只用于显示）
	Skills         []string            // 生效的组织/团队层 Skill id
	OptionalSkills []string            // 已发布为 optional、本团队未启用的组织 Skill id
	// TeamLayer 为真时，TeamID 层登记的全部服务与 Skill 对该成员可见，不必列进 Services / Skills。
	TeamLayer bool
	// EnabledOptionalSkills 是 Skills 中「组织层 optional、本团队已启用」的 id，只决定 Skill 索引顺序；不在 Skills 里的 id 被忽略。
	EnabledOptionalSkills []string
}

// MCPEntryRef 指向核心刚撤回的组织/团队层条目。
type MCPEntryRef struct {
	Kind    string // "service" | "skill"
	ID      string
	Scope   MCPScopeKind // "team" | "org"
	ScopeID string
}

type MCPScopeChange struct {
	Op        string   `json:"op"` // publish | grant_tool | revoke_tool | revoke_member | restore_member | skill_publish | skill_team_enable | skill_team_disable
	ServiceID string   `json:"serviceId,omitempty"`
	SkillID   string   `json:"skillId,omitempty"`
	TeamIDs   []string `json:"teamIds,omitempty"` // publish：["*"] 为全组织
	// MemberIDs：publish / skill_publish 的指定成员（成员 id，≤200）。与 TeamIDs 同为整组替换。
	MemberIDs []string `json:"memberIds,omitempty"`
	Tool      string   `json:"tool,omitempty"`
	MemberID  string   `json:"memberId,omitempty"`
	Mode      string   `json:"mode,omitempty"` // required | optional
}

type MCPHost interface {
	RevokeMemberAccess(ctx context.Context, serviceID, member, by string) error
	RestoreMemberAccess(ctx context.Context, serviceID, member string) error
	ServicesChanged(ctx context.Context, members []string)
	ServiceRecord(ctx context.Context, id string) (MCPServiceRecord, bool, error)
	SkillRecord(ctx context.Context, id string) (SkillRecord, bool, error)
	// ServiceRecordsNamed 列出团队层名为 name 的服务；teamIDs 为空表示全部团队，至多 200 个。
	// 记录的 Tools 恒为空（要工具清单用 ServiceRecord）；按 ScopeID、ID 升序。不判操作者权限。
	ServiceRecordsNamed(ctx context.Context, name string, teamIDs []string) ([]MCPServiceRecord, error)
	// MemberAccess 回 members 中每个成员在该服务上的访问状态，值为
	// available | unbound | pending | authorized | expired | revoked，每个请求的成员都在结果里。
	// members 至多 200 个；不含凭据；不判操作者权限。
	MemberAccess(ctx context.Context, serviceID string, members []string) (map[string]string, error)
}

// MCPServiceRecord is the credential-free catalog record available to edition policy.
type MCPServiceRecord struct {
	ID          string
	Scope       MCPScopeKind
	ScopeID     string
	Name        string
	DisplayName string
	State       string
	Tools       []MCPToolRecord
}

type MCPToolRecord struct {
	Name     string
	Access   string
	ReadOnly bool
}

// SkillRecord contains the publication fields available to edition policy.
type SkillRecord struct {
	ID      string
	Scope   MCPScopeKind
	ScopeID string
	Name    string
	Title   string
	State   string
}

type MCPCredentialChoice struct {
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	UpdatedAt int64  `json:"updatedAt"`
}

type MCPCredentialVault interface {
	ListMCPCredentials(ctx context.Context, member string) ([]MCPCredentialChoice, error)
	// UseMCPCredential verifies ownership. Missing, withdrawn or foreign
	// references return ErrMCPCredentialGone.
	UseMCPCredential(ctx context.Context, member, ref, serviceID string) ([]byte, error)
}

var ErrMCPCredentialGone = errors.New("mcp_credential_gone")
