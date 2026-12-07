package cache

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
)

type RuntimeSpec[K comparable, V any] struct {
	Name, Table, Column string
	Every               time.Duration
	Changed             func(V, V) bool
	Flush               func(context.Context, map[K]V) error
	Owner               func(K) string
	LossNote            string
	Load                func(context.Context, K) (V, bool, error)
}
type runtimeValue[V any] struct {
	value      V
	flushed    V
	hasFlushed bool
	rev        uint64
	dirty      bool
}
type Runtime[K comparable, V any] struct {
	generation   uint64
	observer     Observer
	mu           sync.Mutex
	flushMu      sync.Mutex
	spec         RuntimeSpec[K, V]
	scheduleSpec schedule.Spec
	run          schedule.RunFunc
	values       map[K]runtimeValue[V]
}

func NewRuntime[K comparable, V any](r *Registry, s *schedule.Scheduler, spec RuntimeSpec[K, V]) (*Runtime[K, V], error) {
	if r == nil || s == nil || spec.Name == "" || spec.Column == "" || spec.Every <= 0 || spec.Changed == nil || spec.Flush == nil || spec.Owner == nil || spec.LossNote == "" {
		return nil, errors.New("cache: invalid runtime")
	}
	t, ok := dbpolicy.Lookup(spec.Table)
	if !ok {
		return nil, errors.New("cache: runtime table missing")
	}
	column := false
	for _, c := range t.RuntimeColumns {
		if c == spec.Column {
			column = true
		}
	}
	if !column {
		return nil, errors.New("cache: undeclared runtime column")
	}
	rt := &Runtime[K, V]{observer: r.obs, spec: spec, values: make(map[K]runtimeValue[V])}
	rt.scheduleSpec = schedule.Spec{Name: spec.Name, Every: spec.Every, Scope: schedule.Local, Budget: schedule.Budget{Writes: 60, Tx: 60, RowsWritten: 100000}, Probe: func(context.Context) (bool, error) {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for _, v := range rt.values {
			if v.dirty {
				return true, nil
			}
		}
		return false, nil
	}}
	rt.run = func(ctx context.Context) (schedule.Outcome, error) {
		if err := rt.FlushNow(ctx); err != nil {
			return schedule.Failed, err
		}
		return schedule.Worked, nil
	}
	_, err := s.Register(rt.scheduleSpec, rt.run)
	if err != nil {
		return nil, err
	}
	r.register(spec.Name, spec.Table, t.Class, func(_ context.Context, owner string) error {
		rt.flushMu.Lock()
		defer rt.flushMu.Unlock()
		rt.mu.Lock()
		defer rt.mu.Unlock()
		rt.generation++
		for k := range rt.values {
			if spec.Owner(k) == owner {
				delete(rt.values, k)
			}
		}
		return nil
	}, rt.FlushNow)
	r.bindRuntimeColumn(spec.Name, spec.Column)
	return rt, nil
}
func (rt *Runtime[K, V]) Set(k K, v V) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	old, ok := rt.values[k]
	dirty := !ok || !old.hasFlushed || rt.spec.Changed(old.flushed, v)
	old.value = v
	old.rev++
	old.dirty = old.dirty || dirty
	rt.values[k] = old
}
func (rt *Runtime[K, V]) Get(k K) (V, bool) {
	rt.mu.Lock()
	v, ok := rt.values[k]
	generation := rt.generation
	rt.mu.Unlock()
	if ok {
		return v.value, true
	}
	var zero V
	if rt.spec.Load == nil {
		return zero, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	loaded, found, err := rt.spec.Load(dbpolicy.WithCacheFill(ctx, rt.spec.Table), k)
	if err != nil || !found {
		return zero, false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if current, ok := rt.values[k]; ok {
		return current.value, true
	}
	if rt.generation != generation {
		return loaded, true
	}
	rt.values[k] = runtimeValue[V]{value: loaded, flushed: loaded, hasFlushed: true}
	return loaded, true
}
func (rt *Runtime[K, V]) FlushNow(ctx context.Context) error {
	rt.flushMu.Lock()
	defer rt.flushMu.Unlock()
	rt.mu.Lock()
	batch := make(map[K]V)
	revs := make(map[K]uint64)
	for k, v := range rt.values {
		if v.dirty {
			batch[k] = v.value
			revs[k] = v.rev
		}
	}
	rt.mu.Unlock()
	if o, ok := rt.observer.(DetailObserver); ok {
		o.RuntimeDirty(rt.spec.Name, len(batch))
	}
	if len(batch) == 0 {
		return nil
	}
	if err := rt.spec.Flush(dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite), batch); err != nil {
		if o, ok := rt.observer.(DetailObserver); ok {
			o.RuntimeFlush(rt.spec.Name, "error")
		}
		return err
	}
	if o, ok := rt.observer.(DetailObserver); ok {
		o.RuntimeFlush(rt.spec.Name, "ok")
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for k, rev := range revs {
		if v, ok := rt.values[k]; ok {
			v.flushed = batch[k]
			v.hasFlushed = true
			v.dirty = v.rev != rev && rt.spec.Changed(batch[k], v.value)
			rt.values[k] = v
		}
	}
	return nil
}
