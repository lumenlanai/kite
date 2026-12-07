package relay

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/notify"
)

// Historical cards are evidence, never an authorization command. A machine ID
// alone is not proof of an invitation addressed to the notification recipient.
func (a *App) legacyShareMapped(actor string, raw json.RawMessage) bool {
	if a.shares == nil {
		return false
	}
	var p struct {
		MachineID string `json:"machineId"`
		ShareID   string `json:"shareId"`
	}
	_ = json.Unmarshal(raw, &p)
	if p.ShareID != "" {
		g, ok := a.shares.GetGrant(p.ShareID)
		return ok && g.GranteeAccount == actor && !g.Revoked && (g.Status == ShareStatusActive || g.Status == ShareStatusPending || g.Status == ShareStatusSuspended) && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now())) && (p.MachineID == "" || p.MachineID == g.MachineID)
	}
	if p.MachineID != "" {
		_, ok := a.shares.ActiveGrant(actor, p.MachineID)
		return ok
	}
	return false
}

func (a *App) legacyShareAction(c *gin.Context, actor string, raw json.RawMessage) {
	if a.legacyShareMapped(actor, raw) {
		target := notify.Target{Kind: "share"}
		c.JSON(http.StatusConflict, gin.H{"error": "share.manage_required", "target": target, "productRoute": target.Route("")})
		return
	}
	c.JSON(http.StatusGone, gin.H{"error": "share.historical", "historical": true})
}

// Presentation-only overlay: historical accepted/pending labels cannot claim
// current access. No historical row or platform receipt is rewritten.
func (a *App) presentLegacyShare(n *notify.Notification) {
	if n.Type != notify.TypeShareGranted {
		return
	}
	var p map[string]any
	_ = json.Unmarshal(n.Payload, &p)
	if p == nil {
		p = map[string]any{}
	}
	p["shareDisposition"] = "historical"
	if a.legacyShareMapped(n.AccountID, n.Payload) {
		p["shareDisposition"] = "manage"
	}
	n.ActionState = notify.ActionNone
	n.Payload = jsonx.Must(p)
}
