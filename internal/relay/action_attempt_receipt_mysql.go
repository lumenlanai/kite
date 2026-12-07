package relay

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
)

const actionAttemptReceiptCols = `owner, project_id, work_order_id, attempt, kind,
	actual_machine, actual_agent, execution_id, started_at, deadline, finished_at,
	result, failure_code, body_received, report_received, created_at, updated_at,
	plan_revision, planned_machine, planned_agent, salvaged_output, failure_detail`

func scanActionAttemptReceipt(scan func(...any) error) (ActionAttemptReceipt, error) {
	var receipt ActionAttemptReceipt
	var finishedAt sql.NullTime
	var salvaged sql.NullString
	if err := scan(
		&receipt.Owner, &receipt.ProjectID, &receipt.WorkOrderID, &receipt.Attempt, &receipt.Kind,
		&receipt.ActualMachine, &receipt.ActualAgent, &receipt.ExecutionID,
		&receipt.StartedAt, &receipt.Deadline, &finishedAt,
		&receipt.Result, &receipt.FailureCode, &receipt.BodyReceived, &receipt.ReportReceived,
		&receipt.CreatedAt, &receipt.UpdatedAt,
		&receipt.PlanRevision, &receipt.PlannedMachine, &receipt.PlannedAgent,
		&salvaged, &receipt.FailureDetail,
	); err != nil {
		return ActionAttemptReceipt{}, err
	}
	if finishedAt.Valid {
		at := finishedAt.Time.UTC()
		receipt.FinishedAt = at
	}
	receipt.SalvagedOutput = salvaged.String
	receipt.StartedAt = receipt.StartedAt.UTC()
	receipt.Deadline = receipt.Deadline.UTC()
	receipt.CreatedAt = receipt.CreatedAt.UTC()
	receipt.UpdatedAt = receipt.UpdatedAt.UTC()
	return receipt, nil
}

func (r *mysqlActionRuntimeRepo) PutActionAttemptReceipt(
	ctx context.Context,
	receipt ActionAttemptReceipt,
) (ActionAttemptReceipt, error) {
	if !normalizeActionAttemptReceipt(&receipt) {
		return ActionAttemptReceipt{}, errActionRuntimeInvalid
	}
	now := time.Now().UTC()
	if receipt.CreatedAt.IsZero() {
		receipt.CreatedAt = now
	}
	receipt.UpdatedAt = now
	_, err := r.pg.db.ExecContext(ctx, `INSERT INTO action_attempt_receipts (`+actionAttemptReceiptCols+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
			actual_machine=IF(result='running' OR result=VALUES(result), VALUES(actual_machine), actual_machine),
			actual_agent=IF(result='running' OR result=VALUES(result), VALUES(actual_agent), actual_agent),
			execution_id=IF(result='running' OR result=VALUES(result), VALUES(execution_id), execution_id),
			started_at=IF(result='running' OR result=VALUES(result), VALUES(started_at), started_at),
			deadline=IF(result='running' OR result=VALUES(result), VALUES(deadline), deadline),
			finished_at=IF(result='running' OR result=VALUES(result), VALUES(finished_at), finished_at),
			failure_code=IF(result='running' OR result=VALUES(result), VALUES(failure_code), failure_code),
			body_received=IF(result='running' OR result=VALUES(result), VALUES(body_received), body_received),
			report_received=IF(result='running' OR result=VALUES(result), VALUES(report_received), report_received),
			salvaged_output=IF(result='running' OR result=VALUES(result), VALUES(salvaged_output), salvaged_output),
			failure_detail=IF(result='running' OR result=VALUES(result), VALUES(failure_detail), failure_detail),
			updated_at=IF(result='running' OR result=VALUES(result), VALUES(updated_at), updated_at),
			result=IF(result='running' OR result=VALUES(result), VALUES(result), result)`,
		receipt.Owner, receipt.ProjectID, receipt.WorkOrderID, receipt.Attempt, receipt.Kind,
		receipt.ActualMachine, receipt.ActualAgent, receipt.ExecutionID,
		receipt.StartedAt, receipt.Deadline, sqlx.TimeOrNull(timePointer(receipt.FinishedAt)),
		receipt.Result, receipt.FailureCode, receipt.BodyReceived, receipt.ReportReceived,
		receipt.CreatedAt, receipt.UpdatedAt,
		receipt.PlanRevision, receipt.PlannedMachine, receipt.PlannedAgent,
		salvagedOrNull(receipt.SalvagedOutput), receipt.FailureDetail,
	)
	if err != nil {
		return ActionAttemptReceipt{}, err
	}
	stored, err := scanActionAttemptReceipt(r.pg.db.QueryRowContext(ctx,
		`SELECT `+actionAttemptReceiptCols+` FROM action_attempt_receipts
		 WHERE owner=? AND work_order_id=? AND attempt=?`,
		receipt.Owner, receipt.WorkOrderID, receipt.Attempt,
	).Scan)
	if err != nil {
		return ActionAttemptReceipt{}, err
	}
	if stored.Result != receipt.Result {
		return ActionAttemptReceipt{}, errActionRuntimeConflict
	}
	return stored, nil
}

func (r *mysqlActionRuntimeRepo) ListActionAttemptReceipts(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]ActionAttemptReceipt, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionAttemptReceiptCols+` FROM action_attempt_receipts
		 WHERE owner=? AND project_id=? ORDER BY started_at DESC, work_order_id DESC, attempt DESC LIMIT ?`,
		owner, projectID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActionAttemptReceipt, 0)
	for rows.Next() {
		receipt, err := scanActionAttemptReceipt(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, receipt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// limit 的语义与内存仓储一致：保留最新 N 条，展示仍按发生时间正序。
	sortActionAttemptReceipts(out)
	return out, nil
}

func timePointer(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

// salvagedOrNull 把空的抢救产出落成 NULL——「这一次没有留下任何话」与「留下了空字符串」
// 是两件事，库里要分得开。
func salvagedOrNull(text string) any {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return text
}
