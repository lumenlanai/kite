package relay

import (
	"context"

	"github.com/lumenlanai/kite/relay/cache"
)

// Standalone repositories own no hot projection. App replaces this boundary
// with the existing stores' declarations before serving requests.
func standaloneResidentCL(table string) *cache.Resident {
	return cache.DeclareResident(cache.NewRegistry(cache.NoopBus(), nil), cache.ResidentSpec{
		Name: "cl.repo." + table, Table: table, Size: func() int { return 0 },
		Purge: func(context.Context, string) error { return nil },
	})
}

func (r *mysqlSessionRepo) sessionResidentCL() *cache.Resident {
	r.residentMuCL.Lock()
	defer r.residentMuCL.Unlock()
	if r.residentCL == nil {
		r.residentCL = standaloneResidentCL("sessions")
	}
	return r.residentCL
}
func (r *mysqlApprovalRepo) approvalResidentCL(resolved bool) *cache.Resident {
	r.residentMuCL.Lock()
	defer r.residentMuCL.Unlock()
	if resolved {
		if r.resolvedCL == nil {
			r.resolvedCL = standaloneResidentCL("approvals_resolved")
		}
		return r.resolvedCL
	}
	if r.pendingCL == nil {
		r.pendingCL = standaloneResidentCL("approvals_pending")
	}
	return r.pendingCL
}

// A completed durable purge has already removed machine ownership rows. Carry
// its revalidated targets into projection cleanup instead of looking them up
// after deletion. Ordinary PurgeOwner calls still resolve current ownership.
type residentPurgeKeyCL struct{}
type residentPurgeTargetsCL struct {
	owner    string
	machines []string
}

func (a *App) bindResidentsCL() {
	ownsMachine := func(ctx context.Context, owner, machine string) (bool, error) {
		if purge, ok := ctx.Value(residentPurgeKeyCL{}).(residentPurgeTargetsCL); ok && purge.owner == owner {
			for _, id := range purge.machines {
				if id == machine {
					return true, nil
				}
			}
		}
		got, ok, err := lookupMachineOwner(a.authn, machine)
		return ok && got == owner, err
	}
	s := a.sessions
	a.sessionWritesCL = cache.DeclareResident(a.cache, cache.ResidentSpec{
		Name: "cl.sessions", Table: "sessions",
		Size: func() int { s.mu.RLock(); defer s.mu.RUnlock(); return len(s.sessions) },
		Purge: func(ctx context.Context, owner string) error {
			// Resolve machine ownership without holding the projection mutex.
			var ids []string
			for _, row := range s.List() {
				owned, err := ownsMachine(ctx, owner, row.MachineID)
				if err != nil {
					return err
				}
				if row.StartedBy == owner || owned {
					ids = append(ids, row.ID)
				}
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, id := range ids {
				delete(s.sessions, id)
				delete(s.hotEvents, id)
				delete(s.hydrated, id)
				if !s.sessionsHydrated {
					if s.recoveryTombstones == nil {
						s.recoveryTombstones = make(map[string]struct{})
					}
					s.recoveryTombstones[id] = struct{}{}
				}
				delete(s.pendingDaemonEnds, id)
				delete(s.pendingApprovalSessions, id)
				s.pendingDispatch.Delete(id)
			}
			return nil
		},
	})
	if r, ok := s.repo.(*mysqlSessionRepo); ok {
		r.residentCL = a.sessionWritesCL
	}
	approvals := a.approvals
	pending := cache.DeclareResident(a.cache, cache.ResidentSpec{
		Name: "cl.approvals.pending", Table: "approvals_pending",
		Size: func() int { return approvals.PendingCount() },
		Purge: func(ctx context.Context, owner string) error {
			var ids []string
			for _, row := range approvals.Pending() {
				owned, err := ownsMachine(ctx, owner, row.MachineID)
				if err != nil {
					return err
				}
				if owned {
					ids = append(ids, row.Req.ReqID)
				}
			}
			approvals.mu.Lock()
			defer approvals.mu.Unlock()
			for _, id := range ids {
				delete(approvals.pending, id)
			}
			return nil
		},
	})
	resolved := cache.DeclareResident(a.cache, cache.ResidentSpec{
		Name: "cl.approvals.resolved", Table: "approvals_resolved",
		Size: func() int { approvals.mu.RLock(); defer approvals.mu.RUnlock(); return len(approvals.resolved) },
		Purge: func(ctx context.Context, owner string) error {
			machines := make(map[string]bool)
			for _, row := range approvals.Resolved() {
				owned, err := ownsMachine(ctx, owner, row.MachineID)
				if err != nil {
					return err
				}
				if owned {
					machines[row.MachineID] = true
				}
			}
			approvals.mu.Lock()
			defer approvals.mu.Unlock()
			keep := approvals.resolved[:0]
			for _, row := range approvals.resolved {
				if !machines[row.MachineID] {
					keep = append(keep, row)
				}
			}
			clear(approvals.resolved[len(keep):])
			approvals.resolved = keep
			return nil
		},
	})
	// The stores already publish their in-memory changes after a successful write.
	// Refreshing via Hydrate would reset live session state or duplicate history.
	if r, ok := approvals.repo.(*mysqlApprovalRepo); ok {
		r.pendingCL, r.resolvedCL = pending, resolved
	}
}
