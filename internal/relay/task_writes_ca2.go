package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/textx"
)

func (s *memAgentTaskStore) endTaskCA2(ctx context.Context, owner, id string, end AgentTaskEnd) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawEndTaskCA2(ctx, owner, id, end)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawEndTaskCA2(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error) {
	if !validStoredTaskEnd(end) || len(end.Record) > taskRecordMaxBytes {
		return AgentTask{}, false, errAgentTaskInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner {
		return AgentTask{}, false, sql.ErrNoRows
	}
	if t.EndedAt != nil {
		return t, false, nil
	}
	if end.CriteriaSnapshot != nil {
		if end.MemoryCriteria == nil || t.GovernanceJSON != end.CriteriaSnapshot.GovernanceJSON {
			return t, false, errDossierConflict
		}
		cs, _, err := end.MemoryCriteria(ctx, owner, id)
		if err != nil {
			return t, false, err
		}
		if digest.JSON(cs) != end.CriteriaSnapshot.CriteriaHash {
			return t, false, errDossierConflict
		}
	}

	at := end.At.UTC()
	t.EndedAt, t.HistoryAt, t.EndReason, t.EndNote, t.EndedBy, t.Record = &at, &at, end.Reason, textx.TruncRunes(end.Note, taskEndNoteMaxRunes), end.By, end.Record
	t.UpdatedAt = at
	if t.hasCodename() {
		t.State, t.UnhostedAt, t.UnhostedRemindedAt = actionStateEnded, nil, nil
	}
	s.tasks[id] = t
	return t, true, nil
}

func (s *memAgentTaskStore) updateEndedTaskRecordCA2(ctx context.Context, owner, id, record string) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawUpdateEndedTaskRecordCA2(ctx, owner, id, record)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawUpdateEndedTaskRecordCA2(ctx context.Context, owner, id, record string) (AgentTask, error) {
	if len(record) > taskRecordMaxBytes {
		return AgentTask{}, errAgentTaskInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner {
		return AgentTask{}, sql.ErrNoRows
	}
	if t.EndedAt != nil {
		t.Record = record
		t.UpdatedAt = time.Now().UTC()
		s.tasks[id] = t
	}
	return t, nil
}

func (s *memAgentTaskStore) deleteAccountCA2(ctx context.Context, owner string) error {
	return s.writeTaskOwnerCA2(ctx, owner, func(ctx context.Context) error { return s.rawDeleteAccountCA2(ctx, owner) })
}

func (s *memAgentTaskStore) rawDeleteAccountCA2(ctx context.Context, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.tasks {
		if t.Owner == owner {
			delete(s.tasks, id)
			delete(s.handoffs, id)
			delete(s.members, id)
		}
	}
	for k := range s.codenames {
		if strings.HasPrefix(k, owner+"\x00") {
			delete(s.codenames, k)
		}
	}
	return nil
}

func (s *memAgentTaskStore) createTaskCA2(ctx context.Context, t AgentTask) (err error) {
	err = s.writeCA2(ctx, t.ID, func(ctx context.Context) error {
		err = s.rawCreateTaskCA2(ctx, t)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawCreateTaskCA2(ctx context.Context, t AgentTask) error {
	if !validAgentTask(t) {
		return errAgentTaskInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tasks[t.ID]; exists {
		return nil
	}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	s.tasks[t.ID] = t
	return nil
}

func (s *memAgentTaskStore) setTaskMainCA2(ctx context.Context, owner, id, expected, next string, at time.Time) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawSetTaskMainCA2(ctx, owner, id, expected, next, at)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawSetTaskMainCA2(ctx context.Context, owner, id, expected, next string, at time.Time) (AgentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner {
		return AgentTask{}, false, sql.ErrNoRows
	}
	if t.MainSessionID != expected {
		return t, false, nil
	}
	t.MainSessionID, t.UpdatedAt = next, at.UTC()
	s.tasks[id] = t
	return t, true, nil
}

func (s *mysqlAgentTaskStore) createTaskCA2(ctx context.Context, t AgentTask) (err error) {
	err = s.writeCA2(ctx, t.ID, func(ctx context.Context) error {
		err = s.rawCreateTaskCA2(ctx, t)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawCreateTaskCA2(ctx context.Context, t AgentTask) error {
	if !validAgentTask(t) {
		return errAgentTaskInvalid
	}
	_, err := s.pg.db.ExecContext(ctx, `INSERT IGNORE INTO agent_tasks (id, owner, title, main_session_id, agent, effort, model, created_at, updated_at, origin, launch_client)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, t.ID, t.Owner, t.Title, t.MainSessionID, t.Agent, t.Effort, t.Model, t.CreatedAt.UTC(), t.UpdatedAt.UTC(), t.Origin, t.LaunchClient)
	return err
}

func (s *mysqlAgentTaskStore) endTaskCA2(ctx context.Context, owner, id string, end AgentTaskEnd) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawEndTaskCA2(ctx, owner, id, end)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawEndTaskCA2(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error) {
	if !validStoredTaskEnd(end) || len(end.Record) > taskRecordMaxBytes {
		return AgentTask{}, false, errAgentTaskInvalid
	}
	if end.CriteriaSnapshot != nil {
		return s.endTaskWithCriteriaSnapshot(ctx, owner, id, end)
	}

	res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET ended_at=?, history_at=?, end_reason=?, end_note=?, ended_by=?, record_json=?, updated_at=?,
		state=IF(codename<>'', 'ended', state), unhosted_at=NULL, unhosted_reminded_at=NULL
		WHERE id=? AND owner=? AND ended_at IS NULL`,
		end.At.UTC(), end.At.UTC(), end.Reason, textx.TruncRunes(end.Note, taskEndNoteMaxRunes), end.By, nullableString(end.Record), end.At.UTC(), id, owner)
	if err != nil {
		return AgentTask{}, false, err
	}
	n, _ := res.RowsAffected()
	t, found, err := s.GetTask(ctx, id)
	if err != nil {
		return AgentTask{}, false, err
	}
	if !found || t.Owner != owner {
		return AgentTask{}, false, sql.ErrNoRows
	}
	return t, n == 1, nil
}

func (s *mysqlAgentTaskStore) updateEndedTaskRecordCA2(ctx context.Context, owner, id, record string) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawUpdateEndedTaskRecordCA2(ctx, owner, id, record)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawUpdateEndedTaskRecordCA2(ctx context.Context, owner, id, record string) (AgentTask, error) {
	if len(record) > taskRecordMaxBytes {
		return AgentTask{}, errAgentTaskInvalid
	}
	if _, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET record_json=?, updated_at=? WHERE id=? AND owner=? AND ended_at IS NOT NULL`,
		nullableString(record), time.Now().UTC(), id, owner); err != nil {
		return AgentTask{}, err
	}
	t, found, err := s.GetTask(ctx, id)
	if err != nil {
		return AgentTask{}, err
	}
	if !found || t.Owner != owner {
		return AgentTask{}, sql.ErrNoRows
	}
	return t, nil
}

func (s *mysqlAgentTaskStore) deleteAccountCA2(ctx context.Context, owner string) error {
	return s.writeTaskOwnerCA2(ctx, owner, func(ctx context.Context) error { return s.rawDeleteAccountCA2(ctx, owner) })
}

func (s *mysqlAgentTaskStore) setTaskMainCA2(ctx context.Context, owner, id, expected, next string, at time.Time) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawSetTaskMainCA2(ctx, owner, id, expected, next, at)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawSetTaskMainCA2(ctx context.Context, owner, id, expected, next string, at time.Time) (AgentTask, bool, error) {
	res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET main_session_id=?, updated_at=? WHERE id=? AND owner=? AND main_session_id=?`,
		next, at.UTC(), id, owner, expected)
	if err != nil {
		return AgentTask{}, false, err
	}
	n, _ := res.RowsAffected()
	t, found, getErr := s.GetTask(ctx, id)
	if getErr != nil {
		return AgentTask{}, false, getErr
	}
	if !found || t.Owner != owner {
		return AgentTask{}, false, sql.ErrNoRows
	}
	return t, n == 1, nil
}

func (s *memAgentTaskStore) deleteTaskCA2(ctx context.Context, owner, id string) (err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		err = s.rawDeleteTaskCA2(ctx, owner, id)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawDeleteTaskCA2(ctx context.Context, owner, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task, ok := s.tasks[id]; ok && task.Owner == owner {
		delete(s.tasks, id)
		delete(s.handoffs, id)
		delete(s.members, id)
		for k, row := range s.codenames {
			if row.taskID == id {
				delete(s.codenames, k)
			}
		}
	}
	return nil
}

func (s *mysqlAgentTaskStore) deleteTaskCA2(ctx context.Context, owner, id string) (err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		err = s.rawDeleteTaskCA2(ctx, owner, id)
		return err
	})
	return
}

func (s *memAgentTaskStore) createCodenameTaskCA2(ctx context.Context, t AgentTask) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, t.ID, func(ctx context.Context) error {
		out0, err = s.rawCreateCodenameTaskCA2(ctx, t)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawCreateCodenameTaskCA2(ctx context.Context, t AgentTask) (AgentTask, error) {
	if !validAgentTask(t) || !t.hasCodename() || t.CodenameKey == "" {
		return AgentTask{}, errAgentTaskInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tasks[t.ID]; exists {
		return s.tasks[t.ID], nil
	}
	if t.State == actionStateDraft {
		drafts := 0
		for _, o := range s.tasks {
			if o.Owner == t.Owner && o.State == actionStateDraft && o.DeletedAt == nil && o.EndedAt == nil && !o.LaunchPending {
				drafts++
			}
		}
		if drafts >= actionDraftLimit {
			return AgentTask{}, errDraftLimit
		}
	}
	now := t.CreatedAt.UTC()
	if err := s.reserveLocked(t.Owner, t.CodenameKey, t.Codename, t.ID, now); err != nil {
		return AgentTask{}, err
	}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	s.tasks[t.ID] = t
	return t, nil
}

func (s *memAgentTaskStore) transitionTaskCA2(ctx context.Context, owner, id string, tr TaskTransition) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawTransitionTaskCA2(ctx, owner, id, tr)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawTransitionTaskCA2(ctx context.Context, owner, id string, tr TaskTransition) (AgentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner || !t.hasCodename() {
		return AgentTask{}, false, sql.ErrNoRows
	}
	if !stateIn(t.codenameState(), tr.From) || (tr.ExpectedMain != nil && t.MainSessionID != *tr.ExpectedMain) {
		return t, false, nil
	}
	at := tr.At.UTC()
	if tr.To == actionStateUnhosted && t.State != actionStateUnhosted {
		t.UnhostedAt, t.UnhostedRemindedAt = &at, nil
	}
	if tr.To != actionStateUnhosted {
		t.UnhostedAt, t.UnhostedRemindedAt = nil, nil
	}
	if tr.Reopen {
		t.EndedAt, t.EndReason, t.EndNote, t.EndedBy = nil, "", "", ""
	}
	if tr.NextMain != nil {
		t.MainSessionID = *tr.NextMain
	}
	t.State, t.UpdatedAt = tr.To, at
	s.tasks[id] = t
	return t, true, nil
}

func (s *memAgentTaskStore) markUnhostedRemindedCA2(ctx context.Context, owner, id string, at time.Time) (out0 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawMarkUnhostedRemindedCA2(ctx, owner, id, at)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawMarkUnhostedRemindedCA2(ctx context.Context, owner, id string, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner || t.State != actionStateUnhosted || t.UnhostedRemindedAt != nil {
		return false, nil
	}
	at = at.UTC()
	t.UnhostedRemindedAt = &at
	s.tasks[id] = t
	return true, nil
}

func (s *memAgentTaskStore) advanceNoticeCursorCA2(ctx context.Context, owner, id string, cursor uint64) (err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		err = s.rawAdvanceNoticeCursorCA2(ctx, owner, id, cursor)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawAdvanceNoticeCursorCA2(ctx context.Context, owner, id string, cursor uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner {
		return sql.ErrNoRows
	}
	if cursor > t.NoticeCursor {
		t.NoticeCursor = cursor
		s.tasks[id] = t
	}
	return nil
}

func (s *memAgentTaskStore) deleteDraftCA2(ctx context.Context, owner, id string, now time.Time) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawDeleteDraftCA2(ctx, owner, id, now)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawDeleteDraftCA2(ctx context.Context, owner, id string, now time.Time) (AgentTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner || !t.hasCodename() {
		return AgentTask{}, false, sql.ErrNoRows
	}
	if t.State != actionStateDraft || t.DeletedAt != nil {
		return t, false, nil
	}
	at := now.UTC()
	t.DeletedAt, t.EndedAt, t.EndReason, t.EndedBy, t.State, t.UpdatedAt = &at, &at, taskEndAbandoned, "user", actionStateEnded, at
	s.tasks[id] = t
	row := s.codenames[codenameMapKey(owner, t.CodenameKey)]
	row.alias, row.expiresAt = true, at.Add(codenameAliasTTL)
	s.codenames[codenameMapKey(owner, t.CodenameKey)] = row
	return t, true, nil
}

func (s *memAgentTaskStore) renamePlainTaskCA2(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawRenamePlainTaskCA2(ctx, owner, id, expectedTitle, title, now)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawRenamePlainTaskCA2(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (AgentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner || t.DeletedAt != nil {
		return AgentTask{}, sql.ErrNoRows
	}
	if t.hasCodename() || t.Title != expectedTitle {
		return t, errDossierConflict
	}
	t.Title, t.UpdatedAt, t.TitleCustom = title, now.UTC(), true
	s.tasks[id] = t
	return t, nil
}

func (s *memAgentTaskStore) promoteToCodenameCA2(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawPromoteToCodenameCA2(ctx, owner, id, expectedTitle, p)
		return err
	})
	return
}

func (s *memAgentTaskStore) rawPromoteToCodenameCA2(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (AgentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner || t.DeletedAt != nil {
		return AgentTask{}, sql.ErrNoRows
	}
	if t.hasCodename() || t.Title != expectedTitle {
		return t, errDossierConflict
	}
	if err := s.reserveLocked(owner, p.Key, p.Display, id, p.At); err != nil {
		return t, err
	}
	at := p.At.UTC()
	t.Codename, t.CodenameKey, t.Title, t.Brief = p.Display, p.Key, p.Display, p.Brief
	t.State = promotedState(t.EndedAt != nil, t.MainSessionID)
	if t.State == actionStateUnhosted {
		t.UnhostedAt = &at
	}
	t.DossierRev, t.UpdatedAt = t.DossierRev+1, at
	s.tasks[id] = t
	return t, nil
}

func (s *mysqlAgentTaskStore) createCodenameTaskCA2(ctx context.Context, t AgentTask) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, t.ID, func(ctx context.Context) error {
		out0, err = s.rawCreateCodenameTaskCA2(ctx, t)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawCreateCodenameTaskCA2(ctx context.Context, t AgentTask) (AgentTask, error) {
	if !validAgentTask(t) || !t.hasCodename() || t.CodenameKey == "" {
		return AgentTask{}, errAgentTaskInvalid
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if t.State == actionStateDraft {
			var drafts int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_tasks WHERE owner=? AND state='draft' AND deleted_at IS NULL AND ended_at IS NULL AND launch_pending=FALSE FOR UPDATE`, t.Owner).Scan(&drafts); err != nil {
				return err
			}
			if drafts >= actionDraftLimit {
				return errDraftLimit
			}
		}
		if err := reserveCodenameTx(ctx, tx, t.Owner, t.CodenameKey, t.Codename, t.ID, t.CreatedAt); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO agent_tasks (id, owner, title, main_session_id, agent, effort, model, created_at, updated_at,
			codename, codename_key, state, brief, goal_doc_path, launch_json, dossier_rev, notice_cursor, governance_json,origin,launch_client,launch_request_hash,launch_pending)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			t.ID, t.Owner, t.Title, t.MainSessionID, t.Agent, t.Effort, t.Model, t.CreatedAt.UTC(), t.UpdatedAt.UTC(),
			t.Codename, t.CodenameKey, t.State, t.Brief, t.GoalDocPath, nullableString(t.LaunchJSON), t.DossierRev, t.NoticeCursor, nullableString(t.GovernanceJSON), t.Origin, t.LaunchClient, t.LaunchRequestHash, t.LaunchPending)
		return err
	})
	if err != nil {
		return AgentTask{}, err
	}
	got, _, err := s.GetTask(ctx, t.ID)
	return got, err
}

func (s *mysqlAgentTaskStore) transitionTaskCA2(ctx context.Context, owner, id string, tr TaskTransition) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawTransitionTaskCA2(ctx, owner, id, tr)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawTransitionTaskCA2(ctx context.Context, owner, id string, tr TaskTransition) (AgentTask, bool, error) {
	if len(tr.From) == 0 {
		return AgentTask{}, false, errAgentTaskInvalid
	}
	// MySQL 的 UPDATE 按书写顺序赋值，后面的表达式看到的是前面刚改完的列：凡是要读旧 state 的，必须写在 state=? 之前。
	at := tr.At.UTC()
	q := `UPDATE agent_tasks SET
			unhosted_at = IF(?='unhosted', IF(state='unhosted', unhosted_at, ?), NULL),
			unhosted_reminded_at = IF(?='unhosted', IF(state='unhosted', unhosted_reminded_at, NULL), NULL),
			updated_at=?`
	args := []any{tr.To, at, tr.To, at}
	if tr.Reopen {
		q += `, ended_at=NULL, end_reason='', end_note='', ended_by=''`
	}
	if tr.NextMain != nil {
		q += `, main_session_id=?`
		args = append(args, *tr.NextMain)
	}
	q += `, state=? WHERE id=? AND owner=? AND codename<>'' AND `
	args = append(args, tr.To, id, owner)
	// 老数据 state 为空：带代号的行动按 active 看待，与 codenameState 一致；已结束的以 ended_at 为准。
	q += `(CASE WHEN ended_at IS NOT NULL OR deleted_at IS NOT NULL THEN 'ended' WHEN state='' THEN 'active' ELSE state END) IN (`
	for i, f := range tr.From {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, f)
	}
	q += ")"
	if tr.ExpectedMain != nil {
		q += ` AND main_session_id=?`
		args = append(args, *tr.ExpectedMain)
	}
	res, err := s.pg.db.ExecContext(ctx, q, args...)
	if err != nil {
		return AgentTask{}, false, err
	}
	n, _ := res.RowsAffected()
	cur, found, getErr := s.GetTask(ctx, id)
	if getErr != nil {
		return AgentTask{}, false, getErr
	}
	if !found || cur.Owner != owner || !cur.hasCodename() {
		return AgentTask{}, false, sql.ErrNoRows
	}
	return cur, n == 1, nil
}

func (s *mysqlAgentTaskStore) markUnhostedRemindedCA2(ctx context.Context, owner, id string, at time.Time) (out0 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawMarkUnhostedRemindedCA2(ctx, owner, id, at)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawMarkUnhostedRemindedCA2(ctx context.Context, owner, id string, at time.Time) (bool, error) {
	res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET unhosted_reminded_at=? WHERE id=? AND owner=? AND state='unhosted' AND unhosted_reminded_at IS NULL`, at.UTC(), id, owner)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *mysqlAgentTaskStore) advanceNoticeCursorCA2(ctx context.Context, owner, id string, cursor uint64) (err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		err = s.rawAdvanceNoticeCursorCA2(ctx, owner, id, cursor)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawAdvanceNoticeCursorCA2(ctx context.Context, owner, id string, cursor uint64) error {
	_, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET notice_cursor=GREATEST(notice_cursor, ?) WHERE id=? AND owner=?`, cursor, id, owner)
	return err
}

func (s *mysqlAgentTaskStore) deleteDraftCA2(ctx context.Context, owner, id string, now time.Time) (out0 AgentTask, out1 bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, out1, err = s.rawDeleteDraftCA2(ctx, owner, id, now)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) renamePlainTaskCA2(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawRenamePlainTaskCA2(ctx, owner, id, expectedTitle, title, now)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawRenamePlainTaskCA2(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (AgentTask, error) {
	res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET title=?, title_custom=1, updated_at=? WHERE id=? AND owner=? AND codename='' AND deleted_at IS NULL AND title=?`,
		title, now.UTC(), id, owner, expectedTitle)
	if err != nil {
		return AgentTask{}, err
	}
	n, _ := res.RowsAffected()
	cur, found, getErr := s.GetTask(ctx, id)
	if getErr != nil {
		return AgentTask{}, getErr
	}
	if !found || cur.Owner != owner || cur.DeletedAt != nil {
		return AgentTask{}, sql.ErrNoRows
	}
	if n == 0 {
		return cur, errDossierConflict
	}
	return cur, nil
}

func (s *mysqlAgentTaskStore) promoteToCodenameCA2(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (out0 AgentTask, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		out0, err = s.rawPromoteToCodenameCA2(ctx, owner, id, expectedTitle, p)
		return err
	})
	return
}

func (s *mysqlAgentTaskStore) rawPromoteToCodenameCA2(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (AgentTask, error) {
	var conflict bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var title, codename, main string
		var endedAt, deletedAt sql.NullTime
		if err := tx.QueryRowContext(ctx, `SELECT title, codename, main_session_id, ended_at, deleted_at FROM agent_tasks WHERE id=? AND owner=? FOR UPDATE`, id, owner).
			Scan(&title, &codename, &main, &endedAt, &deletedAt); err != nil {
			return err
		}
		if deletedAt.Valid {
			return sql.ErrNoRows
		}
		if codename != "" || title != expectedTitle {
			conflict = true
			return nil
		}
		if err := reserveCodenameTx(ctx, tx, owner, p.Key, p.Display, id, p.At); err != nil {
			return err
		}
		at := p.At.UTC()
		state := promotedState(endedAt.Valid, main)
		var unhosted any
		if state == actionStateUnhosted {
			unhosted = at
		}
		_, err := tx.ExecContext(ctx, `UPDATE agent_tasks SET codename=?, codename_key=?, title=?, state=?, brief=?, unhosted_at=?, unhosted_reminded_at=NULL,
			dossier_rev=dossier_rev+1, updated_at=? WHERE id=? AND owner=? AND codename=''`,
			p.Display, p.Key, p.Display, state, p.Brief, unhosted, at, id, owner)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return AgentTask{}, sql.ErrNoRows
	}
	cur, _, getErr := s.GetTask(ctx, id)
	if err != nil {
		return cur, err
	}
	if getErr != nil {
		return AgentTask{}, getErr
	}
	if conflict {
		return cur, errDossierConflict
	}
	return cur, nil
}

func (s *memAgentTaskStore) loadTaskCA2(ctx context.Context, id string) (AgentTask, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[id]
	return t, ok, nil
}

func (s *mysqlAgentTaskStore) loadTaskCA2(ctx context.Context, id string) (AgentTask, bool, error) {
	t, err := scanAgentTask(s.pg.db.QueryRowContext(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return AgentTask{}, false, nil
	}
	if err != nil {
		return AgentTask{}, false, err
	}
	return t, true, nil
}

func (s *mysqlAgentTaskStore) deleteTaskOwnerRowsCA2(ctx context.Context, owner string) error {
	_, err := s.pg.db.ExecContext(ctx, "DELETE FROM agent_tasks WHERE owner=?", owner)
	return err
}
func (s *mysqlAgentTaskStore) deleteTaskRowCA2(ctx context.Context, tx *sql.Tx, owner, id string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM agent_tasks WHERE owner=? AND id=?", owner, id)
	return err
}
func (s *mysqlAgentTaskStore) markDraftDeletedCA2(ctx context.Context, tx *sql.Tx, owner, id string, now time.Time) (sql.Result, error) {
	return tx.ExecContext(ctx, `UPDATE agent_tasks SET deleted_at=?, ended_at=?, end_reason=?, ended_by='user', state='ended', updated_at=?
			WHERE id=? AND owner=? AND codename<>'' AND state='draft' AND deleted_at IS NULL`, now.UTC(), now.UTC(), taskEndAbandoned, now.UTC(), id, owner)
}

func (s *memAgentTaskStore) rawMarkTaskDispatchedCA2(_ context.Context, owner, id string) (AgentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, found := s.tasks[id]
	if !found || t.Owner != owner || t.DeletedAt != nil || t.EndedAt != nil {
		return AgentTask{}, errAgentTaskInvalid
	}
	if !t.hasCodename() && (t.Origin == "session" || t.Origin == "migrated") {
		t.Origin = "dispatch"
		s.tasks[id] = t
	}
	return t, nil
}
func (s *memAgentTaskStore) markTaskDispatchedCA2(ctx context.Context, owner, id string) (AgentTask, error) {
	var out AgentTask
	err := s.writeCA2(ctx, id, func(ctx context.Context) error {
		var err error
		out, err = s.rawMarkTaskDispatchedCA2(ctx, owner, id)
		return err
	})
	return out, err
}

func (s *mysqlAgentTaskStore) rawMarkTaskDispatchedCA2(ctx context.Context, owner, id string) (AgentTask, error) {
	_, err := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET origin='dispatch' WHERE owner=? AND id=? AND deleted_at IS NULL AND ended_at IS NULL AND codename='' AND origin IN ('session','migrated')`, owner, id)
	if err != nil {
		return AgentTask{}, err
	}
	t, found, err := s.GetTask(ctx, id)
	if err != nil {
		return AgentTask{}, err
	}
	if !found || t.Owner != owner || t.DeletedAt != nil || t.EndedAt != nil {
		return AgentTask{}, errAgentTaskInvalid
	}
	return t, nil
}

func (s *mysqlAgentTaskStore) markTaskDispatchedCA2(ctx context.Context, owner, id string) (AgentTask, error) {
	var out AgentTask
	err := s.writeCA2(ctx, id, func(ctx context.Context) error {
		var err error
		out, err = s.rawMarkTaskDispatchedCA2(ctx, owner, id)
		return err
	})
	return out, err
}

func (s *mysqlAgentTaskStore) updateCriteriaEndedTaskCA2(ctx context.Context, tx *sql.Tx, owner, id string, end AgentTaskEnd) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_tasks SET ended_at=?,history_at=?,end_reason=?,end_note=?,ended_by=?,record_json=?,updated_at=?,state=IF(codename<>'','ended',state),unhosted_at=NULL,unhosted_reminded_at=NULL WHERE id=? AND owner=? AND ended_at IS NULL`, end.At.UTC(), end.At.UTC(), end.Reason, textx.TruncRunes(end.Note, taskEndNoteMaxRunes), end.By, nullableString(end.Record), end.At.UTC(), id, owner)
	return err
}
func updateDossierTaskRowCA2(ctx context.Context, tx *sql.Tx, owner, id string, n AgentTask) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_tasks SET brief=?,goal_doc_path=?,launch_json=?,governance_json=?,codename=?,codename_key=?,title=?,dossier_rev=?,brief_rev=?,launch_rev=?,codename_rev=?,governance_rev=?,refs_pruned_rev=?,updated_at=? WHERE id=? AND owner=?`, n.Brief, n.GoalDocPath, nullableString(n.LaunchJSON), nullableString(n.GovernanceJSON), n.Codename, n.CodenameKey, n.Title, n.DossierRev, n.BriefRev, n.LaunchRev, n.CodenameRev, n.GovernanceRev, n.RefsPrunedRev, n.UpdatedAt.UTC(), id, owner)
	return err
}

func advanceTaskCursorCA2(ctx context.Context, tx *sql.Tx, owner, id string, now time.Time) (uint64, error) {
	t, err := readTaskFreshCA2(ctx, tx, owner, id, true, false)
	if err != nil {
		return 0, err
	}
	next := t.DossierRev + 1
	_, err = tx.ExecContext(ctx, `UPDATE agent_tasks SET dossier_rev=?,updated_at=? WHERE id=? AND owner=?`, next, now.UTC(), id, owner)
	return next, err
}

func insertLightActionCA2(ctx context.Context, tx *sql.Tx, t AgentTask) error {
	if !validAgentTask(t) {
		return errAgentTaskInvalid
	}
	_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO agent_tasks (id,owner,title,main_session_id,created_at,updated_at,ended_at,end_reason,origin) VALUES (?,?,?,?,?,?,?,?,?)`, t.ID, t.Owner, t.Title, t.MainSessionID, t.CreatedAt.UTC(), t.UpdatedAt.UTC(), t.EndedAt, t.EndReason, t.Origin)
	if err != nil {
		return err
	}
	row, err := readTaskAnyFreshCA2(ctx, tx, t.ID, " FOR UPDATE")
	if err != nil {
		return err
	}
	if row.Owner != t.Owner || row.MainSessionID != t.MainSessionID || row.Origin != t.Origin {
		return errAgentTaskInvalid
	}
	return nil
}

// TouchTaskHistory 打开一条已结束的行动：只写 history_at，起止时间一个字不动（R5）。
// 进行中的行动没有历史位置，直接拒绝；history_at 已在 5 秒内则不写（防抖）。
func (s *memAgentTaskStore) TouchTaskHistory(ctx context.Context, owner, id string, at time.Time) (out time.Time, changed bool, err error) {
	err = s.writeCA2(ctx, id, func(ctx context.Context) error {
		var e error
		out, changed, e = s.rawTouchTaskHistoryCA2(ctx, owner, id, at)
		return e
	})
	return
}
func (s *memAgentTaskStore) rawTouchTaskHistoryCA2(_ context.Context, owner, id string, at time.Time) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok || t.Owner != owner {
		return time.Time{}, false, sql.ErrNoRows
	}
	if t.EndedAt == nil {
		return time.Time{}, false, errAgentTaskInvalid
	}
	if t.HistoryAt != nil && at.Sub(*t.HistoryAt) < 5*time.Second && !at.Before(*t.HistoryAt) {
		return *t.HistoryAt, false, nil
	}
	v := at.UTC()
	t.HistoryAt = &v
	s.tasks[id] = t
	return v, true, nil
}

func (s *mysqlAgentTaskStore) TouchTaskHistory(ctx context.Context, owner, id string, at time.Time) (time.Time, bool, error) {
	at = at.UTC()
	var n int64
	err := s.writeCA2(ctx, id, func(ctx context.Context) error {
		res, e := s.pg.db.ExecContext(ctx, `UPDATE agent_tasks SET history_at=? WHERE id=? AND owner=? AND ended_at IS NOT NULL AND deleted_at IS NULL AND (history_at IS NULL OR history_at < ?)`, at, id, owner, at.Add(-5*time.Second))
		if e != nil {
			return e
		}
		n, e = res.RowsAffected()
		return e
	})
	if err != nil {
		return time.Time{}, false, err
	}
	t, found, err := s.GetTask(ctx, id)
	if err != nil {
		return at, false, err
	}
	if !found || t.Owner != owner {
		err = sql.ErrNoRows
		return at, false, err
	}
	if t.HistoryAt != nil {
		return *t.HistoryAt, n == 1, nil
	}
	return at, n == 1, nil
}
