package relay

import "github.com/lumenlanai/kite/wire"

type MCPToolInput struct {
	Name     string `json:"name"`
	Access   string `json:"access"`
	ReadOnly bool   `json:"readOnly"`
}

type MCPAuthInput struct {
	Kind              string `json:"kind"`
	TokenHeader       string `json:"tokenHeader,omitempty"`
	TokenPrefix       string `json:"tokenPrefix,omitempty"`
	OAuthClientID     string `json:"oauthClientId,omitempty"`
	OAuthClientSecret string `json:"oauthClientSecret,omitempty"`
	TrustCerts        string `json:"trustCerts,omitempty"`
}

type MCPServiceInput struct {
	EgressMachineID *string        `json:"egressMachineId,omitempty"`
	EgressHosts     []string       `json:"egressHosts,omitempty"`
	Scope           wire.MCPSource `json:"scope"`
	ScopeID         string         `json:"scopeId,omitempty"`
	Name            string         `json:"name"`
	DisplayName     string         `json:"displayName"`
	Endpoint        string         `json:"endpoint"`
	Auth            MCPAuthInput   `json:"auth"`
	Confirm         bool           `json:"confirm,omitempty"`
	Tools           []MCPToolInput `json:"tools,omitempty"`
}

type MCPServicePatch struct {
	EgressMachineID   *string        `json:"egressMachineId,omitempty"`
	EgressHosts       []string       `json:"egressHosts,omitempty"`
	DisplayName       *string        `json:"displayName,omitempty"`
	State             *string        `json:"state,omitempty"`
	Tools             []MCPToolInput `json:"tools,omitempty"`
	OAuthClientSecret *string        `json:"oauthClientSecret,omitempty"`
	TrustCerts        *string        `json:"trustCerts,omitempty"`
}

type MCPServiceToolView struct {
	Name        string `json:"name"`
	ExposedName string `json:"exposedName"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description"`
	ReadOnly    bool   `json:"readOnly"`
	Access      string `json:"access"`
	Mine        string `json:"mine"`
}

type MCPServiceView struct {
	Egress      *mcpServiceEgressView `json:"egress,omitempty"`
	ID          string                `json:"id"`
	Name        string                `json:"name"`
	DisplayName string                `json:"displayName"`
	Source      wire.MCPSource        `json:"source"`
	SourceName  string                `json:"sourceName"`
	AuthKind    string                `json:"authKind"`
	State       string                `json:"state"`
	Access      string                `json:"access"`
	ShadowedBy  wire.MCPSource        `json:"shadowedBy,omitempty"`
	RevokedBy   string                `json:"revokedBy,omitempty"`
	RevokedAt   int64                 `json:"revokedAt,omitempty"`
	Manageable  bool                  `json:"manageable"`
	Endpoint    string                `json:"endpoint,omitempty"`
	TrustCerts  string                `json:"trustCerts,omitempty"`
	CatalogAt   int64                 `json:"catalogAt,omitempty"`
	Setup       string                `json:"setup,omitempty"`
	Tools       []MCPServiceToolView  `json:"tools"`
}

type mcpServiceEgressView struct {
	MachineID    string   `json:"machineId"`
	MachineName  string   `json:"machineName"`
	State        string   `json:"state"`
	Hosts        []string `json:"hosts"`
	PendingHosts []string `json:"pendingHosts,omitempty"`
}

type mcpEgressMachineView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

type MCPServiceCheck struct {
	Outcome    string         `json:"outcome,omitempty"`
	ExtraHosts []string       `json:"extraHosts,omitempty"`
	AuthKind   string         `json:"authKind"`
	Tools      []MCPToolInput `json:"tools"`
	Setup      string         `json:"setup,omitempty"`
}

type MCPServiceCheckResponse struct {
	Check MCPServiceCheck `json:"check"`
}

type MCPBindingView struct {
	Access    string `json:"access"`
	RevokedBy string `json:"revokedBy,omitempty"`
	RevokedAt int64  `json:"revokedAt,omitempty"`
}

type MCPBindingTokenInput struct {
	Token         string `json:"token,omitempty"`
	CredentialRef string `json:"credentialRef,omitempty"`
}

type MCPBindingStart struct {
	Kind         string `json:"kind"`
	AuthorizeURL string `json:"authorizeUrl"`
}

type MCPOAuthInput struct {
	State     string `json:"state"`
	Code      string `json:"code"`
	Error     string `json:"error,omitempty"`
	Iss       string `json:"iss,omitempty"`
	IssuerKey string `json:"issuerKey,omitempty"`
}

type SkillToolRefView struct {
	Ref  string `json:"ref"`
	Mine string `json:"mine"`
}

type SkillView struct {
	ID         string             `json:"id"`
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Summary    string             `json:"summary"`
	Source     wire.MCPSource     `json:"source"`
	SourceName string             `json:"sourceName"`
	State      string             `json:"state"`
	Effect     string             `json:"effect"`
	ShadowedBy wire.MCPSource     `json:"shadowedBy,omitempty"`
	Publish    string             `json:"publish,omitempty"`
	Manageable bool               `json:"manageable"`
	Version    int                `json:"version"`
	ToolRefs   []SkillToolRefView `json:"toolRefs"`
}

type SkillDetail struct {
	SkillView
	Body string `json:"body"`
}

type SkillInput struct {
	Scope    wire.MCPSource `json:"scope"`
	ScopeID  string         `json:"scopeId,omitempty"`
	Name     string         `json:"name"`
	Title    string         `json:"title"`
	Summary  string         `json:"summary"`
	Body     string         `json:"body"`
	ToolRefs []string       `json:"toolRefs"`
}

type SkillPatch struct {
	Title    *string   `json:"title,omitempty"`
	Summary  *string   `json:"summary,omitempty"`
	Body     *string   `json:"body,omitempty"`
	ToolRefs *[]string `json:"toolRefs,omitempty"`
	State    *string   `json:"state,omitempty"`
}

type MCPLimitsView struct {
	Version     int64                    `json:"version"`
	Values      wire.MCPLimitValues      `json:"values"`
	UpdatedBy   string                   `json:"updatedBy,omitempty"`
	UpdatedAt   int64                    `json:"updatedAt,omitempty"`
	Recommended wire.MCPLimitValues      `json:"recommended"`
	Basis       mcpLimitBasis            `json:"basis"`
	Ranges      map[string]mcpLimitRange `json:"ranges"`
}

type mcpLimitBasis struct {
	MilliCores int64  `json:"milliCores"`
	CPUFrom    string `json:"cpuFrom"`
	MemoryMiB  *int64 `json:"memoryMiB,omitempty"`
	Estimated  bool   `json:"estimated"`
}

type mcpEffectiveLimitView struct {
	Services mcpServiceLimitView `json:"services"`
}

type mcpServiceLimitView struct {
	Used int `json:"used"`
	Max  int `json:"max"`
}

type MCPEffectiveView struct {
	Limits           *mcpEffectiveLimitView `json:"limits,omitempty"`
	LimitsManageable bool                   `json:"limitsManageable,omitempty"`
	Rev              string                 `json:"rev"`
	Services         []MCPServiceView       `json:"services"`
	Skills           []SkillView            `json:"skills"`
}

type MCPCertProblem struct {
	Problem     string   `json:"problem"`
	Subject     string   `json:"subject"`
	Fingerprint string   `json:"fingerprint"`
	NotAfter    int64    `json:"notAfter"`
	Names       []string `json:"names"`
}

type MCPErrorResponse struct {
	UsedBy            []wire.VaultUse `json:"usedBy,omitempty"`
	RetryAfterSec     int             `json:"retryAfterSec,omitempty"`
	Affected          int             `json:"affected,omitempty"`
	InstallID         string          `json:"installId,omitempty"`
	ServiceID         string          `json:"serviceId,omitempty"`
	NeedCore          string          `json:"needCore,omitempty"`
	Cert              *MCPCertProblem `json:"cert,omitempty"`
	SuggestedAuthKind string          `json:"suggestedAuthKind,omitempty"`
	ChosenAuthKind    string          `json:"chosenAuthKind,omitempty"`
	AllowedScopes     []string        `json:"allowedScopes,omitempty"`
	Target            string          `json:"target,omitempty"`
	Guidance          string          `json:"guidance,omitempty"`
	MachineState      string          `json:"machineState,omitempty"`
	Code              string          `json:"code"`
	Field             string          `json:"field,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	Message           string          `json:"message"`
	Limit             int             `json:"limit,omitempty"`
	ConflictScope     wire.MCPSource  `json:"conflictScope,omitempty"`
	Use               string          `json:"use,omitempty"`
	Retryable         *bool           `json:"retryable,omitempty"`
	AvailableVersion  string          `json:"availableVersion,omitempty"`
	CurrentVersion    *int64          `json:"currentVersion,omitempty"`
}
