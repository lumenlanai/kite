package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

// D32 classifies row locks as writes. Keep them out of Entity.Load, even when
// the transaction read has NoStore=true. The scope executes only the original
// locking query; the enclosing native writer still owns mutation and Commit.
func readLockedCA2[K comparable, V any](ctx context.Context, entity *cache.Entity[K, V], key K, query func(context.Context, K) (V, bool, error)) (value V, found bool, err error) {
	return ext.ReadLockedCA2(ctx, entity, key, query)
}
