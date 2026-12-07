package cache

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type EntitySpec[K comparable, V any] struct {
	Name, Table      string
	Load             func(context.Context, K) (V, bool, error)
	Owner            func(K) string
	MaxEntries       int
	TTL, NegativeTTL time.Duration
	OnInvalidate     func(K)
	NoStore          bool
}
type flight[V any] struct {
	done  chan struct{}
	epoch uint64
	v     V
	found bool
	err   error
}
type entry[K comparable, V any] struct {
	k       K
	v       V
	found   bool
	expires time.Time
}
type entityState[V any] struct {
	epoch          uint64
	loads, writers int
	flight         *flight[V]
}
type Entity[K comparable, V any] struct {
	hits        atomic.Uint64
	sampleEvery uint64
	mu          sync.Mutex
	r           *Registry
	spec        EntitySpec[K, V]
	states      map[K]*entityState[V]
	entries     map[K]*list.Element
	lru         *list.List
	now         func() time.Time
}

func NewEntity[K comparable, V any](r *Registry, spec EntitySpec[K, V]) *Entity[K, V] {
	t, ok := dbpolicy.Lookup(spec.Table)
	if r == nil || !ok || t.Class != dbpolicy.Cached || spec.Load == nil || spec.Owner == nil || spec.MaxEntries <= 0 || spec.NegativeTTL < 0 || spec.TTL < 0 {
		panic("cache: invalid entity")
	}
	if (t.Freshness == dbpolicy.Immediate && (spec.TTL != 0 || spec.NegativeTTL > time.Second)) || (t.Freshness == dbpolicy.Bounded && (spec.TTL <= 0 || spec.TTL > t.MaxStale || spec.NegativeTTL > t.MaxStale)) {
		panic("cache: invalid entity freshness")
	}
	e := &Entity[K, V]{r: r, spec: spec, states: make(map[K]*entityState[V]), entries: make(map[K]*list.Element), lru: list.New(), now: time.Now, sampleEvery: 1000}
	r.register(spec.Name, spec.Table, dbpolicy.Cached, func(_ context.Context, owner string) error { e.InvalidateOwner(owner); return nil }, nil)
	r.bus.Subscribe(func(entity, key string) {
		if entity != spec.Name {
			return
		}
		var k K
		if json.Unmarshal([]byte(key), &k) == nil {
			e.Invalidate(k)
		}
	})
	return e
}
func (e *Entity[K, V]) state(k K) *entityState[V] {
	s := e.states[k]
	if s == nil {
		s = &entityState[V]{}
		e.states[k] = s
	}
	return s
}
func (e *Entity[K, V]) remove(k K) {
	if el := e.entries[k]; el != nil {
		e.lru.Remove(el)
		delete(e.entries, k)
	}
}
func (e *Entity[K, V]) cleanup(k K, s *entityState[V]) {
	if s.loads == 0 && s.writers == 0 && e.entries[k] == nil {
		delete(e.states, k)
	}
}
func (e *Entity[K, V]) observe(result string) {
	if e.r.obs != nil {
		e.r.obs.Request(e.spec.Name, result)
	}
}
func (e *Entity[K, V]) load(ctx context.Context, k K) (V, bool, error) {
	if e.spec.Table != "" {
		ctx = dbpolicy.WithCacheFill(ctx, e.spec.Table)
	}
	return e.spec.Load(ctx, k)
}
func (e *Entity[K, V]) Get(ctx context.Context, k K) (V, bool, error) {
	var zero V
	if err := ctx.Err(); err != nil {
		return zero, false, err
	}
	e.mu.Lock()
	if el := e.entries[k]; el != nil {
		en := el.Value.(entry[K, V])
		if en.expires.IsZero() || e.now().Before(en.expires) {
			e.lru.MoveToFront(el)
			e.mu.Unlock()
			if e.sampleEvery > 0 && e.hits.Add(1)%e.sampleEvery == 0 {
				actual, exists, err := e.spec.Load(dbpolicy.WithCacheAudit(ctx, e.spec.Table), k)
				if err == nil && (exists != en.found || !reflect.DeepEqual(actual, en.v)) {
					if o, ok := e.r.obs.(interface{ Divergence(string) }); ok {
						o.Divergence(e.spec.Name)
					}
					e.mu.Lock()
					if e.entries[k] == el {
						state := e.state(k)
						state.epoch++
						e.remove(k)
						e.cleanup(k, state)
					}
					e.mu.Unlock()
				}
			}
			if en.found {
				e.observe("hit")
			} else {
				e.observe("negative")
			}
			return en.v, en.found, nil
		}
		e.remove(k)
	}
	s := e.state(k)
	if f := s.flight; f != nil && f.epoch == s.epoch {
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return zero, false, ctx.Err()
		case <-f.done:
			return f.v, f.found, f.err
		}
	}
	f := &flight[V]{done: make(chan struct{}), epoch: s.epoch}
	s.flight = f
	s.loads++
	e.mu.Unlock()
	e.observe("miss")
	v, found, err := e.load(ctx, k)
	e.mu.Lock()
	f.v, f.found, f.err = v, found, err
	if !e.spec.NoStore && err == nil && f.epoch == s.epoch && s.writers == 0 && (found || e.spec.NegativeTTL > 0) {
		ttl := e.spec.TTL
		if !found {
			ttl = e.spec.NegativeTTL
		}
		expires := time.Time{}
		if ttl > 0 {
			expires = e.now().Add(ttl)
		}
		e.remove(k)
		e.entries[k] = e.lru.PushFront(entry[K, V]{k, v, found, expires})
		for e.lru.Len() > e.spec.MaxEntries {
			old := e.lru.Back().Value.(entry[K, V]).k
			e.remove(old)
			if os := e.states[old]; os != nil {
				e.cleanup(old, os)
			}
		}
	}
	s.loads--
	if s.flight == f {
		s.flight = nil
	}
	e.cleanup(k, s)
	n := e.lru.Len()
	close(f.done)
	e.mu.Unlock()
	if e.r.obs != nil {
		e.r.obs.Entries(e.spec.Name, n)
	}
	if err != nil {
		e.observe("error")
	}
	return v, found, err
}
func (e *Entity[K, V]) Write(ctx context.Context, k K, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("cache: nil write")
	}
	e.mu.Lock()
	s := e.state(k)
	s.writers++
	s.epoch++
	e.remove(k)
	e.mu.Unlock()
	// Failure also invalidates: a caller may report an ambiguous commit failure.
	var err error
	func() {
		defer func() {
			e.mu.Lock()
			s.epoch++
			s.writers--
			e.remove(k)
			e.cleanup(k, s)
			e.mu.Unlock()
			if e.r.obs != nil {
				e.r.obs.Invalidate(e.spec.Name)
			}
			if e.spec.OnInvalidate != nil {
				e.spec.OnInvalidate(k)
			}
		}()
		err = fn(dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite))
	}()
	key, marshalErr := json.Marshal(k)
	if marshalErr != nil {
		return errors.Join(err, marshalErr)
	}
	return errors.Join(err, e.r.bus.Publish(ctx, e.spec.Name, string(key)))
}
func (e *Entity[K, V]) Invalidate(k K) {
	e.mu.Lock()
	if s := e.states[k]; s != nil {
		s.epoch++
		e.remove(k)
		e.cleanup(k, s)
	}
	e.mu.Unlock()
	if e.r.obs != nil {
		e.r.obs.Invalidate(e.spec.Name)
	}
}
func (e *Entity[K, V]) InvalidateOwner(owner string) {
	e.mu.Lock()
	keys := make([]K, 0, len(e.states))
	for k := range e.states {
		keys = append(keys, k)
	}
	e.mu.Unlock()
	// Owner may perform I/O. Never hold the entity lock across that callback.
	for _, k := range keys {
		if e.spec.Owner(k) == owner {
			e.Invalidate(k)
		}
	}
}
