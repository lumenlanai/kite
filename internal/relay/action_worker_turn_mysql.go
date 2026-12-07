package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// 执行智能体过程留存的持久实现。
//
// 幂等锚是这一轮的 generation：同一轮会被重放（daemon 重连补发、relay 重启后迟到的完成帧），
// 重放多少次都只留一条。

const actionWorkerTurnCols = `owner, project_id, work_order_id, attempt, seq, session_id,
	machine_id, agent, text, truncated, overflow, code, idempotency_key, created_at`

func scanActionWorkerTurn(scan func(...any) error) (ActionWorkerTurn, error) {
	var turn ActionWorkerTurn
	if err := scan(
		&turn.Owner, &turn.ProjectID, &turn.WorkOrderID, &turn.Attempt, &turn.Seq,
		&turn.SessionID, &turn.MachineID, &turn.Agent, &turn.Text, &turn.Truncated,
		&turn.Overflow, &turn.Code, &turn.IdempotencyKey, &turn.CreatedAt,
	); err != nil {
		return ActionWorkerTurn{}, err
	}
	turn.CreatedAt = turn.CreatedAt.UTC()
	return turn, nil
}

func (r *mysqlActionRuntimeRepo) AppendActionWorkerTurn(
	ctx context.Context,
	turn ActionWorkerTurn,
) (ActionWorkerTurn, bool, error) {
	if !normalizeActionWorkerTurn(&turn) {
		return ActionWorkerTurn{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionWorkerTurn{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanActionWorkerTurn(tx.QueryRowContext(ctx,
		`SELECT `+actionWorkerTurnCols+` FROM action_worker_turns
		  WHERE owner=? AND work_order_id=? AND attempt=? AND idempotency_key=?`,
		turn.Owner, turn.WorkOrderID, turn.Attempt, turn.IdempotencyKey,
	).Scan)
	if err == nil {
		return existing, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ActionWorkerTurn{}, false, err
	}

	// 序号在同一事务里取：同一次执行的两轮并发落库时，不会都以为自己是第 n 轮。
	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM action_worker_turns
		  WHERE owner=? AND work_order_id=? AND attempt=? FOR UPDATE`,
		turn.Owner, turn.WorkOrderID, turn.Attempt,
	).Scan(&maxSeq); err != nil {
		return ActionWorkerTurn{}, false, err
	}
	stored := int64(0)
	if maxSeq.Valid {
		stored = maxSeq.Int64
	}
	// 到顶不静默停记：补一条不带正文的「后面还有」，此后不再写。
	if stored >= maxWorkerTurnsPerAttempt {
		alreadyMarked, markErr := workerTurnOverflowMarked(
			ctx, tx, turn.Owner, turn.WorkOrderID, turn.Attempt,
		)
		if markErr != nil {
			return ActionWorkerTurn{}, false, markErr
		}
		if alreadyMarked {
			return ActionWorkerTurn{}, false, tx.Commit()
		}
		turn.Overflow = true
		turn.Text, turn.Truncated, turn.Code = "", false, ""
		turn.IdempotencyKey = "overflow"
	}
	turn.Seq = uint64(stored) + 1
	if turn.CreatedAt.IsZero() {
		turn.CreatedAt = time.Now().UTC()
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO action_worker_turns (`+actionWorkerTurnCols+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		turn.Owner, turn.ProjectID, turn.WorkOrderID, turn.Attempt, turn.Seq,
		turn.SessionID, turn.MachineID, turn.Agent, turn.Text, turn.Truncated,
		turn.Overflow, turn.Code, turn.IdempotencyKey, turn.CreatedAt,
	); err != nil {
		if actionRuntimeDuplicate(err) {
			// 并发写同一轮：另一边已经落了，这次就不是新写入。
			return ActionWorkerTurn{}, false, tx.Commit()
		}
		return ActionWorkerTurn{}, false, err
	}
	return turn, true, tx.Commit()
}

func workerTurnOverflowMarked(
	ctx context.Context,
	tx *sql.Tx,
	owner, workOrderID string,
	attempt uint32,
) (bool, error) {
	var marked int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM action_worker_turns
		  WHERE owner=? AND work_order_id=? AND attempt=? AND overflow=1`,
		owner, workOrderID, attempt,
	).Scan(&marked)
	return marked > 0, err
}

func (r *mysqlActionRuntimeRepo) ListActionWorkerTurns(
	ctx context.Context,
	owner, workOrderID string,
	attempt uint32,
	limit int,
) ([]ActionWorkerTurn, error) {
	if limit <= 0 || limit > maxWorkerTurnsPerAttempt+1 {
		limit = maxWorkerTurnsPerAttempt + 1
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionWorkerTurnCols+` FROM action_worker_turns
		  WHERE owner=? AND work_order_id=? AND attempt=? ORDER BY seq LIMIT ?`,
		owner, workOrderID, attempt, limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]ActionWorkerTurn, 0, limit)
	for rows.Next() {
		turn, scanErr := scanActionWorkerTurn(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, turn)
	}
	return out, rows.Err()
}
