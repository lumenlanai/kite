package relay

import (
	"context"
	"errors"
)

// Like ensureShellCloseAudit, a stable intent is checked before and after append.
// Caller holds the per-machine result lock; the database UNIQUE target remains the
// durable duplicate guard. The existing audit writer is still the only chain writer.
func (a *App) ensureRestartReceiptAudit(ctx context.Context, row *restartReceipt) error {
	if row == nil || row.Audit == nil {
		return nil
	}
	expected := *row.Audit
	// The scoped UNIQUE generated key bounds this exact target lookup to one row.
	query := AuditQuery{Kind: AuditDaemonRestart, MachineID: expected.MachineID, Target: expected.Target, MachineKindTimeIndex: true}
	check := func() (bool, error) {
		rows, err := queryAuditContext(ctx, a.audit, query)
		if err != nil {
			return false, err
		}
		if len(rows) > 1 {
			return false, errors.New("restart_audit_conflict")
		}
		found := false
		for _, r := range rows {
			if !samePersistedAuditEntry(r, expected) {
				return false, errors.New("restart_audit_conflict")
			}
			found = true
		}
		return found, nil
	}
	found, err := check()
	if err != nil {
		return err
	}
	if !found {
		writer, ok := a.audit.(interface{ LogChecked(AuditEntry) error })
		if !ok {
			return errors.New("restart_checked_audit_unavailable")
		}
		if err = a.restartAuditChecked(ctx, writer, expected); err != nil {
			return err
		}
		found, err = check()
		if err != nil {
			return err
		}
		if !found {
			return errors.New("restart_audit_unconfirmed")
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return a.restartReceipts.MarkAudited(ctx, row.Key)
}

// LogChecked has no context API. Bound both the caller's wait and the number of
// ongoing writes. A late completion is found by the next replay's checked read;
// it does not clear the intent or ACK on its own.
func (a *App) restartAuditChecked(ctx context.Context, writer interface{ LogChecked(AuditEntry) error }, entry AuditEntry) error {
	select {
	case a.restartAuditSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() { defer func() { <-a.restartAuditSlots }(); done <- writer.LogChecked(entry) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
