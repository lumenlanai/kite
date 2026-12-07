package relay

import (
	"context"
	"database/sql"
)

func (r *mysqlActionRuntimeRepo) ListProjectPage(ctx context.Context, owner string, q ActionProjectPageQuery) (ActionProjectPage, error) {
	cursor, limit, err := q.decode()
	if err != nil {
		return ActionProjectPage{}, err
	}
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ActionProjectPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM action_projects WHERE owner=? AND storage_deleting=0`, owner).Scan(&total); err != nil {
		return ActionProjectPage{}, err
	}
	where := "owner=? AND storage_deleting=0"
	args := []any{owner}
	if cursor.ID != "" {
		where += " AND (updated_at<? OR (updated_at=? AND id<?))"
		args = append(args, cursor.At, cursor.At, cursor.ID)
	}
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, `SELECT `+actionProjectCols+` FROM action_projects WHERE `+where+` ORDER BY updated_at DESC,id DESC LIMIT ?`, args...)
	if err != nil {
		return ActionProjectPage{}, err
	}
	defer rows.Close()
	projects := make([]ActionProject, 0)
	for rows.Next() {
		project, err := scanActionProject(rows)
		if err != nil {
			return ActionProjectPage{}, err
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return ActionProjectPage{}, err
	}
	if err := rows.Close(); err != nil {
		return ActionProjectPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return ActionProjectPage{}, err
	}
	return projectPageResult(projects, total, limit), nil
}

func (r *mysqlActionRuntimeRepo) ListWorkOrderPage(ctx context.Context, owner string, q ActionWorkOrderPageQuery) (ActionWorkOrderPage, error) {
	where := "w.owner=?"
	args := []any{owner}
	if q.ProjectID != "" {
		where += " AND w.project_id=?"
		args = append(args, q.ProjectID)
	}
	if q.HideNeverDispatched {
		where += " AND NOT (w.state=? AND w.attempt=0)"
		args = append(args, WorkOrderCancelled)
	}
	if q.Orphaned {
		where += ` AND w.state NOT IN (?,?,?) AND EXISTS (SELECT 1 FROM action_projects p WHERE p.id=w.project_id AND p.owner=w.owner AND p.state IN (?,?,?))`
		args = append(args, WorkOrderAccepted, WorkOrderCancelled, WorkOrderFailed, ActionProjectCompleted, ActionProjectFailed, ActionProjectCancelled)
	}
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ActionWorkOrderPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_orders w WHERE `+where, args...).Scan(&total); err != nil {
		return ActionWorkOrderPage{}, err
	}
	where += " AND w.id>?"
	args = append(args, q.AfterID, q.pageLimit()+1)
	orderBy := "w.created_at,w.id"
	if q.Orphaned {
		orderBy = "w.id"
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+qualifyActionColumns(workOrderCols, "w")+` FROM work_orders w WHERE `+where+` ORDER BY `+orderBy+` LIMIT ?`, args...)
	if err != nil {
		return ActionWorkOrderPage{}, err
	}
	defer rows.Close()
	orders := make([]WorkOrder, 0)
	for rows.Next() {
		order, err := scanWorkOrder(rows)
		if err != nil {
			return ActionWorkOrderPage{}, err
		}
		orders = append(orders, order)
	}
	if err := rows.Err(); err != nil {
		return ActionWorkOrderPage{}, err
	}
	if err := rows.Close(); err != nil {
		return ActionWorkOrderPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return ActionWorkOrderPage{}, err
	}
	return workOrderPageResult(orders, total, q.pageLimit()), nil
}
