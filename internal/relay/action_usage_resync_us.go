package relay

import (
	"math"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

const usageKnownMaxUS = 4096

type usageKnownUS struct {
	Key          cache.LedgerKey
	Meta         usageMetadataUS
	Epoch        string
	Rev          uint64
	At, ResyncAt time.Time
	NeedResync   bool
	Replica      *cache.Snapshot
	ReplicaUntil time.Time
}

func (a *App) rememberUsageUS(k cache.LedgerKey, meta usageMetadataUS, epoch string, rev uint64, need bool) {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	now := time.Now()
	fresh := a.usageKnown[:0]
	for _, known := range a.usageKnown {
		if now.Sub(known.At) <= 7*24*time.Hour {
			fresh = append(fresh, known)
		}
	}
	a.usageKnown = fresh
	for i := range a.usageKnown {
		if a.usageKnown[i].Key == k {
			old := &a.usageKnown[i]
			if old.Epoch != epoch || rev >= old.Rev {
				old.Meta = meta
				old.Epoch = epoch
				old.Rev = rev
				old.At = now
			}
			old.NeedResync = old.NeedResync || need
			return
		}
	}
	if len(a.usageKnown) >= usageKnownMaxUS {
		a.usageKnown = a.usageKnown[1:]
	}
	a.usageKnown = append(a.usageKnown, usageKnownUS{Key: k, Meta: meta, Epoch: epoch, Rev: rev, At: now, NeedResync: need})
}
func (a *App) forgetUsageOwnerUS(owner string) {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	kept := a.usageKnown[:0]
	for _, known := range a.usageKnown {
		if known.Key.Owner != owner {
			kept = append(kept, known)
		}
	}
	a.usageKnown = kept
}
func (a *App) markAllUsageResyncUS() {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	for i := range a.usageKnown {
		a.usageKnown[i].NeedResync = true
		a.usageKnown[i].ResyncAt = time.Time{}
	}
}
func (a *App) usageKeysUS(owner, task string) []usageKnownUS {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	out := []usageKnownUS{}
	for _, known := range a.usageKnown {
		if known.Key.Owner == owner && known.Meta.TaskID == task {
			out = append(out, known)
		}
	}
	return out
}
func (a *App) drainUsageResyncUS(limit int) int {
	now := time.Now()
	pending := []usageKnownUS{}
	a.usageMu.Lock()
	for i := range a.usageKnown {
		k := &a.usageKnown[i]
		if len(pending) < limit && k.NeedResync && (k.ResyncAt.IsZero() || now.Sub(k.ResyncAt) >= 10*time.Second) {
			k.ResyncAt = now
			k.NeedResync = false
			pending = append(pending, *k)
		}
	}
	a.usageMu.Unlock()
	sent := 0
	for _, k := range pending {
		if sess, ok := a.sessions.Get(k.Meta.SessionID); !ok || sess.EndedAt != nil {
			continue
		}
		f, err := wire.NewFrame(wire.TypeSessionUsageResync, wire.SessionUsageResync{SessionID: k.Meta.SessionID, NativeSessionID: usageNativeSessionUS(k.Key), LedgerEpoch: k.Epoch, HaveRevision: k.Rev})
		if err == nil && a.hub.SendToDaemon(k.Key.Scope, f) {
			sent++
			infUsageResync.WithLabelValues("recovery").Inc()
		} else {
			a.rememberUsageUS(k.Key, k.Meta, k.Epoch, k.Rev, true)
		}
	}
	return sent
}

func copyUsageSnapshotUS(s cache.Snapshot) cache.Snapshot {
	fields := make(map[string]int64, len(s.Fields))
	for k, v := range s.Fields {
		fields[k] = v
	}
	s.Fields = fields
	return s
}
func (a *App) rememberUsageReplicaUS(s cache.Snapshot) {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	for i := range a.usageKnown {
		k := &a.usageKnown[i]
		if k.Key != s.Key {
			continue
		}
		if k.Replica != nil && k.Replica.Epoch == s.Epoch && k.Replica.Rev > s.Rev {
			return
		}
		value := copyUsageSnapshotUS(s)
		k.Replica = &value
		k.ReplicaUntil = time.Now().Add(30 * time.Second)
		return
	}
}
func (a *App) rememberDegradedUsageUS(s cache.Snapshot, v wire.SessionUsageReport) {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	for i := range a.usageKnown {
		k := &a.usageKnown[i]
		if k.Key != s.Key {
			continue
		}
		value := copyUsageSnapshotUS(s)
		if v.Mode != "absolute" {
			old := k.Replica
			if old == nil || old.Epoch != s.Epoch || old.Rev != v.PrevRevision || old.Rev >= s.Rev {
				return
			}
			value = copyUsageSnapshotUS(*old)
			value.Rev = s.Rev
			value.Final = false
			value.UpdatedAt = s.UpdatedAt
			for name, n := range s.Fields {
				switch name {
				case "input", "output", "cache_read", "cache_write", "messages":
					if value.Fields[name] > math.MaxInt64-n {
						return
					}
					value.Fields[name] += n
				default:
					value.Fields[name] = n
				}
			}
		}
		k.Replica = &value
		k.ReplicaUntil = time.Now().Add(30 * time.Second)
		return
	}
}
func (a *App) usageReplicaUS(k cache.LedgerKey) (cache.Snapshot, bool) {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	for _, known := range a.usageKnown {
		if known.Key == k && known.Replica != nil && time.Now().Before(known.ReplicaUntil) {
			return copyUsageSnapshotUS(*known.Replica), true
		}
	}
	return cache.Snapshot{}, false
}
