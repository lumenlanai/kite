package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

func newMemKeyEntityCA1(reg *cache.Registry, inner agentKeyRepo) *memKeyEntityCA1 {
	r := &memKeyEntityCA1{inner: inner}
	r.root = cache.NewEntity(reg, cache.EntitySpec[string, agentKeyOwner]{Name: "ca1.key.cards", Table: "agent_key_stop_operations", Owner: func(owner string) string { return owner }, MaxEntries: 4096, NegativeTTL: time.Second, Load: func(ctx context.Context, owner string) (agentKeyOwner, bool, error) {
		v, err := inner.View(ctx, owner)
		return v, err == nil, err
	}})
	r.epochs = cache.NewEntity(reg, cache.EntitySpec[string, agentKeyMachine]{Name: "ca1.key.machine-epochs", Table: "agent_key_machine_epochs", Owner: func(string) string { return "" }, MaxEntries: 4096, NegativeTTL: time.Second, Load: inner.Machine})
	return r
}

// Memory-backed development uses the same aggregate cache boundary as MySQL.
type memKeyEntityCA1 struct {
	inner  agentKeyRepo
	root   *cache.Entity[string, agentKeyOwner]
	epochs *cache.Entity[string, agentKeyMachine]
}

func (r *memKeyEntityCA1) View(ctx context.Context, owner string) (agentKeyOwner, error) {
	v, _, err := r.root.Get(ctx, owner)
	return cloneAgentKeyOwner(v), err
}
func (r *memKeyEntityCA1) Update(ctx context.Context, owner string, fn func(*agentKeyOwner) error) (out agentKeyOwner, err error) {
	err = r.root.Write(ctx, owner, func(ctx context.Context) error { out, err = r.inner.Update(ctx, owner, fn); return err })
	return
}
func (r *memKeyEntityCA1) Machine(ctx context.Context, id string) (agentKeyMachine, bool, error) {
	return r.epochs.Get(ctx, id)
}
func (r *memKeyEntityCA1) ObserveMachine(ctx context.Context, id, owner, boot string, register bool) (old, next agentKeyMachine, err error) {
	err = r.epochs.Write(ctx, id, func(ctx context.Context) error {
		old, next, err = r.inner.ObserveMachine(ctx, id, owner, boot, register)
		return err
	})
	return
}
func (r *memKeyEntityCA1) MarkNotified(ctx context.Context, id, owner string, epoch uint64) (out bool, err error) {
	err = r.epochs.Write(ctx, id, func(ctx context.Context) error { out, err = r.inner.MarkNotified(ctx, id, owner, epoch); return err })
	return
}

func (r *memKeyEntityCA1) InvalidateKeyMachines() { r.epochs.InvalidateOwner("") }
