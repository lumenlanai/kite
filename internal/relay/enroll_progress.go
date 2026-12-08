package relay

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type enrollProgressRow struct {
	ext.DeviceCodeTarget
	ExpiresAtMS   int64
	ClaimedAtMS   sql.NullInt64
	EndedReason   sql.NullString
	MachineID     sql.NullString
	LastFetchAtMS sql.NullInt64
}

func deriveEnrollProgress(row enrollProgressRow, now int64, online func(string) bool, quota func(string) (ext.EnrollQuotaNote, bool)) ext.EnrollProgress {
	switch row.EndedReason.String {
	case "claimed":
		result := ext.EnrollProgress{State: "connecting", MachineID: row.MachineID.String}
		if result.MachineID != "" && online(result.MachineID) {
			result.State = "connected"
		} else if now-row.ClaimedAtMS.Int64 >= 60_000 {
			result.State = "offline"
		}
		return result
	case "replaced", "revoked", "exhausted":
		return ext.EnrollProgress{State: row.EndedReason.String}
	}
	if row.ClaimedAtMS.Valid && !row.EndedReason.Valid {
		return ext.EnrollProgress{State: "replaced"}
	}
	if row.ExpiresAtMS <= now {
		return ext.EnrollProgress{State: "expired"}
	}
	result := ext.EnrollProgress{State: "waiting", ExpiresInSec: (row.ExpiresAtMS - now) / 1000}
	if note, found := quota(row.CodeID); found {
		result.State = "quota_full"
		result.Reason, result.MaxMachines, result.CurrentMachines = note.Reason, note.Max, note.Current
		return result
	}
	if row.LastFetchAtMS.Valid {
		result.State = "installing"
		if now-row.LastFetchAtMS.Int64 >= 180_000 {
			result.State = "stalled"
		}
	}
	return result
}

func (a *App) noteEnrollQuota(code ext.DeviceCodeTarget, denial *ext.Denial) {
	if code.CodeID == "" || denial == nil || denial.Reason == "" || denial.Limit == nil {
		return
	}
	now := a.installCodes.store.millis()
	if code.CodeExpiresAtMS <= now {
		return
	}
	note := ext.EnrollQuotaNote{
		Reason: denial.Reason, Max: denial.Limit.Max, Current: denial.Limit.Current,
		AtMS: now, ExpiresAtMS: code.CodeExpiresAtMS,
	}
	a.enrollQuotaMu.Lock()
	defer a.enrollQuotaMu.Unlock()
	if a.enrollQuotaNotes == nil {
		a.enrollQuotaNotes = make(map[string]ext.EnrollQuotaNote)
	}
	for id, existing := range a.enrollQuotaNotes {
		if existing.ExpiresAtMS <= now {
			delete(a.enrollQuotaNotes, id)
		}
	}
	a.enrollQuotaNotes[code.CodeID] = note
}

func (a *App) enrollQuotaNote(codeID string) (ext.EnrollQuotaNote, bool) {
	a.enrollQuotaMu.Lock()
	defer a.enrollQuotaMu.Unlock()
	note, found := a.enrollQuotaNotes[codeID]
	if found && note.ExpiresAtMS <= a.installCodes.store.millis() {
		delete(a.enrollQuotaNotes, codeID)
		found = false
	}
	return note, found
}

type EnrollProgressResponse struct {
	State           string `json:"state"`
	MachineID       string `json:"machineId,omitempty"`
	MachineName     string `json:"machineName,omitempty"`
	ExpiresInSec    int64  `json:"expiresInSec,omitempty"`
	Reason          string `json:"reason,omitempty"`
	MaxMachines     int    `json:"maxMachines,omitempty"`
	CurrentMachines int    `json:"currentMachines,omitempty"`
}

func (a *App) postInstallCodeProgress(c *gin.Context) {
	if a.installCodeEnabled == nil || !a.installCodeEnabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": "feature_unavailable"})
		return
	}
	var req struct {
		Code string `json:"code" binding:"required"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	owner := webActor(c)
	if owner == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	codes := a.DeviceCodes()
	if codes == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database_required"})
		return
	}
	progress, err := codes.Progress(c.Request.Context(), owner, req.Code)
	switch {
	case errors.Is(err, ext.ErrEnrollProgressNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "install_code_not_found"})
	case errors.Is(err, ext.ErrEnrollProgressRateLimited):
		c.Header("Retry-After", "10")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate_limited"})
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
	default:
		response := EnrollProgressResponse{
			State: progress.State, MachineID: progress.MachineID, ExpiresInSec: progress.ExpiresInSec,
			Reason: progress.Reason, MaxMachines: progress.MaxMachines, CurrentMachines: progress.CurrentMachines,
		}
		if progress.MachineID != "" {
			response.MachineName = a.Machines().OwnedMachineName(owner, progress.MachineID)
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, response)
	}
}
