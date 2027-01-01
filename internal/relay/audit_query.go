package relay

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"
)

func auditMatchesScope(e AuditEntry, q AuditQuery) bool {
	if q.CallsByActor && (e.Kind == AuditHeadlessCall || e.Kind == AuditDelegateContract || e.Kind == AuditAppContract) && q.Actor != "" && e.Actor != q.Actor {
		return false
	}
	own := slices.Contains(q.OwnKinds, e.Kind)
	if own && e.Actor != q.OwnActor {
		return false
	}
	// 共享电脑的对话限制不拦本人做过的事。
	if !own && e.SessionID != "" && slices.Contains(q.RestrictedMachines, e.MachineID) && !slices.Contains(q.AllowedSessions, e.SessionID) {
		return false
	}
	if q.Scoped && !own && (q.Actor == "" || e.Actor != q.Actor) && !slices.Contains(q.MachineIDs, e.MachineID) &&
		!slices.Contains(q.AllowedActors, e.Actor) && !slices.Contains(q.AllowedTargets, e.Target) {
		return false
	}
	if q.Actor != "" && !q.Scoped && e.Actor != q.Actor {
		return false
	}
	if q.ExactActor != "" && e.Actor != q.ExactActor {
		return false
	}
	if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, e.Kind) {
		return false
	}
	if q.TargetNotEmpty && e.Target == "" {
		return false
	}
	if len(q.Results) > 0 && !slices.Contains(q.Results, defaultAuditResult(e.Result)) {
		return false
	}
	if q.Result != "" && defaultAuditResult(e.Result) != q.Result {
		return false
	}
	return matchQ(q.Search, string(e.Kind), e.MachineID, e.SessionID, e.Detail, e.Actor)
}

func auditSQLWhere(q AuditQuery) ([]string, []any) {
	where := []string{}
	args := []any{}
	add := func(clause string, value any) { where = append(where, clause+" ?"); args = append(args, value) }
	ownIn := "kind IN (" + strings.TrimSuffix(strings.Repeat("?,", len(q.OwnKinds)), ",") + ")"
	ownArgs := make([]any, 0, len(q.OwnKinds))
	for _, kind := range q.OwnKinds {
		ownArgs = append(ownArgs, string(kind))
	}
	if len(q.RestrictedMachines) > 0 {
		clause := "(machine_id NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(q.RestrictedMachines)), ",") + ") OR session_id=''"
		for _, id := range q.RestrictedMachines {
			args = append(args, id)
		}
		if len(q.AllowedSessions) > 0 {
			clause += " OR session_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(q.AllowedSessions)), ",") + ")"
			for _, id := range q.AllowedSessions {
				args = append(args, id)
			}
		}
		if len(q.OwnKinds) > 0 {
			clause += " OR " + ownIn // 下一条限定是本人做的
			args = append(args, ownArgs...)
		}
		where = append(where, clause+")")
	}
	if len(q.OwnKinds) > 0 {
		where = append(where, "(NOT "+ownIn+" OR actor = ?)")
		args = append(append(args, ownArgs...), q.OwnActor)
	}
	if q.Scoped {
		scope := []string{}
		if len(q.OwnKinds) > 0 {
			scope = append(scope, ownIn) // 上一条已限定是本人做的
			args = append(args, ownArgs...)
		}
		if q.Actor != "" {
			scope = append(scope, "actor = ?")
			args = append(args, q.Actor)
		}
		if len(q.MachineIDs) > 0 {
			scope = append(scope, "machine_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(q.MachineIDs)), ",")+")")
			for _, id := range q.MachineIDs {
				args = append(args, id)
			}
		}
		for _, list := range []struct {
			column string
			values []string
		}{{"actor", q.AllowedActors}, {"target", q.AllowedTargets}} {
			if len(list.values) == 0 {
				continue
			}
			scope = append(scope, list.column+" IN ("+strings.TrimSuffix(strings.Repeat("?,", len(list.values)), ",")+")")
			for _, value := range list.values {
				args = append(args, value)
			}
		}
		if len(scope) == 0 {
			where = append(where, "1=0")
		} else {
			where = append(where, "("+strings.Join(scope, " OR ")+")")
		}
	} else if q.Actor != "" {
		add("actor =", q.Actor)
	}
	if q.ExactActor != "" {
		add("actor =", q.ExactActor)
	}
	if q.MachineID != "" {
		add("machine_id =", q.MachineID)
	}
	if q.SessionID != "" {
		add("session_id =", q.SessionID)
	}
	if q.Kind != "" {
		add("kind =", string(q.Kind))
	}
	if q.Target != "" {
		add("target =", q.Target)
	}
	if q.TargetNotEmpty {
		where = append(where, "target <> ''")
	}
	if len(q.Results) > 0 {
		where = append(where, "result IN ("+strings.TrimSuffix(strings.Repeat("?,", len(q.Results)), ",")+")")
		for _, result := range q.Results {
			args = append(args, result)
		}
	}
	if q.Result != "" {
		add("result =", q.Result)
	}
	if !q.Since.IsZero() {
		add("at >=", q.Since)
	}
	if !q.Until.IsZero() {
		add("at <=", q.Until)
	}
	if len(q.Kinds) > 0 {
		where = append(where, "kind IN ("+strings.TrimSuffix(strings.Repeat("?,", len(q.Kinds)), ",")+")")
		for _, kind := range q.Kinds {
			args = append(args, string(kind))
		}
	}
	if q.Search != "" {
		clauses := []string{}
		for _, col := range []string{"kind", "machine_id", "session_id", "detail", "actor"} {
			clauses = append(clauses, "LOCATE(?,LOWER("+col+")) > 0")
			args = append(args, strings.ToLower(strings.TrimSpace(q.Search)))
		}
		where = append(where, "("+strings.Join(clauses, " OR ")+")")
	}
	return where, args
}

// ownConfirmsOnly：手机上的确认有的不落在任何电脑上，本人按「是我做的」查，别人一律看不到。
func ownConfirmsOnly(q *AuditQuery, owner string) {
	q.OwnKinds, q.OwnActor = []AuditKind{AuditDecisionConfirm}, owner
}

func (a *App) auditOwnerQuery(owner string, includeActor bool) (AuditQuery, error) {
	if a.hasTeamPolicy() {
		q, err := a.teamPolicy().TeamAuditOwnerQuery(owner)
		if err == nil && !isDevEscapeActor(owner) {
			ownConfirmsOnly(&q, owner)
		}
		return q, err
	}
	owned, filter, err := a.machineIDsOwnedByChecked(owner)
	if err != nil {
		return AuditQuery{}, err
	}
	q := AuditQuery{Scoped: filter}
	if filter {
		if includeActor {
			q.Actor = owner
		}
		ownConfirmsOnly(&q, owner)
		for id := range owned {
			q.MachineIDs = append(q.MachineIDs, id)
		}
		sort.Strings(q.MachineIDs)
	}
	if filter {
		for _, id := range q.MachineIDs {
			if !a.machineOwnerExempt(owner, id) {
				q.RestrictedMachines = append(q.RestrictedMachines, id)
			}
		}
		if len(q.RestrictedMachines) > 0 {
			for _, session := range a.sessions.List() {
				if slices.Contains(q.RestrictedMachines, session.MachineID) && a.sessionAccessibleTo(owner, session.ID) {
					q.AllowedSessions = append(q.AllowedSessions, session.ID)
				}
			}
		}
	}

	return q, nil
}

type auditPageReader interface {
	QueryPage(AuditQuery) ([]AuditEntry, int, error)
}

func queryAuditPage(sink AuditSink, q AuditQuery) ([]AuditEntry, int, error) {
	if reader, ok := sink.(auditPageReader); ok {
		return reader.QueryPage(q)
	}
	all := q
	all.Limit = 0
	all.Offset = 0
	rows, err := queryAuditChecked(sink, all)
	if err != nil {
		return nil, 0, err
	}
	total := len(rows)
	rows = rows[min(max(0, q.Offset), total):]
	if q.Limit > 0 && len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	return rows, total, nil
}
func (a *mysqlAudit) QueryPage(q AuditQuery) ([]AuditEntry, int, error) {
	ctx, cancel := context.WithTimeout(a.pg.ctx, 10*time.Second)
	defer cancel()
	where, args := auditSQLWhere(q)
	sqlText := "SELECT COUNT(*) FROM audit_log"
	if len(where) > 0 {
		sqlText += " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := a.pg.db.QueryRowContext(ctx, sqlText, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := a.QueryChecked(q)
	return rows, total, err
}
