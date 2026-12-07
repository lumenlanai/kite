package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sort"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

// Project pages are ordered by the indexed (updated_at, id) pair, descending.
// Each page observes current committed state; this is not a historical snapshot.
// Newer inserts do not shift the cursor or repeat previously returned projects.
type ActionProjectPageQuery struct {
	Kind   string `json:"kind,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}
type actionProjectCursor struct {
	At time.Time `json:"at"`
	ID string    `json:"id"`
}
type ActionProjectPage struct {
	Projects   []ActionProject
	Total      int
	NextCursor string
}

// An omitted kind yields omitted (each tool's own default); an explicitly
// empty/null value is outside the frozen enum, just like an unknown value or a
// wrong JSON type. list_actions omits to "" (the web projection: codename
// actions plus companion/dispatch ones), find_action omits to "codename".
func actionKindArgument(raw json.RawMessage, kind, omitted string) (string, error) {
	if kind != "" {
		if !validActionKind(kind) {
			return "", errInvalidArguments
		}
		return kind, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", errInvalidArguments
	}
	if _, present := fields["kind"]; present {
		return "", errInvalidArguments
	}
	return omitted, nil
}

func (q ActionProjectPageQuery) decode() (actionProjectCursor, int, error) {
	limit := q.Limit
	if limit == 0 {
		limit = 200
	}
	if !validActionKind(q.Kind) || limit < 1 || limit > 1000 || len(q.Cursor) > 512 {
		return actionProjectCursor{}, 0, errActionRuntimeInvalid
	}
	var cursor actionProjectCursor
	if q.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.At.IsZero() || !ids.ValidOpaqueID(cursor.ID, 64) {
			return cursor, 0, errActionRuntimeInvalid
		}
	}
	return cursor, limit, nil
}
func projectPageResult(projects []ActionProject, total, limit int) ActionProjectPage {
	page := ActionProjectPage{Projects: projects, Total: total}
	if len(projects) > limit {
		page.Projects = projects[:limit]
		last := page.Projects[limit-1]
		raw, _ := json.Marshal(actionProjectCursor{At: last.UpdatedAt, ID: last.ID})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page
}
func (r *memActionRuntimeRepo) ListProjectPage(_ context.Context, owner string, q ActionProjectPageQuery) (ActionProjectPage, error) {
	cursor, limit, err := q.decode()
	if err != nil {
		return ActionProjectPage{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	projects := make([]ActionProject, 0)
	total := 0
	for _, project := range r.projects {
		if project.Owner != owner {
			continue
		}
		total++
		if cursor.ID != "" && (project.UpdatedAt.After(cursor.At) || project.UpdatedAt.Equal(cursor.At) && project.ID >= cursor.ID) {
			continue
		}
		projects = append(projects, cloneActionProject(project))
	}
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].UpdatedAt.Equal(projects[j].UpdatedAt) {
			return projects[i].ID > projects[j].ID
		}
		return projects[i].UpdatedAt.After(projects[j].UpdatedAt)
	})
	return projectPageResult(projects, total, limit), nil
}

// Detail hides attempts cancelled before dispatch. Orphan cleanup reads only
// nonterminal orders of terminal projects; it must walk every page, even while
// cancellation removes earlier rows from the candidate set.
type ActionWorkOrderPageQuery struct {
	ProjectID           string
	AfterID             string
	Limit               int
	HideNeverDispatched bool
	Orphaned            bool
}
type ActionWorkOrderPage = ext.ActionWorkOrderPage

func workOrderPageResult(orders []WorkOrder, total, limit int) ActionWorkOrderPage {
	page := ActionWorkOrderPage{Orders: orders, Total: total}
	if len(orders) > limit {
		page.Orders = orders[:limit]
		page.NextID = page.Orders[limit-1].ID
	}
	return page
}
func (q ActionWorkOrderPageQuery) pageLimit() int {
	if q.Limit <= 0 || q.Limit > 5000 {
		return 500
	}
	return q.Limit
}
func (r *memActionRuntimeRepo) ListWorkOrderPage(_ context.Context, owner string, q ActionWorkOrderPageQuery) (ActionWorkOrderPage, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	orders := make([]WorkOrder, 0)
	total := 0
	for _, order := range r.workOrders {
		if order.Owner != owner || q.ProjectID != "" && order.ProjectID != q.ProjectID {
			continue
		}
		if q.HideNeverDispatched && order.State == WorkOrderCancelled && order.Attempt == 0 {
			continue
		}
		if q.Orphaned {
			project, found := r.projects[order.ProjectID]
			if !found || project.Owner != owner || !actionProjectTerminal(project.State) || actionWorkOrderTerminal(order.State) {
				continue
			}
		}
		total++
		if order.ID <= q.AfterID {
			continue
		}
		orders = append(orders, cloneWorkOrder(order))
	}
	sort.Slice(orders, func(i, j int) bool {
		if !q.Orphaned && !orders[i].CreatedAt.Equal(orders[j].CreatedAt) {
			return orders[i].CreatedAt.Before(orders[j].CreatedAt)
		}
		return orders[i].ID < orders[j].ID
	})
	return workOrderPageResult(orders, total, q.pageLimit()), nil
}
