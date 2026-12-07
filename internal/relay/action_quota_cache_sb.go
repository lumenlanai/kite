package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) ensureExternalRegistrySB() *cache.Registry {
	if a.cache == nil {
		a.cache = cache.NewRegistry(cache.NoopBus(), relayCacheObserver{})
	}
	return a.cache
}

type quotaVersionSB struct {
	revision uint64
	storedAt time.Time
	dirty    bool
}
type quotaExternalKeySB struct {
	key      actionQuotaKey
	revision uint64
}
type quotaSeedSB struct{}

func (r *actionQuotaReqRouter) BindExternalSB(reg *cache.Registry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factsSB = nil
	r.ensureExternalLockedSB(reg)
}
func (r *actionQuotaReqRouter) ensureExternalLockedSB(reg *cache.Registry) {
	if r.factsSB != nil {
		return
	}
	if r.versionsSB == nil {
		r.versionsSB = make(map[actionQuotaKey]quotaVersionSB)
	}
	r.factsSB = cache.NewExternal(cache.RegistryOrStandalone(reg), cache.ExternalSpec[quotaExternalKeySB, wire.AgentQuotaResponse]{
		Name: "sb.external.cli_quota", Source: "daemon.agent_quota", TTL: actionQuotaCacheTTL, NegativeTTL: 0, MaxStale: actionQuotaCacheTTL, MaxEntries: maxActionQuotaCache,
		Owner: func(k quotaExternalKeySB) string { return k.key.owner },
		Load: func(ctx context.Context, _ quotaExternalKeySB) (wire.AgentQuotaResponse, bool, error) {
			v, ok := ctx.Value(quotaSeedSB{}).(wire.AgentQuotaResponse)
			return v, ok, nil
		},
	})
}
func (r *actionQuotaReqRouter) cachedEntrySB(key actionQuotaKey) (wire.AgentQuotaResponse, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureExternalLockedSB(nil)
	v, ok := r.versionsSB[key]
	if !ok || time.Since(v.storedAt) > actionQuotaCacheTTL {
		delete(r.versionsSB, key)
		return wire.AgentQuotaResponse{}, false, false
	}
	response, found, err := r.factsSB.Get(context.Background(), quotaExternalKeySB{key, v.revision})
	return response, v.dirty, found && err == nil
}
func (r *actionQuotaReqRouter) storeSB(key actionQuotaKey, response wire.AgentQuotaResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureExternalLockedSB(nil)
	if _, ok := r.versionsSB[key]; !ok && len(r.versionsSB) >= maxActionQuotaCache {
		var oldest actionQuotaKey
		var at time.Time
		for k, v := range r.versionsSB {
			if at.IsZero() || v.storedAt.Before(at) {
				oldest, at = k, v.storedAt
			}
		}
		delete(r.versionsSB, oldest)
	}
	r.nextVersionSB++
	v := quotaVersionSB{revision: r.nextVersionSB, storedAt: time.Now()}
	r.versionsSB[key] = v
	_, _, _ = r.factsSB.Get(context.WithValue(context.Background(), quotaSeedSB{}, response), quotaExternalKeySB{key, v.revision})
}
func (r *actionQuotaReqRouter) markDirtySB(key actionQuotaKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.versionsSB[key]; ok {
		v.dirty = true
		r.versionsSB[key] = v
	}
}
func (r *actionQuotaReqRouter) dueForRefreshSB(now time.Time, after time.Duration, limit int) []actionQuotaKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]actionQuotaKey, 0, limit)
	for key, v := range r.versionsSB {
		if len(out) >= limit {
			break
		}
		if v.dirty || now.Sub(v.storedAt) >= after {
			out = append(out, key)
		}
	}
	return out
}
