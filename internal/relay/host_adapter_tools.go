package relay

import (
	"context"
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	mcptools "github.com/lumenlanai/kite/mcptools"
)

type hostToolHost struct{ a *App }

func (hostToolHost) AgentTools(credential ext.AgentCredential) []mcptools.Tool {
	return (relayToolCatalog{}).agentTools(agentCredential(credential))
}

func (h hostToolHost) AgentToolScope(name string) string {
	return h.a.agentToolScope(name)
}

func (h hostToolHost) ConfirmWorkbench(ctx context.Context, owner, credential, name, token string, run func(frozen json.RawMessage) (any, error)) (any, error) {
	return h.a.confirmWorkbench(ctx, owner, credential, name, token, run)
}

func (h hostToolHost) IssueWorkbenchPreview(ctx context.Context, owner, credential, name string, frozen any, preview map[string]any) (any, error) {
	return h.a.issueWorkbenchPreview(ctx, owner, credential, name, frozen, preview)
}

func (h hostToolHost) PostSessionMCP(c *gin.Context) {
	h.a.postSessionMCP(c)
}

func (h hostToolHost) ProductSkill() mcptools.ProductSkill {
	return h.a.productSkill()
}

func (h hostToolHost) UserSessionTools() []mcptools.Tool {
	return h.a.userSessionTools()
}
