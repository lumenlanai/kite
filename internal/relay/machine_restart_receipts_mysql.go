package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type mysqlRestartReceipts struct {
	pg       *MySQLStore
	commitTx func(*sql.Tx) error
}

func (*mysqlRestartReceipts) Durable() bool { return true }

const restartReceiptColumns = ext.RestartReceiptColumns

func scanRestartReceipt(s interface{ Scan(...any) error }) (restartReceipt, error) {
	var r restartReceipt
	var raw, audit []byte
	if err := s.Scan(&r.Key, &r.MachineID, &raw, &r.Actor, &r.At, &audit, &r.AuditPending); err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r.Result); err != nil {
		return r, err
	}
	if len(audit) > 0 {
		var a AuditEntry
		if err := json.Unmarshal(audit, &a); err != nil {
			return r, err
		}
		r.Audit = &a
	}
	if r.AuditPending != (r.Audit != nil) {
		return r, errors.New("restart_audit_pending_mismatch")
	}
	return r, nil
}

// The callback locks and validates the authorized dispatched row in this transaction.
// This repository writes business facts only. In particular it never calls an audit writer.
func (s *mysqlRestartReceipts) putRawCA1(ctx context.Context, machine string, v wire.DaemonRestartResult, synthetic bool, lock restartDispatchLocker) (*restartReceipt, error) {
	tx, err := s.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	dispatch, err := lock(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err = checkRestartDispatch(dispatch, v); err != nil {
		return nil, err
	}
	key := restartReceiptKey(machine, v)
	old, err := scanRestartReceipt(tx.QueryRowContext(ctx, "SELECT "+restartReceiptColumns+" FROM restart_receipts WHERE receipt_key=? FOR UPDATE", key))
	if err == nil {
		if !sameRestartReceipt(old, v) {
			return nil, errors.New("restart_receipt_conflict")
		}
		if err = s.commitTransaction(tx); err != nil {
			return nil, err
		}
		return &old, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var terminal string
	err = tx.QueryRowContext(ctx, "SELECT phase FROM restart_receipts WHERE machine_id=? AND request_id=? AND phase IN ('exiting','rejected','canceled') LIMIT 1", machine, v.RequestID).Scan(&terminal)
	if err == nil {
		if synthetic {
			return nil, nil
		}
		if restartPhaseRank(v.Status) >= 4 && v.Status != terminal {
			return nil, errors.New("restart_terminal_conflict")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	row := makeRestartReceipt(machine, v, dispatch)
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	audit, err := json.Marshal(row.Audit)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO restart_receipts (receipt_key,machine_id,request_id,started_at,phase,payload,actor,created_at,audit_payload,audit_pending) VALUES (?,?,?,?,?,?,?,?,?,1)`, row.Key, machine, v.RequestID, v.StartedAt, v.Status, raw, row.Actor, row.At, audit)
	if err != nil {
		return nil, err
	}
	// Unknown commit outcome is deliberately not treated as success. Exact replay reads this row.
	if err = s.commitTransaction(tx); err != nil {
		return nil, err
	}
	return &row, nil
}
func (s *mysqlRestartReceipts) MarkAudited(ctx context.Context, key string) error {
	_, err := s.pg.db.ExecContext(ctx, "UPDATE restart_receipts SET audit_payload=NULL,audit_pending=0 WHERE receipt_key=?", key)
	return err
}
func (s *mysqlRestartReceipts) List(ctx context.Context, machine, request string, since time.Time, limit int) ([]restartReceipt, error) {
	if since.IsZero() {
		since = time.Unix(0, 0)
	}
	q := "SELECT " + restartReceiptColumns + " FROM restart_receipts WHERE machine_id=? AND created_at>=?"
	args := []any{machine, since}
	if request != "" {
		q += " AND request_id=?"
		args = append(args, request)
	}
	q += " ORDER BY created_at DESC,receipt_key"
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []restartReceipt{}
	for rows.Next() {
		r, err := scanRestartReceipt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *mysqlRestartReceipts) commitTransaction(tx *sql.Tx) error {
	if s.commitTx != nil {
		return s.commitTx(tx)
	}
	return tx.Commit()
}

func (s *mysqlRestartReceipts) PendingAudit(ctx context.Context, machine string, after restartAuditCursor, before time.Time, limit int) ([]restartReceipt, error) {
	index := "idx_restart_audit_pending"
	if machine != "" {
		index = "idx_restart_machine_audit_pending"
	}
	q := "SELECT " + restartReceiptColumns + " FROM restart_receipts FORCE INDEX (" + index + ") WHERE audit_pending=1"
	args := []any{}
	if machine != "" {
		q += " AND machine_id=?"
		args = append(args, machine)
	}
	if !before.IsZero() {
		q += " AND created_at<=?"
		args = append(args, before)
	}
	if !after.At.IsZero() {
		q += " AND (created_at>? OR (created_at=? AND receipt_key>?))"
		args = append(args, after.At, after.At, after.Key)
	}
	q += " ORDER BY created_at,receipt_key LIMIT ?"
	args = append(args, limit)
	rows, err := s.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []restartReceipt{}
	for rows.Next() {
		r, err := scanRestartReceipt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
