package sessiontools

import (
	"context"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/digest"
)

type mcpOriginKey struct{}

type mcpOrigin struct {
	ip        string
	userAgent string
}

// WithMCPOrigin records the HTTP request origin for tool audit entries.
func WithMCPOrigin(ctx context.Context, ip, userAgent string) context.Context {
	return context.WithValue(ctx, mcpOriginKey{}, mcpOrigin{ip: ip, userAgent: userAgent})
}

// MCPOriginFromContext reads the recorded HTTP request origin.
func MCPOriginFromContext(ctx context.Context) (ip, userAgent string, ok bool) {
	origin, ok := ctx.Value(mcpOriginKey{}).(mcpOrigin)
	return origin.ip, origin.userAgent, ok
}

func TeamDispatchTool(name string) bool {
	return name == GetDispatchPolicy || name == UpdateDispatchPolicy
}

func TeamMemoryReadTool(name string) bool {
	return name == MemoryOverview || name == MemorySearch
}

func IsMachineIdentityTool(name string) bool {
	switch name {
	case PreviewMachineRemoval, GetMachineRemoval, PreviewMachineMerge, GetMachineMerge:
		return true
	}
	return false
}

func IsProjectTool(name string) bool {
	return name == ListProjects || name == GetProject
}

func IsDelegatedRequest(c *gin.Context) bool {
	return c.GetString("authMode") == "delegated"
}

// EcosystemOpsScope returns the hub grant required for an operations tool.
func EcosystemOpsScope(name string) string {
	switch name {
	case GetOpsOverview, ListOpsResources, ListOpsCalls, GetOpsCall, ListOpsTools, TestOpsConnection, ListPluginCards, SearchPlugins, ListPlugins, GetPlugin, OpenApp, ListOpsCredentials, GetAppData, GetLinkedWork,
		ListFlows, GetFlow, PreviewFlowRun, GetFlowRun, ListFlowRuns, ListFlowGrants:
		return "kite:mcp.read"
	case CallMCPTool, WithdrawDecision, InstallPlugin, UpgradePlugin, SetPluginState, UninstallPlugin, SetPluginConnection, SetFileHandler, SetAppData,
		SaveFlow, RequestFlowRun, ControlFlowRun:
		return "kite:mcp.operate"
	default:
		return ""
	}
}

// EcosystemAgentScopes maps hub grants onto the existing agent checks.
func EcosystemAgentScopes(scopes []string) []string {
	out := append([]string(nil), scopes...)
	operate := slices.Contains(scopes, "kite:mcp.operate")
	if slices.Contains(scopes, "kite:mcp.read") || operate {
		out = append(out, "machines.read", "memory.read", "devices.read", "release.read")
	}
	if operate {
		out = append(out, "sessions.write", "memory.write", "remote.exec", "review.request", "devices.write", "release.write")
	}
	return out
}

func OwnerHash(raw string) string { return digest.SHA256Hex(raw) }
