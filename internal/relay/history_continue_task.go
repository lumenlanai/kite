package relay

import (
	"context"
	"database/sql"
	"time"

	"go.uber.org/zap"
)

// ReopenTaskForContinue keeps the original host and dates. The main-session CAS
// prevents an old host's resume from reopening a task that has changed hosts.
func (s *memAgentTaskStore) ReopenTaskForContinue(ctx context.Context, owner, id, sid string, at time.Time) (out AgentTask, changed bool, err error) {
	err = s.writeCA2(ctx, id, func(context.Context) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		t, ok := s.tasks[id]
		if !ok || t.Owner != owner {
			return sql.ErrNoRows
		}
		out = t
		if t.MainSessionID != sid || t.EndedAt == nil || t.DeletedAt != nil {
			return nil
		}
		t.EndedAt, t.EndReason, t.EndNote, t.EndedBy = nil, "", "", ""
		t.State, t.UpdatedAt = actionStateActive, at.UTC()
		t.UnhostedAt, t.UnhostedRemindedAt = nil, nil
		s.tasks[id], out, changed = t, t, true
		return nil
	})
	return
}

func (s *mysqlAgentTaskStore) ReopenTaskForContinue(ctx context.Context, owner, id, sid string, at time.Time) (out AgentTask, changed bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		r, e := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET ended_at=NULL,end_reason='',end_note='',ended_by='',state='active',unhosted_at=NULL,unhosted_reminded_at=NULL,updated_at=? WHERE id=? AND owner=? AND main_session_id=? AND ended_at IS NOT NULL AND deleted_at IS NULL`, at.UTC(), id, owner, sid)
		if e != nil {
			return e
		}
		n, e := r.RowsAffected()
		changed = n > 0
		return e
	})
	if err == nil {
		out, _, err = s.GetTask(ctx, id)
	}
	return
}

func (a *App) reopenTaskForContinue(ctx context.Context, sess Session) error {
	if sess.TaskID == "" || a.tasks == nil {
		return nil
	}
	t, found, err := a.tasks.GetTask(ctx, sess.TaskID)
	if err != nil || !found {
		return err
	}
	t, changed, err := a.tasks.ReopenTaskForContinue(ctx, t.Owner, t.ID, sess.ID, time.Now().UTC())
	if err != nil {
		return err
	}
	if changed {
		a.cacheTask(t)
	}
	return nil
}

// Retried on session.started as well: a transient store failure after dispatch
// must not leave an actually resumed conversation permanently labelled ended.
func (a *App) reconcileContinuedTask(ctx context.Context, sess Session) {
	if err := a.reopenTaskForContinue(ctx, sess); err != nil {
		a.log.Warn("续接对话的会话状态更新失败", zap.String("session", sess.ID), zap.Error(err))
	}
}
