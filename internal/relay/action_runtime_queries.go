package relay

import (
	"context"
	"sort"
)

func (r *memActionRuntimeRepo) ListLiveProjects(ctx context.Context, owner string) ([]ActionProject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []ActionProject{}
	for _, p := range r.projects {
		if p.Owner == owner && !actionProjectTerminal(p.State) {
			out = append(out, cloneActionProject(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *mysqlActionRuntimeRepo) ListLiveProjects(ctx context.Context, owner string) ([]ActionProject, error) {
	out := []ActionProject{}
	after := ""
	const pageSize = 256
	for {
		rows, err := r.pg.db.QueryContext(ctx, `SELECT `+actionProjectCols+` FROM action_projects WHERE owner=? AND id>? AND state NOT IN (?,?,?) ORDER BY id LIMIT ?`, owner, after, ActionProjectCompleted, ActionProjectFailed, ActionProjectCancelled, pageSize)
		if err != nil {
			return nil, err
		}
		count := 0
		for rows.Next() {
			p, err := scanActionProject(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, p)
			after = p.ID
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if count < pageSize {
			return out, nil
		}
	}
}

func (r *memActionRuntimeRepo) LatestWorkReports(ctx context.Context, owner string, orders []WorkOrder) (map[string]WorkReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := map[string]WorkReport{}
	for _, o := range orders {
		if o.Attempt == 0 {
			continue
		}
		reports := r.workReports[actionReportIndex(o.ID, o.Attempt)]
		if len(reports) > 0 && reports[len(reports)-1].Owner == owner {
			out[o.ID] = cloneJSON(reports[len(reports)-1])
		}
	}
	return out, nil
}
