package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type platformModelFiling = ext.PlatformModelFiling

func (a *App) getFeatures(c *gin.Context) {
	platform := false
	if a.containersAvailable() && !a.containerPlatformRejected.Load() && a.containerPlatformEnabled != nil {
		enabled, err := a.containerPlatformEnabled(c.Request.Context())
		platform = err == nil && enabled
	}
	fields := gin.H{
		"groups":              true,
		"projectPlans":        true,
		"cloudServers":        a.cfg.CloudServersEnabled,
		"dshContainers":       a.containersAvailable(),
		"containerPower":      a.containerPowerAvailable(),
		"containerPlatform":   platform,
		"hostedRuns":          a.hostedAvailable() && a.delegatedPolicy != nil && a.delegatedPolicy.HostedConfigured(),
		"platformModelFiling": a.modelFiling,
		"containerAgents":     containerAgentsCapability(),
		"debugPages":          a.tunnelEdge.enabled(),
		"mcpPrivateScopes":    a.cfg.mcpPrivateScopes(),
		"mcpServices":         a.mcpEnabled(),
		"mcpMachineEgress":    a.mcpMachineEgressEnabled(),
		"mcpCredentialVault":  a.mcpEnabled() && a.mcpCredentialVault() != nil,
		"ops":                 a.opsEnabled(),
		"plugins":             a.opsEnabled(),
		"bots":                a.botsEnabled(),
	}
	if a.containerRuntimeProvider != nil {
		a.containerRuntimeProvider.AddFeatures(fields)
	}
	c.JSON(http.StatusOK, fields)
}
