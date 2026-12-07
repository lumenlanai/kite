package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (a *App) prepareContainerEnrollment(c *gin.Context, code claimedServerCode, req *enrollRequest) (bool, error) {
	containers := a.Operations()
	if containers == nil {
		return false, nil
	}
	v, err := containers.store.mutate(c.Request.Context(), code.Owner, code.TargetID, func(v *containerRecord) error {
		if v.State != "starting" {
			return sql.ErrNoRows
		}
		if !v.MachineID.Valid {
			v.MachineID = sql.NullString{String: "m_" + strings.ReplaceAll(uuid.NewString(), "-", ""), Valid: true}
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	req.MachineID = v.MachineID.String
	req.Fingerprint = ""
	req.Reset = false
	req.Hostname = v.Name
	req.Agents = []string{containerAgentName(v.Agent)}
	req.Workspaces = []string{"/workspace"}
	c.Set("containerEnrollment", v.ID)
	c.Set("containerEnrollmentChannel", v.Channel)
	return true, nil
}

// Scope settings belong to the retained machine. Revoked tokens supply only
// scope metadata, and only to the authenticated enrollment for the same owner.
func (a *App) containerEnrollmentScope(ctx context.Context, owner, machine string, defaults MachineScope) (MachineScope, error) {
	if auth := ca1UnwrapAuthn(a.authn); auth != nil {
		scope, err := containerEnrollmentScopeCA1(ctx, auth.pg.db, owner, machine)
		if errors.Is(err, sql.ErrNoRows) {
			return defaults, nil
		}
		return scope, err
	}
	if auth, ok := a.authn.(*memAuthn); ok {
		auth.mu.RLock()
		defer auth.mu.RUnlock()
		var latest *MachineToken
		for _, record := range auth.byTok {
			if record.MachineID == machine && record.Owner == owner && !record.Removed && (latest == nil || latest.IssuedAt.Before(record.IssuedAt)) {
				latest = record
			}
		}
		if latest != nil {
			return latest.Scope, nil
		}
	}
	return defaults, nil
}
