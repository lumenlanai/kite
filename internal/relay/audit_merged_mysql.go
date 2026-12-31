package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// Audit-only reads exclude task results and action bodies and walk a stable time/ID
// keyset. The row guard is an error, never a successful partial projection.
func (s *mysqlDelegatedTaskStore) ListAuditTasks(ctx context.Context, owner string, w auditReadWindow) ([]DelegatedTask, error) {
	cols := strings.Replace(delegatedTaskCols, "status, result, error,", "status, NULL, '',", 1)
	where, args := w.sourceSQL(owner)
	out, err := readAuditPages(ctx, s.pg.db, `SELECT `+cols+` FROM delegated_task WHERE `+where, args, "updated_at", w.rowLimit(), func(rows *sql.Rows) (DelegatedTask, auditCursor, error) {
		v, err := scanDelegatedTask(rows)
		return v, auditCursor{v.UpdatedAt, v.ID}, err
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, err
}

func (r *mysqlActionRuntimeRepo) ListAuditProjects(ctx context.Context, owner string, w auditReadWindow) ([]ActionProject, error) {
	where, args := w.sourceSQL(owner)
	return readAuditPages(ctx, r.pg.db, `SELECT id, owner, title, brief, orchestrator_snapshot_json, orchestrator_session_id, state, created_at, updated_at, delegate_app_id, delegate_display_name FROM action_projects WHERE storage_deleting=0 AND `+where, args, "updated_at", w.rowLimit(), func(rows *sql.Rows) (ActionProject, auditCursor, error) {
		var p ActionProject
		var snapshot []byte
		var app, name, brief sql.NullString
		if err := rows.Scan(&p.ID, &p.Owner, &p.Title, &brief, &snapshot, &p.OrchestratorSessionID, &p.State, &p.CreatedAt, &p.UpdatedAt, &app, &name); err != nil {
			return p, auditCursor{}, err
		}
		if err := json.Unmarshal(snapshot, &p.OrchestratorSnapshot); err != nil {
			return p, auditCursor{}, err
		}
		p.Brief = brief.String
		p.DelegateSource.AppID, p.DelegateSource.DisplayName = app.String, name.String
		return p, auditCursor{p.UpdatedAt, p.ID}, nil
	})
}

type auditEntryReader interface {
	ListAuditEntries(AuditQuery) ([]AuditEntry, error)
}

func (a *mysqlAudit) ListAuditEntries(q AuditQuery) ([]AuditEntry, error) {
	ctx, cancel := context.WithTimeout(a.pg.ctx, 10*time.Second)
	defer cancel()
	if len(q.Kinds) == 0 {
		q.Kinds = []AuditKind{AuditHeadlessCall, AuditDelegateContract, AuditAppContract}
		for kind := range auditStandaloneKinds {
			q.Kinds = append(q.Kinds, kind)
		}
	}
	// Separate actor and machine ranges so each page can seek its composite
	// index. Machine ranges exclude the actor range, so rows are never duplicated.
	queries := []AuditQuery{q}
	if q.Scoped {
		queries = nil
		if q.Actor != "" {
			actorQuery := q
			actorQuery.Scoped, actorQuery.MachineIDs = false, nil
			queries = append(queries, actorQuery)
		}
		for _, id := range q.MachineIDs {
			if q.MachineID != "" && q.MachineID != id {
				continue
			}
			machineQuery := q
			machineQuery.Scoped, machineQuery.Actor = false, ""
			machineQuery.MachineIDs, machineQuery.MachineID = nil, id
			queries = append(queries, machineQuery)
		}
		// 团队口径不带 Actor：本人那几类单独取一趟，没有电脑编号的才不会漏。
		if q.Actor != q.OwnActor && len(q.OwnKinds) > 0 {
			ownQuery := q
			ownQuery.Scoped, ownQuery.MachineIDs = false, nil
			ownQuery.Actor, ownQuery.Kinds = q.OwnActor, q.OwnKinds
			queries = append(queries, ownQuery)
		}
	}
	out := []AuditEntry{}
	limit := auditReadWindow{MaxRows: q.MaxRows}.rowLimit()
	for _, part := range queries {
		query, args := auditEntryRangeSQL(q, part)
		page, err := readAuditPages(ctx, a.pg.db, query, args, "at", limit-len(out), func(rows *sql.Rows) (AuditEntry, auditCursor, error) {
			var e AuditEntry
			var id string
			err := rows.Scan(&id, &e.At, &e.Kind, &e.MachineID, &e.SessionID, &e.Actor, &e.Target, &e.Result, &e.Detail)
			return e, auditCursor{e.At, id}, err
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, nil
}

func auditEntryRangeSQL(q, part AuditQuery) (string, []any) {
	where, args := auditSQLWhere(part)
	if q.Scoped && part.Actor == "" && q.Actor != "" {
		where = append(where, "actor<>?")
		args = append(args, q.Actor)
	}
	if q.Scoped && part.Actor == "" && q.Actor != q.OwnActor {
		for _, kind := range q.OwnKinds { // 已由本人那一趟取过
			where = append(where, "kind<>?")
			args = append(args, string(kind))
		}
	}
	// Calls belong to their actor even when targeting a visible machine.
	where = append(where, "(kind NOT IN ('call.headless','call.delegate') OR actor=? OR ?)")
	args = append(args, q.Actor, !q.Scoped && q.Actor == "")
	return `SELECT id,at,kind,machine_id,session_id,actor,target,result,CASE WHEN kind IN ('call.headless','call.delegate','decision.confirm') THEN detail ELSE '' END FROM audit_log WHERE ` + strings.Join(where, " AND "), args
}

type auditCursor struct {
	at time.Time
	id string
}

// readAuditPages reads at most maxRows+1 matching metadata rows. Every page
// repeats owner/time predicates and seeks (time,id), including equal timestamps.
func readAuditPages[T any](ctx context.Context, db *sql.DB, query string, args []any, timeKey string, maxRows int, scan func(*sql.Rows) (T, auditCursor, error)) ([]T, error) {
	out := []T{}
	var after auditCursor
	for {
		pageQuery, pageArgs := auditPageSQL(query, args, timeKey, after, min(auditReadPageSize, maxRows-len(out)+1))
		rows, err := db.QueryContext(ctx, pageQuery, pageArgs...)
		if err != nil {
			return nil, err
		}
		count := 0
		for rows.Next() {
			v, id, err := scan(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, v)
			after = id
			count++
			if len(out) > maxRows {
				rows.Close()
				return nil, errAuditReadLimit
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return out, nil
		}
	}
}

// Shared by the live reader and its opt-in EXPLAIN probe.
func auditPageSQL(query string, args []any, timeKey string, after auditCursor, limit int) (string, []any) {
	pageArgs := append([]any{}, args...)
	if after.id != "" {
		query += " AND (" + timeKey + ">? OR (" + timeKey + "=? AND id>?))"
		pageArgs = append(pageArgs, after.at, after.at, after.id)
	}
	return query + " ORDER BY " + timeKey + ",id LIMIT ?", append(pageArgs, limit)
}

func auditSQLIDs(owner string, ids []string) (string, []any) {
	args := []any{owner}
	for _, id := range ids {
		args = append(args, id)
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}
func (r *mysqlActionRuntimeRepo) AuditSessionProjects(ctx context.Context, owner string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	for _, id := range ids {
		out[id] = ""
	}
	marks, args := auditSQLIDs(owner, ids)
	rows, err := r.pg.db.QueryContext(ctx, `SELECT session_id, MIN(project_id), COUNT(*) FROM work_orders WHERE owner=? AND session_id IN (`+marks+`) GROUP BY session_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		var count int
		if err := rows.Scan(&id, &project, &count); err != nil {
			return nil, err
		}
		if count == 1 {
			out[id] = project
		}
	}
	return out, rows.Err()
}
func (r *mysqlActionRuntimeRepo) AuditProjectTasks(ctx context.Context, owner string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	for _, id := range ids {
		out[id] = ""
	}
	marks, args := auditSQLIDs(owner, ids)
	rows, err := r.pg.db.QueryContext(ctx, `SELECT project_id, delegated_task_id FROM (
 SELECT project_id, delegated_task_id, ROW_NUMBER() OVER (PARTITION BY project_id ORDER BY created_at,id) AS ordinal
 FROM work_orders WHERE owner=? AND project_id IN (`+marks+`)) ranked WHERE ordinal <= 8 ORDER BY project_id, ordinal`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var task sql.NullString
		if err := rows.Scan(&id, &task); err != nil {
			return nil, err
		}
		if out[id] == "" && task.String != "" {
			out[id] = task.String
		}
	}
	return out, rows.Err()
}
