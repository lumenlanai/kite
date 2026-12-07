package cache

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
)

type LedgerMode int

const (
	Additive LedgerMode = iota
	Revisioned
)

type LedgerKey struct{ Owner, Scope, ID string }
type Delta struct {
	Key          LedgerKey
	Epoch        string
	Rev, PrevRev uint64
	// Absolute replaces the complete field set and does not depend on PrevRev.
	Absolute bool
	Add, Set map[string]int64
}
type ApplyResult int

const (
	Applied ApplyResult = iota
	Duplicate
	NeedResync
	Degraded
)

type Snapshot struct {
	Key        LedgerKey
	Epoch      string
	Rev        uint64
	SettledRev uint64
	Fields     map[string]int64
	Final      bool
	UpdatedAt  time.Time
}
type LedgerBackend interface {
	Apply(context.Context, Delta) (ApplyResult, error)
	Read(context.Context, LedgerKey) (Snapshot, bool, error)
	DirtyBefore(context.Context, time.Time, int) ([]LedgerKey, error)
	MarkFlushed(context.Context, LedgerKey, string, uint64) error
	MarkFinal(context.Context, LedgerKey, string, uint64) error
	PurgeOwner(context.Context, string) error
	Healthy() bool
}

// PinnedAdditiveBackend is an optional capability for backends that freeze an
// immutable checkpoint batch while accepting new additive input. The backend
// must keep new input out of the frozen batch and preserve its residual on exact
// ACK (including retry/final ACK). It may therefore accept Apply during SQL
// settlement. Backends without this capability remain serialized with settlement.
type PinnedAdditiveBackend interface {
	PinsAdditiveBatches()
}

// Settler owns the durable settlement baseline. Checkpoint must preserve the
// last settled cumulative fields separately from its current projection.
// Final locks/CASes the stored epoch/revision and charges only fields beyond the
// previously settled cumulative fields; it advances SettledRev to Snapshot.Rev
// in the caller transaction. The database baseline, not a possibly stale cache
// snapshot, decides whether anything remains to settle.
type Settler interface {
	Checkpoint(context.Context, Snapshot) (bool, error)
	Final(context.Context, *sql.Tx, Snapshot) (bool, error)
	Load(context.Context, LedgerKey) (Snapshot, bool, error)
	PurgeOwner(context.Context, string) error
}
type LedgerSpec struct {
	Name, Table                                       string
	Mode                                              LedgerMode
	Checkpoint, ReplicaTTL, ReadTimeout, WriteTimeout time.Duration
	// SharedCheckpoint aliases a backend whose owner ledger alone schedules and drains it.
	SharedCheckpoint bool
	LossNote         string
}
type replica struct {
	s     Snapshot
	until time.Time
}
type Ledger struct {
	checkpointMu sync.Mutex
	observer     Observer
	opMu         sync.RWMutex
	mu           sync.Mutex
	spec         LedgerSpec
	backend      LedgerBackend
	settler      Settler
	replicas     map[LedgerKey]replica
}

func cloneSnapshot(s Snapshot) Snapshot {
	fields := make(map[string]int64, len(s.Fields))
	for k, v := range s.Fields {
		fields[k] = v
	}
	s.Fields = fields
	return s
}
func NewLedger(r *Registry, s *schedule.Scheduler, spec LedgerSpec, b LedgerBackend, st Settler) (*Ledger, error) {
	if r == nil || s == nil || b == nil || st == nil || spec.Checkpoint < time.Second || spec.Checkpoint > time.Hour || spec.ReplicaTTL <= 0 || spec.ReadTimeout <= 0 || spec.WriteTimeout <= 0 || spec.LossNote == "" || (spec.Mode != Additive && spec.Mode != Revisioned) {
		return nil, errors.New("cache: invalid ledger")
	}
	l := &Ledger{observer: r.obs, spec: spec, backend: b, settler: st, replicas: make(map[LedgerKey]replica)}
	if spec.SharedCheckpoint {
		r.register(spec.Name, spec.Table, dbpolicy.Ledger, l.purge, nil)
		return l, nil
	}

	_, err := s.Register(schedule.Spec{Name: spec.Name, Every: spec.Checkpoint, Scope: schedule.Local, Budget: schedule.Budget{Reads: 10000, Writes: 10000, Tx: 10000, RowsWritten: 100000}, Probe: func(ctx context.Context) (bool, error) {
		keys, err := b.DirtyBefore(ctx, time.Now(), 1)
		return len(keys) > 0, err
	}}, func(ctx context.Context) (schedule.Outcome, error) {
		n, err := l.checkpoint(ctx)
		if err != nil {
			return schedule.Failed, err
		}
		if n == 0 {
			return schedule.Idle, nil
		}
		return schedule.Worked, nil
	})
	if err != nil {
		return nil, err
	}
	r.register(spec.Name, spec.Table, dbpolicy.Ledger, l.purge, func(ctx context.Context) error {
		for {
			n, err := l.checkpoint(ctx)
			if err != nil || n == 0 {
				return err
			}
		}
	})
	return l, nil
}
func (l *Ledger) remember(s Snapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for k, v := range l.replicas {
		if !now.Before(v.until) {
			delete(l.replicas, k)
		}
	}
	old, ok := l.replicas[s.Key]
	if ok && old.s.Epoch == s.Epoch && (old.s.Rev > s.Rev || old.s.Final && !s.Final && s.Rev <= old.s.Rev) {
		return
	}
	if ok && old.s.Epoch == s.Epoch && old.s.SettledRev > s.SettledRev {
		s.SettledRev = old.s.SettledRev
	}
	l.replicas[s.Key] = replica{cloneSnapshot(s), now.Add(l.spec.ReplicaTTL)}
}
func (l *Ledger) Apply(ctx context.Context, d Delta) (ApplyResult, error) {
	// Default additive backends require an uninterrupted freeze/SQL/ACK cycle.
	// Explicitly pinned backends own isolation and residual handling themselves.
	if _, pinned := l.backend.(PinnedAdditiveBackend); l.spec.Mode == Additive && !pinned {
		l.checkpointMu.Lock()
		defer l.checkpointMu.Unlock()
	}
	l.opMu.RLock()
	defer l.opMu.RUnlock()
	healthy := l.backend.Healthy()
	if o, ok := l.observer.(DetailObserver); ok {
		o.LedgerHealthy(l.spec.Name, healthy)
	}
	if !healthy {
		if o, ok := l.observer.(DetailObserver); ok {
			o.LedgerApply(l.spec.Name, "degraded")
		}
		return Degraded, nil
	}
	work, cancel := context.WithTimeout(ctx, l.spec.WriteTimeout)
	defer cancel()
	result, err := l.backend.Apply(work, d)
	if o, ok := l.observer.(DetailObserver); ok {
		label := "error"
		if err == nil {
			labels := []string{"applied", "duplicate", "resync", "degraded"}
			if int(result) >= 0 && int(result) < len(labels) {
				label = labels[result]
			}
		}
		o.LedgerApply(l.spec.Name, label)
	}
	if result == Applied && err == nil {
		read, cancel := context.WithTimeout(ctx, l.spec.ReadTimeout)
		defer cancel()
		if s, ok, e := l.backend.Read(read, d.Key); e == nil && ok {
			l.remember(s)
		}
	}
	return result, err
}
func (l *Ledger) Read(ctx context.Context, k LedgerKey) (Snapshot, bool, error) {
	l.opMu.RLock()
	defer l.opMu.RUnlock()
	l.mu.Lock()
	v, ok := l.replicas[k]
	if ok && !time.Now().Before(v.until) {
		delete(l.replicas, k)
		ok = false
	}
	l.mu.Unlock()
	if ok {
		return cloneSnapshot(v.s), true, nil
	}
	var best Snapshot
	found := false
	if l.backend.Healthy() {
		read, cancel := context.WithTimeout(ctx, l.spec.ReadTimeout)
		s, ok, err := l.backend.Read(read, k)
		cancel()
		if err == nil && ok {
			best, found = s, true
		}
	}
	stored, exists, err := l.settler.Load(dbpolicy.WithCacheFill(ctx, l.spec.Table), k)
	if exists && err == nil {
		if !found || stored.Epoch == best.Epoch && (stored.Rev > best.Rev || stored.Rev == best.Rev && stored.Final) || stored.Epoch != best.Epoch && (stored.Final || stored.UpdatedAt.After(best.UpdatedAt)) {
			best, found = stored, true
		} else if stored.Epoch == best.Epoch && stored.SettledRev > best.SettledRev {
			best.SettledRev = stored.SettledRev
		}
	}
	if found {
		l.remember(best)
		return cloneSnapshot(best), true, nil
	}
	return stored, false, err
}

// SettleFinal deliberately leaves transaction ownership with the caller.
// After Commit succeeds the caller invokes FinalCommitted. On rollback it must not.
func (l *Ledger) SettleFinal(ctx context.Context, tx *sql.Tx, s Snapshot) (bool, error) {
	if tx == nil {
		return false, errors.New("cache: final requires caller transaction")
	}
	s.Final = true
	written, err := l.settler.Final(dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite), tx, cloneSnapshot(s))
	l.observeSettle("final", written, err)
	return written, err
}
func (l *Ledger) FinalCommitted(ctx context.Context, s Snapshot) error {
	l.opMu.RLock()
	defer l.opMu.RUnlock()
	// Drop a possibly older display replica. The next read compares the backend
	// against committed DB facts instead of treating the incoming frame as truth.
	l.mu.Lock()
	delete(l.replicas, s.Key)
	l.mu.Unlock()
	work, cancel := context.WithTimeout(ctx, l.spec.WriteTimeout)
	defer cancel()
	return l.backend.MarkFinal(work, s.Key, s.Epoch, s.Rev)
}
func (l *Ledger) checkpoint(ctx context.Context) (int, error) {
	l.checkpointMu.Lock()
	defer l.checkpointMu.Unlock()
	l.opMu.RLock()
	defer l.opMu.RUnlock()
	keys, err := l.backend.DirtyBefore(ctx, time.Now(), 1000)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, k := range keys {
		s, ok, err := l.backend.Read(ctx, k)
		if err != nil {
			return n, err
		}
		if !ok {
			continue
		}
		if !s.Final {
			written, settleErr := l.settler.Checkpoint(dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite), cloneSnapshot(s))
			l.observeSettle("checkpoint", written, settleErr)
			err = settleErr
			if err != nil {
				return n, err
			}
		}
		if err = l.backend.MarkFlushed(ctx, k, s.Epoch, s.Rev); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
func (l *Ledger) purge(ctx context.Context, owner string) error {
	l.opMu.Lock()
	defer l.opMu.Unlock()
	l.mu.Lock()
	for k := range l.replicas {
		if k.Owner == owner {
			delete(l.replicas, k)
		}
	}
	l.mu.Unlock()
	return errors.Join(l.backend.PurgeOwner(ctx, owner), l.settler.PurgeOwner(dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite), owner))
}

func (l *Ledger) observeSettle(kind string, written bool, err error) {
	if o, ok := l.observer.(DetailObserver); ok {
		outcome := "stale"
		if written {
			outcome = "written"
		}
		if err != nil {
			outcome = "error"
		}
		o.LedgerSettle(l.spec.Name, kind, outcome)
	}
}
