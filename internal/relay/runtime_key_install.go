package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// The injected source or installed provider takes precedence, including an explicit nil.
// A composition without a provider uses the built-in personal vault.
func (a *App) installAgentKeys(deps AppDeps) {
	repo := deps.AgentKeys
	if repo == nil {
		if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
			repo = newMysqlAgentKeyRepo(pg)
		} else {
			repo = newMemAgentKeyRepo()
		}
	}
	kt := deps.AgentKeyKeytail
	if kt == nil {
		provided := false
		for _, p := range a.plugins {
			if vault, ok := p.(ext.AgentKeyVaultProvider); ok {
				provided = true
				kt = vault.AgentKeyVault(ext.AgentKeyVaultConfig{
					Production: a.cfg.IsProd(), SecretService: a.cfg.SecretServiceConfig(),
					EditionSettings: a.cfg.deployment, FirstParty: deps.FirstParty,
				}, a.log)
			}
		}
		if !provided {
			cards, _ := repo.(personalVaultStorage)
			kt = newPersonalKeyVault(cards, a.box)
		}
	}
	a.agentKeys = newAgentKeyService(repo, kt)
	a.resolveAgentKeyPlan = a.resolveDSHPlan
	a.agentKeys.peerAllowed = func(owner, id string) bool {
		actual, ok, err := lookupMachineOwner(a.authn, id)
		return err == nil && ok && actual == owner
	}
	a.agentKeys.machineView = func(id string) (wire.AgentKeyMachine, bool) {
		m, ok := a.registry.Get(id)
		if !ok {
			return wire.AgentKeyMachine{}, false
		}
		return a.agentKeyMachine(m), true
	}
	a.hub.prepareDaemonFrame = func(machine string, f wire.Frame) (wire.Frame, error) {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeHTTPTimeout+runtimeTicketTimeout)
		defer cancel()
		return a.prepareDSHFrame(ctx, "", machine, f)
	}
	a.agentKeys.notify = a.emitAgentKeyUsed
	a.agentKeys.decisionChanged = a.publishAgentKeyDecision
	a.agentKeys.stateChanged = a.agentKeyReadinessChanged
}
