package relay

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/archivestore"
)

func (a *App) objectStorageView(ctx context.Context, owner string) (objectStorageStatus, error) {
	view := a.groupObjects.status()
	db := a.groups.store.mysql
	if db != nil {
		err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(objects.size),0) FROM (
			SELECT object_key, size FROM kite_group_files WHERE owner=?
			UNION SELECT object_key, size FROM kite_project_plans WHERE owner=?
		) AS objects`, owner, owner).Scan(&view.UsedBytes)
		return view, err
	}
	seen := map[string]int64{}
	a.groups.store.mu.RLock()
	for _, g := range a.groups.store.groups {
		if g.Owner == owner {
			for _, f := range g.files {
				seen[f.Key] = f.Size
			}
		}
	}
	a.groups.store.mu.RUnlock()
	if p, ok := a.planBackend.(*builtinProjectPlans); ok {
		p.mu.RLock()
		for _, history := range p.mem {
			for _, row := range history {
				if row.owner == owner {
					seen[row.objectKey] = row.size
				}
			}
		}
		p.mu.RUnlock()
	}
	for _, size := range seen {
		view.UsedBytes += size
	}
	return view, nil
}

func (a *App) purgeGroupOwner(ctx context.Context, owner string) error {
	if a.groups == nil {
		return nil
	}
	db := a.groups.store.mysql
	if db != nil {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, q := range []string{
			"DELETE FROM kite_group_asks WHERE owner=?", "DELETE FROM kite_group_messages WHERE owner=?",
			"DELETE FROM kite_group_files WHERE owner=?", "DELETE FROM kite_group_topics WHERE owner=?",
			"DELETE FROM kite_group_members WHERE owner=?", "DELETE FROM kite_groups WHERE owner=?",
			"DELETE FROM kite_project_plans WHERE owner=?",
			"DELETE FROM kite_bot_runs WHERE owner=?", "DELETE FROM kite_bot_months WHERE owner=?",
			"DELETE FROM kite_bot_event_cursors WHERE owner=?", "DELETE FROM kite_bots WHERE owner=?",
			"DELETE FROM kite_account_timezones WHERE owner=?",
		} {
			if _, err := tx.ExecContext(ctx, q, owner); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	} else {
		if a.bots != nil {
			a.bots.purgeMemoryOwner(owner)
		}
		a.groups.store.mu.Lock()
		for id, g := range a.groups.store.groups {
			if g.Owner == owner {
				delete(a.groups.store.groups, id)
			}
		}
		a.groups.store.mu.Unlock()
		if p, ok := a.planBackend.(*builtinProjectPlans); ok {
			p.mu.Lock()
			for id, history := range p.mem {
				if len(history) > 0 && history[0].owner == owner {
					delete(p.mem, id)
				}
			}
			p.mu.Unlock()
		}
	}
	if a.groupObjects.store == nil {
		return nil
	}
	for _, kind := range []string{"groups", "plans", "bots"} {
		prefix := archivestore.UserKey(owner, kind) + "/"
		for after := ""; ; {
			items, next, err := a.groupObjects.store.List(ctx, prefix, after, 1000)
			if err != nil {
				return errObjectStoreUnavailable
			}
			for _, item := range items {
				if err := a.groupObjects.store.Delete(ctx, item.Key); err != nil {
					return errObjectStoreUnavailable
				}
			}
			if next == "" {
				break
			}
			after = next
		}
	}
	return nil
}

func (a *App) groupSweepOrphanObjects(ctx context.Context) {
	a.retainBots(ctx)
	if a.groupObjects.store == nil {
		return
	}
	db := a.groups.store.mysql
	if db == nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	total := 0
	for afterOwner := ""; ; {
		owners, err := groupSQLRows(db, ctx, func(row rowScanner) (string, error) {
			var owner string
			err := row.Scan(&owner)
			return owner, err
		}, `SELECT owner FROM (SELECT owner FROM kite_groups WHERE owner>? UNION
			SELECT owner FROM kite_project_plans WHERE owner>?) AS active_owners ORDER BY owner LIMIT 100`, afterOwner, afterOwner)
		if err != nil || len(owners) == 0 {
			break
		}
		for _, owner := range owners {
			for _, kind := range []string{"groups", "plans"} {
				count, err := a.groupSweepObjectsFor(ctx, db, owner, kind, cutoff, 10_000-total)
				total += count
				if err != nil || total >= 10_000 {
					a.log.Info("group object sweep ended", zap.Int("removed", total), zap.Bool("completed", err == nil))
					return
				}
			}
		}
		afterOwner = owners[len(owners)-1]
	}
	a.log.Info("group object sweep finished", zap.Int("removed", total))
}

func (a *App) groupSweepObjectsFor(ctx context.Context, db *sql.DB, owner, kind string, cutoff time.Time, limit int) (int, error) {
	count := 0
	prefix := archivestore.UserKey(owner, kind) + "/"
	for after := ""; count < limit; {
		items, next, err := a.groupObjects.store.List(ctx, prefix, after, 1000)
		if err != nil {
			return count, err
		}
		var keys []any
		for _, item := range items {
			if item.ModTime.Before(cutoff) {
				keys = append(keys, item.Key)
			}
		}
		if len(keys) > 0 {
			query := "SELECT object_key FROM kite_group_files WHERE owner=? AND object_key IN ("
			if kind == "plans" {
				query = "SELECT object_key FROM kite_project_plans WHERE owner=? AND object_key IN ("
			}
			query += strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + ")"
			used, err := groupSQLRows(db, ctx, func(row rowScanner) (string, error) {
				var key string
				err := row.Scan(&key)
				return key, err
			}, query, append([]any{owner}, keys...)...)
			if err != nil {
				return count, err
			}
			refs := make(map[string]bool, len(used))
			for _, key := range used {
				refs[key] = true
			}
			for _, key := range keys {
				if name := key.(string); !refs[name] {
					if err := a.groupObjects.store.Delete(ctx, name); err != nil {
						return count, err
					}
					count++
					if count >= limit {
						return count, nil
					}
				}
			}
		}
		if next == "" {
			break
		}
		after = next
	}
	return count, nil
}
