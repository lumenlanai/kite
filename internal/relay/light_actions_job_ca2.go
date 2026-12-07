package relay

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lumenlanai/kite/relay/cache"
)

// This is the existing offline maintenance process, not a second live relay.
// Its writer gate and transaction ownership stay in light_actions_job.go.
func (j *lightActionJob) batchCA2(ctx context.Context) (n int, more bool, err error) {
	tasks := newMysqlAgentTaskStoreCA2(&MySQLStore{db: j.db, ctx: ctx})
	err = standaloneResidentCL("sessions").Write(ctx, func(ctx context.Context) error {
		return tasks.writeCA2(ctx, "", func(ctx context.Context) error { n, more, err = j.rawBatchCA2(ctx); return err })
	})
	return
}
func (j *lightActionJob) rollbackCA2(ctx context.Context, confirmation string) (out lightRollbackPreview, err error) {
	tasks := newMysqlAgentTaskStoreCA2(&MySQLStore{db: j.db, ctx: ctx})
	err = standaloneResidentCL("sessions").Write(ctx, func(ctx context.Context) error {
		return tasks.writeCA2(ctx, "", func(ctx context.Context) error { out, err = j.rawRollbackCA2(ctx, confirmation); return err })
	})
	return
}
func lightJobCountCA2(ctx context.Context, q rowQuerier, query string, args ...any) (int, error) {
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[int, int]{Name: "ca2.light-job.count", Table: "agent_tasks", MaxEntries: 1, NoStore: true, Owner: func(int) string { return "" }, Load: func(ctx context.Context, _ int) (int, bool, error) {
		var count int
		err := q.QueryRowContext(ctx, query, args...).Scan(&count)
		return count, err == nil, err
	}})
	count, _, err := entity.Get(ctx, 0)
	return count, err
}
func lightRollbackTasksCA2(ctx context.Context, tx *sql.Tx, query string) ([]lightRollbackRow, error) {
	scan := func(ctx context.Context, query string) ([]lightRollbackRow, bool, error) {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		out := []lightRollbackRow{}
		for rows.Next() {
			var row lightRollbackRow
			if err := rows.Scan(&row.TaskID, &row.SessionID, &row.Owner, &row.Codename, &row.Origin, &row.Title, &row.TitleCustom, &row.EndReason, &row.EndedBy); err != nil {
				return nil, false, err
			}
			out = append(out, row)
		}
		return out, true, rows.Err()
	}
	plain := strings.TrimSuffix(query, " FOR UPDATE")
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[int, []lightRollbackRow]{Name: "ca2.light-job.tasks", Table: "agent_tasks", MaxEntries: 1, NoStore: true, Owner: func(int) string { return "" }, Load: func(ctx context.Context, _ int) ([]lightRollbackRow, bool, error) { return scan(ctx, plain) }})
	if plain != query {
		out, _, err := readLockedCA2(ctx, entity, 0, func(ctx context.Context, _ int) ([]lightRollbackRow, bool, error) { return scan(ctx, query) })
		return out, err
	}
	out, _, err := entity.Get(ctx, 0)
	return out, err
}
