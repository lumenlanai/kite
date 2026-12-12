package relay

import (
	"sort"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// snapshotMachineIDsFor examines identifiers and owner/grant facts before copying
// or decorating machine/session payloads. It never enumerates machine_tokens.
// The result is request-local; ownership and grants retain their existing authority.
func (a *App) snapshotMachineIDsFor(actor string) (map[string]struct{}, bool) {
	ids, filter, _ := a.visibleMachineIDsChecked(actor)
	return ids, filter
}

// One machine visibility rule for fleet, sessions, approvals and audit. Candidate
// IDs include retained sessions and token-only machines, without copying tokens.
// Unowned live bootstrap machines remain visible; sessionAccessibleTo separately
// rejects hydrated sessions whose durable owner is unavailable.
func (a *App) visibleMachineIDsChecked(actor string) (map[string]struct{}, bool, error) {
	candidates := map[string]struct{}{}
	for _, id := range a.registry.IDs() {
		candidates[id] = struct{}{}
	}
	for _, id := range a.sessions.MachineIDs() {
		candidates[id] = struct{}{}
	}
	for _, p := range a.approvals.Pending() {
		candidates[p.MachineID] = struct{}{}
	}
	for _, p := range a.approvals.Resolved() {
		candidates[p.MachineID] = struct{}{}
	}
	if isDevEscapeActor(actor) {
		return candidates, false, nil
	}
	actor = strings.TrimSpace(actor)
	ids, err := a.authn.MachineIDsForOwnerChecked(actor)
	if err != nil {
		return nil, true, err
	}
	for _, id := range ids {
		candidates[id] = struct{}{}
	}
	if a.shares != nil {
		for _, grant := range a.shares.LiveGrantsSnapshot() {
			if grant.GranteeAccount == actor {
				candidates[grant.MachineID] = struct{}{}
			}
		}
	}
	out := map[string]struct{}{}
	for id := range candidates {
		visible, err := a.machineVisibleToChecked(actor, id)
		if err != nil {
			return nil, true, err
		}
		if visible {
			out[id] = struct{}{}
		}
	}
	return out, true, nil
}

func (r *Registry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.machines))
	for id := range r.machines {
		out = append(out, id)
	}
	return out
}
func (s *SessionStore) MachineIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[string]struct{}{}
	for _, session := range s.sessions {
		seen[session.MachineID] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out
}
func (s *SessionStore) ListForMachines(ids map[string]struct{}) []Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Session{}
	for _, session := range s.sessions {
		if _, ok := ids[session.MachineID]; ok {
			out = append(out, *session)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// Frames are shared only within this broadcast. No cross-broadcast cache or
// second ownership state survives a revocation, reconnect or relay restart.
func (a *App) broadcastSnapshotPerAccount(kind wire.Type, build func(string) any) {
	type result struct {
		frame wire.Frame
		ok    bool
	}
	built := map[string]result{}
	a.hub.BroadcastPerWeb(func(actor string) (wire.Frame, bool) {
		if r, ok := built[actor]; ok {
			return r.frame, r.ok
		}
		frame, err := wire.NewFrame(kind, build(actor))
		r := result{frame: frame, ok: err == nil}
		built[actor] = r
		return r.frame, r.ok
	})
}
