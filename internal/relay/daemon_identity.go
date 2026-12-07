package relay

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

func (a *App) getDaemonIdentity(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	mt, err := a.authn.Verify(bearerToken(c.Request))
	switch {
	case errors.Is(err, ErrAuthUnavailable):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": MachineIdentityRequestUnavailable})
	case err != nil:
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
	case mt.Owner == "":
		c.JSON(http.StatusConflict, gin.H{"error": "owner_unknown"})
	default:
		c.JSON(http.StatusOK, gin.H{"machineId": mt.MachineID, "owner": mt.Owner})
	}
}
