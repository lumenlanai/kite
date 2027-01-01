package relay

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

var errRetireForeignToken = errors.New(MachineIdentityMergeForeignToken)
var errRetireMissing = errors.New(MachineIdentityTargetNotFound)

func (a *App) postMachineRetire(c *gin.Context) {
	token := bearerToken(c.Request)
	mt, err := a.authn.Verify(token)
	if err != nil {
		// Retry a retirement whose successful response was lost.
		if !errors.Is(err, ErrAuthUnavailable) {
			if checked, ok := a.authn.(ext.IdentityRejectReasonProvider); ok {
				reason, reasonErr := checked.IdentityRejectReason(token)
				if reasonErr == nil && reason == "retired" {
					c.JSON(http.StatusOK, gin.H{"ok": true})
					return
				}
				if reasonErr != nil {
					err = reasonErr
				}
			}
		}
		if errors.Is(err, ErrAuthUnavailable) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": MachineIdentityRequestUnavailable})
		} else {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		}
		return
	}
	if strings.TrimSpace(mt.Owner) == "" || a.agentAuth == nil || a.agentAuth.db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": MachineIdentityRequestUnavailable})
		return
	}
	a.identityMu.Lock()
	defer a.identityMu.Unlock()
	unlock := a.lockMachineLifecycles([]string{mt.MachineID})
	defer unlock()
	if a.hub.DaemonOnline(mt.MachineID) {
		c.JSON(http.StatusConflict, gin.H{"error": MachineIdentityMachineOnline})
		return
	}
	current, err := a.authn.Verify(token)
	if err != nil || current.MachineID != mt.MachineID || current.Owner != mt.Owner {
		if errors.Is(err, ErrAuthUnavailable) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": MachineIdentityRequestUnavailable})
		} else {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		}
		return
	}
	entry := AuditEntry{Kind: AuditKind("machine.retire"), Actor: mt.Owner, MachineID: mt.MachineID, Target: mt.MachineID, Result: "ok", At: time.Now().UTC()}
	err = a.identityTransactionCA1(c.Request.Context(), entry, func(ctx context.Context, tx *sql.Tx) error {
		return retireMachineTxCA1(ctx, tx, mt)
	})
	if err != nil {
		// A failed commit can be ambiguous. Read back before reporting failure;
		// never infer deletion or success from a closed socket.
		retired, live, readErr := a.retireReadbackCA1(context.Background(), mt)
		if readErr == nil && retired && !live {
			a.publishRetiredMachine(mt.Owner, mt.MachineID)
			c.JSON(http.StatusOK, gin.H{"ok": true})
			return
		}
		a.log.Warn("machine retirement failed", zap.String("machine", mt.MachineID), zap.Error(err))
		if errors.Is(err, errRetireForeignToken) {
			c.JSON(http.StatusConflict, gin.H{"error": MachineIdentityMergeForeignToken})
			return
		}
		if errors.Is(err, errRetireMissing) {
			c.JSON(http.StatusNotFound, gin.H{"error": MachineIdentityTargetNotFound})
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": MachineIdentityRequestUnavailable})
		return
	}
	a.publishRetiredMachine(mt.Owner, mt.MachineID)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *App) publishRetiredMachine(owner, id string) {
	if cache, ok := a.authn.(*cachedAuthn); ok {
		cache.invalidate(id)
	}
	a.registry.markRetired(id)
	a.announceFleetChange(owner, id)
	a.broadcastFleet()
}
