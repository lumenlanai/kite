package relay

import (
	"context"
	"time"

	"go.uber.org/zap"
)

const restartStartupAuditBatch = 100
const restartStartupAuditBudget = 30 * time.Second

// Called once after the migrated store and the existing audit writer are wired.
// Startup never waits for IO. There is no timer, keeper, or periodic retry.
func (a *App) startRestartReceiptAuditRecovery() {
	a.restartStartupAuditOnce.Do(func() {
		a.restartStartupAuditDone = make(chan struct{})
		if !a.restartReceipts.Durable() {
			close(a.restartStartupAuditDone)
			return
		}
		before := time.Now().UTC()
		go func() {
			defer close(a.restartStartupAuditDone)
			ctx, cancel := context.WithTimeout(context.Background(), restartStartupAuditBudget)
			defer cancel()
			a.recoverRestartReceiptAudits(ctx, before)
		}()
	})
}

// A fixed creation cutoff excludes later receipts. Keyset pagination and a total
// deadline bound this one pass; failed rows retain their intent for reconnect or
// the next startup. A failure advances the cursor, never spins on the same row.
func (a *App) recoverRestartReceiptAudits(ctx context.Context, before time.Time) {
	after := restartAuditCursor{}
	for {
		rows, err := a.restartReceipts.PendingAudit(ctx, "", after, before, restartStartupAuditBatch)
		if err != nil {
			a.restartStartupAuditFailed(err)
			return
		}
		for _, row := range rows {
			after = restartAuditCursor{At: row.At, Key: row.Key}
			attempt, cancel := context.WithTimeout(ctx, a.restartBudget())
			unlock, err := a.restartResultLocks.LockCtx(attempt, row.MachineID)
			if err == nil {
				err = a.ensureRestartReceiptAudit(attempt, &row)
				unlock()
			}
			cancel()
			if err != nil {
				a.restartStartupAuditFailed(err)
			}
			if ctx.Err() != nil {
				return
			}
		}
		if len(rows) < restartStartupAuditBatch {
			return
		}
	}
}

func (a *App) restartStartupAuditFailed(err error) {
	a.metrics.restartAuditRecoveryFailures.Inc()
	a.log.Warn("kite-relay: restart startup audit recovery failed; durable intent retained", zap.Error(err))
}
