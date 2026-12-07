package relay

import (
	"context"
	"sync"
)

type memAgentKeyRepo struct {
	mu       sync.Mutex
	owners   map[string]agentKeyOwner
	machines map[string]agentKeyMachine
}

func newMemAgentKeyRepo() *memAgentKeyRepo {
	return &memAgentKeyRepo{owners: map[string]agentKeyOwner{}, machines: map[string]agentKeyMachine{}}
}

func (r *memAgentKeyRepo) Update(ctx context.Context, owner string, fn func(*agentKeyOwner) error) (agentKeyOwner, error) {
	if err := ctx.Err(); err != nil {
		return agentKeyOwner{}, err
	}
	if owner == "" {
		return agentKeyOwner{}, errAgentKeyInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.owners[owner]
	if !ok {
		row = newAgentKeyOwner()
	}
	row = cloneAgentKeyOwner(row)
	if err := fn(&row); err != nil {
		return agentKeyOwner{}, err
	}
	if err := ctx.Err(); err != nil {
		return agentKeyOwner{}, err
	}
	r.owners[owner] = cloneAgentKeyOwner(row)
	return cloneAgentKeyOwner(row), nil
}
func (r *memAgentKeyRepo) View(ctx context.Context, owner string) (agentKeyOwner, error) {
	if err := ctx.Err(); err != nil {
		return agentKeyOwner{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.owners[owner]
	if !ok {
		return newAgentKeyOwner(), nil
	}
	return cloneAgentKeyOwner(row), nil
}

func nextAgentKeyMachine(old agentKeyMachine, id, owner, boot string, register bool) agentKeyMachine {
	out := old
	if old.ID == "" {
		out = agentKeyMachine{ID: id, Owner: owner, Epoch: 1}
	} else if register || old.Owner != owner {
		out.Owner = owner
		out.Epoch++
		out.Notified = false
	}
	if boot != "" {
		out.BootID = boot
	}
	return out
}
func (r *memAgentKeyRepo) ObserveMachine(ctx context.Context, id, owner, boot string, register bool) (agentKeyMachine, agentKeyMachine, error) {
	if err := ctx.Err(); err != nil {
		return agentKeyMachine{}, agentKeyMachine{}, err
	}
	if id == "" || owner == "" {
		return agentKeyMachine{}, agentKeyMachine{}, errAgentKeyInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.machines[id]
	next := nextAgentKeyMachine(old, id, owner, boot, register)
	r.machines[id] = next
	return old, next, nil
}
func (r *memAgentKeyRepo) Machine(ctx context.Context, id string) (agentKeyMachine, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentKeyMachine{}, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.machines[id]
	return m, ok, nil
}
func (r *memAgentKeyRepo) MarkNotified(ctx context.Context, id, owner string, epoch uint64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.machines[id]
	if !ok || m.Owner != owner || m.Epoch != epoch || m.Notified {
		return false, nil
	}
	m.Notified = true
	r.machines[id] = m
	return true, nil
}
