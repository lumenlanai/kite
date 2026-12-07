package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

type infCA1State struct {
	tokenWrites   *cache.Entity[ca1AuthKey, ca1AuthValue]
	machineWrites *cache.Resident
	machineSeen   *cache.Runtime[ca1OwnerID, ca1Presence]
}

func (s *infCA1State) init(a *App) error {
	if c, ok := a.authn.(*cachedAuthn); ok {
		c.bindCA1(a.cache)
	}
	if m := ca1UnwrapAuthn(a.authn); m != nil {
		m.bindCA1(a.cache)
		s.tokenWrites = m.entity
		m.afterCA1Write = func() {
			if c, ok := a.authn.(*cachedAuthn); ok {
				c.owners.InvalidateOwner("")
				c.scopes.InvalidateOwner("")
			}
		}
	} else {
		// Memory Authn is an authoritative fact store. Its entity supplies the same
		// write boundary without adding a second process token map or changing Authn.
		s.tokenWrites = cache.NewEntity(a.cache, cache.EntitySpec[ca1AuthKey, ca1AuthValue]{Name: "ca1.authn.memory", Table: "machine_tokens", Owner: func(ca1AuthKey) string { return "" }, MaxEntries: 1, Load: func(ctx context.Context, k ca1AuthKey) (ca1AuthValue, bool, error) {
			v, err := a.authn.Verify(k.ID)
			return ca1AuthValue{Token: v}, err == nil, err
		}})
	}
	a.agentAuth.bindCA1(a.cache)
	if a.agentKeys != nil {
		switch source := a.agentKeys.repo.(type) {
		case ext.AuthorizationCacheBinder:
			source.BindCA1(a)
		case *mysqlAgentKeyRepo:
			source.bindCA1(a.cache)
		default:
			a.agentKeys.repo = newMemKeyEntityCA1(a.cache, a.agentKeys.repo)
		}
	}
	s.machineWrites = cache.DeclareResident(a.cache, cache.ResidentSpec{Name: "ca1.machines", Table: "machines", Size: func() int { return len(a.registry.IDs()) }, Purge: func(ctx context.Context, owner string) error {
		if c, ok := a.authn.(*cachedAuthn); ok {
			c.owners.InvalidateOwner("")
			c.scopes.InvalidateOwner("")
		}
		if s.tokenWrites != nil {
			s.tokenWrites.InvalidateOwner("")
		}
		a.agentAuth.entity.InvalidateOwner("")
		a.agentAuth.listed.InvalidateOwner("")
		for _, purge := range a.pluginHooks.machinesPurges {
			purge()
		}
		if a.agentKeys != nil {
			if source, ok := a.agentKeys.repo.(ext.KeyMachineInvalidator); ok {
				source.InvalidateKeyMachines()
			}
		}
		return nil
	}})
	if r, ok := a.registry.repo.(*mysqlMachineRepo); ok {
		r.residentCA1 = s.machineWrites
	}
	return nil
}
func (a *App) ca1AgentKeyProjection(actor string, m *Machine) {
	a.enrichAgentKeyMachine(actor, m)
}
