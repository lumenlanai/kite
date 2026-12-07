package relay

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type mysqlAgentKeyRepo struct {
	db               *sql.DB
	operationsEntity *cache.Entity[string, agentKeyOwner]
	machinesEntity   *cache.Entity[string, agentKeyMachine]
}

func newMysqlAgentKeyRepo(pg *MySQLStore) *mysqlAgentKeyRepo {
	r := &mysqlAgentKeyRepo{db: pg.db}
	r.bindCA1(cache.NewRegistry(cache.NoopBus(), nil))
	return r
}
func (r *mysqlAgentKeyRepo) viewRawCA1(ctx context.Context, owner string) (agentKeyOwner, error) {
	row := newAgentKeyOwner()
	if owner == "" {
		return row, errAgentKeyInvalid
	}
	return readAgentKeyCards(ctx, r.db, owner)
}
func readAgentKeyCards(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, owner string) (agentKeyOwner, error) {
	row := newAgentKeyOwner()
	rows, err := db.QueryContext(ctx, `SELECT operation_id,metadata FROM agent_key_stop_operations WHERE owner=?`, owner)
	if err != nil {
		return row, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			return row, err
		}
		var op agentKeyCardRecord
		if err = json.Unmarshal(raw, &op); err != nil {
			return row, err
		}
		// A compatibility counter must never complete a card captured using
		// the retired authorization sequence. M cleans up the stored records.
		if op.Version < 2 && op.Card != nil && op.Card.Status == "pending" {
			op.Card.Status = "expired"
			op.State = "expired"
			op.Result = "expired"
		}
		// Old in-flight local-stop bookkeeping is deliberately ignored.
		if op.Card != nil || op.Invocation != nil || (op.Kind == "direct" && op.State == "done") || op.Kind == "retry" {
			row.Operations[id] = op
		}
	}
	return row, rows.Err()
}
func (r *mysqlAgentKeyRepo) Update(ctx context.Context, owner string, fn func(*agentKeyOwner) error) (agentKeyOwner, error) {
	return r.updateCards(ctx, owner, fn, nil)
}

// persist participates in the same transaction as the validated card change.
func (r *mysqlAgentKeyRepo) updateCards(ctx context.Context, owner string, fn func(*agentKeyOwner) error, persist func(*sql.Tx) error) (agentKeyOwner, error) {
	if owner == "" {
		return agentKeyOwner{}, errAgentKeyInvalid
	}
	if fn == nil {
		return r.View(ctx, owner)
	}
	next := newAgentKeyOwner()
	err := r.operationsEntity.Write(ctx, owner, func(ctx context.Context) error {
		conn, err := r.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		// The retired owner table is no longer an aggregate lock. A scoped
		// connection lock serializes card/idempotency changes across relays
		// without creating a replacement persistent authority row.
		lock := "kite:cards:" + agentKeyHash(owner)[:48]
		var acquired sql.NullInt64
		if err = conn.QueryRowContext(ctx, `SELECT GET_LOCK(?,5)`, lock).Scan(&acquired); err != nil {
			return err
		}
		if !acquired.Valid || acquired.Int64 != 1 {
			return errAgentKeyConflict
		}
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var released sql.NullInt64
			if releaseErr := conn.QueryRowContext(releaseCtx, `SELECT RELEASE_LOCK(?)`, lock).Scan(&released); releaseErr != nil {
				// Never return a connection carrying a named lock to the pool.
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		before, err := readAgentKeyCards(dbpolicy.WithCacheFill(ctx, "agent_key_stop_operations"), conn, owner)
		if err != nil {
			return err
		}
		next = cloneAgentKeyOwner(before)
		if fn != nil {
			if err = fn(&next); err != nil {
				return err
			}
		}
		if reflect.DeepEqual(before, next) {
			return nil
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if persist != nil {
			if err := persist(tx); err != nil {
				return err
			}
		}
		// Write only changed card/idempotency rows. Never touch the four retired
		// authority tables, even to establish an owner aggregate root.
		for id, op := range next.Operations {
			if old, ok := before.Operations[id]; ok && reflect.DeepEqual(old, op) {
				continue
			}
			raw, err := json.Marshal(op)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO agent_key_stop_operations(owner,operation_id,metadata) VALUES(?,?,?) ON DUPLICATE KEY UPDATE metadata=VALUES(metadata)`, owner, id, raw); err != nil {
				return err
			}
		}
		for id := range before.Operations {
			if _, ok := next.Operations[id]; !ok {
				if _, err = tx.ExecContext(ctx, `DELETE FROM agent_key_stop_operations WHERE owner=? AND operation_id=?`, owner, id); err != nil {
					return err
				}
			}
		}
		return tx.Commit()
	})
	return next, err
}

func (r *mysqlAgentKeyRepo) observeMachineRawCA1(ctx context.Context, id, owner, boot string, register bool) (agentKeyMachine, agentKeyMachine, error) {
	if id == "" || owner == "" {
		return agentKeyMachine{}, agentKeyMachine{}, errAgentKeyInvalid
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return agentKeyMachine{}, agentKeyMachine{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `INSERT INTO agent_key_machine_epochs(machine_id,owner,epoch) VALUES(?,?,0) ON DUPLICATE KEY UPDATE machine_id=VALUES(machine_id)`, id, owner); err != nil {
		return agentKeyMachine{}, agentKeyMachine{}, err
	}
	old, err := scanAgentKeyMachine(tx.QueryRowContext(ctx, `SELECT machine_id,owner,epoch,boot_id,notified FROM agent_key_machine_epochs WHERE machine_id=? FOR UPDATE`, id))
	if err != nil {
		return agentKeyMachine{}, agentKeyMachine{}, err
	}
	if old.Epoch == 0 {
		old = agentKeyMachine{}
	}
	next := nextAgentKeyMachine(old, id, owner, boot, register)
	if _, err = tx.ExecContext(ctx, `UPDATE agent_key_machine_epochs SET owner=?,epoch=?,boot_id=?,notified=? WHERE machine_id=?`, next.Owner, next.Epoch, next.BootID, next.Notified, id); err != nil {
		return agentKeyMachine{}, agentKeyMachine{}, err
	}
	if err = tx.Commit(); err != nil {
		return agentKeyMachine{}, agentKeyMachine{}, err
	}
	return old, next, nil
}
func scanAgentKeyMachine(row interface{ Scan(...any) error }) (agentKeyMachine, error) {
	var m agentKeyMachine
	err := row.Scan(&m.ID, &m.Owner, &m.Epoch, &m.BootID, &m.Notified)
	return m, err
}
func (r *mysqlAgentKeyRepo) machineRawCA1(ctx context.Context, id string) (agentKeyMachine, bool, error) {
	m, err := scanAgentKeyMachine(r.db.QueryRowContext(ctx, `SELECT machine_id,owner,epoch,boot_id,notified FROM agent_key_machine_epochs WHERE machine_id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return agentKeyMachine{}, false, nil
	}
	return m, err == nil, err
}
func (r *mysqlAgentKeyRepo) markNotifiedRawCA1(ctx context.Context, id, owner string, epoch uint64) (bool, error) {
	res, err := r.db.ExecContext(ctx, `UPDATE agent_key_machine_epochs SET notified=TRUE WHERE machine_id=? AND owner=? AND epoch=? AND notified=FALSE`, id, owner, epoch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *mysqlAgentKeyRepo) vaultDB() *sql.DB { return r.db }
