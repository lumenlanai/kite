package robinsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// SQL has no private cache: API reads, worker claims and retries use these rows.
type SQL struct {
	DB       *sql.DB
	LogLabel string
}

const columns = `id,owner,task_id,lane_key,operation,project_id,milestone_id,scope_json,plan_item_id,code,evidence_ref,state,attempts,generation,last_error,next_at,created_at`

type scanner interface{ Scan(...any) error }

func scan(row scanner) (j Job, err error) {
	var scope string
	err = row.Scan(&j.ID, &j.Owner, &j.TaskID, &j.LaneKey, &j.Operation, &j.ProjectID, &j.MilestoneID, &scope, &j.PlanItemID, &j.Code, &j.EvidenceRef, &j.State, &j.Attempts, &j.Generation, &j.ErrorCode, &j.NextAt, &j.CreatedAt)
	if err == nil {
		err = json.Unmarshal([]byte(scope), &j.MilestoneScope)
	}
	return
}
func logTx(ctx context.Context, tx *sql.Tx, j Job, state, code string, at time.Time, logLabel string) error {
	refs, _ := json.Marshal([]string{"robin-sync:" + j.ID, "state:" + state, "reason:" + code, j.EvidenceRef})
	label := map[string]string{"pending": "待同步", "synced": "已同步", "dead": "未同步（重试已停止）", "superseded": "缺项已由明确编号替代"}[state]
	body := fmt.Sprintf("%s：%s · %s · %s · %s", logLabel, j.LaneKey, j.PlanItemID, j.Code, label)
	_, err := tx.ExecContext(ctx, `INSERT INTO agent_task_log (task_id,owner,kind,body,writer,refs_json,at) VALUES (?,?,'state',?,'relay',?,?)`, j.TaskID, j.Owner, body, string(refs), at.UTC())
	return err
}

// EnqueueTx must be called inside the source fact's transaction. A duplicate
// source event cannot reset attempts or revive an exhausted job.
func EnqueueTx(ctx context.Context, tx *sql.Tx, j Job, logLabel string) error {
	scope, err := json.Marshal(j.MilestoneScope)
	if err != nil {
		return err
	}
	r, err := tx.ExecContext(ctx, `INSERT INTO agent_task_robin_sync (`+columns+`,lease_until) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE id=id`, j.ID, j.Owner, j.TaskID, j.LaneKey, j.Operation, j.ProjectID, j.MilestoneID, string(scope), j.PlanItemID, j.Code, j.EvidenceRef, j.State, 0, 1, j.ErrorCode, j.NextAt.UTC(), j.CreatedAt.UTC(), j.NextAt.UTC())
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if j.Operation == "evidence" && j.Code != "" {
		rows, err := tx.QueryContext(ctx, `SELECT `+columns+` FROM agent_task_robin_sync WHERE owner=? AND task_id=? AND project_id=? AND plan_item_id=? AND code='' AND evidence_ref=? AND last_error='acceptance_mapping_required' AND state IN ('pending','running','dead') FOR UPDATE`, j.Owner, j.TaskID, j.ProjectID, j.PlanItemID, j.EvidenceRef)
		if err != nil {
			return err
		}
		old := []Job{}
		for rows.Next() {
			v, err := scan(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			old = append(old, v)
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
		for _, v := range old {
			if _, err = tx.ExecContext(ctx, `UPDATE agent_task_robin_sync SET state='superseded',last_error='acceptance_mapping_replaced' WHERE id=?`, v.ID); err != nil {
				return err
			}
			if err = logTx(ctx, tx, v, "superseded", "acceptance_mapping_replaced", j.CreatedAt, logLabel); err != nil {
				return err
			}
		}
	}
	if n == 0 {
		return nil
	}
	return logTx(ctx, tx, j, "pending", j.ErrorCode, j.CreatedAt, logLabel)
}
func (s SQL) Claim(ctx context.Context, now time.Time) (Job, bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	j, err := scan(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM agent_task_robin_sync WHERE (state='pending' AND next_at<=?) OR (state='running' AND lease_until<=?) ORDER BY next_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now.UTC(), now.UTC()))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, err
	}
	j.Attempts++
	_, err = tx.ExecContext(ctx, `UPDATE agent_task_robin_sync SET state='running',attempts=?,lease_until=? WHERE id=?`, j.Attempts, now.Add(Lease).UTC(), j.ID)
	if err != nil {
		return Job{}, false, err
	}
	return j, true, tx.Commit()
}
func (s SQL) Finish(ctx context.Context, j Job, o Outcome) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.ExecContext(ctx, `UPDATE agent_task_robin_sync SET state=?,last_error=?,next_at=? WHERE id=? AND state='running' AND attempts=? AND generation=?`, o.State, o.ErrorCode, o.NextAt.UTC(), j.ID, j.Attempts, j.Generation)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if err = logTx(ctx, tx, j, o.State, o.ErrorCode, time.Now(), s.LogLabel); err != nil {
		return err
	}
	return tx.Commit()
}
func (s SQL) List(ctx context.Context, owner, task, after string, limit int) ([]Job, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+columns+` FROM agent_task_robin_sync WHERE owner=? AND task_id=? AND id>? ORDER BY id LIMIT ?`, owner, task, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Retry is a CAS against the observed generation; replay cannot grant another
// retry budget. Authorization and action scope are rechecked under the task lock.
func (s SQL) Retry(ctx context.Context, owner, task, id, host string, generation int, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	locked, err := lockedTaskCA2(ctx, tx, task)
	if err != nil {
		return err
	}
	actualOwner, actualHost, ended := locked.Owner, locked.Host, locked.Ended
	if owner != actualOwner || host == "" || host != actualHost || ended.Valid {
		return errors.New("not_action_host")
	}
	j, err := scan(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM agent_task_robin_sync WHERE owner=? AND task_id=? AND id=? FOR UPDATE`, owner, task, id))
	if err != nil {
		return err
	}
	if j.ErrorCode == "acceptance_mapping_required" {
		return errors.New("acceptance_mapping_required")
	}
	if j.Generation == generation+1 {
		return tx.Commit()
	}
	if j.Generation != generation || j.State != "dead" {
		return errors.New("sync_retry_conflict")
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_task_robin_sync SET state='pending',attempts=0,generation=generation+1,last_error='',next_at=? WHERE id=?`, now.UTC(), id)
	if err != nil {
		return err
	}
	if err = logTx(ctx, tx, j, "pending", "manual_retry", now, s.LogLabel); err != nil {
		return err
	}
	return tx.Commit()
}

// Delay returns the next persisted retry/lease deadline. The 30-second cap is
// only cross-process recovery; normal source commits signal the worker.
func (s SQL) Delay(ctx context.Context, now time.Time) (time.Duration, error) {
	var next sql.NullTime
	err := s.DB.QueryRowContext(ctx, `SELECT MIN(due) FROM (SELECT MIN(next_at) AS due FROM agent_task_robin_sync WHERE state='pending' UNION ALL SELECT MIN(lease_until) AS due FROM agent_task_robin_sync WHERE state='running') AS deadlines`).Scan(&next)
	if err != nil {
		return 30 * time.Second, err
	}
	if !next.Valid {
		return 30 * time.Second, nil
	}
	delay := next.Time.Sub(now)
	if delay < 0 {
		delay = 0
	}
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return delay, nil
}
