package relay

import (
	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// Audit actions for connecting accounts. None of them records a value.
const (
	AuditMCPBindingCancel        ext.AuditKind = "mcp.binding.cancel"
	AuditMCPBindingRefreshFailed ext.AuditKind = "mcp.binding.refresh_failed"
	AuditMCPVaultItemSet         ext.AuditKind = "mcp.vault_item.set"
	AuditMCPVaultItemDelete      ext.AuditKind = "mcp.vault_item.delete"
	AuditMCPConnectAppSet        ext.AuditKind = "mcp.connect_app.set"
	AuditMCPConnectAppDelete     ext.AuditKind = "mcp.connect_app.delete"
)

// registerConnectRoutes reserves the account connection and vault routes. Each
// one answers that it is not supported, without reading the request body.
func (a *App) registerConnectRoutes(web *gin.RouterGroup) {
	read, write := a.connectUnsupported(false), a.connectUnsupported(true)
	web.POST("/plugins/:id/connection/start", write)
	web.POST("/plugins/:id/connection/cancel", write)
	web.POST("/plugins/:id/connection/secret", write)
	web.DELETE("/plugins/:id/connection", write)
	web.PUT("/plugins/:id/connection/app", write)
	web.DELETE("/plugins/:id/connection/app", write)
	web.GET("/vault/items", read)
	web.POST("/vault/items", write)
	web.PUT("/vault/items/:id/value", write)
	web.DELETE("/vault/items/:id", write)
}

func (a *App) connectUnsupported(write bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.mcpWebActor(c, write); ok {
			writeMCPError(c, mcpFailure("connect_method_unavailable", ""))
		}
	}
}
