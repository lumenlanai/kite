package robinsync

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/relay/cache"
)

type ca2TaskGuard struct {
	Owner, Host string
	Ended       sql.NullTime
}

func lockedTaskCA2(ctx context.Context, tx *sql.Tx, id string) (ca2TaskGuard, error) {
	query := func(ctx context.Context, id string, lock string) (ca2TaskGuard, bool, error) {
		var row ca2TaskGuard
		err := tx.QueryRowContext(ctx, `SELECT owner,main_session_id,ended_at FROM agent_tasks WHERE id=?`+lock, id).Scan(&row.Owner, &row.Host, &row.Ended)
		return row, err == nil, err
	}
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[string, ca2TaskGuard]{
		Name: "ca2.robin.task-lock", Table: "agent_tasks", MaxEntries: 1, NoStore: true, Owner: func(string) string { return "" },
		Load: func(ctx context.Context, id string) (ca2TaskGuard, bool, error) { return query(ctx, id, "") },
	})
	var row ca2TaskGuard
	err := entity.Write(ctx, id, func(ctx context.Context) error {
		var err error
		row, _, err = query(ctx, id, " FOR UPDATE")
		return err
	})
	return row, err
}
