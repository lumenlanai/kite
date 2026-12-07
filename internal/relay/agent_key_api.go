package relay

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/jsonx"
)

func (a *App) getAgentKeySupport(c *gin.Context) {
	owner, ok := a.agentKeyWebGate(c, false)
	if !ok {
		return
	}
	// A form result is only a prompt to read authority. Refresh P1 and derive
	// decision closure from its binding; postMessage never grants permission.
	_ = a.agentKeys.Recheck(c.Request.Context(), owner, true)
	if err := a.agentKeys.reconcileDecisions(c.Request.Context(), owner); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	support, err := a.agentKeySupport(c.Request.Context(), owner)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	c.JSON(http.StatusOK, support)
}
func (a *App) postAgentKeyStop(c *gin.Context) {
	owner, ok := a.agentKeyWebGate(c, true)
	if !ok {
		return
	}
	var in agentKeyStopRequest
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil || jsonx.DecodeStrict(raw, &in) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	op, err := a.agentKeyCardStop(c.Request.Context(), owner, in)
	if err != nil {
		switch {
		case errors.Is(err, errAgentKeyInvalid):
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		case errors.Is(err, errAgentKeyNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		case errors.Is(err, errAgentKeyConflict):
			c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		}
		return
	}
	support, err := a.agentKeySupport(c.Request.Context(), owner)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"state": op.Result, "keySupport": support})
}

func (a *App) agentKeyWebGate(c *gin.Context, write bool) (string, bool) {
	owner, err := a.resolveWebActor(c)
	if err != nil || owner == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", false
	}
	if isDelegatedRequest(c) || !a.isUserWebSession(c) || (write && a.isDemoActor(owner)) {
		c.JSON(http.StatusForbidden, gin.H{"error": "execution_denied"})
		return "", false
	}
	c.Header("Cache-Control", "no-store")
	return owner, true
}
