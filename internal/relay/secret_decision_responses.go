package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// postSecretDecisionMismatch：REST 上对 sr_ 的答复 / 撤下一律不收。
func postSecretDecisionMismatch(c *gin.Context) {
	c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
}
