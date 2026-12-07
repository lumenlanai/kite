package relay

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type ca2TaskSourceKey struct{}
type ca2TaskReadSourceKey struct{}
type ca2TaskLoader func(context.Context, string) (AgentTask, bool, error)
type ca2TaskBindingKey struct{}
type ca2TaskBinding struct {
	entity       *cache.Entity[string, agentTaskView]
	ownerTaskIDs *cache.Entity[string, []string]
	taskScan     *cache.Entity[*ca2TaskQuery, []AgentTask]
	taskRead     *cache.Entity[*ca2TaskQuery, AgentTask]
}

func (s *ca2TaskBinding) writeCA2(ctx context.Context, id string, fn func(context.Context) error) error {
	if s.entity == nil {
		return fn(ctx)
	}
	return s.entity.Write(ctx, id, func(ctx context.Context) error { return fn(context.WithValue(ctx, ca2TaskBindingKey{}, s)) })
}

// Ownership resolution is a fresh, read-only cache-layer load. It must not call
// the primary entity while that entity holds its invalidation lock. No routing
// map or second result cache is retained in business code.
func ca2OwnerLookup[K comparable, V any](r *cache.Registry, name, table string, load func(context.Context, K) (V, bool, error), owner func(V) string) func(K) string {
	policy, _ := dbpolicy.Lookup(table)
	ttl := time.Duration(0)
	if policy.Freshness == dbpolicy.Bounded {
		ttl = policy.MaxStale
	}
	lookup := cache.NewEntity(r, cache.EntitySpec[K, V]{Name: name, Table: table, MaxEntries: 1, TTL: ttl, NoStore: true, Owner: func(K) string { return "" }, Load: load})
	return func(key K) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		value, found, err := lookup.Get(ctx, key)
		if err == nil && found {
			return owner(value)
		}
		return ""
	}
}

func (s *memActionDossierStore) writeTaskCA2(ctx context.Context, id string, fn func(context.Context) error) error {
	if s.tasks == nil {
		return fn(ctx)
	}
	return s.tasks.writeCA2(ctx, id, fn)
}
func (s *memActionDossierStore) proposalTaskIDCA2(owner, id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, found := s.proposals()[id]
	if found && row.Owner == owner {
		return row.TaskID
	}
	return ""
}

// The offline historical migration has no App. Its ownership probe is deliberately
// a one-shot cache fill and cannot retain a task across migration batches.
func historicalTaskOwnerCA2(ctx context.Context, db *sql.DB, id string) (string, error) {
	r := cache.NewRegistry(nil, nil)
	e := cache.NewEntity(r, cache.EntitySpec[string, string]{
		Name: "ca2.historical-task-owner", Table: "agent_tasks", MaxEntries: 1, NoStore: true,
		Owner: func(string) string { return "" },
		Load: func(ctx context.Context, id string) (string, bool, error) {
			var owner string
			err := db.QueryRowContext(ctx, `SELECT owner FROM agent_tasks WHERE id=?`, id).Scan(&owner)
			return owner, err == nil, err
		},
	})
	owner, _, err := e.Get(ctx, id)
	return owner, err
}

func (b *ca2TaskBinding) bindOwnerIDsCA2(registry *cache.Registry, load func(context.Context, string) ([]string, bool, error)) {
	b.ownerTaskIDs = cache.NewEntity(registry, cache.EntitySpec[string, []string]{Name: "ca2.tasks.owner-ids", Table: "agent_tasks", MaxEntries: 1, NoStore: true, Owner: func(owner string) string { return owner }, Load: load})
}
func (b *ca2TaskBinding) writeTaskOwnerCA2(ctx context.Context, owner string, fn func(context.Context) error) error {
	if b.entity == nil || b.ownerTaskIDs == nil {
		return fn(ctx)
	}
	ids, _, err := b.ownerTaskIDs.Get(ctx, owner)
	if err != nil {
		return err
	}
	sort.Strings(ids)
	var write func(context.Context, int) error
	write = func(ctx context.Context, i int) error {
		if i == len(ids) {
			return fn(ctx)
		}
		return b.entity.Write(ctx, ids[i], func(ctx context.Context) error { return write(ctx, i+1) })
	}
	return b.entity.Write(ctx, "", func(ctx context.Context) error { return write(ctx, 0) })
}
func (s *memAgentTaskStore) ownerTaskIDsCA2(_ context.Context, owner string) ([]string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0)
	for id, row := range s.tasks {
		if row.Owner == owner {
			ids = append(ids, id)
		}
	}
	return ids, true, nil
}
func (s *mysqlAgentTaskStore) ownerTaskIDsCA2(ctx context.Context, owner string) ([]string, bool, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT id FROM agent_tasks WHERE owner=?`, owner)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false, err
		}
		ids = append(ids, id)
	}
	return ids, true, rows.Err()
}
