package relay

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

func storageTaskVersionsCA2(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, owner string, sizes bool) ([]storageTaskVersionCA2, error) {
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[int, []storageTaskVersionCA2]{
		Name: "ca2.storage.old-versions", Table: "agent_tasks", MaxEntries: 1, NoStore: true,
		Owner: func(int) string { return owner },
		Load: func(ctx context.Context, _ int) ([]storageTaskVersionCA2, bool, error) {
			query := storageOldVersionsQuery
			if sizes {
				query = strings.Replace(query, "SELECT d.task_id,d.path,d.version", "SELECT d.size", 1)
			}
			rows, err := q.QueryContext(ctx, query, owner)
			if err != nil {
				return nil, false, err
			}
			defer rows.Close()
			out := []storageTaskVersionCA2{}
			for rows.Next() {
				var row storageTaskVersionCA2
				if sizes {
					err = rows.Scan(&row.Size)
				} else {
					err = rows.Scan(&row.TaskID, &row.Path, &row.Version)
				}
				if err != nil {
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

const storageOldVersionsQuery = `SELECT d.task_id,d.path,d.version FROM agent_task_docs d JOIN agent_tasks t ON t.id=d.task_id AND t.owner=d.owner
 WHERE d.owner=? AND d.state='active' AND t.state IN ('ended','done','completed') AND d.version<(SELECT MAX(m.version) FROM agent_task_docs m WHERE m.task_id=d.task_id AND m.path=d.path)
 AND EXISTS(SELECT 1 FROM storage_file_keys k WHERE k.owner=d.owner AND k.op='refs_backfill' AND k.idem_key=d.task_id)
 AND ` + storageUnreferencedVersion + ` ORDER BY d.task_id,d.path,d.version LIMIT 100`

const storageUnreferencedVersion = `NOT EXISTS(SELECT 1 FROM action_file_refs r WHERE r.owner=d.owner
	AND r.task_id=d.task_id AND r.target_path=d.path AND r.target_version IN (0,d.version))`

func storageDossierOldVersions(ctx context.Context, tx *sql.Tx, owner, task string, paths []any) (*sql.Rows, error) {
	query := `SELECT d.path,d.version,d.size
		FROM agent_task_docs d JOIN (
			SELECT path,MAX(version) AS version FROM agent_task_docs
			WHERE owner=? AND task_id=? AND path IN (` + inPlaceholders(len(paths)) + `) GROUP BY path
		) latest ON latest.path=d.path
		WHERE d.owner=? AND d.task_id=? AND d.state='active' AND d.version<latest.version
		AND ` + storageUnreferencedVersion + ` ORDER BY d.path,d.version`
	args := append([]any{owner, task}, paths...)
	return tx.QueryContext(ctx, query, append(args, owner, task)...)
}

type storageTaskVersionCA2 = ext.StorageTaskVersionCA2
