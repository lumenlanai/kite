package relay

import (
	"context"
	"slices"
	"sort"
)

func (s *memDelegatedTaskStore) ListAuditTasks(ctx context.Context, owner string, w auditReadWindow) ([]DelegatedTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []DelegatedTask{}
	for _, v := range s.rows {
		if v.Owner == owner && (w.Since.IsZero() || !v.UpdatedAt.Before(w.Since) || slices.Contains(w.IDs, v.ID)) && (w.Until.IsZero() || !v.CreatedAt.After(w.Until)) {
			v.Result = ""
			v.Error = ""
			out = append(out, v)
			if len(out) > w.rowLimit() {
				return nil, errAuditReadLimit
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}
func (r *memActionRuntimeRepo) ListAuditProjects(ctx context.Context, owner string, w auditReadWindow) ([]ActionProject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []ActionProject{}
	for _, v := range r.projects {
		if v.Owner == owner && (w.Since.IsZero() || !v.UpdatedAt.Before(w.Since) || slices.Contains(w.IDs, v.ID)) && (w.Until.IsZero() || !v.CreatedAt.After(w.Until)) {
			v = cloneActionProject(v)
			v.Objective = ""
			v.FinalAnswer = ""
			v.FieldNotes = ""
			out = append(out, v)
			if len(out) > w.rowLimit() {
				return nil, errAuditReadLimit
			}
		}
	}
	return out, nil
}

func readAuditEntries(sink AuditSink, q AuditQuery) ([]AuditEntry, error) {
	q.CallsByActor = true
	if len(q.Kinds) == 0 {
		q.Kinds = []AuditKind{AuditHeadlessCall, AuditDelegateContract, AuditAppContract}
		for kind := range auditStandaloneKinds {
			q.Kinds = append(q.Kinds, kind)
		}
	}
	if reader, ok := sink.(auditEntryReader); ok {
		return reader.ListAuditEntries(q)
	}
	q.Limit = auditReadWindow{MaxRows: q.MaxRows}.rowLimit() + 1
	rows, err := queryAuditChecked(sink, q)
	if err != nil {
		return nil, err
	}
	if len(rows) >= q.Limit {
		return nil, errAuditReadLimit
	}
	return rows, nil
}

func (r *memActionRuntimeRepo) AuditSessionProjects(ctx context.Context, owner string, ids []string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := map[string]string{}
	count := map[string]int{}
	for _, id := range ids {
		out[id] = ""
	}
	for _, o := range r.workOrders {
		if _, wanted := out[o.SessionID]; wanted && o.Owner == owner {
			out[o.SessionID] = o.ProjectID
			count[o.SessionID]++
		}
	}
	for id, n := range count {
		if n != 1 {
			out[id] = ""
		}
	}
	return out, nil
}
func (r *memActionRuntimeRepo) AuditProjectTasks(ctx context.Context, owner string, ids []string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	orders := map[string][]WorkOrder{}
	out := map[string]string{}
	for _, id := range ids {
		out[id] = ""
	}
	for _, o := range r.workOrders {
		if _, wanted := out[o.ProjectID]; wanted && o.Owner == owner {
			orders[o.ProjectID] = append(orders[o.ProjectID], o)
		}
	}
	for id, list := range orders {
		sort.Slice(list, func(i, j int) bool {
			if list[i].CreatedAt.Equal(list[j].CreatedAt) {
				return list[i].ID < list[j].ID
			}
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		})
		for _, o := range list[:min(8, len(list))] {
			if o.DelegatedTaskID != "" {
				out[id] = o.DelegatedTaskID
				break
			}
		}
	}
	return out, nil
}
