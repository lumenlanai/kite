package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Storage for account keys and the bindings that refer to them.

const vaultItemColumns = "id,scope,scope_id,kind,subject,name,type_key,labels_json,generation,ciphertext,expires_at_ms,created_at_ms,updated_at_ms"

// mcpBindingSelect reads bindings with the item they refer to. A row that still
// holds an old-column credential refers to no item (compat: T-27).
const mcpBindingSelect = `SELECT b.service_id,b.member,b.state,b.secret_ct,b.expires_at_ms,b.revoked_by,b.revoked_at_ms,b.created_at_ms,b.updated_at_ms,b.credential_ref,
	b.method_id,b.auth_epoch,b.vault_item_id,b.rejected_generation,b.recipient_json,b.account_label,b.connected_at_ms,v.id,v.generation,v.expires_at_ms,
	b.auth_kind,b.issuer,b.client_id,b.granted_scopes,b.refresh_attempts,b.renew_after_ms
	FROM mcp_bindings b LEFT JOIN vault_items v ON v.id=b.vault_item_id AND v.scope='member' AND v.scope_id=b.member
	AND b.secret_ct IS NULL AND b.credential_ref IS NULL`

type vaultRow struct {
	ID, Scope, ScopeID, Kind, Subject, Name, TypeKey string
	Labels, Ciphertext                               []byte
	Generation, CreatedAt, UpdatedAt                 int64
	ExpiresAt                                        sql.NullInt64
}

func newVaultItemID(now time.Time) string { return "vi_" + newOpsID(now)[3:] }

func scanVaultRow(row interface{ Scan(...any) error }) (vaultRow, error) {
	var v vaultRow
	var subject sql.NullString
	err := row.Scan(&v.ID, &v.Scope, &v.ScopeID, &v.Kind, &subject, &v.Name, &v.TypeKey, &v.Labels, &v.Generation,
		&v.Ciphertext, &v.ExpiresAt, &v.CreatedAt, &v.UpdatedAt)
	v.Subject = subject.String
	return v, err
}

func (s mcpStore) getVaultItem(ctx context.Context, scope, scopeID, id string) (vaultRow, error) {
	return scanVaultRow(s.db.QueryRowContext(ctx, "SELECT "+vaultItemColumns+" FROM vault_items WHERE id=? AND scope=? AND scope_id=?", id, scope, scopeID))
}

func (s mcpStore) vaultItemBySubject(ctx context.Context, key vaultKey, kind string) (vaultRow, error) {
	return scanVaultRow(s.db.QueryRowContext(ctx, "SELECT "+vaultItemColumns+" FROM vault_items WHERE scope=? AND scope_id=? AND kind=? AND subject=?",
		key.Scope, key.ScopeID, kind, key.Subject))
}

// memberVaultItems lists a member's secrets and grants; app secrets are never
// listed to members.
func (s mcpStore) memberVaultItems(ctx context.Context, member string) ([]vaultRow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+vaultItemColumns+
		" FROM vault_items WHERE scope='member' AND scope_id=? AND kind IN ('secret','grant') ORDER BY name,id", member)
	return mcpRows(rows, err, scanVaultRow)
}

func (s mcpStore) secretCount(ctx context.Context, member string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vault_items WHERE scope='member' AND scope_id=? AND kind='secret'", member).Scan(&count)
	return count, err
}

// insertVaultItem replaces an earlier grant or app secret for the same subject:
// a new authorization takes a new number.
func insertVaultItem(ctx context.Context, tx *sql.Tx, v vaultRow) error {
	if v.Subject != "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM vault_items WHERE scope=? AND scope_id=? AND kind=? AND subject=?",
			v.Scope, v.ScopeID, v.Kind, v.Subject); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO vault_items ("+vaultItemColumns+") VALUES ("+mcpSQLSlots(13)+")",
		v.ID, v.Scope, v.ScopeID, v.Kind, mcpNullableString(v.Subject), v.Name, v.TypeKey, v.Labels, v.Generation,
		v.Ciphertext, v.ExpiresAt, v.CreatedAt, v.UpdatedAt)
	return err
}

func replaceVaultValue(ctx context.Context, tx *sql.Tx, v vaultRow, expectGen int64) error {
	result, err := tx.ExecContext(ctx, `UPDATE vault_items SET ciphertext=?,generation=?,expires_at_ms=?,updated_at_ms=?
		WHERE id=? AND scope=? AND scope_id=? AND generation=?`,
		v.Ciphertext, v.Generation, v.ExpiresAt, v.UpdatedAt, v.ID, v.Scope, v.ScopeID, expectGen)
	if err := mcpRequireWrite(result, err); err != nil {
		if errors.Is(err, errBindingStateChanged) {
			return mcpFailure("conflict", "generation")
		}
		return err
	}
	return nil
}

func (s mcpStore) deleteVaultItem(ctx context.Context, scope, scopeID, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM vault_items WHERE id=? AND scope=? AND scope_id=?", id, scope, scopeID)
	return err
}

// shareVaultItem keeps a selected item from being deleted until the binding
// that refers to it commits.
func shareVaultItem(ctx context.Context, tx *sql.Tx, member, id string) error {
	err := tx.QueryRowContext(ctx, "SELECT id FROM vault_items WHERE id=? AND scope='member' AND scope_id=? LOCK IN SHARE MODE", id, member).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpFailure("vault_item_not_found", "")
	}
	return err
}

// vaultBinding is what connecting writes: an item of the built-in vault or a
// reference held by the edition's custody, never both.
type vaultBinding struct {
	ServiceID, Member, ItemID, Ref, MethodID, Recipient, Account string
	ExpiresAt                                                    sql.NullInt64
}

// connectBinding writes a connection, clearing every other credential column.
// The caller has locked the row and checked that access is not revoked.
func connectBinding(ctx context.Context, tx *sql.Tx, v vaultBinding) error {
	now := mcpNow()
	_, err := tx.ExecContext(ctx, `INSERT INTO mcp_bindings (service_id,member,state,credential_ref,expires_at_ms,vault_item_id,method_id,recipient_json,account_label,connected_at_ms,auth_epoch,created_at_ms,updated_at_ms,auth_kind)
		VALUES (?,?,'authorized',?,?,?,?,?,?,?,1,?,?,'token') ON DUPLICATE KEY UPDATE auth_kind='token',issuer=NULL,client_id=NULL,granted_scopes=NULL,grant_expires_at_ms=NULL, state='authorized',secret_ct=NULL,
		credential_ref=VALUES(credential_ref),expires_at_ms=VALUES(expires_at_ms),vault_item_id=VALUES(vault_item_id),
		method_id=VALUES(method_id),recipient_json=VALUES(recipient_json),account_label=VALUES(account_label),
		connected_at_ms=VALUES(connected_at_ms),auth_epoch=auth_epoch+1,rejected_generation=NULL,refresh_attempts=0,
		renew_after_ms=NULL,expiry_notified_ms=NULL,updated_at_ms=GREATEST(updated_at_ms+1,VALUES(updated_at_ms))`,
		v.ServiceID, v.Member, mcpNullableString(v.Ref), v.ExpiresAt, mcpNullableString(v.ItemID), mcpNullableString(v.MethodID),
		mcpNullableString(v.Recipient), mcpNullableString(v.Account), now, now, now)
	return err
}

// memberBindings lists every connection a member has.
func (s mcpStore) memberBindings(ctx context.Context, member string) ([]mcpBinding, error) {
	rows, err := s.db.QueryContext(ctx, mcpBindingSelect+" WHERE b.member=? ORDER BY b.service_id", member)
	return mcpRows(rows, err, s.scanBinding)
}

// lockItemBindings locks the connections that refer to an item and counts them.
func (s mcpStore) lockItemBindings(ctx context.Context, tx *sql.Tx, member, item string) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT service_id FROM mcp_bindings WHERE member=? AND vault_item_id=?
		AND secret_ct IS NULL AND credential_ref IS NULL FOR UPDATE`, member, item)
	services, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var id string
		return id, row.Scan(&id)
	})
	return len(services), err
}

// setItemAccount updates the account name of every connection using an item.
func setItemAccount(ctx context.Context, tx *sql.Tx, member, item, account string) error {
	_, err := tx.ExecContext(ctx, `UPDATE mcp_bindings SET account_label=? WHERE member=? AND vault_item_id=?
		AND secret_ct IS NULL AND credential_ref IS NULL`, mcpNullableString(account), member, item)
	return err
}

func deleteMemberItem(ctx context.Context, tx *sql.Tx, member, id string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM vault_items WHERE id=? AND scope='member' AND scope_id=?", id, member)
	return err
}

// rejectHeld records that the service refused the value this binding read. A
// replaced or reselected value is not marked: its generation or epoch differs.
// Bookkeeping: updated_at_ms is left alone.
func (s mcpStore) rejectHeld(ctx context.Context, b mcpBinding) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_bindings SET rejected_generation=? WHERE service_id=? AND member=? AND auth_epoch=? AND vault_item_id=?`,
		b.ItemGen, b.ServiceID, b.Member, b.AuthEpoch, b.ItemID)
	return err
}

// recordRecipient fills in who receives a connection made before recipients
// were kept (compat: T-27).
func (s mcpStore) recordRecipient(ctx context.Context, b mcpBinding, recipient string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE mcp_bindings SET recipient_json=? WHERE service_id=? AND member=? AND recipient_json IS NULL",
		recipient, b.ServiceID, b.Member)
	return err
}

// deleteConnectData removes what a withdrawn install held: grants of every
// member, its app registrations and their secrets. Members' secrets stay.
func deleteConnectData(ctx context.Context, tx *sql.Tx, serviceID, installID string) error {
	for _, step := range []struct{ query, arg string }{
		{"DELETE FROM oauth_client_apps WHERE audience=?", installID},
		{"DELETE FROM vault_items WHERE scope='install' AND scope_id=?", installID},
		{"DELETE FROM vault_items WHERE kind='grant' AND subject=?", serviceID},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.arg); err != nil {
			return err
		}
	}
	return nil
}

func (s mcpStore) orphanGrants(ctx context.Context) ([]vaultRow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+vaultItemColumns+` FROM vault_items g WHERE g.kind='grant' AND g.scope='member'
		AND NOT EXISTS (SELECT 1 FROM mcp_bindings b WHERE b.service_id=g.subject AND b.member=g.scope_id
			AND b.vault_item_id=g.id AND b.secret_ct IS NULL AND b.credential_ref IS NULL)
		AND NOT EXISTS (SELECT 1 FROM mcp_oauth_flows f WHERE f.service_id=g.subject AND f.member=g.scope_id
			AND (f.outcome IS NULL OR f.outcome='exchanging'))`)
	return mcpRows(rows, err, scanVaultRow)
}

// dropOrphanGrant rechecks under the binding's lock, so an authorization that
// has not written its binding yet keeps its item.
func (s mcpStore) dropOrphanGrant(ctx context.Context, g vaultRow) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var referenced sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT vault_item_id FROM mcp_bindings WHERE service_id=? AND member=?
			AND secret_ct IS NULL AND credential_ref IS NULL FOR UPDATE`, g.Subject, g.ScopeID).Scan(&referenced)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if referenced.String == g.ID {
			return nil
		}
		var waiting int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_oauth_flows WHERE service_id=? AND member=?
			AND (outcome IS NULL OR outcome='exchanging')`, g.Subject, g.ScopeID).Scan(&waiting); err != nil || waiting > 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM vault_items WHERE id=?", g.ID)
		return err
	})
}

// dropOrphanApps removes registrations and secrets of installs that are gone.
func (s mcpStore) dropOrphanApps(ctx context.Context) error {
	for _, query := range []string{
		`DELETE FROM oauth_client_apps WHERE audience<>'official' AND NOT EXISTS
			(SELECT 1 FROM mcp_services m WHERE m.addon_install_id=oauth_client_apps.audience)`,
		`DELETE FROM vault_items WHERE kind='app' AND scope='install' AND NOT EXISTS
			(SELECT 1 FROM mcp_services m WHERE m.addon_install_id=vault_items.scope_id)`,
	} {
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}
