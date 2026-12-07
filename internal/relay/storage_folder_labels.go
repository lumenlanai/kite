package relay

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lumenlanai/kite/relay/cache"
)

// storageFolderNames hydrates only the returned page in its existing read
// transaction. Direct project metadata and NoStore task metadata each use one
// owner-scoped batch query; neither changes folder keys or ordering.
func storageFolderNames(ctx context.Context, tx *sql.Tx, owner string, folders []storageFolder) error {
	projects, tasks := []string{}, []string{}
	for _, folder := range folders {
		if strings.HasPrefix(folder.Name, "ap_") {
			projects = append(projects, folder.Name)
		} else {
			tasks = append(tasks, folder.Name)
		}
	}
	names := map[string]string{}
	if len(projects) > 0 {
		placeholders := make([]string, len(projects))
		args := []any{owner}
		for i, id := range projects {
			placeholders[i] = "?"
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, "SELECT id,title FROM action_projects WHERE owner=? AND id IN ("+strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				_ = rows.Close()
				return err
			}
			names[id] = strings.TrimSpace(name)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
	}
	taskNames, err := storageTaskFolderNamesCA2(ctx, tx, owner, tasks)
	if err != nil {
		return err
	}
	for id, name := range taskNames {
		names[id] = name
	}
	for i := range folders {
		folders[i].DisplayName = names[folders[i].Name]
	}
	return nil
}

// The caller's transaction preserves page-local metadata visibility. NoStore
// makes each page's single task-name batch a fresh read, with no retained map.
func storageTaskFolderNamesCA2(ctx context.Context, tx *sql.Tx, owner string, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return map[string]string{}, nil
	}
	entity := cache.NewEntity(cache.NewRegistry(nil, nil), cache.EntitySpec[int, map[string]string]{
		Name: "ca2.storage.folder-names", Table: "agent_tasks", MaxEntries: 1, NoStore: true,
		Owner: func(int) string { return owner },
		Load: func(ctx context.Context, _ int) (map[string]string, bool, error) {
			placeholders := make([]string, len(ids))
			args := []any{owner}
			for i, id := range ids {
				placeholders[i] = "?"
				args = append(args, id)
			}
			rows, err := tx.QueryContext(ctx, "SELECT id,COALESCE(NULLIF(TRIM(codename),''),title) FROM agent_tasks WHERE owner=? AND id IN ("+strings.Join(placeholders, ",")+")", args...)
			if err != nil {
				return nil, false, err
			}
			defer rows.Close()
			names := map[string]string{}
			for rows.Next() {
				var id, name string
				if err := rows.Scan(&id, &name); err != nil {
					return nil, false, err
				}
				names[id] = strings.TrimSpace(name)
			}
			return names, true, rows.Err()
		},
	})
	names, _, err := entity.Get(ctx, 0)
	return names, err
}
