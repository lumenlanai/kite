package ext

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"

	mcptools "github.com/lumenlanai/kite/mcptools"
)

// ServerInventory exposes the cloud-server operations used by core enrollment and fleet startup.
type ServerInventory interface {
	Available() bool
	LockServer(context.Context, string) (func(), error)
	ServerInstalling(context.Context, string, string) (bool, error)
	ClaimMachine(context.Context, string, string) (string, error)
	RestoreBindings(context.Context, func(machine, server string)) error
}

const ServerAccessActionTrustHostKey = "trust_host_key"

type ServerAccessPayload struct {
	Action        string `json:"action"`
	Detail        string `json:"detail"`
	ServerID      string `json:"serverId"`
	ServerName    string `json:"serverName"`
	Command       string `json:"command"`
	Cwd           string `json:"cwd"`
	CommandDigest string `json:"commandDigest"`
}

type ServerAccessError struct{ Code, DecisionID string }

func (e *ServerAccessError) Error() string { return e.Code }

// Tool combines the declaration, access requirements and implementation of a tool.
type Tool struct {
	Def              mcptools.Def
	Scope            ToolScope
	Gate             ToolGate
	MaxArgumentBytes int
	Handle           func(context.Context, ToolCall) (ToolResult, error)
}

type ToolProvider interface {
	Tools() []Tool
}

// DelegatedRequestPolicy applies the installed identity provider's request and tool rules.
type DelegatedRequestPolicy interface {
	RequestAuthorization
	VerificationContext(*gin.Context) context.Context
	HumanActionAllowed(Principal) bool
	AppDecisionIdentity(Principal, string) bool
	LogAppContractCall(*gin.Context, Principal, time.Time)
	NotificationClientKey(Principal) string
	HostedConfigured() bool
	AllowUserMCP(Principal) bool
	ToolScopeAllowed(Principal, string) bool
	MCPCaller(Principal) *AgentCaller
	ActionCaller(Principal) AgentCaller
}

type ToolScope struct {
	AgentScope           string
	UserSession          bool
	UnrestrictedMachines bool
	// Conversation offers read-only member tools and any scope-gated tool through local MCP.
	// Scope-gated tools are listed and callable only in attended ordinary conversations,
	// under the conversation's agent identity.
	// Plugin registration rejects names already used by built-in daemon tools.
	Conversation bool
}

type ToolCall struct {
	Caller     AgentCaller
	Principal  Principal
	Name       string
	Arguments  json.RawMessage
	Bearer     string
	Credential *AgentCaller
	SessionID  string
}

// ToolResult is the payload encoded by the relay's existing MCP transport.
type ToolResult = any

// ToolHost exposes relay tool operations to plugins.
type ToolHost interface {
	AgentTools(AgentCredential) []mcptools.Tool
	AgentToolScope(name string) string
	UserSessionTools() []mcptools.Tool
	ConfirmWorkbench(ctx context.Context, owner, credential, name, token string, run func(frozen json.RawMessage) (any, error)) (any, error)
	IssueWorkbenchPreview(ctx context.Context, owner, credential, name string, frozen any, preview map[string]any) (any, error)
	PostSessionMCP(c *gin.Context)
	ProductSkill() mcptools.ProductSkill
}
