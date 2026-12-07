package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

func (r *mysqlAgentKeyRepo) bindCA1(reg *cache.Registry) {
	r.operationsEntity = cache.NewEntity(reg, cache.EntitySpec[string, agentKeyOwner]{Name: "ca1.key.cards", Table: "agent_key_stop_operations", Owner: func(owner string) string { return owner }, MaxEntries: 4096, NegativeTTL: time.Second, Load: func(ctx context.Context, owner string) (agentKeyOwner, bool, error) {
		row, err := r.viewRawCA1(ctx, owner)
		return row, err == nil, err
	}})
	r.machinesEntity = cache.NewEntity(reg, cache.EntitySpec[string, agentKeyMachine]{Name: "ca1.key.machine-epochs", Table: "agent_key_machine_epochs", Owner: func(string) string { return "" }, MaxEntries: 4096, NegativeTTL: time.Second, Load: r.machineRawCA1})
}
func (r *mysqlAgentKeyRepo) View(ctx context.Context, owner string) (agentKeyOwner, error) {
	if owner == "" {
		return agentKeyOwner{}, errAgentKeyInvalid
	}
	row, _, err := r.operationsEntity.Get(ctx, owner)
	return cloneAgentKeyOwner(row), err
}
func (r *mysqlAgentKeyRepo) ObserveMachine(ctx context.Context, id, owner, boot string, register bool) (old, next agentKeyMachine, err error) {
	err = r.machinesEntity.Write(ctx, id, func(ctx context.Context) error {
		old, next, err = r.observeMachineRawCA1(ctx, id, owner, boot, register)
		return err
	})
	return
}
func (r *mysqlAgentKeyRepo) Machine(ctx context.Context, id string) (agentKeyMachine, bool, error) {
	return r.machinesEntity.Get(ctx, id)
}
func (r *mysqlAgentKeyRepo) MarkNotified(ctx context.Context, id, owner string, epoch uint64) (out bool, err error) {
	err = r.machinesEntity.Write(ctx, id, func(ctx context.Context) error { out, err = r.markNotifiedRawCA1(ctx, id, owner, epoch); return err })
	return
}

func (r *mysqlAgentKeyRepo) InvalidateKeyMachines() { r.machinesEntity.InvalidateOwner("") }
