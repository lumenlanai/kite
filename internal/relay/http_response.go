package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

func teamAuthError(c *gin.Context, status int, code string) {
	ext.WriteTeamAuthError(c, status, code)
}

func bindTeamJSON(c *gin.Context, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16*1024)
	if c.ShouldBindJSON(dst) != nil {
		teamAuthError(c, http.StatusBadRequest, "invalid_arguments")
		return false
	}
	return true
}
