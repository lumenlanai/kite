package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

func (a *App) appDecisionIdentity(id Identity, scope string) bool {
	return a.delegatedPolicy != nil && a.delegatedPolicy.AppDecisionIdentity(id, scope)
}

// decisionUser is limited to the decision inbox; it does not widen web-only
// release, credential or security confirmation endpoints.
func (a *App) decisionUser(c *gin.Context, scope string) bool {
	if _, agent := c.Get("agentCredential"); agent {
		return false
	}
	if a.isUserWebSession(c) {
		return true
	}
	id, ok := webIdentityOf(c)
	return ok && a.appDecisionIdentity(id, scope)
}

func (a *App) requireDecisionUser(c *gin.Context) bool {
	if a.decisionUser(c, scopeApprovalsWrite) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": "answer_in_app"})
	return false
}
