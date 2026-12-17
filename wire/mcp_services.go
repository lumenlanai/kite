package wire

import "encoding/json"

const TypeMCPServicesChanged Type = "mcp.services.changed" // relay → daemon
const CapMCPServicesV1 = "mcp.services.v1"                 // daemon hello caps

const (
	MethodMCPServicesList = "kite_mcp_services_list"
	MethodMCPServicesCall = "kite_mcp_services_call"
)

type MCPServicesChanged struct {
	SessionIDs []string `json:"sessionIds"` // 本电脑上受影响的会话
	Rev        string   `json:"rev"`
}

type MCPSource string // "org" | "team" | "user"

// 内部方法 kite_mcp_services_list 的 Data（经 ActionToolRequest/Response，不对模型开放）
type MCPServicesList struct {
	Rev                string           `json:"rev"`
	Tools              []MCPServiceTool `json:"tools"`             // Filtered by session type, up to 128.
	Omitted            int              `json:"omitted,omitempty"` // 超过 128 未列出的可用工具数
	Skills             []MCPSkillIndex  `json:"skills"`            // Effective skill index, up to 20.
	LimitsManageable   bool             `json:"limitsManageable,omitempty"`
	SkillsOmitted      int              `json:"skillsOmitted,omitempty"`
	AddonTools         []string         `json:"addonTools,omitempty"`
	AddonToolsComplete bool             `json:"addonToolsComplete,omitempty"`
}
type MCPServiceTool struct {
	Name         string          `json:"name"` // 暴露名 ≤48
	Service      string          `json:"service"`
	ServiceTitle string          `json:"serviceTitle"`
	Source       MCPSource       `json:"source"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description"`        // 「[显示名] 」+ 上游说明，合计 ≤1024 字符
	InputSchema  json.RawMessage `json:"inputSchema"`        // ≤8 KB
	ReadOnly     bool            `json:"readOnly,omitempty"` // 管理员确认的标记
	NeedsBinding bool            `json:"needsBinding,omitempty"`
	Risk         string          `json:"risk,omitempty"` // read | write | cost | delete | unrated
	Plugin       string          `json:"plugin,omitempty"`
}
type MCPSkillIndex struct {
	Name    string    `json:"name"`
	Title   string    `json:"title"`
	Summary string    `json:"summary"`
	Source  MCPSource `json:"source"`
}

// 内部方法 kite_mcp_services_call 的 Arguments
type MCPServicesCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// 成功时 Data = 加了来源说明的 CallToolResult（content / isError / structuredContent / _meta）。
// A denied reply carries MCPServicesDenied in Detail.
type MCPServicesDenied struct {
	Code          string `json:"code"`
	Field         string `json:"field,omitempty"`
	Service       string `json:"service,omitempty"`
	Tool          string `json:"tool,omitempty"`
	BindURL       string `json:"bindUrl,omitempty"` // 只会是云鸢绑定页链接（I7）
	Machine       string `json:"machine,omitempty"`
	MachineState  string `json:"machineState,omitempty"`
	Window        string `json:"window,omitempty"`
	RetryAfterSec int    `json:"retryAfterSec,omitempty"`
	Next          string `json:"next"` // 给模型转述的下一步，一句话
	Reason        string `json:"reason,omitempty"`
	VendorCode    string `json:"vendorCode,omitempty"`
	Use           string `json:"use,omitempty"`
	Retryable     *bool  `json:"retryable,omitempty"`
	// AvailableVersion names a newer version that replaces a revoked one.
	AvailableVersion string `json:"availableVersion,omitempty"`
}

type MCPChangePreview struct {
	Op                string             `json:"op"`
	Scope             string             `json:"scope"`
	ScopeName         string             `json:"scopeName"`
	ServiceID         string             `json:"serviceId,omitempty"`
	Name              string             `json:"name"`
	DisplayName       string             `json:"displayName"`
	Endpoint          string             `json:"endpoint,omitempty"` // 登记、撤回时给完整地址
	AuthKind          string             `json:"authKind,omitempty"`
	Outcome           string             `json:"outcome,omitempty"`
	Tools             []MCPChangeTool    `json:"tools,omitempty"`
	Audience          []string           `json:"audience,omitempty"` // 团队显示名；"*" = 全组织
	Member            string             `json:"member,omitempty"`   // 成员显示名
	Tool              string             `json:"tool,omitempty"`
	Deletes           *MCPChangeDeletes  `json:"deletes,omitempty"`         // {bindings, grants}
	Shadows           []string           `json:"shadows,omitempty"`         // 将覆盖的同名团队服务
	AudienceMembers   []string           `json:"audienceMembers,omitempty"` // 指定成员的显示名
	ShadowMembers     []MCPShadowMembers `json:"shadowMembers,omitempty"`   // 将覆盖：某团队中 N 人的同名服务
	PreviewHash       string             `json:"previewHash"`
	Egress            *MCPChangeEgress   `json:"egress,omitempty"`
	CheckAfterConfirm bool               `json:"checkAfterConfirm,omitempty"`
	ExtraHosts        []string           `json:"extraHosts,omitempty"`
	Limits            *MCPChangeLimits   `json:"limits,omitempty"`
	Result            *MCPChangeResult   `json:"result,omitempty"` // {status: applied|rejected|failed, code?}
}

// MCPShadowMembers 是指定成员发布时被覆盖的同名团队服务：Team 为团队显示名，Count 为该团队中受影响的人数。
type MCPShadowMembers struct {
	Team  string `json:"team"`
	Count int    `json:"count"`
}

type MCPChangeEgress struct {
	Machine string `json:"machine"`
	Before  string `json:"before,omitempty"`
	Plain   bool   `json:"plain,omitempty"`
}

type MCPChangeLimits struct {
	Version     int64          `json:"version"`
	Before      MCPLimitValues `json:"before"`
	After       MCPLimitValues `json:"after"`
	Recommended MCPLimitValues `json:"recommended"`
}

type MCPLimitValues struct {
	MaxUserServices    int `json:"maxUserServices"`
	BindingCallsPerMin int `json:"bindingCallsPerMin"`
	UserCallsPerMin    int `json:"userCallsPerMin"`
	UserCallsPerDay    int `json:"userCallsPerDay"`
}

type MCPChangeTool struct {
	Name     string         `json:"name"`
	Access   string         `json:"access"`
	ReadOnly bool           `json:"readOnly"`
	Before   *MCPChangeTool `json:"before,omitempty"`
}
type MCPChangeDeletes struct {
	Bindings int `json:"bindings"`
	Grants   int `json:"grants"`
}
type MCPChangeResult struct {
	Status    string `json:"status"`
	Code      string `json:"code,omitempty"`
	ServiceID string `json:"serviceId,omitempty"`
}
type SkillChangePreview struct {
	Op         string   `json:"op"`
	Scope      string   `json:"scope"`
	ScopeName  string   `json:"scopeName"`
	SkillID    string   `json:"skillId,omitempty"`
	Name       string   `json:"name"`
	Title      string   `json:"title"`
	Summary    string   `json:"summary"`
	Body       string   `json:"body,omitempty"`       // 新建或修改后的全文
	BodyBefore string   `json:"bodyBefore,omitempty"` // 修改前全文，界面按两段渲染差异
	ToolRefs   []string `json:"toolRefs,omitempty"`
	Publish    string   `json:"publish,omitempty"`
	TeamName   string   `json:"teamName,omitempty"`
	// AudienceMembers 指定成员的显示名。
	AudienceMembers []string         `json:"audienceMembers,omitempty"`
	PreviewHash     string           `json:"previewHash"`
	Result          *MCPChangeResult `json:"result,omitempty"`
}
