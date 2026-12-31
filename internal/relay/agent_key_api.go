package relay

import (
	"crypto/sha256"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
)

func (a *App) getAgentKeySupport(c *gin.Context) {
	owner, ok := a.agentKeyGate(c, false, scopeApprovalsRead)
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
	owner, ok := a.agentKeyGate(c, true, scopeApprovalsWrite)
	if !ok {
		return
	}
	var in agentKeyStopRequest
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil || jsonx.DecodeStrict(raw, &in) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	proof, ok := a.ownerForCard(c, ext.ConfirmOp{Action: ext.ConfirmAgentKeyStop, Resource: in.BindingID, Digest: sha256.Sum256(raw)})
	if !ok || !a.consumeConfirm(c, proof) {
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

// agentKeyWebGate 只放网页本人（填密钥要在网页办）。
func (a *App) agentKeyWebGate(c *gin.Context, write bool) (string, bool) {
	return a.agentKeyGate(c, write, "")
}

// agentKeyGate：网页本人，或持有 scope 的应用里的本人；scope 为空只放网页本人。
func (a *App) agentKeyGate(c *gin.Context, write bool, scope string) (string, bool) {
	owner, err := a.resolveWebActor(c)
	if err != nil || owner == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", false
	}
	if !a.isUserWebSession(c) && (scope == "" || !a.appOwner(c, scope)) || (write && a.isDemoActor(owner)) {
		c.JSON(http.StatusForbidden, gin.H{"error": "execution_denied"})
		return "", false
	}
	c.Header("Cache-Control", "no-store")
	return owner, true
}
