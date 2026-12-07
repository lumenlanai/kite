package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Dispatch authorization remains in the existing audit row. Only this read-only
// adapter crosses into it; the business repository never writes the audit chain.
func (a *App) restartDispatchLock(machine, request string) restartDispatchLocker {
	return func(ctx context.Context, tx *sql.Tx) (AuditEntry, error) {
		var owner string
		if tx != nil {
			var err error
			owner, err = restartOwnerCA1(ctx, tx, machine)
			if errors.Is(err, sql.ErrNoRows) {
				return AuditEntry{}, errors.New("restart_dispatch_missing")
			}
			if err != nil {
				return AuditEntry{}, err
			}
			// Reuse the audit reader's canonical column decoder, including its
			// manifest-recognized read-only AuditKind conversion.
			return scanAuditRow(tx.QueryRowContext(ctx, `SELECT at,kind,machine_id,session_id,actor,source_ip,ua,target,result,detail,chain_seq,prev_hash,entry_hash
    FROM audit_log FORCE INDEX(idx_audit_machine_kind_at) WHERE machine_id=? AND actor=? AND kind='daemon.restart' AND at>=? AND target=? AND result='dispatched' ORDER BY id LIMIT 1 FOR UPDATE`, machine, owner, time.Now().Add(-restartAuditWindow), request))
		}
		currentOwner, owned, ownerErr := lookupMachineOwner(a.authn, machine)
		if ownerErr != nil {
			return AuditEntry{}, ownerErr
		}
		if !owned || currentOwner == "" {
			return AuditEntry{}, errors.New("restart_dispatch_missing")
		}
		// Exact authorized request only; multiple dispatch rows fail closed rather than picking a page.
		rows, err := queryAuditContext(ctx, a.audit, AuditQuery{Kind: AuditDaemonRestart, Actor: currentOwner, MachineID: machine, Target: request, Result: "dispatched", Since: time.Now().Add(-restartAuditWindow)})
		if err != nil {
			return AuditEntry{}, err
		}
		if len(rows) != 1 {
			return AuditEntry{}, errors.New("restart_dispatch_missing")
		}
		return rows[0], nil
	}
}
