package relay

import (
	"context"
	"time"
)

const machineLastSeenCheckpointInterval = time.Minute

// FlushOnlineLastSeen snapshots under the registry lock, then releases it
// before one database UPDATE. Heartbeats never wait for checkpoint I/O.
func (r *Registry) FlushOnlineLastSeen(ctx context.Context) error {
	if r.flushRuntimeCA1 != nil {
		return r.flushRuntimeCA1(ctx)
	}
	if r.repo == nil {
		return nil
	}
	r.checkpointMu.Lock()
	defer r.checkpointMu.Unlock()
	r.mu.Lock()
	ids := make([]string, 0, len(r.machines))
	observed := make(map[string]time.Time)
	for id, m := range r.machines {
		if !m.Online {
			continue
		}
		prior, ok := r.checkpointSeen[id]
		if ok && prior.Equal(m.LastSeen) {
			continue
		}
		ids = append(ids, id)
		observed[id] = m.LastSeen
	}
	at := r.now()
	r.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	if err := r.repo.UpdateLastSeenBatch(ctx, ids, at); err != nil {
		return err
	}
	if r.checkpointSeen == nil {
		r.checkpointSeen = make(map[string]time.Time)
	}
	for id, seen := range observed {
		r.checkpointSeen[id] = seen
	}
	return nil
}

// The shared Runtime scheduler owns checkpoint timing. Keep the existing
// main lifecycle join point so shutdown waits for cancellation as before.
func (r *Registry) runLastSeenCheckpoints(ctx context.Context) { <-ctx.Done() }
