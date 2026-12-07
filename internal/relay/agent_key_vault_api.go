package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

func personalVaultNoStore(c *gin.Context) { c.Header("Cache-Control", "no-store") }

type personalFill struct {
	DecisionID string          `json:"decisionId"`
	Intent     string          `json:"intent"`
	Expected   json.RawMessage `json:"expected"`
	Key        string          `json:"key"`
	expected   *wire.AgentKeyVersion
}

func (in *personalFill) valid(decisionRoute func(string) string) bool {
	if in.Expected != nil && jsonx.DecodeStrict(in.Expected, &in.expected) != nil {
		return false
	}
	if in.expected != nil && *in.expected == (wire.AgentKeyVersion{}) {
		in.expected = nil
	}
	if in.expected != nil && (!ext.ValidRuntimeBindingID(in.expected.BindingID) || in.expected.VaultVersion == 0) {
		return false
	}
	if in.DecisionID != "" {
		return decisionRoute(in.DecisionID) == decisionRouteAgentKey && (in.Intent == "" || in.Intent == "setup" || in.Intent == "replace")
	}
	return in.Expected != nil && ((in.Intent == "setup" && in.expected == nil) || (in.Intent == "replace" && in.expected != nil))
}

// Dedicated user-only endpoint: the input never reaches MCP, the generic
// decision answer ledger or a returned error. Only the receipt is public.
func (a *App) fillPersonalAgentKey(c *gin.Context) {
	owner, ok := a.agentKeyWebGate(c, true)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10))
	defer clear(body)
	var input personalFill
	if err != nil || jsonx.DecodeStrict(body, &input) != nil || !input.valid(a.decisionHooks().DecisionRoute) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	value := []byte(input.Key)
	input.Key = ""
	defer clear(value)
	if len(value) < 8 || bytes.IndexByte(value, 0) >= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	ctx := c.Request.Context()
	version, err := a.personalVault().Store(ctx, owner, input, value)
	switch {
	case err == nil:
		_ = a.agentKeys.Recheck(ctx, owner, true)
		_ = a.agentKeys.reconcileDecisions(ctx, owner)
		reply := gin.H{"keyVersion": version}
		if input.DecisionID != "" {
			a.publishAgentKeyDecision(owner, input.DecisionID)
			reply["decisionId"] = input.DecisionID
			reply["status"] = "completed"
		}
		c.JSON(http.StatusOK, reply)
	case errors.Is(err, errVaultUnconfigured):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": errVaultUnconfigured.Error()})
	case errors.Is(err, errVaultKeyUnavailable):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": errVaultKeyUnavailable.Error()})
	case errors.Is(err, errAgentKeyNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
	case errors.Is(err, errAgentKeyConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
	}
}
