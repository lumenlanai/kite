package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

const (
	actionResultSessionHeader   = "X-Kite-Session-Id"
	actionResultWorkOrderHeader = "X-Kite-Work-Order-Id"
	actionResultSchemaHeader    = "X-Kite-Result-Schema"
	actionResultSHAHeader       = "X-Kite-Result-Sha256"
	actionResultSizeHeader      = "X-Kite-Result-Size"
)

func (a *App) putActionResult(c *gin.Context) {
	if a.archiveStore == nil || a.archiveStore.Backend() == "noop" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "result_store_unavailable"})
		return
	}
	mt, err := a.authn.Verify(bearerToken(c.Request))
	if err != nil {
		if errors.Is(err, ErrAuthUnavailable) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
		} else {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		}
		return
	}
	sessionID := strings.TrimSpace(c.GetHeader(actionResultSessionHeader))
	identity, err := a.actionIdentityFor(c.Request.Context(), mt.MachineID, sessionID)
	if err != nil || identity.role != "worker" {
		c.JSON(http.StatusForbidden, gin.H{"error": "action_identity_denied"})
		return
	}
	workOrderID := strings.TrimSpace(c.GetHeader(actionResultWorkOrderHeader))
	schema := strings.TrimSpace(c.GetHeader(actionResultSchemaHeader))
	sha := strings.ToLower(strings.TrimSpace(c.GetHeader(actionResultSHAHeader)))
	size, sizeErr := strconv.ParseInt(strings.TrimSpace(c.GetHeader(actionResultSizeHeader)), 10, 64)
	if sizeErr == nil && size > a.structuredResultMaxBytes() {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "result_too_large"})
		return
	}
	ref, refErr := a.structuredResultRefForSubmission(identity, schema, actionResultSubmissionRef{
		SHA256: sha, SizeBytes: size,
	})
	if sizeErr != nil || refErr != nil || workOrderID != identity.order.ID ||
		schema != identity.order.ResultSchema || !identity.order.ResultDeclared {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_result_ref"})
		return
	}
	bodyReader := http.MaxBytesReader(c.Writer, c.Request.Body, a.structuredResultMaxBytes()+1)
	body, readErr := io.ReadAll(bodyReader)
	if readErr != nil || int64(len(body)) > a.structuredResultMaxBytes() {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "result_too_large"})
		return
	}
	body, err = compactStructuredResult(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_result"})
		return
	}
	digest := sha256.Sum256(body)
	if int64(len(body)) != ref.SizeBytes || hex.EncodeToString(digest[:]) != ref.SHA256 {
		c.JSON(http.StatusConflict, gin.H{"error": "result_integrity_failed"})
		return
	}
	if err := a.archiveStore.Put(
		c.Request.Context(), strings.TrimPrefix(ref.StorageRef, "archive://"),
		body, wire.ActionResultContentType,
	); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "result_store_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"stored": true})
}
