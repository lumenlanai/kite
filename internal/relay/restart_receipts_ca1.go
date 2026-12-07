package relay

import (
	"context"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

// The authorization callback locks machine_tokens with FOR SHARE. This is a
// locking target, not a pure cache fill or a read-only subquery reference.
// Keep the scope outside Put's actual Commit (including unknown outcomes) and
// rollback. This request-lifetime entity retains no authorization snapshots.
func (s *mysqlRestartReceipts) Put(ctx context.Context, machine string, v wire.DaemonRestartResult, synthetic bool, lock restartDispatchLocker) (row *restartReceipt, err error) {
	entity := cache.NewEntity(cache.NewRegistry(cache.NoopBus(), nil), cache.EntitySpec[string, struct{}]{
		Name: "ca1.restart.token-lock", Table: "machine_tokens", MaxEntries: 1,
		Owner: func(string) string { return "" }, NoStore: true,
		Load: func(context.Context, string) (struct{}, bool, error) { return struct{}{}, false, nil },
	})
	err = entity.Write(ctx, machine, func(ctx context.Context) error {
		row, err = s.putRawCA1(ctx, machine, v, synthetic, lock)
		return err
	})
	return
}
