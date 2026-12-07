package cache

import (
	"container/list"
	"context"
	"strings"
	"time"
)

// ExternalSpec declares the origin and freshness bound for facts without a DB table.
// NegativeTTL == 0 disables negative caching; positive entries always have a TTL.
type ExternalSpec[K comparable, V any] struct {
	Name, Source               string
	TTL, NegativeTTL, MaxStale time.Duration
	MaxEntries                 int
	Owner                      func(K) string
	Load                       func(context.Context, K) (V, bool, error)
}

// External uses the same bounded LRU, epoch invalidation and per-key flights as
// Entity, without granting a database cache-fill context to its source loader.
type External[K comparable, V any] struct{ entity *Entity[K, V] }

func NewExternal[K comparable, V any](r *Registry, spec ExternalSpec[K, V]) *External[K, V] {
	if r == nil || strings.TrimSpace(spec.Name) == "" || strings.TrimSpace(spec.Source) == "" || spec.Owner == nil || spec.Load == nil || spec.MaxEntries <= 0 || spec.TTL <= 0 || spec.NegativeTTL < 0 || spec.MaxStale <= 0 || spec.TTL > spec.MaxStale || spec.NegativeTTL > spec.MaxStale {
		panic("cache: invalid external source or freshness")
	}
	e := &Entity[K, V]{r: r, spec: EntitySpec[K, V]{Name: spec.Name, TTL: spec.TTL, NegativeTTL: spec.NegativeTTL, MaxEntries: spec.MaxEntries, Owner: spec.Owner, Load: spec.Load}, states: make(map[K]*entityState[V]), entries: make(map[K]*list.Element), lru: list.New(), now: time.Now}
	r.registerItem(spec.Name, registration{externalSource: spec.Source, purge: func(_ context.Context, owner string) error { e.InvalidateOwner(owner); return nil }})
	return &External[K, V]{entity: e}
}
func (e *External[K, V]) Get(ctx context.Context, k K) (V, bool, error) { return e.entity.Get(ctx, k) }
