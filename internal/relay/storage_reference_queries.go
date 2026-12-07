package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/relay/cache"
)

// The signature and exact cursor are frozen by D46 for the SB merge consumer.
func storageReferenceCandidatesCA2(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]storageTaskRefCA2, error) {
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[int, []storageTaskRefCA2]{
		Name: "ca2.storage.reference-candidates", Table: "agent_tasks", MaxEntries: 1, NoStore: true,
		Owner: func(int) string { return "" },
		Load: func(ctx context.Context, _ int) ([]storageTaskRefCA2, bool, error) {
			rows, err := q.QueryContext(ctx, "SELECT t.owner,t.id FROM agent_tasks t WHERE NOT EXISTS(SELECT 1 FROM storage_file_keys k WHERE k.owner=t.owner AND k.op='refs_backfill' AND k.idem_key=t.id) ORDER BY t.id LIMIT 10")
			if err != nil {
				return nil, false, err
			}
			defer rows.Close()
			out := []storageTaskRefCA2{}
			for rows.Next() {
				var row storageTaskRefCA2
				if err := rows.Scan(&row.Owner, &row.ID); err != nil {
					return nil, false, err
				}
				out = append(out, row)
			}
			return out, true, rows.Err()
		},
	})
	out, _, err := entity.Get(ctx, 0)
	return out, err
}

func lockAgentTaskOwnerTxCA2(ctx context.Context, tx *sql.Tx, task string) (string, error) {
	query := func(ctx context.Context, id string, lock string) (string, bool, error) {
		var owner string
		err := tx.QueryRowContext(ctx, "SELECT owner FROM agent_tasks WHERE id=?"+lock, id).Scan(&owner)
		return owner, err == nil, err
	}
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[string, string]{
		Name: "ca2.storage.locked-task-owner", Table: "agent_tasks", MaxEntries: 1, NoStore: true, Owner: func(string) string { return "" },
		Load: func(ctx context.Context, id string) (string, bool, error) { return query(ctx, id, "") },
	})
	owner, _, err := readLockedCA2(ctx, entity, task, func(ctx context.Context, id string) (string, bool, error) { return query(ctx, id, " FOR UPDATE") })
	return owner, err
}

type storageTaskRefCA2 struct{ Owner, ID string }
