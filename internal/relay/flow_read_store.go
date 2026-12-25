package relay

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/lumenlanai/kite/wire"
)

// The reads behind lists and logs. A list walks the (owner, created_at_ms)
// index; a log walks its primary key (run_id, seq), so picking one step's lines
// reads at most one run's log.

func (s mysqlFlowStore) list(ctx context.Context, owner string, q flowRunQuery) ([]flowRun, error) {
	query, args := "SELECT "+flowRunColumns+" FROM app_flow_runs WHERE owner=?", []any{owner}
	add := func(condition string, values ...any) {
		query, args = query+" AND "+condition, append(args, values...)
	}
	if q.productID != "" {
		add("product_id=?", q.productID)
	}
	if q.kind != "" {
		add("kind=?", q.kind)
	}
	if q.app != "" {
		add("JSON_UNQUOTE(JSON_EXTRACT(plan,'$.app'))=?", q.app)
	}
	if q.active != nil {
		ended := "state IN ('succeeded','failed','undone','stopped','rejected','expired','stale')"
		if *q.active {
			ended = "NOT " + ended
		}
		add(ended)
	}
	if q.beforeID != "" {
		add("(created_at_ms<? OR created_at_ms=? AND id<?)", q.beforeAt, q.beforeAt, q.beforeID)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY created_at_ms DESC,id DESC LIMIT ?", append(args, q.limit)...)
	return mcpRows(rows, err, scanFlowRun)
}

func (s mysqlFlowStore) events(ctx context.Context, runID string, q flowEventQuery) ([]wire.FlowEvent, bool, error) {
	query, args := "SELECT seq,at_ms,step_id,level,text FROM app_flow_run_events WHERE run_id=?", []any{runID}
	if q.stepID != "" {
		query, args = query+" AND step_id=?", append(args, q.stepID)
	}
	order := " ORDER BY seq DESC"
	switch {
	case q.after != nil:
		query, args, order = query+" AND seq>?", append(args, *q.after), " ORDER BY seq"
	case q.before != nil:
		query, args = query+" AND seq<?", append(args, *q.before)
	}
	rows, err := s.db.QueryContext(ctx, query+order+" LIMIT ?", append(args, q.limit+1)...)
	events, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (wire.FlowEvent, error) {
		var event wire.FlowEvent
		var at int64
		err := row.Scan(&event.Seq, &at, &event.StepID, &event.Level, &event.Text)
		event.At = flowTime(at)
		return event, err
	})
	if err != nil {
		return nil, false, err
	}
	more := len(events) > q.limit
	events = events[:min(len(events), q.limit)]
	if q.after == nil {
		slices.Reverse(events)
	}
	return events, more, nil
}

func (s *memFlowStore) list(_ context.Context, owner string, q flowRunQuery) ([]flowRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var runs []flowRun
	for _, entry := range s.runs {
		run := entry.run
		var frozen flowFrozen
		if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
			return nil, err
		}
		older := q.beforeID == "" || run.CreatedAt < q.beforeAt || run.CreatedAt == q.beforeAt && run.ID < q.beforeID
		if run.Owner == owner && older && (q.productID == "" || run.ProductID == q.productID) &&
			(q.kind == "" || run.Kind == q.kind) && (q.app == "" || frozen.App == q.app) &&
			(q.active == nil || *q.active != flowRunEnded(run.State)) {
			runs = append(runs, run)
		}
	}
	slices.SortFunc(runs, func(a, b flowRun) int {
		return cmp.Or(cmp.Compare(b.CreatedAt, a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	return runs[:min(len(runs), q.limit)], nil
}

func (s *memFlowStore) events(_ context.Context, runID string, q flowEventQuery) ([]wire.FlowEvent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var events []wire.FlowEvent
	if entry, ok := s.runs[runID]; ok {
		for _, event := range entry.events {
			if (q.stepID == "" || event.StepID == q.stepID) && (q.after == nil || event.Seq > *q.after) &&
				(q.after != nil || q.before == nil || event.Seq < *q.before) {
				events = append(events, event)
			}
		}
	}
	more := len(events) > q.limit
	switch {
	case !more:
	case q.after != nil:
		events = events[:q.limit]
	default:
		events = events[len(events)-q.limit:]
	}
	return events, more, nil
}
