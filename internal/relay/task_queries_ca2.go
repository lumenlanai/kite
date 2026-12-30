package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

func (s *mysqlAgentTaskStore) listTasksCA2(ctx context.Context, owner string, limit int) ([]AgentTask, error) {
	return s.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL ORDER BY created_at DESC, id DESC LIMIT ?`, owner, false, owner, clampTaskListLimit(limit))
}

func (s *mysqlAgentTaskStore) listTasksPageCA2(ctx context.Context, owner string, q AgentTaskPageQuery) ([]AgentTask, error) {
	limit := clampTaskListLimit(q.Limit)
	filter := actionKindPredicate(q.Kind)
	filtered := func(query string) string { return strings.Replace(query, " ORDER BY", filter+" ORDER BY", 1) }
	switch {
	case !q.Ended && q.After == nil:
		return s.scanTasksCA2(ctx, filtered(agentTasksOpenSQL), owner, false, owner, limit+1)
	case !q.Ended:
		at := time.UnixMicro(q.After.Key).UTC()
		return s.scanTasksCA2(ctx, filtered(agentTasksOpenAfterSQL), owner, false, owner, at, at, q.After.ID, limit+1)
	case q.After == nil:
		return s.scanTasksCA2(ctx, filtered(agentTasksEndedSQL), owner, false, owner, limit+1)
	default:
		at := time.UnixMicro(q.After.Key).UTC()
		return s.scanTasksCA2(ctx, filtered(agentTasksEndedAfterSQL), owner, false, owner, at, at, q.After.ID, limit+1)
	}
}

func (s *mysqlAgentTaskStore) listTaskLaunchesCA2(ctx context.Context, owner string) ([]AgentTask, error) {
	return s.scanTasksCA2(ctx, `SELECT id, title, launch_json FROM agent_tasks WHERE owner=? AND deleted_at IS NULL AND launch_json IS NOT NULL`, owner, true, owner)
}

func (s *mysqlAgentTaskStore) listUnendedTasksCA2(ctx context.Context, afterID string, limit int) ([]AgentTask, error) {
	return s.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE ended_at IS NULL AND id>? ORDER BY id LIMIT ?`, "", false, afterID, clampTaskListLimit(limit))
}

const (
	// 没结束的行动是少数：走 (owner, ended_at) 的「ended_at IS NULL」，再按建立时间排（行数少，文件排序可以接受）。
	agentTasksOpenSQL       = `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL AND ended_at IS NULL ORDER BY created_at DESC, id DESC LIMIT ?`
	agentTasksOpenAfterSQL  = `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL AND ended_at IS NULL AND (created_at < ? OR (created_at = ? AND id < ?)) ORDER BY created_at DESC, id DESC LIMIT ?`
	agentTasksEndedSQL      = `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL AND ended_at IS NOT NULL ORDER BY COALESCE(history_at, ended_at) DESC, id DESC LIMIT ?`
	agentTasksEndedAfterSQL = `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL AND ended_at IS NOT NULL AND (COALESCE(history_at, ended_at) < ? OR (COALESCE(history_at, ended_at) = ? AND id < ?)) ORDER BY COALESCE(history_at, ended_at) DESC, id DESC LIMIT ?`
)

type ca2TaskQuery = ext.Ca2TaskQuery

func (b *ca2TaskBinding) bindTaskQueriesCA2(registry *cache.Registry, db *sql.DB) {
	b.taskScan = cache.NewEntity(registry, cache.EntitySpec[*ca2TaskQuery, []AgentTask]{
		Name: "ca2.tasks.scan", Table: "agent_tasks", MaxEntries: 1, NoStore: true,
		Owner: func(k *ca2TaskQuery) string { return k.Owner }, Load: func(ctx context.Context, k *ca2TaskQuery) ([]AgentTask, bool, error) {
			var rows *sql.Rows
			var err error
			if k.Tx != nil {
				rows, err = k.Tx.QueryContext(ctx, k.SQL, k.Args...)
			} else {
				rows, err = db.QueryContext(ctx, k.SQL, k.Args...)
			}
			if err != nil {
				return nil, false, err
			}
			defer rows.Close()
			out := []AgentTask{}
			for rows.Next() {
				var row AgentTask
				if k.Launches {
					row.Owner = k.Owner
					err = rows.Scan(&row.ID, &row.Title, &row.LaunchJSON)
				} else {
					row, err = scanAgentTask(rows)
				}
				if err != nil {
					return nil, false, err
				}
				out = append(out, row)
			}
			return out, true, rows.Err()
		},
	})
	b.taskRead = cache.NewEntity(registry, cache.EntitySpec[*ca2TaskQuery, AgentTask]{
		Name: "ca2.tasks.transaction", Table: "agent_tasks", MaxEntries: 1, NoStore: true,
		Owner: func(k *ca2TaskQuery) string { return k.Owner }, Load: func(ctx context.Context, k *ca2TaskQuery) (AgentTask, bool, error) {
			var row AgentTask
			var err error
			if k.Tx != nil {
				row, err = scanAgentTask(k.Tx.QueryRowContext(ctx, k.SQL, k.Args...))
			} else {
				row, err = scanAgentTask(db.QueryRowContext(ctx, k.SQL, k.Args...))
			}
			if errors.Is(err, sql.ErrNoRows) {
				return row, false, nil
			}
			return row, err == nil, err
		},
	})
}
func newMysqlAgentTaskStoreCA2(pg *MySQLStore) *mysqlAgentTaskStore {
	s := &mysqlAgentTaskStore{pg: pg}
	registry := cache.NewRegistry(nil, nil)
	s.bindTaskQueriesCA2(registry, pg.db)
	s.entity = cache.NewEntity(registry, cache.EntitySpec[string, AgentTask]{Name: "agent.tasks", Table: "agent_tasks", MaxEntries: 1, NoStore: true, Owner: func(string) string { return "" }, Load: s.loadTaskCA2})
	s.bindOwnerIDsCA2(registry, s.ownerTaskIDsCA2)
	return s
}
func (s *mysqlAgentTaskStore) scanTasksCA2(ctx context.Context, q string, owner string, launches bool, args ...any) ([]AgentTask, error) {
	rows, _, err := s.taskScan.Get(ctx, &ca2TaskQuery{SQL: q, Args: args, Owner: owner, Launches: launches})
	return rows, err
}
func (b *ca2TaskBinding) readTaskTransactionCA2(ctx context.Context, tx *sql.Tx, owner, id string, lock, codename bool) (AgentTask, error) {
	q := `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE id=? AND owner=?`
	if codename {
		q += ` AND codename<>''`
	}
	if lock {
		q += ` FOR UPDATE`
	}
	row, found, err := b.readTaskQueryCA2(ctx, &ca2TaskQuery{SQL: q, Args: []any{id, owner}, Owner: owner, Tx: tx})
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	return row, err
}

func commitDossierWithCacheCA2(ctx context.Context, tasks *mysqlAgentTaskStore, d *mysqlActionDossierStore, owner, id string, b dossierBatch) (out dossierBatchResult, err error) {
	err = tasks.writeCA2(ctx, id, func(ctx context.Context) error {
		out, err = commitMySQLDossierBatch(ctx, tasks, d, owner, id, b)
		return err
	})
	return
}

func taskQueryBindingCA2(ctx context.Context) *ca2TaskBinding {
	binding, _ := ctx.Value(ca2TaskBindingKey{}).(*ca2TaskBinding)
	if binding == nil || binding.taskRead == nil {
		binding = &ca2TaskBinding{}
		binding.bindTaskQueriesCA2(cache.NewRegistry(nil, nil), nil)
	}
	return binding
}
func readTaskAnyFreshCA2(ctx context.Context, tx *sql.Tx, id, lock string) (AgentTask, error) {
	binding := taskQueryBindingCA2(ctx)
	q := `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE id=?` + lock
	row, found, err := binding.readTaskQueryCA2(ctx, &ca2TaskQuery{SQL: q, Args: []any{id}, Tx: tx})
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	return row, err
}
func lockedTaskOwnerCA2(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	row, err := readTaskAnyFreshCA2(ctx, tx, id, " FOR UPDATE")
	return row.Owner, err
}
func sharedTaskExistsCA2(ctx context.Context, tx *sql.Tx, owner, id string) error {
	b := taskQueryBindingCA2(ctx)
	_, found, err := b.readTaskQueryCA2(ctx, &ca2TaskQuery{SQL: `SELECT ` + agentTaskColumns + ` FROM agent_tasks WHERE id=? AND owner=? LOCK IN SHARE MODE`, Args: []any{id, owner}, Owner: owner, Tx: tx})
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	return err
}

func (s *mysqlAgentTaskStore) listTasksByKindCA2(ctx context.Context, owner, include string, limit int) ([]AgentTask, error) {
	if !validActionKind(include) {
		return nil, errAgentTaskInvalid
	}
	return s.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL`+actionKindPredicate(include)+` ORDER BY created_at DESC,id DESC LIMIT ?`, owner, false, owner, clampTaskListLimit(limit))
}

func (b *ca2TaskBinding) readTaskQueryCA2(ctx context.Context, q *ca2TaskQuery) (AgentTask, bool, error) {
	if !strings.Contains(q.SQL, " FOR UPDATE") && !strings.Contains(q.SQL, " LOCK IN SHARE MODE") && !strings.Contains(q.SQL, " FOR SHARE") {
		return b.taskRead.Get(ctx, q)
	}
	return readLockedCA2(ctx, b.taskRead, q, func(ctx context.Context, q *ca2TaskQuery) (AgentTask, bool, error) {
		row, err := scanAgentTask(q.Tx.QueryRowContext(ctx, q.SQL, q.Args...))
		if errors.Is(err, sql.ErrNoRows) {
			return row, false, nil
		}
		return row, err == nil, err
	})
}

func (s *mysqlAgentTaskStore) ListEndedCodenameForRules(ctx context.Context, owner string, limit int) ([]AgentTask, error) {
	return s.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE owner=? AND deleted_at IS NULL AND ended_at IS NOT NULL AND codename<>'' ORDER BY ended_at DESC,id DESC LIMIT ?`, owner, false, owner, limit)
}
