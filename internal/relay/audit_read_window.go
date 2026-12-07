package relay

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

const (
	auditDefaultWindow = 7 * 24 * time.Hour
	auditMaxWindow     = ext.AuditMaxWindow
	auditReadMaxRows   = ext.AuditReadMaxRows
	auditReadPageSize  = 256
)

var errAuditReadLimit = errors.New("audit_read_limit_exceeded")

type auditReadWindow struct {
	IDs     []string
	Since   time.Time
	Until   time.Time
	MaxRows int
}

func (w auditReadWindow) rowLimit() int {
	if w.MaxRows > 0 && w.MaxRows < auditReadMaxRows {
		return w.MaxRows
	}
	return auditReadMaxRows
}

func auditRequestWindow(c *gin.Context) (auditReadWindow, bool) {
	now := time.Now().UTC()
	w := auditReadWindow{Until: now, MaxRows: auditReadMaxRows}
	if raw := c.Query("until"); raw != "" {
		until, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "audit_invalid_until"})
			return w, false
		}
		if until.After(now) {
			// Browser clocks may run ahead; never read past the server's present.
			until = now
		}
		w.Until = until
	}
	w.Since = w.Until.Add(-auditDefaultWindow)
	if raw := c.Query("since"); raw != "" {
		since, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "audit_invalid_since"})
			return w, false
		}
		if since.After(w.Until) || w.Until.Sub(since) > auditMaxWindow {
			c.JSON(http.StatusBadRequest, gin.H{"error": "audit_window_out_of_range", "maxWindowDays": 31})
			return w, false
		}
		w.Since = since
	}
	return w, true
}

// An explicit upper bound lets an open page keep its original bounded window.
// Requests without until retain the live-window cache behavior.
func auditWindowCacheKey(c *gin.Context, w auditReadWindow) string {
	key := w.Since.UTC().Format(time.RFC3339Nano)
	if c.Query("since") == "" {
		key = "default7d"
	}
	if c.Query("until") != "" {
		key += "|" + w.Until.UTC().Format(time.RFC3339Nano)
	}
	return key
}

func auditReadError(c *gin.Context, err error) {
	if errors.Is(err, errAuditReadLimit) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "audit_read_limit_exceeded", "maxRows": auditReadMaxRows})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "audit_unavailable"})
}

// Container metadata may predate the window while its audit events fall inside it.
// IDs come only from the already owner-scoped audit and work-order reads.
func (w auditReadWindow) sourceSQL(owner string) (string, []any) {
	clause := "owner=? AND created_at<=? AND (updated_at>=?"
	args := []any{owner, w.Until, w.Since}
	if len(w.IDs) > 0 {
		clause += " OR id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(w.IDs)), ",") + ")"
		for _, id := range w.IDs {
			args = append(args, id)
		}
	}
	return clause + ")", args
}
