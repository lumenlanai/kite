package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

// R-G1: data repair belongs to the shared scheduler, not a schema migration.
// Both discovery and the write recheck the same predicate: opening, continuing,
// or ending a task between the two must never have its history position changed.
const historyAtBackfillBatch = 500
const historyAtBackfillWhere = "history_at IS NULL AND ended_at IS NOT NULL"

func init() {
	registerSchedule("hb", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{
				Name: "history.at.backfill", Every: 10 * time.Second, IdleMax: 2 * time.Minute,
				Timeout: 30 * time.Second, Scope: schedule.Local,
				Budget: schedule.Budget{Reads: 6000, Writes: 3000, RowsWritten: 3000},
				Probe: func(ctx context.Context) (bool, error) {
					rows, err := a.historyAtCandidates(ctx, 1)
					return len(rows) != 0, err
				},
			}, func(ctx context.Context) (schedule.Outcome, error) {
				n, err := a.runHistoryAtBackfill(ctx)
				if err != nil {
					return schedule.Failed, err
				}
				if n == 0 {
					return schedule.Idle, nil
				}
				return schedule.Worked, nil
			}
	})
}

func (a *App) historyAtCandidates(ctx context.Context, limit int) ([]AgentTask, error) {
	if a.cfg == nil || !a.cfg.HistoryBackfillEnable {
		return nil, nil
	}
	s, ok := a.tasks.(*mysqlAgentTaskStore)
	if !ok {
		return nil, nil
	}
	return s.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE `+historyAtBackfillWhere+` ORDER BY id LIMIT ?`, "", false, limit)
}

func (s *mysqlAgentTaskStore) backfillTaskHistoryAt(ctx context.Context, id string) (int64, error) {
	var changed int64
	err := s.writeCA2(ctx, id, func(ctx context.Context) error {
		res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET history_at=ended_at WHERE id=? AND `+historyAtBackfillWhere, id)
		if err != nil {
			return err
		}
		changed, err = res.RowsAffected()
		return err
	})
	return changed, err
}

func (a *App) runHistoryAtBackfill(ctx context.Context) (int, error) {
	rows, err := a.historyAtCandidates(ctx, historyAtBackfillBatch)
	if err != nil {
		return 0, err
	}
	Metrics().historyAtBackfillLastBatch.Set(float64(len(rows)))
	if len(rows) == 0 {
		return 0, nil
	}
	s := a.tasks.(*mysqlAgentTaskStore)
	updated := 0
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return updated, err
		}
		n, err := s.backfillTaskHistoryAt(ctx, row.ID)
		if err != nil {
			return updated, err
		}
		updated += int(n)
		Metrics().historyAtBackfilled.Add(float64(n))
	}
	return updated, nil
}
