package relay

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

func (r *mysqlMachineRepo) EnsureMachine(m MachineRecord) (inserted bool, err error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	err = r.residentCA1.Write(ctx, func(ctx context.Context) error { inserted, err = r.ensureMachineRawCA1(ctx, m); return err })
	return
}
func (r *mysqlMachineRepo) ConfirmEnrollment(id string) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.residentCA1.Write(ctx, func(ctx context.Context) error { return r.confirmEnrollmentRawCA1(ctx, id) })
}
func (r *mysqlMachineRepo) SaveMachine(m MachineRecord) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.residentCA1.Write(ctx, func(ctx context.Context) error { return r.saveMachineRawCA1(ctx, m) })
}
func (r *mysqlMachineRepo) UpdateDisplayName(id, name string) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.residentCA1.Write(ctx, func(ctx context.Context) error { return r.updateDisplayNameRawCA1(ctx, id, name) })
}
func (r *mysqlMachineRepo) UpdateMachineOS(id, os string) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.residentCA1.Write(ctx, func(ctx context.Context) error { return r.updateMachineOSRawCA1(ctx, id, os) })
}
func (r *mysqlMachineRepo) RemoveMachine(id string) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.residentCA1.Write(ctx, func(ctx context.Context) error { return r.removeMachineRawCA1(ctx, id) })
}
func (r *mysqlMachineRepo) UpdateLastSeenBatch(ctx context.Context, ids []string, at time.Time) error {
	return r.residentCA1.Write(ctx, func(ctx context.Context) error { return r.updateLastSeenBatchRawCA1(ctx, ids, at) })
}

func (a *App) bindMachineRuntimeCA1(scheduler *schedule.Scheduler) error {
	rt, err := cache.NewRuntime(a.cache, scheduler, cache.RuntimeSpec[ca1OwnerID, ca1Presence]{Name: "ca1.machines.seen", Table: "machines", Column: "last_seen", Every: time.Minute, Changed: changedCA1Presence, Owner: func(k ca1OwnerID) string { return k.Owner }, LossNote: "Unflushed machine last-seen observations may be lost after abrupt exit; the shared scheduler controls flush timing and authorization uses tokens and the resident registry.", Load: func(ctx context.Context, k ca1OwnerID) (ca1Presence, bool, error) {
		owner, _, ownerErr := lookupMachineOwner(a.authn, k.ID)
		if ownerErr != nil || owner != k.Owner {
			return ca1Presence{}, false, ownerErr
		}
		if r, ok := a.registry.repo.(*mysqlMachineRepo); ok {
			var at time.Time
			err := r.pg.db.QueryRowContext(ctx, "SELECT last_seen FROM machines WHERE id=?", k.ID).Scan(&at)
			return ca1Presence{at, false}, err == nil, err
		}
		m, ok := a.registry.Get(k.ID)
		if !ok {
			return ca1Presence{}, false, nil
		}
		return ca1Presence{m.LastSeen, false}, true, nil
	}, Flush: func(ctx context.Context, values map[ca1OwnerID]ca1Presence) error {
		return a.machineWrites.Write(ctx, func(ctx context.Context) error { return flushMachinesCA1(ctx, a.registry.repo, values) })
	}})
	if err != nil {
		return err
	}
	a.machineSeen = rt
	a.registry.flushRuntimeCA1 = rt.FlushNow
	a.registry.noteRuntimeCA1 = func(id string, at time.Time, online bool) {
		owner, _, err := lookupMachineOwner(a.authn, id)
		if err != nil {
			return
		}
		key := ca1OwnerID{Owner: owner, ID: id}
		rt.Get(key) // Seed the last-flushed baseline before considering this observation.
		rt.Set(key, ca1Presence{at, online})
	}
	return nil
}
func flushMachinesCA1(ctx context.Context, repo MachineRepo, values map[ca1OwnerID]ca1Presence) error {
	if repo == nil {
		return nil
	}
	// A bootstrap machine can acquire an owner while observations are dirty.
	// Coalesce both runtime keys to the latest timestamp for that physical row.
	latest := make(map[string]time.Time, len(values))
	for k, v := range values {
		if at, ok := latest[k.ID]; !ok || v.At.After(at) {
			latest[k.ID] = v.At
		}
	}
	keys := make([]string, 0, len(latest))
	for id := range latest {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	r, mysql := repo.(*mysqlMachineRepo)
	if !mysql {
		for _, id := range keys {
			if err := repo.UpdateLastSeenBatch(ctx, []string{id}, latest[id]); err != nil {
				return err
			}
		}
		return nil
	}
	for start := 0; start < len(keys); start += 2048 {
		batch := keys[start:min(start+2048, len(keys))]
		var q strings.Builder
		q.WriteString("UPDATE machines SET last_seen=GREATEST(last_seen,CASE id")
		args := make([]any, 0, 3*len(batch))
		for _, id := range batch {
			q.WriteString(" WHEN ? THEN ?")
			args = append(args, id, latest[id])
		}
		q.WriteString(" ELSE last_seen END) WHERE enrollment_pending=FALSE AND id IN (")
		for i, id := range batch {
			if i > 0 {
				q.WriteByte(',')
			}
			q.WriteByte('?')
			args = append(args, id)
		}
		q.WriteByte(')')
		if _, err := r.pg.db.ExecContext(ctx, q.String(), args...); err != nil {
			return err
		}
	}
	return nil
}
