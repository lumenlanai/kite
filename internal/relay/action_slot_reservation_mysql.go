package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// 行动级并发预留的持久实现。
//
// 主键就是 (owner, project_id)：一场行动至多一条预留。幂等因此是天然的——重复申请只是
// 更新槽数与租约，不会长出第二条。归属隔离与既有对象同一条纪律：所有读写都带 owner，
// 跨 owner 一律表现为「不存在」。

const actionSlotReservationCols = `owner, project_id, slots, demands_json, lease_owner, lease_until, created_at, updated_at`

func scanActionSlotReservation(scan func(...any) error) (ActionSlotReservation, error) {
	var (
		reservation ActionSlotReservation
		demandsRaw  []byte
	)
	if err := scan(
		&reservation.Owner, &reservation.ProjectID, &reservation.Slots, &demandsRaw,
		&reservation.LeaseOwner, &reservation.LeaseUntil,
		&reservation.CreatedAt, &reservation.UpdatedAt,
	); err != nil {
		return ActionSlotReservation{}, err
	}
	if len(demandsRaw) > 0 {
		if err := json.Unmarshal(demandsRaw, &reservation.Demands); err != nil {
			return ActionSlotReservation{}, err
		}
	}
	reservation.LeaseUntil = reservation.LeaseUntil.UTC()
	reservation.CreatedAt = reservation.CreatedAt.UTC()
	reservation.UpdatedAt = reservation.UpdatedAt.UTC()
	return reservation, nil
}

func (r *mysqlActionRuntimeRepo) AcquireSlotReservation(
	ctx context.Context,
	reservation ActionSlotReservation,
	now time.Time,
) (ActionSlotReservation, error) {
	if !normalizeActionSlotReservation(&reservation) || !reservation.LeaseUntil.After(now) {
		return ActionSlotReservation{}, errActionReservationInvalid
	}
	demandsRaw, err := json.Marshal(reservation.Demands)
	if err != nil {
		return ActionSlotReservation{}, err
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionSlotReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// 项目必须存在且属于这个 owner——预留是挂在行动上的，没有行动就没有预留。
	var projectOwner string
	err = tx.QueryRowContext(ctx,
		`SELECT owner FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`, reservation.ProjectID,
	).Scan(&projectOwner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && projectOwner != reservation.Owner) {
		return ActionSlotReservation{}, errActionRuntimeNotFound
	}
	if err != nil {
		return ActionSlotReservation{}, err
	}

	reservation.CreatedAt = now.UTC()
	reservation.UpdatedAt = now.UTC()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO action_slot_reservations (`+actionSlotReservationCols+`)
		 VALUES (?,?,?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE
		   slots=VALUES(slots), demands_json=VALUES(demands_json),
		   lease_owner=VALUES(lease_owner), lease_until=VALUES(lease_until),
		   updated_at=VALUES(updated_at)`,
		reservation.Owner, reservation.ProjectID, reservation.Slots, demandsRaw,
		reservation.LeaseOwner, reservation.LeaseUntil, reservation.CreatedAt, reservation.UpdatedAt,
	); err != nil {
		return ActionSlotReservation{}, err
	}
	stored, err := scanActionSlotReservation(tx.QueryRowContext(ctx,
		`SELECT `+actionSlotReservationCols+` FROM action_slot_reservations
		  WHERE owner=? AND project_id=?`,
		reservation.Owner, reservation.ProjectID,
	).Scan)
	if err != nil {
		return ActionSlotReservation{}, err
	}
	return stored, tx.Commit()
}

func (r *mysqlActionRuntimeRepo) RenewSlotReservation(
	ctx context.Context,
	owner, projectID, leaseOwner string,
	leaseUntil, now time.Time,
) (ActionSlotReservation, bool, error) {
	// 租约只许往前走：一次迟到的续租不该把有效期缩回去，那会让占位提前消失。
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE action_slot_reservations
		    SET lease_until=?, updated_at=?
		  WHERE owner=? AND project_id=? AND lease_owner=? AND lease_until>? AND lease_until<?`,
		leaseUntil.UTC(), now.UTC(), owner, projectID, leaseOwner, now.UTC(), leaseUntil.UTC(),
	)
	if err != nil {
		return ActionSlotReservation{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return ActionSlotReservation{}, false, err
	}
	stored, err := scanActionSlotReservation(r.pg.db.QueryRowContext(ctx,
		`SELECT `+actionSlotReservationCols+` FROM action_slot_reservations
		  WHERE owner=? AND project_id=? AND lease_owner=? AND lease_until>?`,
		owner, projectID, leaseOwner, now.UTC(),
	).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ActionSlotReservation{}, false, nil
	}
	if err != nil {
		return ActionSlotReservation{}, false, err
	}
	// affected==0 但行还在（租约已经比这次续得更远）：这仍是一次成功的续租，不报失租。
	_ = affected
	return stored, true, nil
}

func (r *mysqlActionRuntimeRepo) ReleaseSlotReservation(
	ctx context.Context,
	owner, projectID string,
) (bool, error) {
	result, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM action_slot_reservations WHERE owner=? AND project_id=?`, owner, projectID,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (r *mysqlActionRuntimeRepo) ListActiveSlotReservations(
	ctx context.Context,
	owner string,
	now time.Time,
) ([]ActionSlotReservation, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionSlotReservationCols+` FROM action_slot_reservations
		  WHERE owner=? AND lease_until>? ORDER BY project_id`,
		owner, now.UTC(),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]ActionSlotReservation, 0, 8)
	for rows.Next() {
		reservation, scanErr := scanActionSlotReservation(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, reservation)
	}
	return out, rows.Err()
}
