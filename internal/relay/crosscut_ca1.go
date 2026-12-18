package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

// Rare cross-cut reads have request-scoped entities: their mixed-table predicates
// cannot be retained across writes owned by other lanes. The hot identity reads
// use the long-lived entities in authn_entity_ca1.go and credentials_ca1.go.
func readOnceCA1[T any](ctx context.Context, table string, load func(context.Context) (T, error)) (T, error) {
	e := cache.NewEntity(cache.NewRegistry(cache.NoopBus(), nil), cache.EntitySpec[string, T]{Name: "ca1.request." + table, Table: table, Owner: func(string) string { return "" }, MaxEntries: 1, Load: func(ctx context.Context, _ string) (T, bool, error) { v, err := load(ctx); return v, err == nil, err }})
	v, _, err := e.Get(ctx, "")
	return v, err
}
func (a *App) writeAuthorizationCA1(ctx context.Context, owner string, fn func(context.Context) error) error {
	if a.machineWrites != nil {
		next := fn
		fn = func(ctx context.Context) error { return a.machineWrites.Write(ctx, next) }
	}
	run := func(ctx context.Context) error {
		return a.agentAuth.entity.Write(ctx, ca1CredentialKey{Owner: owner}, fn)
	}
	if a.tokenWrites != nil {
		return a.tokenWrites.Write(ctx, ca1AuthKey{Kind: "external-write", ID: owner}, run)
	}
	if m := ca1UnwrapAuthn(a.authn); m != nil {
		return m.entity.Write(ctx, ca1AuthKey{Kind: "external-write", ID: owner}, run)
	}
	return run(ctx)
}
func (a *App) identityTransactionCA1(ctx context.Context, entry AuditEntry, mutate func(context.Context, *sql.Tx) error) error {
	return a.writeAuthorizationCA1(ctx, entry.Actor, func(ctx context.Context) error {
		return identityAuditWithTransaction(ctx, a.audit, entry, func(tx *sql.Tx) error { return mutate(ctx, tx) })
	})
}
func (a *App) machineExistenceCA1(ctx context.Context, id string) (exists, retired bool, err error) {
	err = a.agentAuth.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM machines WHERE id=?), EXISTS(SELECT 1 FROM machines WHERE id=? AND retired_at IS NOT NULL)", id, id).Scan(&exists, &retired)
	return
}
func (a *App) machineRetiredCA1(ctx context.Context, id string) (bool, error) {
	_, retired, err := a.machineExistenceCA1(ctx, id)
	return retired, err
}
func (a *App) machineRefVisibleCA1(ctx context.Context, owner, id string) (bool, error) {
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (bool, error) {
		var visible bool
		err := a.agentAuth.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines m WHERE m.id=? AND m.retired_at IS NULL AND EXISTS (SELECT 1 FROM machine_tokens t WHERE t.machine_id=m.id AND t.owner=? AND t.revoked=0 AND t.removed=0))`, id, owner).Scan(&visible)
		return visible, err
	})
}
func containerEnrollmentScopeCA1(ctx context.Context, db *sql.DB, owner, machine string) (MachineScope, error) {
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (MachineScope, error) {
		var scope MachineScope
		var raw []byte
		err := db.QueryRowContext(ctx, `SELECT scope FROM machine_tokens
			WHERE machine_id=? AND owner=? AND removed=FALSE ORDER BY issued_at DESC LIMIT 1`, machine, owner).Scan(&raw)
		if err != nil {
			return scope, err
		}
		if err := json.Unmarshal(raw, &scope); err != nil {
			return MachineScope{}, err
		}
		return scope, nil
	})
}

func revokeMachineTokensTxCA1(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE machine_tokens SET revoked=TRUE, removed=TRUE WHERE machine_id=?`, id)
	return err
}

type archiveCredentialHold func(context.Context, *sql.Tx) error

var errArchiveCredentialGone = errors.New("archive credential revoked")

func holdLiveMachineCredentialTxCA1(ctx context.Context, tx *sql.Tx, machine string) error {
	if tx == nil {
		return ErrAuthUnavailable
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_tokens
		WHERE machine_id=? AND revoked=FALSE AND removed=FALSE FOR SHARE`, machine).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return errArchiveCredentialGone
	}
	return nil
}

func (a *App) withArchiveCredential(ctx context.Context, machine string, write func(context.Context, archiveCredentialHold) error) error {
	if ca1UnwrapAuthn(a.authn) != nil {
		entity := cache.NewEntity(cache.NewRegistry(cache.NoopBus(), nil), cache.EntitySpec[string, struct{}]{
			Name: "ca1.archive.token-lock", Table: "machine_tokens", MaxEntries: 1, NoStore: true,
			Owner: func(string) string { return "" },
			Load:  func(context.Context, string) (struct{}, bool, error) { return struct{}{}, false, nil },
		})
		return entity.Write(ctx, machine, func(ctx context.Context) error {
			return write(ctx, func(ctx context.Context, tx *sql.Tx) error {
				return holdLiveMachineCredentialTxCA1(ctx, tx, machine)
			})
		})
	}
	if auth, ok := a.authn.(*memAuthn); ok {
		auth.mu.RLock()
		defer auth.mu.RUnlock()
		return write(ctx, func(context.Context, *sql.Tx) error {
			for _, token := range auth.byTok {
				if token.MachineID == machine && !token.Revoked && !token.Removed {
					return nil
				}
			}
			return errArchiveCredentialGone
		})
	}
	return ErrAuthUnavailable
}
func (s *agentAuthStore) credentialOwnerCA1(ctx context.Context, id string) string {
	v, err := readOnceCA1(ctx, "agent_credentials", func(ctx context.Context) (string, error) {
		var owner string
		err := s.db.QueryRowContext(ctx, "SELECT owner FROM agent_credentials WHERE id=?", id).Scan(&owner)
		return owner, err
	})
	if err != nil {
		return ""
	}
	return v
}

// FOR SHARE is a locking target, so its caller must enclose the complete
// receipt transaction in Entity.Write. It must never execute inside a fill.
func restartOwnerCA1(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT owner FROM machine_tokens WHERE machine_id=? AND owner<>'' ORDER BY issued_at DESC LIMIT 1 FOR SHARE`, id).Scan(&owner)
	return owner, err
}

func lightActionMachineOwnerCA1(db *sql.DB) func(string) (string, bool, error) {
	return func(id string) (string, bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var owner string
		var err error
		owner, err = readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (string, error) {
			var owner string
			err := db.QueryRowContext(ctx, `SELECT owner FROM machine_tokens WHERE machine_id=? AND owner<>'' ORDER BY issued_at DESC LIMIT 1`, id).Scan(&owner)
			return owner, err
		})
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return owner, owner != "", err
	}
}
func machineStandingCA1(ctx context.Context, q rowQuerier, owner, id string, locked bool) (machineStanding, error) {
	if locked {
		return machineStandingRawCA1(ctx, q, owner, id, true)
	}
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (machineStanding, error) {
		return machineStandingRawCA1(ctx, q, owner, id, false)
	})
}
func machineStandingRawCA1(ctx context.Context, q rowQuerier, owner, id string, forUpdate bool) (machineStanding, error) {
	var s machineStanding
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE id=?`+lock, id).Scan(&s.rows); err != nil {
		return s, err
	}
	err := q.QueryRowContext(ctx, `SELECT COUNT(*),
		CAST(COALESCE(SUM(owner=?),0) AS SIGNED),
		CAST(COALESCE(SUM(owner=? AND removed=FALSE),0) AS SIGNED),
		CAST(COALESCE(SUM(owner<>? AND revoked=FALSE AND removed=FALSE),0) AS SIGNED)
		FROM machine_tokens WHERE machine_id=?`+lock, owner, owner, owner, id).Scan(&s.total, &s.mine, &s.activeMine, &s.foreign)
	return s, err
}
func historicalMachineVisibleCA1(ctx context.Context, db *sql.DB, query, owner, machine string) (bool, error) {
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (bool, error) {
		var valid bool
		err := db.QueryRowContext(ctx, query, machine, owner, machine, owner).Scan(&valid)
		return valid, err
	})
}
func rewriteCredentialScopesCA1(ctx context.Context, tx *sql.Tx, owner string, rw scopeRewrite) error {
	rows, err := tx.QueryContext(ctx, "SELECT id,payload FROM agent_credentials WHERE owner=? ORDER BY id FOR UPDATE", owner)
	if err != nil {
		return err
	}
	var credentials []machineScopeRow
	for rows.Next() {
		var row machineScopeRow
		if err = rows.Scan(&row.id, &row.payload); err != nil {
			_ = rows.Close()
			return err
		}
		credentials = append(credentials, row)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, row := range credentials {
		payload, changed, e := rw.credential(json.RawMessage(row.payload))
		if e != nil {
			return fmt.Errorf("credential scope: %w", e)
		}
		if changed {
			if _, e = tx.ExecContext(ctx, "UPDATE agent_credentials SET payload=? WHERE id=? AND owner=?", []byte(payload), row.id, owner); e != nil {
				return e
			}
		}
	}

	return nil
}
func retireMachineTxCA1(ctx context.Context, tx *sql.Tx, mt MachineToken) error {
	var retired bool
	e := tx.QueryRowContext(ctx, `SELECT retired_at IS NOT NULL FROM machines WHERE id=? FOR UPDATE`, mt.MachineID).Scan(&retired)
	if errors.Is(e, sql.ErrNoRows) {
		return errRetireMissing
	}
	if e != nil {
		return e
	}
	if retired {
		return errRetireMissing
	}
	var foreign int
	if e = readRowCA1(ctx, "machine_tokens", func(ctx context.Context) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_tokens WHERE machine_id=? AND owner<>? AND revoked=FALSE AND removed=FALSE`, mt.MachineID, mt.Owner).Scan(&foreign)
	}); e != nil {
		return e
	}
	if foreign != 0 {
		return errRetireForeignToken
	}
	res, e := tx.ExecContext(ctx, `UPDATE machine_tokens SET revoked=TRUE WHERE machine_id=? AND owner=? AND revoked=FALSE AND removed=FALSE`, mt.MachineID, mt.Owner)
	if e != nil {
		return e
	}
	count, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if count == 0 {
		return errRetireMissing
	}
	_, e = tx.ExecContext(ctx, `UPDATE machines SET retired_at=UTC_TIMESTAMP(6) WHERE id=?`, mt.MachineID)
	return e
}
func (a *App) retireReadbackCA1(ctx context.Context, mt MachineToken) (retired, live bool, err error) {
	v, err := readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) ([2]bool, error) {
		var v [2]bool
		e := a.agentAuth.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines WHERE id=? AND retired_at IS NOT NULL), EXISTS(SELECT 1 FROM machine_tokens WHERE machine_id=? AND owner=? AND revoked=FALSE AND removed=FALSE)`, mt.MachineID, mt.MachineID, mt.Owner).Scan(&v[0], &v[1])
		return v, e
	})
	return v[0], v[1], err
}

const machineDeleteSQLCA1 = `DELETE FROM machines WHERE id=?`

func (a *App) machineRemovalAppliedRawCA1(ctx context.Context, owner, id string) (bool, error) {
	var rows, live int
	err := a.machineIdentityDB().QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM machines WHERE id=?),
		(SELECT COUNT(*) FROM machine_tokens WHERE machine_id=? AND revoked=FALSE)`, id, id).Scan(&rows, &live)
	if err != nil {
		return false, err
	}
	return rows == 0 && live == 0, nil
}
func credentialScopePayloadsCA1(ctx context.Context, db *sql.DB, owner string) ([][]byte, error) {
	return readOnceCA1(ctx, "agent_credentials", func(ctx context.Context) ([][]byte, error) {
		rows, err := db.QueryContext(ctx, `SELECT payload FROM agent_credentials WHERE owner=?`, owner)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out [][]byte
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return nil, err
			}
			out = append(out, raw)
		}
		return out, rows.Err()
	})
}

func machineTokenOwnerExistsCA1() string {
	return `EXISTS(SELECT 1 FROM machine_tokens WHERE machine_id=? AND owner=?)`
}

func readRowCA1(ctx context.Context, table string, scan func(context.Context) error) error {
	_, err := readOnceCA1(ctx, table, func(ctx context.Context) (bool, error) {
		err := scan(ctx)
		return err == nil, err
	})
	return err
}
