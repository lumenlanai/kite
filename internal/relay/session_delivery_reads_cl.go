package relay

import (
	"context"
	"database/sql"
	"time"
)

// Queue admission locks the parent through its owning session repository. The
// caller retains the transaction, so deletion and admission keep the same fence.
func lockDeliverySessionCL(ctx context.Context, tx *sql.Tx, id string) error {
	var parent string
	// D32 treats locks as writes. As with readLockedCA2, the owner supplies
	// the public cache boundary for this lock; the native queue writer retains
	// its transaction and Commit, and this query changes no session projection.
	return standaloneResidentCL("sessions").Write(ctx, func(ctx context.Context) error {
		return tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE id=? FOR UPDATE`, id).Scan(&parent)
	})
}

// Delivery owns the candidate relation; sessions owns the lifecycle predicates.
// Keep filtering and LIMIT in one SQL statement so ended/orphan candidates are
// not starved by an earlier page of still-live sessions.
func nativeQueuedSessionRowsCL(ctx context.Context, db *sql.DB, candidates string, cutoff time.Time) (*sql.Rows, error) {
	return db.QueryContext(ctx, `SELECT d.* FROM (`+candidates+`) d WHERE (CASE WHEN NOT d.initial_delivery THEN d.created_at WHEN d.initial_ready_at IS NOT NULL THEN d.initial_ready_at WHEN d.generation<>'' THEN d.created_at END)<=? OR NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id=d.session_id AND s.ended_at IS NULL) ORDER BY d.created_at LIMIT 500`, cutoff)
}
func legacyWrittenSessionRowsCL(ctx context.Context, db *sql.DB, candidates string) (*sql.Rows, error) {
	return db.QueryContext(ctx, `SELECT d.session_id FROM (`+candidates+`) d JOIN sessions s ON s.id=d.session_id WHERE s.ended_at IS NOT NULL LIMIT 500`)
}
