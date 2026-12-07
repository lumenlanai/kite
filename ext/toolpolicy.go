package ext

import (
	"context"

	mcptools "github.com/lumenlanai/kite/mcptools"
)

// ToolRequest identifies an authenticated caller on either MCP surface.
type ToolRequest struct {
	Principal  Principal
	Credential *AgentCaller
}

func (r ToolRequest) Owner() string {
	if r.Credential != nil {
		return r.Credential.Owner
	}
	return r.Principal.Actor
}

type ToolGate uint8

const (
	ToolGateScope ToolGate = iota
	ToolGateMember
	ToolGateOperator
)

// ToolPolicy supplies request-specific access and schema policies for registered tools.
type ToolPolicy interface {
	Claims(name string) bool
	Access(context.Context, ToolRequest) func(name string) bool
	ToolSchema(mcptools.Tool) mcptools.Tool
	UserSessionTools(context.Context, ToolRequest, []mcptools.Tool) []mcptools.Tool
}
