package relay

import (
	"context"
	"time"
)

func (a *App) agentKeyStatus(ctx context.Context, c agentCredential) (any, error) {
	support, err := a.agentKeySupport(ctx, c.Owner)
	if err != nil {
		return nil, err
	}
	perMachine := []map[string]any{}
	for _, m := range a.registry.List() {
		owner, owned, e := lookupMachineOwner(a.authn, m.ID)
		if e != nil || !owned || owner != c.Owner || !a.agentMachineAllowed(c, m.ID) {
			continue
		}
		m.SupportedAgents = buildSupportedAgents(m.ReportedAgents)
		a.enrichAgentKeyMachine(c.Owner, &m)
		for _, row := range m.SupportedAgents {
			if row.KeyResult != nil {
				perMachine = append(perMachine, map[string]any{"machineId": m.ID, "result": row.KeyResult})
			}
		}
	}
	return map[string]any{"agentKey": support.AgentKey, "binding": support.Binding, "actions": support.Actions, "perMachine": perMachine}, nil
}

func (s *agentKeyService) reserveRetry(ctx context.Context, owner, machine string) (bool, error) {
	coalesced := false
	key := "akr_" + agentKeyHash(machine)
	_, err := s.repo.Update(ctx, owner, func(o *agentKeyOwner) error {
		if op, ok := o.Operations[key]; ok && s.now().Before(op.ExpiresAt) {
			coalesced = true
			return nil
		}
		o.Operations[key] = agentKeyCardRecord{Version: 2, ID: key, Kind: "retry", State: "done", ExpiresAt: s.now().Add(30 * time.Second)}
		return nil
	})
	return coalesced, err
}
