package relay

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const archivedSessionBackfillBatch = 50

func init() {
	registerScheduleBound("cl", func(a *App) (schedule.Spec, schedule.RunFunc) {
		job := archivedSessionBackfill{app: a}
		return schedule.Spec{
			Name:    "session.archived.backfill",
			Every:   time.Second,
			Timeout: 30 * time.Second,
			IdleMax: 2 * time.Minute,
			Scope:   schedule.Local,
			Budget:  schedule.Budget{Reads: 1, Writes: archivedSessionBackfillBatch, RowsWritten: archivedSessionBackfillBatch},
			Probe:   job.due,
		}, job.run
	}, nil)
}

type archivedSessionBackfill struct {
	app               *App
	next              int
	after             string
	inserted, skipped int
}

func (j *archivedSessionBackfill) due(context.Context) (bool, error) {
	return j.app.cfg != nil && j.next < len(j.app.cfg.ArchivedSessionBackfillTasks) && j.app.sqlDB() != nil, nil
}

func (j *archivedSessionBackfill) run(ctx context.Context) (schedule.Outcome, error) {
	if due, _ := j.due(ctx); !due {
		return schedule.Idle, nil
	}
	taskID := j.app.cfg.ArchivedSessionBackfillTasks[j.next]
	rows, err := j.loadPage(ctx, taskID)
	if err != nil {
		return schedule.Failed, fmt.Errorf("read archived session backfill page for %s: %w", taskID, err)
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return schedule.Failed, err
		}
		inserted := false
		if !row.exists {
			inserted, err = j.app.sessions.repo.InsertArchivedSessionIfAbsent(row.session)
			if err != nil {
				return schedule.Failed, fmt.Errorf("backfill archived session %s of %s: %w", row.session.ID, taskID, err)
			}
		}
		if inserted {
			j.inserted++
		} else {
			j.skipped++
		}
		j.after = row.session.ID
	}
	if len(rows) < archivedSessionBackfillBatch {
		j.app.log.Info("relay: 已归档对话回填完成", zap.String("task", taskID), zap.Int("inserted", j.inserted), zap.Int("skipped", j.skipped))
		j.next++
		j.after, j.inserted, j.skipped = "", 0, 0
	}
	return schedule.Worked, nil
}

type archivedSessionBackfillRow struct {
	session Session
	exists  bool
}

func (j *archivedSessionBackfill) loadPage(ctx context.Context, taskID string) ([]archivedSessionBackfillRow, error) {
	rows, err := j.app.sqlDB().QueryContext(ctx, `
		SELECT m.session_id, m.machine_id, m.agent,
		       COALESCE((SELECT a.vendor FROM session_archives a WHERE a.session_id=m.session_id
		                 ORDER BY a.archived_at DESC, a.id DESC LIMIT 1), m.agent),
		       m.workspace, m.title, m.owner, m.goal, m.role, m.last_notice_json,
		       m.started_at, COALESCE(m.ended_at,m.removed_at), m.end_code, m.removed_at, s.id IS NOT NULL
		FROM agent_task_members m LEFT JOIN sessions s ON s.id=m.session_id
		WHERE m.task_id=? AND m.removed_at IS NOT NULL AND m.session_id>?
		ORDER BY m.session_id LIMIT ?`, taskID, j.after, archivedSessionBackfillBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []archivedSessionBackfillRow
	for rows.Next() {
		row := archivedSessionBackfillRow{session: Session{TaskID: taskID, Phase: wire.PhaseEnded}}
		s := &row.session
		var notice sql.NullString
		if err := rows.Scan(&s.ID, &s.MachineID, &s.Agent, &s.Vendor, &s.Workspace, &s.Title, &s.StartedBy, &s.Goal,
			&s.TaskRole, &notice, &s.StartedAt, &s.EndedAt, &s.Code, &s.ArchivedAt, &row.exists); err != nil {
			return nil, err
		}
		s.ArchiveMachineID = s.MachineID
		s.UpdatedAt = *s.ArchivedAt
		if notice.Valid {
			s.archivedBackfillNotice = &notice.String
		}
		page = append(page, row)
	}
	return page, rows.Err()
}
