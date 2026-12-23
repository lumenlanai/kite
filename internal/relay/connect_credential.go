package relay

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// Which of the custody application's keys a connection uses, so the member can
// go straight to replacing it. Asked for on its own: plugin lists and details
// never wait on the custody application.

const connectionKeyTimeout = 5 * time.Second

type connectionKey struct {
	CredentialID string `json:"credentialId"`
	Name         string `json:"name"`
	NeedsAllow   bool   `json:"needsAllow"`
}

func (a *App) getConnectionCredential(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	_, service, manifest, err := a.getAddon(ctx, actor, c.Param("id"), false)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	// The stored reference is not used: a refused key clears it, which is when
	// the member most needs to find the key.
	binding, err := a.mcpReadBinding(ctx, service.ID, actor)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	_, secret := secretMethod(manifest, binding.MethodID)
	if !secret || a.mcpCredentialVault() == nil || binding.Stored == "" || binding.Stored == "revoked" || binding.Stored == "pending" ||
		binding.AuthKind == "oauth" || binding.ItemID != "" || len(binding.SecretCT) != 0 {
		writeMCPError(c, mcpFailure("vault_item_not_found", ""))
		return
	}
	lookup := installedProvider[ext.MCPCredentialLookup](a.plugins, nil)
	if lookup == nil {
		writeKeyLookupFailure(c, http.StatusConflict, "connect_method_unavailable")
		return
	}
	call, cancel := context.WithTimeout(ctx, connectionKeyTimeout)
	defer cancel()
	key, found, err := lookup.BoundMCPCredential(call, actor, service.ID)
	switch {
	case errors.Is(err, ext.ErrMCPCredentialLookupUnsupported):
		writeKeyLookupFailure(c, http.StatusConflict, "connect_method_unavailable")
	case err != nil:
		writeKeyLookupFailure(c, http.StatusServiceUnavailable, "mcp_endpoint_unreachable")
	case !found:
		writeMCPError(c, mcpFailure("vault_item_not_found", ""))
	default:
		c.JSON(http.StatusOK, connectionKey{CredentialID: key.ID, Name: key.Name,
			NeedsAllow: key.NeedsAllow || mcpBindingAccess(service, binding, mcpNow()) != "authorized"})
	}
}

// writeKeyLookupFailure answers with this route's own status for two codes whose
// shared status belongs to other requests.
func writeKeyLookupFailure(c *gin.Context, status int, code string) {
	failure, en := mcpError{code: code}, acceptsEnglish(c)
	c.JSON(status, failure.response(mcpErrorMessage(code, en, failure), en))
}
