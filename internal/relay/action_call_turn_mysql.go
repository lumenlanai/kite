package relay

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
)

// headless 调用过程留存的持久实现。
//
// 幂等锚是 (owner, req_id, seq)——同一次调用的同一步，重复落盘拿到的是同一个键。
// 用 INSERT IGNORE 而不是 ON DUPLICATE KEY UPDATE：过程是**已经发生的事实**，
// 不该被后写的那一次改写；重复落盘只该是空操作。

const actionCallTurnCols = `owner, project_id, req_id, seq, kind, purpose,
	work_order_id, attempt, machine_id, agent, code, action, text, created_at`

func scanActionCallTurn(scan func(...any) error) (ActionCallTurn, error) {
	var turn ActionCallTurn
	if err := scan(
		&turn.Owner, &turn.ProjectID, &turn.ReqID, &turn.Seq, &turn.Kind, &turn.Purpose,
		&turn.WorkOrderID, &turn.Attempt, &turn.MachineID, &turn.Agent,
		&turn.Code, &turn.Action, &turn.Text, &turn.CreatedAt,
	); err != nil {
		return ActionCallTurn{}, err
	}
	turn.CreatedAt = turn.CreatedAt.UTC()
	return turn, nil
}

func (r *mysqlActionRuntimeRepo) AppendActionCallTurns(
	ctx context.Context,
	turns []ActionCallTurn,
) error {
	valid := make([]ActionCallTurn, 0, len(turns))
	for _, turn := range turns {
		if normalizeActionCallTurn(&turn) {
			valid = append(valid, turn)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	// 🔴 一条 INSERT 落一批：一次调用动辄上百步，逐条发等于把一次写放大成上百次往返。
	// 分片是因为占位符有上限（每行 14 个），不是因为语义需要分开。
	const perStatement = 200
	for start := 0; start < len(valid); start += perStatement {
		end := start + perStatement
		if end > len(valid) {
			end = len(valid)
		}
		batch := valid[start:end]
		placeholders := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*14)
		for _, turn := range batch {
			placeholders = append(placeholders, "(?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			args = append(args,
				turn.Owner, turn.ProjectID, turn.ReqID, turn.Seq, turn.Kind, turn.Purpose,
				turn.WorkOrderID, turn.Attempt, turn.MachineID, turn.Agent,
				turn.Code, turn.Action, turn.Text, turn.CreatedAt,
			)
		}
		if _, err := r.pg.db.ExecContext(ctx,
			`INSERT IGNORE INTO action_call_turns (`+actionCallTurnCols+`) VALUES `+
				strings.Join(placeholders, ","),
			args...,
		); err != nil {
			return err
		}
	}
	return nil
}

func (r *mysqlActionRuntimeRepo) ListActionCallTurns(
	ctx context.Context,
	owner, reqID string,
	limit int,
) ([]ActionCallTurn, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(reqID, 191) {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > maxCallTurnsPerCall {
		limit = maxCallTurnsPerCall
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionCallTurnCols+`
		   FROM action_call_turns
		  WHERE owner=? AND req_id=?
		  ORDER BY seq
		  LIMIT ?`,
		owner, reqID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActionCallTurn, 0, limit)
	for rows.Next() {
		turn, scanErr := scanActionCallTurn(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, turn)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) ListActionCallTurnsByWorkOrder(
	ctx context.Context,
	owner, workOrderID string,
	attempt uint32,
	limit int,
) ([]ActionCallTurn, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(workOrderID, 64) || attempt == 0 {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > maxCallTurnsPerCall {
		limit = maxCallTurnsPerCall
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionCallTurnCols+`
		   FROM action_call_turns
		  WHERE owner=? AND work_order_id=? AND attempt=?
		  ORDER BY seq
		  LIMIT ?`,
		owner, workOrderID, attempt, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActionCallTurn, 0, limit)
	for rows.Next() {
		turn, scanErr := scanActionCallTurn(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, turn)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) ListActionCallTurnHeads(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]ActionCallTurnHead, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	// 🔴 摘要在库里聚合，不是把几千步拉回来自己数：界面要先知道「有哪几次可看」，
	// 用户还没点开就先付一次全量传输的代价，那是把慢藏起来而不是解决它。
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT req_id,
		        MIN(kind), MIN(purpose), MIN(work_order_id), MIN(attempt),
		        MIN(machine_id), MIN(agent),
		        COUNT(*), MIN(created_at), MAX(created_at)
		   FROM action_call_turns
		  WHERE owner=? AND project_id=?
		  GROUP BY req_id
		  ORDER BY MIN(created_at)
		  LIMIT ?`,
		owner, projectID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActionCallTurnHead, 0, 8)
	for rows.Next() {
		var head ActionCallTurnHead
		var started, ended time.Time
		var kind, purpose, workOrderID, machineID, agent sql.NullString
		var attempt sql.NullInt64
		if scanErr := rows.Scan(
			&head.ReqID, &kind, &purpose, &workOrderID, &attempt,
			&machineID, &agent, &head.Steps, &started, &ended,
		); scanErr != nil {
			return nil, scanErr
		}
		head.Kind, head.Purpose = kind.String, purpose.String
		head.WorkOrderID, head.MachineID, head.Agent = workOrderID.String, machineID.String, agent.String
		head.Attempt = uint32(attempt.Int64)
		head.StartedAt, head.EndedAt = started.UTC(), ended.UTC()
		out = append(out, head)
	}
	return out, rows.Err()
}
