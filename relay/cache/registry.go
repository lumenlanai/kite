// Package cache owns relay process caches, buffered state and usage ledgers.
package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type Bus interface {
	Publish(context.Context, string, string) error
	Subscribe(func(string, string))
}
type noopBus struct{}

func (noopBus) Publish(context.Context, string, string) error { return nil }
func (noopBus) Subscribe(func(string, string))                {}
func NoopBus() Bus                                            { return noopBus{} }

type Observer interface {
	Request(entity, result string)
	Invalidate(entity string)
	Entries(entity string, n int)
}

type registration struct {
	runtimeColumn  string
	externalSource string
	table          string
	purge          func(context.Context, string) error
	close          func(context.Context) error
}
type Registry struct {
	mu     sync.Mutex
	bus    Bus
	obs    Observer
	items  map[string]registration
	closed bool
}

func NewRegistry(bus Bus, obs Observer) *Registry {
	if bus == nil {
		bus = NoopBus()
	}
	return &Registry{bus: bus, obs: obs, items: make(map[string]registration)}
}

// RegistryOrStandalone keeps standalone repositories on the same cache contract.
func RegistryOrStandalone(reg *Registry) *Registry {
	if reg == nil {
		return NewRegistry(NoopBus(), nil)
	}
	return reg
}

func (r *Registry) register(name, table string, class dbpolicy.Class, purge func(context.Context, string) error, closeFn func(context.Context) error) {
	t, ok := dbpolicy.Lookup(table)
	if !ok || t.Class != class {
		panic("cache: table policy missing or incompatible: " + table)
	}
	r.registerItem(name, registration{table: table, purge: purge, close: closeFn})
}
func (r *Registry) registerItem(name string, item registration) {
	if name == "" || item.purge == nil {
		panic("cache: invalid registration")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		panic("cache: registration after close")
	}
	if _, ok := r.items[name]; ok {
		panic("cache: duplicate " + name)
	}
	r.items[name] = item
}

func (r *Registry) PurgeOwner(ctx context.Context, owner string) error {
	r.mu.Lock()
	items := make([]registration, 0, len(r.items))
	for _, v := range r.items {
		items = append(items, v)
	}
	r.mu.Unlock()
	var errs []error
	for _, v := range items {
		if err := v.purge(ctx, owner); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
func (r *Registry) Close(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	items := make([]registration, 0, len(r.items))
	for _, v := range r.items {
		items = append(items, v)
	}
	r.mu.Unlock()
	var errs []error
	for _, v := range items {
		if v.close != nil {
			if err := v.close(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Verify permits explicitly Pending migrations and requires every implemented
// cached, resident and ledger table to have a registered implementation.
func (r *Registry) Verify() error { return r.VerifyForPlugins(nil) }

// VerifyForPlugins checks the bindings for this composition. A nil set checks the full catalog.
func (r *Registry) VerifyForPlugins(installed map[string]bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	tables := make(map[string]bool)
	columns := make(map[string]map[string]bool)
	for _, v := range r.items {
		if v.externalSource != "" {
			continue
		}
		tables[v.table] = true
		if v.runtimeColumn != "" {
			if columns[v.table] == nil {
				columns[v.table] = make(map[string]bool)
			}
			columns[v.table][v.runtimeColumn] = true
		}
	}
	for _, t := range dbpolicy.All() {
		if installed != nil && t.CachePlugin != "" && !installed[t.CachePlugin] {
			continue
		}
		if t.Pending == "" {
			for _, column := range t.RuntimeColumns {
				if !columns[t.Name][column] {
					return fmt.Errorf("cache: unbound runtime column %s.%s", t.Name, column)
				}
			}
		}
		if t.Pending == "" && (t.Class == dbpolicy.Cached || t.Class == dbpolicy.Resident || t.Class == dbpolicy.Ledger) && !tables[t.Name] {
			return fmt.Errorf("cache: unbound table %s", t.Name)
		}
	}
	return nil
}

type ResidentSpec struct {
	Name, Table string
	Purge       func(context.Context, string) error
	Size        func() int
	// Refresh reconciles the in-memory state with committed database state.
	// It may also run when a matching bus invalidation is received; callers must
	// support concurrent refreshes using the projection's own synchronization.
	Refresh func(context.Context) error
}

// Resident is the write boundary for a declared in-memory table projection.
type Resident struct {
	r    *Registry
	spec ResidentSpec
}

func DeclareResident(r *Registry, spec ResidentSpec) *Resident {
	if spec.Size == nil {
		panic("cache: resident size missing")
	}
	r.register(spec.Name, spec.Table, dbpolicy.Resident, spec.Purge, nil)
	resident := &Resident{r: r, spec: spec}
	r.bus.Subscribe(func(name, _ string) {
		if name == spec.Name && spec.Refresh != nil {
			// Bus callbacks carry no context or error response. Never republish.
			_ = spec.Refresh(context.Background())
		}
	})
	if r.obs != nil {
		r.obs.Entries(spec.Name, spec.Size())
	}
	return resident
}

// Write marks fn as a cache write, then refreshes and publishes invalidation.
// fn must include the actual transaction Commit: Refresh and invalidation run
// only after fn (and therefore Commit) returns. Failure also refreshes because
// a caller may report an ambiguous commit failure.
func (r *Resident) Write(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("cache: nil write")
	}
	fnErr := fn(dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite))
	var refreshErr error
	if r.spec.Refresh != nil {
		refreshErr = r.spec.Refresh(ctx)
	}
	if r.r.obs != nil {
		r.r.obs.Invalidate(r.spec.Name)
	}
	publishErr := r.r.bus.Publish(ctx, r.spec.Name, "*")
	return errors.Join(fnErr, refreshErr, publishErr)
}

// DetailObserver is optional so the frozen minimal Observer remains compatible.
type DetailObserver interface {
	RuntimeFlush(name, outcome string)
	RuntimeDirty(name string, n int)
	LedgerApply(name, result string)
	LedgerHealthy(name string, healthy bool)
	LedgerSettle(name, kind, outcome string)
	LedgerOldest(name string, seconds float64)
}

func (r *Registry) bindRuntimeColumn(name, column string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.items[name]
	item.runtimeColumn = column
	r.items[name] = item
}
