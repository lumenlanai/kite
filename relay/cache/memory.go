package cache

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

type memoryLedger struct {
	additiveRevision uint64
	mu               sync.Mutex
	items            map[LedgerKey]Snapshot
	dirty            map[LedgerKey]time.Time
}

func NewMemoryBackend(name string) LedgerBackend {
	if name == "" {
		panic("cache: empty backend name")
	}
	return &memoryLedger{items: make(map[LedgerKey]Snapshot), dirty: make(map[LedgerKey]time.Time)}
}
func (b *memoryLedger) Healthy() bool { return true }
func (b *memoryLedger) Apply(ctx context.Context, d Delta) (ApplyResult, error) {
	if err := ctx.Err(); err != nil {
		return Degraded, err
	}
	for _, v := range d.Add {
		if v < 0 {
			return NeedResync, errors.New("cache: negative delta")
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s, exists := b.items[d.Key]
	sameEpoch := exists && s.Epoch == d.Epoch
	if sameEpoch && s.Final && d.Rev <= s.SettledRev {
		return Duplicate, nil
	}
	absolute := d.Absolute
	if d.Epoch != "" {
		if sameEpoch && d.Rev <= s.Rev {
			return Duplicate, nil
		}
		if (d.Absolute || !sameEpoch) && d.Set == nil {
			return NeedResync, nil
		}
		if sameEpoch && !d.Absolute && d.PrevRev != s.Rev {
			return NeedResync, nil
		}
		// A new epoch requires a complete Set, even when PrevRev is zero.
		if !sameEpoch {
			absolute = true
			s = Snapshot{Key: d.Key, Epoch: d.Epoch, Fields: make(map[string]int64)}
		}
		s.Rev = d.Rev
	} else {
		// Keep flushed batch identities unique without retaining per-key tombstones.
		b.additiveRevision++
		s.Rev = b.additiveRevision
	}
	s.Final = false
	if s.Fields == nil || absolute {
		s.Key = d.Key
		s.Fields = make(map[string]int64)
	}
	if !absolute {
		for k, v := range d.Add {
			s.Fields[k] += v
		}
	}
	for k, v := range d.Set {
		s.Fields[k] = v
	}
	s.UpdatedAt = time.Now()
	b.items[d.Key] = s
	if _, ok := b.dirty[d.Key]; !ok {
		b.dirty[d.Key] = s.UpdatedAt
	}
	return Applied, nil
}
func (b *memoryLedger) Read(ctx context.Context, k LedgerKey) (Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.items[k]
	return cloneSnapshot(s), ok, nil
}
func (b *memoryLedger) DirtyBefore(ctx context.Context, t time.Time, limit int) ([]LedgerKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]LedgerKey, 0)
	for k, at := range b.dirty {
		if !at.After(t) {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, c := out[i], out[j]
		if a.Owner != c.Owner {
			return a.Owner < c.Owner
		}
		if a.Scope != c.Scope {
			return a.Scope < c.Scope
		}
		return a.ID < c.ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Marks are exact identity CASes, including the empty epoch of additive batches.
func (b *memoryLedger) MarkFlushed(ctx context.Context, k LedgerKey, epoch string, rev uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if s, ok := b.items[k]; ok && s.Epoch == epoch && s.Rev == rev {
		if epoch == "" {
			delete(b.items, k)
		}
		delete(b.dirty, k)
	}
	return nil
}
func (b *memoryLedger) MarkFinal(ctx context.Context, k LedgerKey, epoch string, rev uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if s, ok := b.items[k]; ok && s.Epoch == epoch && s.Rev == rev {
		s.Final = true
		s.SettledRev = rev
		b.items[k] = s
		delete(b.dirty, k)
	}
	return nil
}
func (b *memoryLedger) PurgeOwner(ctx context.Context, owner string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.items {
		if k.Owner == owner {
			delete(b.items, k)
			delete(b.dirty, k)
		}
	}
	return nil
}
