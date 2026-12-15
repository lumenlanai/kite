package wire

import (
	"encoding/json"
	"time"
)

type PluginSource string // "official" | "builtin" | "third_party" | "custom"
type PluginKind string   // "package" | "custom_tools" | "custom_guide" | "ops_builtin"

type PluginRunOn struct {
	Kind        string `json:"kind"` // "remote" | "cloud" | "machine"
	MachineID   string `json:"machineId,omitempty"`
	MachineName string `json:"machineName,omitempty"`
}

type PluginTool struct {
	Name         string    `json:"name"` // 暴露名
	Label        LocalText `json:"label"`
	Risk         string    `json:"risk"` // read|write|cost|delete|unrated
	ConfirmWrite bool      `json:"confirmWrite,omitempty"`
}

type PluginPermissions struct {
	Tools       []PluginTool       `json:"tools"` // 不含 internal
	Credentials *PluginCredentials `json:"credentials,omitempty"`
	Hosts       []string           `json:"hosts"`
	RunOptions  []string           `json:"runOptions"`
}

type PluginCredentials struct {
	Fields []OpsCredField `json:"fields"`
	Help   LocalText      `json:"help"`
}

type PluginRiskChange struct {
	Tool  string `json:"tool"`
	Field string `json:"field"` // risk|confirmWrite|previewTool|internal|server
	From  string `json:"from"`
	To    string `json:"to"`
}

type PluginDiff struct {
	Added              []PluginTool       `json:"added"`
	Removed            []PluginTool       `json:"removed"`
	Changed            []PluginRiskChange `json:"changed"`
	CredentialsChanged bool               `json:"credentialsChanged"`
	HostsChanged       []string           `json:"hostsChanged"`
	ServersChanged     bool               `json:"serversChanged"`
	Widens             bool               `json:"widens"`
}

type PluginCard struct {
	ID       string    `json:"id"`
	Position string    `json:"position"` // plugin_detail | ops_connection
	Kind     string    `json:"kind"`     // status | metric | list | actions
	Title    LocalText `json:"title"`
}

type PluginView struct {
	InstallID        string            `json:"installId"` // package: ad_…；custom_tools / ops_builtin: mcp_…；custom_guide: skill_…
	Kind             PluginKind        `json:"kind"`
	Name             string            `json:"name"`
	ToolPrefix       string            `json:"toolPrefix,omitempty"` // 仅 package
	DisplayName      LocalText         `json:"displayName"`
	Description      string            `json:"description"`
	Category         string            `json:"category"`          // custom_* 固定为 "custom"
	Version          string            `json:"version,omitempty"` // 仅 package
	Source           PluginSource      `json:"source"`
	Publisher        string            `json:"publisher"`
	Scope            MCPSource         `json:"scope"`
	State            string            `json:"state"`
	Code             string            `json:"code,omitempty"`
	RunOn            PluginRunOn       `json:"runOn"` // custom_tools: kind="remote"，有访问来源电脑时带 machineId
	ServiceID        string            `json:"serviceId,omitempty"`
	SkillID          string            `json:"skillId,omitempty"` // custom_guide
	CredentialState  string            `json:"credentialState"`
	AvailableVersion string            `json:"availableVersion,omitempty"`
	AvailableDiff    *PluginDiff       `json:"availableDiff,omitempty"`
	MissingTools     []string          `json:"missingTools,omitempty"`
	Permissions      PluginPermissions `json:"permissions"` // custom_tools: 工具与生效档位来自工具行；custom_guide: 空
	Cards            []PluginCard      `json:"cards"`
	Custom           *PluginCustom     `json:"custom,omitempty"`
	Editable         bool              `json:"editable"`
}

type PluginCustom struct { // 只在 custom_* 上出现；字段取自现有 wire.MCPService / wire.Skill
	EndpointHost string   `json:"endpointHost,omitempty"` // custom_tools
	AuthKind     string   `json:"authKind,omitempty"`     // none|token|oauth|auto
	Members      []string `json:"members,omitempty"`      // 团队范围的成员限定
	Title        string   `json:"title,omitempty"`        // custom_guide
	Summary      string   `json:"summary,omitempty"`
	ToolRefs     []string `json:"toolRefs,omitempty"`
}

type PluginListing struct {
	Name        string       `json:"name"`
	DisplayName LocalText    `json:"displayName"`
	Description string       `json:"description"`
	Category    string       `json:"category"`
	Version     string       `json:"version"`
	Source      PluginSource `json:"source"`
	InstallID   string       `json:"installId,omitempty"`
}

type PluginInstallPreview struct {
	InspectID   string            `json:"inspectId"`
	Listing     PluginListing     `json:"listing"`
	Permissions PluginPermissions `json:"permissions"`
	Signed      bool              `json:"signed"`
	SHA256      string            `json:"sha256"`
	PreviewHash string            `json:"previewHash"`
}

type PluginCardData struct {
	ID     string          `json:"id"`
	Status string          `json:"status"` // ok|empty|unreachable|permission_denied|unsupported
	Data   json.RawMessage `json:"data,omitempty"`
	At     time.Time       `json:"at"`
}

type PluginInstallResult struct {
	Status      string      `json:"status"` // installed|needs_confirmation|already_installed|upgraded
	Plugin      *PluginView `json:"plugin,omitempty"`
	CallID      string      `json:"callId,omitempty"`
	DecisionIDs []string    `json:"decisionIds,omitempty"`
	Preview     *OpsPreview `json:"preview,omitempty"`
	ConnectCard string      `json:"connectCard,omitempty"`
}
