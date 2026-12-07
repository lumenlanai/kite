package cache

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
)

const checkpointSequence = "_ca2_checkpoint"

// Pin a checkpoint before settlement. Further additive input remains in the
// frozen core backend; retries cannot silently replace a possibly committed
// snapshot with its old bytes plus newer input.
type PinnedMemoryBackend struct {
	mu       sync.Mutex
	raw      LedgerBackend
	process  string
	sequence int64
	pinned   map[LedgerKey]Snapshot
}

func NewPinnedMemoryBackend(name string) *PinnedMemoryBackend {
	return &PinnedMemoryBackend{raw: NewMemoryBackend(name), process: uuid.NewString(), pinned: map[LedgerKey]Snapshot{}}
}

var _ PinnedAdditiveBackend = (*PinnedMemoryBackend)(nil)

func (*PinnedMemoryBackend) PinsAdditiveBatches() {}

func (b *PinnedMemoryBackend) Healthy() bool { return b.raw.Healthy() }
func (b *PinnedMemoryBackend) Apply(ctx context.Context, delta Delta) (ApplyResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if delta.Epoch == "" && delta.Set != nil {
		return NeedResync, errors.New("ca2: additive delta must not contain Set")
	}
	return b.raw.Apply(ctx, delta)
}
func (b *PinnedMemoryBackend) Read(ctx context.Context, key LedgerKey) (Snapshot, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, err
	}
	if snapshot, found := b.pinned[key]; found {
		return cloneSnapshot(snapshot), true, nil
	}
	return b.raw.Read(ctx, key)
}
func (b *PinnedMemoryBackend) DirtyBefore(ctx context.Context, before time.Time, limit int) ([]LedgerKey, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keys, err := b.raw.DirtyBefore(ctx, before, limit)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if _, exists := b.pinned[key]; exists {
			continue
		}
		snapshot, found, err := b.raw.Read(ctx, key)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		b.sequence++
		snapshot.Fields[checkpointSequence] = b.sequence
		b.pinned[key] = cloneSnapshot(snapshot)
	}
	return keys, nil
}

// acknowledgePinned runs under b.mu, excluding Apply until the exact raw
// batch is consumed and any concurrent additive tail becomes a fresh batch.
func (b *PinnedMemoryBackend) acknowledgePinned(ctx context.Context, key LedgerKey, pin Snapshot, final bool) error {
	raw, found, err := b.raw.Read(ctx, key)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("ca2: pinned raw checkpoint unavailable")
	}
	if raw.Epoch == pin.Epoch && raw.Rev == pin.Rev {
		if final {
			if err := b.raw.MarkFinal(ctx, key, pin.Epoch, pin.Rev); err != nil {
				return err
			}
		}
		if err := b.raw.MarkFlushed(ctx, key, pin.Epoch, pin.Rev); err != nil {
			return err
		}
	} else {
		if raw.Epoch != "" || pin.Epoch != "" || raw.Rev <= pin.Rev {
			return errors.New("ca2: advanced checkpoint is not an additive tail")
		}
		residual := make(map[string]int64)
		for field, value := range raw.Fields {
			if field == checkpointSequence {
				continue
			}
			frozen := pin.Fields[field]
			if value < 0 || frozen < 0 || value < frozen {
				return errors.New("ca2: negative checkpoint residual")
			}
			if value > frozen {
				residual[field] = value - frozen
			}
		}
		for field, value := range pin.Fields {
			if field == checkpointSequence {
				continue
			}
			if value < 0 || value > raw.Fields[field] {
				return errors.New("ca2: negative checkpoint residual")
			}
		}
		if err := b.raw.MarkFlushed(ctx, key, raw.Epoch, raw.Rev); err != nil {
			return err
		}
		if len(residual) > 0 {
			// The fixed memory backend cannot fail a validated nonnegative Add
			// except for cancellation. Finish this local replay after clearing,
			// even if the caller expires between these two memory operations.
			result, err := b.raw.Apply(context.WithoutCancel(ctx), Delta{Key: key, Add: residual})
			if err != nil {
				return err
			}
			if result != Applied {
				return errors.New("ca2: checkpoint residual replay rejected")
			}
		}
	}
	delete(b.pinned, key)
	return nil
}

func (b *PinnedMemoryBackend) MarkFlushed(ctx context.Context, key LedgerKey, epoch string, revision uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	snapshot, found := b.pinned[key]
	if !found {
		return nil
	}
	if snapshot.Epoch != epoch || snapshot.Rev != revision {
		return errors.New("ca2: checkpoint revision mismatch")
	}
	return b.acknowledgePinned(ctx, key, snapshot, false)
}
func (b *PinnedMemoryBackend) MarkFinal(ctx context.Context, key LedgerKey, epoch string, revision uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if pin, found := b.pinned[key]; found {
		if pin.Epoch != epoch || pin.Rev != revision {
			return errors.New("ca2: final checkpoint identity mismatch")
		}
		return b.acknowledgePinned(ctx, key, pin, true)
	}
	if err := b.raw.MarkFinal(ctx, key, epoch, revision); err != nil {
		return err
	}
	// Standalone finals have no buffered mirror. An old unpinned ACK must not
	// consume a newer epoch/revision that arrived on the same logical key.
	snapshot, found, err := b.raw.Read(ctx, key)
	if err != nil {
		return err
	}
	if found && snapshot.Epoch == epoch && snapshot.Rev == revision {
		return b.raw.MarkFlushed(ctx, key, snapshot.Epoch, snapshot.Rev)
	}
	return nil
}

func (b *PinnedMemoryBackend) PurgeOwner(ctx context.Context, owner string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.raw.PurgeOwner(ctx, owner); err != nil {
		return err
	}
	for key := range b.pinned {
		if key.Owner == owner {
			delete(b.pinned, key)
		}
	}
	return nil
}

// PendingKeysLocked returns the pinned keys selected by match under the lock.
func (b *PinnedMemoryBackend) PendingKeysLocked(match func(LedgerKey) bool) []LedgerKey {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []LedgerKey
	for key := range b.pinned {
		if match(key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// PendingSourceKeys reads the backing pending keys without freezing new pins.
func (b *PinnedMemoryBackend) PendingSourceKeys(ctx context.Context, before time.Time, limit int) ([]LedgerKey, error) {
	return b.raw.DirtyBefore(ctx, before, limit)
}

// RemainingAfterCommitted snapshots the in-memory tail after removing batches
// whose checkpoint tokens have been committed by the caller's durable read.
func (b *PinnedMemoryBackend) RemainingAfterCommitted(ctx context.Context, before time.Time, match func(LedgerKey) bool, committed map[LedgerKey]string) ([]Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keys, err := b.raw.DirtyBefore(ctx, before, 0)
	if err != nil {
		return nil, err
	}
	var result []Snapshot
	for _, key := range keys {
		if !match(key) {
			continue
		}
		snapshot, found, err := b.raw.Read(ctx, key)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if pin, pinned := b.pinned[key]; pinned {
			token, err := b.CheckpointToken(pin)
			if err != nil {
				return nil, err
			}
			if committed[key] == token {
				snapshot = cloneSnapshot(snapshot)
				for field, value := range pin.Fields {
					snapshot.Fields[field] -= value
				}
			}
		}
		result = append(result, snapshot)
	}
	return result, nil
}

func (b *PinnedMemoryBackend) CheckpointToken(snapshot Snapshot) (string, error) {
	sequence := snapshot.Fields[checkpointSequence]
	if sequence <= 0 {
		return "", errors.New("ca2: unpinned additive checkpoint")
	}
	return b.process + ":" + strconv.FormatInt(sequence, 10), nil
}
