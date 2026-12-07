package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// action_overview_store_mysql.go —— 行动概览改版的 MySQL 实现（迁移 0154）。
//
// 并发：每个写入先 `SELECT … FROM agent_tasks WHERE id=? FOR UPDATE` 锁住这条行动的任务行（与 PutDoc 同一把锁），
// 同一条行动上的条件改动、待办勾选、回复、幂等键占用因此全部串行；不同行动互不影响。

type queryer = ext.Queryer

// lockTaskTx 开事务并锁住任务行；owner 不符一律当作行动不存在。带前置条件（TaskGuard）时，在持锁的同一个事务里读任务行现状再核对一次——
// 交接（main_session_id 变了）和结束（ended_at / deleted_at / state）都改这一行，所以与它们互斥，检查通过之后不会再被它们改掉（复审 R1）。
func (s *mysqlActionDossierStore) lockTaskTx(ctx context.Context, owner, taskID string, guard ...TaskGuard) (*sql.Tx, error) {
	tx, _, err := s.lockTaskView(ctx, owner, taskID, guard...)
	return tx, err
}

// lockTaskView 同 lockTaskTx，并把锁内读到的任务行现状一并交回（申请同意时用它判断行动是否已结束）。
func (s *mysqlActionDossierStore) lockTaskView(ctx context.Context, owner, taskID string, guard ...TaskGuard) (*sql.Tx, taskGateView, error) {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, taskGateView{}, err
	}
	task, readErr := readTaskFreshCA2(ctx, tx, owner, taskID, true, false)
	if readErr != nil || task.Owner != owner {
		_ = tx.Rollback()
		return nil, taskGateView{}, errActionNotFound
	}
	v := gateViewOfTask(task, true)
	for _, g := range guard {
		if err := g.check(owner, v); err != nil {
			_ = tx.Rollback()
			return nil, taskGateView{}, err
		}
	}
	return tx, v, nil
}

// claimKeyTx 在已锁任务行的事务里占用幂等键：命中同参的旧键回上次结果（found=true）；同键异参回 idempotency_conflict；过期的旧键当作不存在并删掉。
func claimKeyTx(ctx context.Context, tx *sql.Tx, owner, taskID string, c *WriteKeyClaim, now time.Time) (prev []byte, found bool, err error) {
	if c == nil {
		return nil, false, nil
	}
	if !c.valid() {
		return nil, false, errInvalidArguments
	}
	var op, sha string
	var created time.Time
	var raw sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT op, args_sha256, result_json, created_at FROM agent_task_write_keys WHERE owner=? AND task_id=? AND idem_key=?`, owner, taskID, c.Key).Scan(&op, &sha, &raw, &created)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if now.Sub(created.UTC()) > writeKeyTTL {
		_, err := tx.ExecContext(ctx, `DELETE FROM agent_task_write_keys WHERE owner=? AND task_id=? AND idem_key=?`, owner, taskID, c.Key)
		return nil, false, err
	}
	if op != c.Op || sha != c.ArgsSHA {
		return nil, false, errIdempotencyClash
	}
	return []byte(raw.String), true, nil
}

func rememberKeyTx(ctx context.Context, tx *sql.Tx, owner, taskID string, c *WriteKeyClaim, result any, now time.Time) error {
	if c == nil {
		return nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	// 顺手清掉这条行动上已过期的键（键只保留 24 小时），不另起清扫任务。
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_task_write_keys WHERE owner=? AND task_id=? AND created_at<?`, owner, taskID, now.Add(-writeKeyTTL).UTC()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_task_write_keys (owner, task_id, idem_key, op, args_sha256, result_json, created_at) VALUES (?,?,?,?,?,?,?)`,
		owner, taskID, c.Key, c.Op, c.ArgsSHA, string(raw), now.UTC())
	return err
}

const criterionColumns = `id, task_id, owner, title, detail, sort_order, state, progress, note, evidence_json, handoff_json, closure_json, version, updated_by_kind, updated_by_id, created_at, updated_at`

func scanCriterion(row rowScanner) (ActionCriterion, error) {
	var c ActionCriterion
	var detail, note, evidence, handoff, closure sql.NullString
	var progress sql.NullInt64
	if err := row.Scan(&c.ID, &c.TaskID, &c.Owner, &c.Title, &detail, &c.SortOrder, &c.State, &progress, &note, &evidence, &handoff, &closure, &c.Version, &c.UpdatedByKind, &c.UpdatedByID, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return ActionCriterion{}, err
	}
	c.Detail, c.Note = detail.String, note.String
	if progress.Valid {
		v := int(progress.Int64)
		c.Progress = &v
	}
	if evidence.Valid && evidence.String != "" {
		_ = json.Unmarshal([]byte(evidence.String), &c.Evidence)
	}
	if handoff.Valid && handoff.String != "" && handoff.String != "null" {
		if err := json.Unmarshal([]byte(handoff.String), &c.Handoff); err != nil {
			return ActionCriterion{}, err
		}
	}
	if closure.Valid && closure.String != "" && closure.String != "null" {
		if err := json.Unmarshal([]byte(closure.String), &c.Closure); err != nil {
			return ActionCriterion{}, err
		}
	}
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	return c, nil
}

func listCriteriaQ(ctx context.Context, q queryer, owner, taskID, suffix string) ([]ActionCriterion, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+criterionColumns+` FROM agent_task_criteria WHERE owner=? AND task_id=? AND deleted_at IS NULL ORDER BY sort_order, created_at, id`+suffix, owner, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionCriterion{}
	for rows.Next() {
		c, err := scanCriterion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListCriteria(ctx context.Context, owner, taskID string) ([]ActionCriterion, int64, error) {
	list, err := listCriteriaQ(ctx, s.pg.db, owner, taskID, ``)
	if err != nil {
		return nil, 0, err
	}
	var rev int64
	if err := s.pg.db.QueryRowContext(ctx, `SELECT criteria_rev FROM agent_task_overview_meta WHERE task_id=? AND owner=?`, taskID, owner).Scan(&rev); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}
	return list, rev, nil
}

func (s *mysqlActionDossierStore) ApplyCriteria(ctx context.Context, in CriteriaApply) (CriteriaApplyResult, error) {
	return s.applyCriteriaWriteCA2(ctx, in)
}

func (s *mysqlActionDossierStore) rawApplyCriteriaCA2(ctx context.Context, in CriteriaApply) (CriteriaApplyResult, error) {
	tx, err := s.lockTaskTx(ctx, in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return CriteriaApplyResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if prev, found, err := claimKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, in.Now); err != nil {
		return CriteriaApplyResult{}, err
	} else if found {
		var res CriteriaApplyResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	res, err := applyCriteriaTx(ctx, tx, in)
	if err != nil {
		return CriteriaApplyResult{}, err
	}
	if err := rememberKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, res, in.Now); err != nil {
		return CriteriaApplyResult{}, err
	}
	return res, tx.Commit()
}

// applyCriteriaTx 在已锁任务行的事务里核对 criteria_rev（选填）并应用一批改动，推进 criteria_rev。不提交、不碰幂等键。
func applyCriteriaTx(ctx context.Context, tx *sql.Tx, in CriteriaApply) (CriteriaApplyResult, error) {
	if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO agent_task_overview_meta (task_id, owner, criteria_rev) VALUES (?,?,0)`, in.TaskID, in.Owner); err != nil {
		return CriteriaApplyResult{}, err
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, `SELECT criteria_rev FROM agent_task_overview_meta WHERE task_id=? FOR UPDATE`, in.TaskID).Scan(&rev); err != nil {
		return CriteriaApplyResult{}, err
	}
	if in.ExpectedCriteriaRev != nil && *in.ExpectedCriteriaRev != rev {
		return CriteriaApplyResult{}, errCriteriaStale
	}
	cur, err := listCriteriaQ(ctx, tx, in.Owner, in.TaskID, ` FOR UPDATE`)
	if err != nil {
		return CriteriaApplyResult{}, err
	}
	_, changes, defChanged, err := applyCriteriaOps(cur, in.Ops, in.Owner, in.TaskID, in.ByKind, in.ByID, in.Now)
	if err != nil {
		return CriteriaApplyResult{}, err
	}
	for _, ch := range changes {
		switch ch.Op {
		case criteriaOpRemove:
			if _, err := tx.ExecContext(ctx, `UPDATE agent_task_criteria SET deleted_at=?, updated_at=?, updated_by_kind=?, updated_by_id=?, version=version+1 WHERE owner=? AND task_id=? AND id=?`,
				in.Now.UTC(), in.Now.UTC(), in.ByKind, in.ByID, in.Owner, in.TaskID, ch.Before.ID); err != nil {
				return CriteriaApplyResult{}, err
			}
		case criteriaOpAdd:
			c := ch.After
			if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_criteria (`+criterionColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				c.ID, c.TaskID, c.Owner, c.Title, nullableText(c.Detail), c.SortOrder, c.State, nullableProgress(c.Progress), nullableText(c.Note), jsonOrNil(c.Evidence), jsonOrNil(c.Handoff), jsonOrNil(c.Closure), c.Version, c.UpdatedByKind, c.UpdatedByID, c.CreatedAt, c.UpdatedAt); err != nil {
				return CriteriaApplyResult{}, errInvalidArguments // 主键冲突（复用了已删除条件的编号）
			}
		default:
			c := ch.After
			if _, err := tx.ExecContext(ctx, `UPDATE agent_task_criteria SET title=?, detail=?, sort_order=?, state=?, progress=?, note=?, evidence_json=?, handoff_json=?, closure_json=?, version=?, updated_by_kind=?, updated_by_id=?, updated_at=? WHERE owner=? AND task_id=? AND id=?`,
				c.Title, nullableText(c.Detail), c.SortOrder, c.State, nullableProgress(c.Progress), nullableText(c.Note), jsonOrNil(c.Evidence), jsonOrNil(c.Handoff), jsonOrNil(c.Closure), c.Version, c.UpdatedByKind, c.UpdatedByID, c.UpdatedAt, c.Owner, c.TaskID, c.ID); err != nil {
				return CriteriaApplyResult{}, err
			}
		}
		sourceID, text := "", ""
		if ch.Op == criteriaOpRemove {
			sourceID = ch.Before.ID
		} else {
			sourceID = ch.After.ID
			text = storageRefText(ch.After.Evidence)
		}
		if err := storageSyncRefsTx(ctx, tx, in.Owner, in.TaskID, "criterion_evidence", sourceID, text); err != nil {
			return CriteriaApplyResult{}, err
		}
	}
	if defChanged {
		rev++
		if _, err := tx.ExecContext(ctx, `UPDATE agent_task_overview_meta SET criteria_rev=? WHERE task_id=?`, rev, in.TaskID); err != nil {
			return CriteriaApplyResult{}, err
		}
	}
	if len(changes) > 0 {
		if _, err := advanceDossierCursorTx(ctx, tx, in.Owner, in.TaskID, in.ByKind+":"+in.ByID, in.Now); err != nil {
			return CriteriaApplyResult{}, err
		}
	}
	return CriteriaApplyResult{Changes: changes, CriteriaRev: rev, DefChanged: defChanged}, nil
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableProgress(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *mysqlActionDossierStore) GetTodo(ctx context.Context, owner, taskID string, todoID int64) (ActionTodo, bool, error) {
	t, err := scanActionTodo(s.pg.db.QueryRowContext(ctx, `SELECT `+actionTodoColumns+` FROM agent_task_todos WHERE id=? AND task_id=? AND owner=?`, todoID, taskID, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return ActionTodo{}, false, nil
	}
	return t, err == nil, err
}

func (s *mysqlActionDossierStore) SetTodoState(ctx context.Context, in TodoStateChange) (TodoStateResult, error) {
	return s.setTodoStateWriteCA2(ctx, in)
}

func (s *mysqlActionDossierStore) rawSetTodoStateCA2(ctx context.Context, in TodoStateChange) (TodoStateResult, error) {
	if !validTodoStateTarget(in.State) {
		return TodoStateResult{}, errInvalidArguments
	}
	tx, err := s.lockTaskTx(ctx, in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return TodoStateResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if prev, found, err := claimKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, in.Now); err != nil {
		return TodoStateResult{}, err
	} else if found {
		var res TodoStateResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	t, err := scanActionTodo(tx.QueryRowContext(ctx, `SELECT `+actionTodoColumns+` FROM agent_task_todos WHERE id=? AND task_id=? AND owner=? FOR UPDATE`, in.TodoID, in.TaskID, in.Owner))
	if errors.Is(err, sql.ErrNoRows) {
		return TodoStateResult{}, errTodoNotFound
	}
	if err != nil {
		return TodoStateResult{}, err
	}
	res, err := changeTodoState(t, in)
	if err != nil {
		return TodoStateResult{}, err
	}
	if res.Changed {
		rev, err := advanceDossierCursorTx(ctx, tx, in.Owner, in.TaskID, in.By, in.Now)
		if err != nil {
			return TodoStateResult{}, err
		}
		res.Todo.Rev = rev
		var doneAt any
		if res.Todo.DoneAt != nil {
			doneAt = res.Todo.DoneAt.UTC()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_task_todos SET state=?, updated_at=?, version=?, done_at=?, done_by=?,rev=? WHERE id=?`,
			res.Todo.State, res.Todo.UpdatedAt.UTC(), res.Todo.Version, doneAt, res.Todo.DoneBy, res.Todo.Rev, in.TodoID); err != nil {
			return TodoStateResult{}, err
		}
	}
	if err := rememberKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, res, in.Now); err != nil {
		return TodoStateResult{}, err
	}
	return res, tx.Commit()
}

func (s *mysqlActionDossierStore) AddTodoReply(ctx context.Context, in TodoReplyAdd) (TodoReplyResult, error) {
	return s.addTodoReplyWriteCA2(ctx, in)
}

func (s *mysqlActionDossierStore) rawAddTodoReplyCA2(ctx context.Context, in TodoReplyAdd) (TodoReplyResult, error) {
	tx, err := s.lockTaskTx(ctx, in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return TodoReplyResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if prev, found, err := claimKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, in.Now); err != nil {
		return TodoReplyResult{}, err
	} else if found {
		var res TodoReplyResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	t, err := scanActionTodo(tx.QueryRowContext(ctx, `SELECT `+actionTodoColumns+` FROM agent_task_todos WHERE id=? AND task_id=? AND owner=?`, in.TodoID, in.TaskID, in.Owner))
	if errors.Is(err, sql.ErrNoRows) {
		return TodoReplyResult{}, errTodoNotFound
	}
	if err != nil {
		return TodoReplyResult{}, err
	}
	if in.RequireWho != "" && t.Who != in.RequireWho {
		return TodoReplyResult{}, errTodoStateInvalid
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_task_todo_replies WHERE owner=? AND task_id=? AND todo_id=?`, in.Owner, in.TaskID, in.TodoID).Scan(&n); err != nil {
		return TodoReplyResult{}, err
	}
	if n >= todoRepliesMax {
		return TodoReplyResult{}, errReplyLimit
	}
	at := in.Now.UTC().Truncate(time.Millisecond)
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_task_todo_replies (owner, task_id, todo_id, text, by_kind, by_id, delivery, created_at) VALUES (?,?,?,?,?,?, 'queued', ?)`,
		in.Owner, in.TaskID, in.TodoID, in.Text, in.ByKind, in.ByID, at)
	if err != nil {
		return TodoReplyResult{}, err
	}
	id, _ := res.LastInsertId()
	out := TodoReplyResult{Reply: ActionTodoReply{ID: id, TodoID: in.TodoID, TaskID: in.TaskID, Owner: in.Owner, Text: in.Text, ByKind: in.ByKind, ByID: in.ByID, Delivery: "queued", CreatedAt: at}, Todo: t}
	if err := rememberKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, out, in.Now); err != nil {
		return TodoReplyResult{}, err
	}
	if _, err := advanceDossierCursorTx(ctx, tx, in.Owner, in.TaskID, in.ByKind+":"+in.ByID, in.Now); err != nil {
		return TodoReplyResult{}, err
	}
	return out, tx.Commit()
}

func (s *mysqlActionDossierStore) SetTodoReplyDelivery(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) error {
	return s.setTodoReplyDeliveryWriteCA2(ctx, owner, taskID, replyID, delivery, noticeID)
}

func (s *mysqlActionDossierStore) rawSetTodoReplyDeliveryCA2(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) error {
	tx, err := s.lockTaskTx(ctx, owner, taskID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var oldDelivery, oldNotice string
	err = tx.QueryRowContext(ctx, `SELECT delivery,notice_id FROM agent_task_todo_replies WHERE id=? AND owner=? AND task_id=? FOR UPDATE`, replyID, owner, taskID).Scan(&oldDelivery, &oldNotice)
	if errors.Is(err, sql.ErrNoRows) {
		return errTodoNotFound
	}
	if err != nil {
		return err
	}
	if oldDelivery == delivery && oldNotice == noticeID {
		return tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, `UPDATE agent_task_todo_replies SET delivery=?,notice_id=? WHERE id=? AND owner=? AND task_id=?`, delivery, noticeID, replyID, owner, taskID); err != nil {
		return err
	}
	if _, err = advanceDossierCursorTx(ctx, tx, owner, taskID, "relay", time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *mysqlActionDossierStore) ListTodoReplies(ctx context.Context, owner, taskID string) ([]ActionTodoReply, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT id, todo_id, task_id, owner, text, by_kind, by_id, delivery, notice_id, created_at FROM agent_task_todo_replies WHERE owner=? AND task_id=? ORDER BY id LIMIT 5000`, owner, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionTodoReply{}
	for rows.Next() {
		var r ActionTodoReply
		if err := rows.Scan(&r.ID, &r.TodoID, &r.TaskID, &r.Owner, &r.Text, &r.ByKind, &r.ByID, &r.Delivery, &r.NoticeID, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.CreatedAt = r.CreatedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}
