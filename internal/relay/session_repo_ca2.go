package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lumenlanai/kite/relay/cache"
)

// Give this session repository its own immutable context view. The underlying
// database remains shared; MySQLStore.ctx used by other repositories is untouched.
func (a *App) bindSessionTaskEntityCA2() {
	if a.sessions == nil {
		return
	}
	if repo, ok := a.sessions.repo.(*mysqlSessionRepo); ok {
		pg := repo.pg
		binding := &ca2TaskBinding{entity: a.taskEntity}
		if tasks, ok := a.tasks.(*mysqlAgentTaskStore); ok {
			binding = &tasks.ca2TaskBinding
		} else {
			binding.bindTaskQueriesCA2(cache.NewRegistry(nil, nil), pg.db)
		}
		repo.pg = &MySQLStore{db: pg.db, ctx: context.WithValue(pg.ctx, ca2TaskBindingKey{}, binding), log: pg.log}
	}
}

// SaveSession retains its original single transaction. The binding comes from
// the task store on this MySQLStore, so the read and write use the same Registry.
func (r *mysqlSessionRepo) saveEndedSessionCA2(ctx context.Context, s Session) error {
	binding, _ := r.pg.ctx.Value(ca2TaskBindingKey{}).(*ca2TaskBinding)
	if binding == nil || binding.entity == nil {
		// Standalone repository users have no App cache; use a local write boundary.
		source := &mysqlAgentTaskStore{pg: r.pg}
		binding = &ca2TaskBinding{entity: cache.NewEntity(cache.NewRegistry(cache.NoopBus(), nil), cache.EntitySpec[string, agentTaskView]{Name: "agent.tasks", Table: "agent_tasks", MaxEntries: 1, Owner: func(string) string { return "" }, Load: source.loadTaskCA2})}
	}
	id := s.TaskID
	var storedID string
	// saveSessionUsing preserves an existing task_id even for a stale snapshot.
	if err := r.pg.db.QueryRowContext(ctx, "SELECT COALESCE(task_id,'') FROM sessions WHERE id=?", s.ID).Scan(&storedID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if storedID != "" {
		id = storedID
	}
	return binding.entity.Write(ctx, id, func(ctx context.Context) error {
		tx, err := r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := saveSessionUsing(ctx, tx, s); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_tasks t SET ended_at=?,end_reason='sessions_ended',ended_by='system' WHERE t.id=(SELECT task_id FROM sessions WHERE id=?) AND t.main_session_id=? AND t.codename='' AND t.ended_at IS NULL AND NOT EXISTS(SELECT 1 FROM action_member_reservations ar WHERE ar.task_id=t.id AND ar.state='starting') AND (SELECT COUNT(*) FROM sessions ss WHERE ss.task_id=t.id AND ss.archived_at IS NULL)=1`, s.EndedAt, s.ID, s.ID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (a *App) sessionRowStateCA2(ctx context.Context, sid string) (exists, running bool) {
	if a.actionGrants != nil && a.actionGrants.db != nil {
		var r int
		err := a.actionGrants.db.QueryRowContext(ctx, `SELECT running FROM sessions WHERE id=?`, sid).Scan(&r)
		if err != nil {
			return false, false
		}
		return true, r == 1
	}
	s, ok := a.sessions.Get(sid)
	return ok, ok && s.Running
}

func (r *mysqlSessionRepo) taskBindingCA2() *ca2TaskBinding {
	if b, ok := r.pg.ctx.Value(ca2TaskBindingKey{}).(*ca2TaskBinding); ok && b.entity != nil {
		return b
	}
	return &newMysqlAgentTaskStoreCA2(r.pg).ca2TaskBinding
}

func (r *mysqlSessionRepo) saveSessionStartCA2(snap *Session, t *AgentTask) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	boundID := snap.TaskID
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		return r.taskBindingCA2().writeCA2(ctx, boundID, func(ctx context.Context) error {
			tx, err := r.pg.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			var task, role, lane, machine string
			err = tx.QueryRowContext(ctx, `SELECT task_id,task_role,task_lane,machine_id FROM sessions WHERE id=? FOR UPDATE`, snap.ID).Scan(&task, &role, &lane, &machine)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if machine != snap.MachineID {
					return errors.New("session_machine_mismatch")
				}
				if task != "" {
					snap.TaskID, snap.TaskRole, snap.TaskLane = task, role, lane
					t = nil
				}
			}
			finish := func(ctx context.Context) error {
				var complete bool
				if err := tx.QueryRowContext(ctx, `SELECT completed FROM light_action_migration WHERE id=1`).Scan(&complete); err != nil {
					return err
				}
				if complete && snap.TaskID == "" {
					return errSessionActionRequired
				}
				if t != nil {
					if err := insertLightAction(ctx, tx, *t); err != nil {
						return err
					}
					if err := insertLightActionDispatcher(ctx, tx, *t, *snap); err != nil {
						return err
					}
				}
				if snap.TaskID != "" {
					if _, err := readTaskAnyFreshCA2(ctx, tx, snap.TaskID, " FOR UPDATE"); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE agent_tasks SET ended_at=NULL,end_reason='',end_note='',ended_by='' WHERE id=? AND main_session_id=? AND codename='' AND end_reason='sessions_ended' AND (SELECT COUNT(*) FROM sessions ss WHERE ss.task_id=agent_tasks.id AND ss.archived_at IS NULL)=1`, snap.TaskID, snap.ID); err != nil {
						return err
					}
				}
				if err := saveSessionUsing(ctx, tx, *snap); err != nil {
					return err
				}
				return tx.Commit()
			}
			if snap.TaskID != boundID {
				return r.taskBindingCA2().writeCA2(ctx, snap.TaskID, finish)
			}
			return finish(ctx)
		})
	})
}

func (r *mysqlSessionRepo) updateLightSessionTitleCA2(snap Session) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	boundID := snap.TaskID
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		return r.taskBindingCA2().writeCA2(ctx, boundID, func(ctx context.Context) error {
			tx, err := r.pg.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			var previous, task string
			if err := tx.QueryRowContext(ctx, `SELECT title,task_id FROM sessions WHERE id=? FOR UPDATE`, snap.ID).Scan(&previous, &task); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return errSessionNotFound
				}
				return err
			}
			finish := func(ctx context.Context) error {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title=?,title_source=?,updated_at=? WHERE id=?`, snap.Title, snap.TitleSource, snap.UpdatedAt, snap.ID); err != nil {
					return err
				}
				if task != "" {
					if _, err := tx.ExecContext(ctx, `UPDATE agent_tasks SET title=? WHERE id=? AND main_session_id=? AND codename='' AND title_custom=0 AND (title='' OR title=?)`, taskTitleFrom(snap.Title), task, snap.ID, taskTitleFrom(previous)); err != nil {
						return err
					}
				}
				return tx.Commit()
			}
			if task != boundID {
				return r.taskBindingCA2().writeCA2(ctx, task, finish)
			}
			return finish(ctx)
		})
	})
}

func (r *mysqlSessionRepo) releaseTaskSessionCA2(id, from string, t AgentTask) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		return r.taskBindingCA2().writeCA2(ctx, t.ID, func(ctx context.Context) error {
			tx, err := r.pg.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			var actual string
			if err := tx.QueryRowContext(ctx, `SELECT task_id FROM sessions WHERE id=? FOR UPDATE`, id).Scan(&actual); err != nil {
				return err
			}
			if actual != from {
				return errSessionTaskConflict
			}
			if err := insertLightAction(ctx, tx, t); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET task_id=?,task_role='main',task_lane='' WHERE id=? AND task_id=?`, t.ID, id, from); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			return nil
		})
	})
}
