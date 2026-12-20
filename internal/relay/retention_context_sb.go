package relay

import (
	"context"
	"time"
)

// Keep the owning audit chain, lock and reanchor algorithm. Bind only its
// operation context while holding that same chain lock, so scheduled SQL stays
// attributed to the Spec and honors its cancellation and counters.
func pruneAuditContextSB(ctx context.Context, store pruner, days int) (int64, error) {
	audit, ok := store.(*mysqlAudit)
	if !ok {
		return store.Prune(days)
	}
	if days <= 0 {
		return 0, nil
	}
	cutoff := audit.now().Add(-time.Duration(days) * 24 * time.Hour).UnixMicro()
	return audit.pruneBatched(ctx, cutoff)
}
func pruneEventsContextSB(ctx context.Context, store eventPruner, days int) (int64, error) {
	repo, ok := store.(*mysqlSessionRepo)
	if !ok {
		return store.PruneEvents(days)
	}
	// PruneEvents uses only pg.db and pg.ctx. Do not copy live mutex/atomic fields
	// or mutate the shared store's lifetime context.
	bound := &mysqlSessionRepo{pg: &MySQLStore{db: repo.pg.db, ctx: ctx}}
	return bound.PruneEvents(days)
}
