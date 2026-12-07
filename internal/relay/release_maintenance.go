package relay

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const releaseMaintenanceRetryAfterSeconds = "30"

// releaseMaintenanceGate closes every public /v1 surface during the
// compatibility cutover except the daemon websocket. Existing web sockets are
// disconnected by the maintenance restart; this gate prevents their reconnects
// and all REST writes while keeping daemon connectivity available for a canary
// autoupdate rollout.
func releaseMaintenanceGate(cfg *Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg == nil || !cfg.ReleaseMaintenance {
			c.Next()
			return
		}
		path := c.Request.URL.Path
		if path == "/v1/daemon/connect" || (path != "/v1" && !strings.HasPrefix(path, "/v1/")) {
			c.Next()
			return
		}
		c.Header("Retry-After", releaseMaintenanceRetryAfterSeconds)
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
			"error": "relay release maintenance",
		})
	}
}
