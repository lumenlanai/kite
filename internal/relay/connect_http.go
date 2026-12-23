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
func (a *App) registerConnectRoutes(web *gin.RouterGroup) {
	web.POST("/plugins/:id/connection/start", a.postConnectionStart)
	web.POST("/plugins/:id/connection/cancel", a.postConnectionCancel)
	web.POST("/plugins/:id/connection/secret", a.postConnectionSecret)
	web.DELETE("/plugins/:id/connection", a.deleteConnection)
	web.PUT("/plugins/:id/connection/app", a.putConnectionApp)
	web.DELETE("/plugins/:id/connection/app", a.deleteConnectionApp)
	web.GET("/plugins/:id/connection/credential", a.getConnectionCredential)
	web.GET("/vault/items", a.getVaultItems)
	web.POST("/vault/items", a.postVaultItem)
	web.PUT("/vault/items/:id/value", a.putVaultItemValue)
	web.DELETE("/vault/items/:id", a.deleteVaultItemRoute)
}
