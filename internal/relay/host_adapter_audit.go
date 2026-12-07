package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

func (h hostAudit) Alerter() ext.AuditAlerter { return pickAlerter(h.a.cfg, h.a.log) }

func (h hostAudit) LogChecked(entry ext.AuditEntry) error {
	checked, ok := h.a.audit.(ext.CheckedAuditLog)
	if !ok {
		return errors.New("checked audit unavailable")
	}
	return checked.LogChecked(entry)
}

func (hostAudit) ScanAuditRow(row ext.RowScanner) (ext.AuditEntry, error) {
	return scanAuditRow(row)
}

func (h hostAudit) WithTransaction(ctx context.Context, entry ext.AuditEntry, mutate func(*sql.Tx) error) error {
	return identityAuditWithTransaction(ctx, h.a.audit, entry, mutate)
}

func (h hostAudit) AuditContext() gin.HandlerFunc {
	return h.a.auditContext()
}

func (h hostAudit) LogAudit(c *gin.Context, e ext.AuditEntry) {
	h.a.logAudit(c, e)
}

func (h hostAudit) AuditFrom(c *gin.Context) (ip, ua string) {
	return auditFrom(c)
}

func (h hostAudit) AuditReadError(c *gin.Context, err error) {
	auditReadError(c, err)
}
