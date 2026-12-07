package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	kitids "github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

var (
	errVaultUnconfigured   = errors.New("vault_storage_unconfigured")
	errVaultKeyUnavailable = errors.New("vault_key_unavailable")
)

func (v *personalKeyVault) writable() bool { return v.cards != nil && v.box != nil }

// Store applies the user's direct compare-and-swap or commits a fill card and
// its version receipt in the same transaction as the ciphertext.
func (v *personalKeyVault) Store(ctx context.Context, owner string, in personalFill, value []byte) (*wire.AgentKeyVersion, error) {
	if !v.writable() {
		return nil, errVaultUnconfigured
	}
	expected := in.expected
	saved := wire.AgentKeyVersion{BindingID: "rb_" + kitids.RandomHex(16), VaultVersion: 1}
	persist := func(tx *sql.Tx) error {
		ciphertext, err := v.box.Seal(value)
		if err != nil {
			return errVaultKeyUnavailable
		}
		if expected == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO personal_agent_key_vault(owner,agent,binding_id,vault_version,ciphertext) VALUES(?,'deepseek',?,1,NULL) ON DUPLICATE KEY UPDATE owner=VALUES(owner)`, owner, saved.BindingID)
			if err != nil {
				return err
			}
			return vaultWriteResult(tx.ExecContext(ctx, `UPDATE personal_agent_key_vault SET binding_id=?,vault_version=1,ciphertext=? WHERE owner=? AND agent='deepseek' AND ciphertext IS NULL`, saved.BindingID, ciphertext, owner))
		}
		return vaultWriteResult(tx.ExecContext(ctx, `UPDATE personal_agent_key_vault SET binding_id=?,vault_version=?,ciphertext=? WHERE owner=? AND agent='deepseek' AND binding_id=? AND vault_version=? AND ciphertext IS NOT NULL`, saved.BindingID, saved.VaultVersion, ciphertext, owner, expected.BindingID, expected.VaultVersion))
	}
	if in.DecisionID == "" {
		if expected != nil {
			saved.VaultVersion = expected.VaultVersion + 1
		}
		tx, err := v.cards.vaultDB().BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		if err = persist(tx); err != nil {
			return nil, err
		}
		return &saved, tx.Commit()
	}
	_, err := v.cards.updateCards(ctx, owner, func(row *agentKeyOwner) error {
		op, ok := row.Operations[in.DecisionID]
		if !ok || op.Card == nil || op.Kind != "fill" {
			return errAgentKeyNotFound
		}
		if in.Intent != "" && in.Intent != op.Card.Intent || in.Expected != nil && !equalKeyVersion(expected, op.Baseline) {
			return errAgentKeyConflict
		}
		if op.Card.Status == "completed" && op.SavedVersion != nil {
			saved = *op.SavedVersion
			return nil
		}
		if op.Card.Status != "pending" || !time.Now().Before(op.Card.ExpiresAt) {
			return errAgentKeyConflict
		}
		expected = op.Baseline
		if expected != nil {
			saved.VaultVersion = expected.VaultVersion + 1
		}
		op.State, op.Card.Status, op.Result = "completed", "completed", "completed"
		op.SavedVersion = &saved
		row.Operations[in.DecisionID] = op
		return nil
	}, persist)
	return &saved, err
}

func vaultWriteResult(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return errAgentKeyConflict
	}
	return err
}

func (v *personalKeyVault) State(ctx context.Context, owner string) (ext.AgentKeyVaultState, error) {
	state := ext.AgentKeyVaultState{Check: "not_found"}
	if !v.writable() {
		state.PersonalCode = errVaultUnconfigured.Error()
	}
	if v.cards == nil {
		return state, nil
	}
	var id wire.AgentKeyVersion
	var ciphertext []byte
	err := v.cards.vaultDB().QueryRowContext(ctx, `SELECT binding_id,vault_version,ciphertext FROM personal_agent_key_vault WHERE owner=? AND agent='deepseek'`, owner).Scan(&id.BindingID, &id.VaultVersion, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return ext.AgentKeyVaultState{}, err
	}
	if ciphertext == nil {
		state.Check = "binding_revoked"
		return state, nil
	}
	state.Check, state.KeyVersion = "ok", &id
	if v.box == nil {
		return state, nil
	}
	// Status must distinguish a lost data key from a usable saved version
	// before the user tries to launch. Never retain the plaintext.
	plain, openErr := v.box.Open(ciphertext)
	clear(plain)
	if openErr != nil {
		state.PersonalCode = errVaultKeyUnavailable.Error()
	}
	return state, nil
}

func (v *personalKeyVault) Revoke(ctx context.Context, owner, binding string, seq uint64) (runtimeRetired, error) {
	if v.cards == nil {
		return runtimeRetired{}, errVaultUnconfigured
	}
	// An already retired or replaced binding is no longer usable.
	_, err := v.cards.vaultDB().ExecContext(ctx, `UPDATE personal_agent_key_vault SET ciphertext=NULL WHERE owner=? AND agent='deepseek' AND binding_id=? AND (?=0 OR vault_version=?)`, owner, binding, seq, seq)
	return runtimeRetired{Status: "retired"}, err
}
