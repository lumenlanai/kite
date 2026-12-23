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

// registerConnectRoutes registers the account connection and vault routes.
// Those not implemented yet answer that they are not supported, without reading
// the request body.
func (a *App) registerConnectRoutes(web *gin.RouterGroup) {
	write := a.connectUnsupported()
	web.POST("/plugins/:id/connection/start", a.postConnectionStart)
	web.POST("/plugins/:id/connection/cancel", a.postConnectionCancel)
	web.POST("/plugins/:id/connection/secret", a.postConnectionSecret)
	web.DELETE("/plugins/:id/connection", a.deleteConnection)
	web.PUT("/plugins/:id/connection/app", write)
	web.DELETE("/plugins/:id/connection/app", write)
	web.GET("/vault/items", a.getVaultItems)
	web.POST("/vault/items", a.postVaultItem)
	web.PUT("/vault/items/:id/value", a.putVaultItemValue)
	web.DELETE("/vault/items/:id", a.deleteVaultItemRoute)
}

func (a *App) connectUnsupported() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.mcpWebActor(c, true); ok {
			writeMCPError(c, mcpFailure("connect_method_unavailable", ""))
		}
	}
}
