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
		AND secret_ct IS NULL AND credential_ref IS NULL ORDER BY service_id FOR UPDATE`, member, item)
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

// unrecordedBindings lists every member's connection with no recorded
// recipient (compat: T-27).
func (s mcpStore) unrecordedBindings(ctx context.Context, serviceID string) ([]mcpBinding, error) {
	rows, err := s.db.QueryContext(ctx, mcpBindingSelect+" WHERE b.service_id=? AND b.recipient_json IS NULL", serviceID)
	return mcpRows(rows, err, s.scanBinding)
}

// tellPermission records what the member was told and reports whether this is
// news. Bookkeeping: updated_at_ms is left alone.
func (s mcpStore) tellPermission(ctx context.Context, b mcpBinding, digest string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE mcp_bindings SET permission_told=? WHERE service_id=? AND member=?
		AND (permission_told IS NULL OR permission_told<>?)`, digest, b.ServiceID, b.Member, digest)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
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

// orphanGrants lists authorizations no connection refers to. A flow that ran
// out of time no longer keeps one.
func (s mcpStore) orphanGrants(ctx context.Context) ([]vaultRow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+vaultItemColumns+` FROM vault_items g WHERE g.kind='grant' AND g.scope='member'
		AND NOT EXISTS (SELECT 1 FROM mcp_bindings b WHERE b.service_id=g.subject AND b.member=g.scope_id
			AND b.vault_item_id=g.id AND b.secret_ct IS NULL AND b.credential_ref IS NULL)
		AND NOT EXISTS (SELECT 1 FROM mcp_oauth_flows f WHERE f.service_id=g.subject AND f.member=g.scope_id
			AND (f.outcome IS NULL OR f.outcome='exchanging') AND f.expires_at_ms>?)`, mcpNow())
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
			AND (outcome IS NULL OR outcome='exchanging') AND expires_at_ms>?`, g.Subject, g.ScopeID, mcpNow()).Scan(&waiting); err != nil || waiting > 0 {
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

// Authorizations in progress and the connections they produce. A member has at
// most one flow per service.

const (
	flowExchanging = "exchanging" // the code is being exchanged
	flowDone       = "done"
	flowCanceled   = "canceled"
	flowFailed     = "failed"
	flowScopeShort = "scope_short"
	flowTimeout    = "timeout" // derived from the time, never stored

	// Recorded on flows that ended because the connection did; not shown.
	flowEndedByDisconnect = "disconnected"
	flowEndedByConnect    = "superseded" // connected another way meanwhile
)

type connectFlow struct {
	State, ServiceID, Member                      string
	ID, MethodID, Issuer, ClientID                string
	RedirectURI, Recipient, Scopes, Outcome, Code string
	VerifierCT                                    []byte
	ExpiresAt, AppGeneration                      int64
}

// open reports whether the flow can still produce a connection.
func (f connectFlow) open() bool { return f.Outcome == "" || f.Outcome == flowExchanging }

// result is the outcome as of now; empty while the member can still answer.
func (f connectFlow) result(now int64) string {
	if f.open() && f.ExpiresAt <= now {
		return flowTimeout
	}
	return f.Outcome
}

const connectFlowColumns = "state,service_id,member,verifier_ct,expires_at_ms,flow_id,method_id,issuer,client_id,app_generation,redirect_uri,recipient_json,scopes,outcome,outcome_code"

func scanConnectFlow(row interface{ Scan(...any) error }) (connectFlow, error) {
	var f connectFlow
	var id, method, issuer, client, redirect, recipient, scopes, outcome, code sql.NullString
	var generation sql.NullInt64
	err := row.Scan(&f.State, &f.ServiceID, &f.Member, &f.VerifierCT, &f.ExpiresAt, &id, &method, &issuer, &client,
		&generation, &redirect, &recipient, &scopes, &outcome, &code)
	f.ID, f.MethodID, f.Issuer, f.ClientID = id.String, method.String, issuer.String, client.String
	f.RedirectURI, f.Recipient, f.Scopes, f.Outcome, f.Code = redirect.String, recipient.String, scopes.String, outcome.String, code.String
	f.AppGeneration = generation.Int64
	return f, err
}

// memberFlow is the member's latest authorization for a service.
func (s mcpStore) memberFlow(ctx context.Context, service, member string) (connectFlow, error) {
	return scanConnectFlow(s.db.QueryRowContext(ctx, "SELECT "+connectFlowColumns+" FROM mcp_oauth_flows WHERE service_id=? AND member=?", service, member))
}

func (s mcpStore) flowByState(ctx context.Context, state string) (connectFlow, error) {
	return scanConnectFlow(s.db.QueryRowContext(ctx, "SELECT "+connectFlowColumns+" FROM mcp_oauth_flows WHERE state=?", state))
}

func flowForUpdate(ctx context.Context, tx *sql.Tx, state string) (connectFlow, error) {
	return scanConnectFlow(tx.QueryRowContext(ctx, "SELECT "+connectFlowColumns+" FROM mcp_oauth_flows WHERE state=? FOR UPDATE", state))
}

// replaceFlow drops whatever the member had and starts f.
func replaceFlow(ctx context.Context, tx *sql.Tx, f connectFlow) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_oauth_flows WHERE service_id=? AND member=?", f.ServiceID, f.Member); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO mcp_oauth_flows ("+connectFlowColumns+") VALUES ("+mcpSQLSlots(15)+")",
		f.State, f.ServiceID, f.Member, f.VerifierCT, f.ExpiresAt, f.ID, mcpNullableString(f.MethodID), mcpNullableString(f.Issuer),
		mcpNullableString(f.ClientID), f.AppGeneration, f.RedirectURI, mcpNullableString(f.Recipient), mcpNullableString(f.Scopes), nil, nil)
	return err
}

// claimFlow lets exactly one callback exchange the code.
func (s mcpStore) claimFlow(ctx context.Context, state string) error {
	result, err := s.db.ExecContext(ctx, "UPDATE mcp_oauth_flows SET outcome=? WHERE state=? AND outcome IS NULL", flowExchanging, state)
	return mcpRequireWrite(result, err)
}

// finishFlow records how a flow ended and discards its verifier.
func finishFlow(ctx context.Context, q mcpSQLWriter, state, outcome, code string) error {
	now := mcpNow()
	result, err := q.ExecContext(ctx, `UPDATE mcp_oauth_flows SET outcome=?,outcome_code=?,verifier_ct='',expires_at_ms=?,finished_at_ms=?
		WHERE state=? AND (outcome IS NULL OR outcome=?)`, outcome, mcpNullableString(code), now, now, state, flowExchanging)
	return mcpRequireWrite(result, err)
}

// cancelFlows ends the member's unfinished flow, so a late callback writes
// nothing back. flowID narrows it to one flow; empty takes whichever there is.
func cancelFlows(ctx context.Context, q mcpSQLWriter, service, member, flowID, code string) (bool, error) {
	now := mcpNow()
	result, err := q.ExecContext(ctx, `UPDATE mcp_oauth_flows SET outcome=?,outcome_code=?,verifier_ct='',expires_at_ms=?,finished_at_ms=?
		WHERE service_id=? AND member=? AND (?='' OR flow_id=?) AND (outcome IS NULL OR outcome=?)`,
		flowCanceled, mcpNullableString(code), now, now, service, member, flowID, flowID, flowExchanging)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// grantBinding is what a finished authorization writes.
type grantBinding struct {
	vaultBinding
	Issuer, ClientID, Scopes string
	GrantExpires             int64
}

// connectGrant writes a signed-in connection, clearing every other credential
// column. The caller has locked the row and checked that access is not revoked.
func connectGrant(ctx context.Context, tx *sql.Tx, v grantBinding) error {
	if err := connectBinding(ctx, tx, v.vaultBinding); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE mcp_bindings SET auth_kind='oauth',issuer=?,client_id=?,granted_scopes=?,grant_expires_at_ms=?
		WHERE service_id=? AND member=?`, mcpNullableString(v.Issuer), mcpNullableString(v.ClientID), mcpNullableString(v.Scopes),
		sql.NullInt64{Int64: v.GrantExpires, Valid: v.GrantExpires != 0}, v.ServiceID, v.Member)
	return err
}

// lockServiceBindings is serviceBindings once the caller holds the service row.
func (s mcpStore) lockServiceBindings(ctx context.Context, tx *sql.Tx, service string) ([]mcpBinding, error) {
	rows, err := tx.QueryContext(ctx, mcpBindingSelect+" WHERE b.service_id=? ORDER BY b.member FOR UPDATE OF b", service)
	return mcpRows(rows, err, s.scanBinding)
}

func deleteGrantItem(ctx context.Context, tx *sql.Tx, service, member string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM vault_items WHERE scope='member' AND scope_id=? AND kind='grant' AND subject=?", member, service)
	return err
}

// grantShared reports whether another live connection may rest on the same
// authorization: same app, and the same account or one of them unknown.
func (s mcpStore) grantShared(ctx context.Context, member, issuer, client, account string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_bindings WHERE member=? AND issuer=? AND client_id=? AND state='authorized'
		AND (account_label IS NULL OR ?='' OR account_label=?)`, member, issuer, client, account, account).Scan(&count)
	return count > 0, err
}

// serviceBindings lists every member's connection to a service.
func (s mcpStore) serviceBindings(ctx context.Context, service string) ([]mcpBinding, error) {
	rows, err := s.db.QueryContext(ctx, mcpBindingSelect+" WHERE b.service_id=? ORDER BY b.member", service)
	return mcpRows(rows, err, s.scanBinding)
}

// expireGrant keeps what the row refers to, so it can still be revoked.
// attempts tells a refusal (0) from a renewal that went unanswered (2).
func (s mcpStore) expireGrant(ctx context.Context, b mcpBinding, attempts int) error {
	result, err := s.db.ExecContext(ctx, `UPDATE mcp_bindings SET state='expired',refresh_attempts=?,renew_after_ms=NULL,
		updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE service_id=? AND member=? AND updated_at_ms=? AND state='authorized'`,
		attempts, mcpNow(), b.ServiceID, b.Member, b.UpdatedAt)
	return mcpRequireWrite(result, err)
}

// deferRenewal is bookkeeping: updated_at_ms is left alone.
func (s mcpStore) deferRenewal(ctx context.Context, b mcpBinding, attempts int, after int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_bindings SET refresh_attempts=?,renew_after_ms=? WHERE service_id=? AND member=? AND updated_at_ms=?`,
		attempts, sql.NullInt64{Int64: after, Valid: after != 0}, b.ServiceID, b.Member, b.UpdatedAt)
	return err
}

// saveServiceAuth keeps what discovery and registration learned about a
// plugin's service. It does not change the service's version.
func (s mcpStore) saveServiceAuth(ctx context.Context, id string, auth, secret []byte) error {
	_, err := s.db.ExecContext(ctx, "UPDATE mcp_services SET auth_json=?,client_secret_ct=? WHERE id=?", auth, secret, id)
	return err
}

type clientAppRow struct {
	ClientID, SecretRef, TokenEndpoint, RevocationEndpoint, InstallURL string
	Generation                                                         int64
}

func (s mcpStore) clientAppRow(ctx context.Context, audience, issuer string) (clientAppRow, error) {
	var row clientAppRow
	var revocation, install sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT client_id,secret_ref,token_endpoint,revocation_endpoint,install_url,generation
		FROM oauth_client_apps WHERE audience=? AND issuer=?`, audience, issuer).Scan(&row.ClientID, &row.SecretRef,
		&row.TokenEndpoint, &revocation, &install, &row.Generation)
	row.RevocationEndpoint, row.InstallURL = revocation.String, install.String
	return row, err
}

func lockServiceRow(ctx context.Context, tx *sql.Tx, id string) error {
	var found string
	return tx.QueryRowContext(ctx, "SELECT id FROM mcp_services WHERE id=? FOR UPDATE", id).Scan(&found)
}

// setBindingIssuer records who issued a self-hosted service's token.
func setBindingIssuer(ctx context.Context, tx *sql.Tx, service, member, issuer, client string) error {
	_, err := tx.ExecContext(ctx, "UPDATE mcp_bindings SET issuer=?,client_id=?,refresh_attempts=0,renew_after_ms=NULL WHERE service_id=? AND member=?",
		mcpNullableString(issuer), mcpNullableString(client), service, member)
	return err
}

// writeRenewed stores a renewal on the row. secret is only for a token still
// held in the old column.
func writeRenewed(ctx context.Context, tx *sql.Tx, service, member string, secret []byte, expires, grantExpires int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE mcp_bindings SET secret_ct=?,expires_at_ms=?,grant_expires_at_ms=?,refresh_attempts=0,renew_after_ms=NULL,
		rejected_generation=NULL,updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE service_id=? AND member=?`, secret,
		sql.NullInt64{Int64: expires, Valid: expires != 0}, sql.NullInt64{Int64: grantExpires, Valid: grantExpires != 0},
		mcpNow(), service, member)
	return err
}

// Changing an app registration.

type appConnection struct{ ServiceID, Member string }

// lockAudienceServices locks the services of the installs that use an app.
func lockAudienceServices(ctx context.Context, tx *sql.Tx, installs []string) ([]string, error) {
	if len(installs) == 0 {
		return nil, nil
	}
	args := make([]any, len(installs))
	for i, install := range installs {
		args[i] = install
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM mcp_services WHERE addon_install_id IN ("+mcpSQLSlots(len(args))+") ORDER BY id FOR UPDATE", args...)
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var id string
		return id, row.Scan(&id)
	})
}

func appArgs(issuer, client string, services []string) []any {
	args := []any{issuer, client}
	for _, service := range services {
		args = append(args, service)
	}
	return args
}

// lockAppConnections locks the working connections made with one app.
func lockAppConnections(ctx context.Context, tx *sql.Tx, services []string, issuer, client string) ([]appConnection, error) {
	if len(services) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT service_id,member FROM mcp_bindings WHERE issuer=? AND client_id=? AND state='authorized' AND service_id IN ("+
		mcpSQLSlots(len(services))+") ORDER BY service_id,member FOR UPDATE", appArgs(issuer, client, services)...)
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (appConnection, error) {
		var c appConnection
		return c, row.Scan(&c.ServiceID, &c.Member)
	})
}

func expireAppConnections(ctx context.Context, tx *sql.Tx, connections []appConnection) error {
	for _, c := range connections {
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_bindings SET state='expired',refresh_attempts=0,renew_after_ms=NULL,
			updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE service_id=? AND member=?`, mcpNow(), c.ServiceID, c.Member); err != nil {
			return err
		}
	}
	return nil
}

// failAppFlows ends the sign-ins under way with one app, so a late callback
// exchanges nothing and writes nothing.
func failAppFlows(ctx context.Context, tx *sql.Tx, services []string, issuer, client string) error {
	if len(services) == 0 {
		return nil
	}
	now := mcpNow()
	args := append([]any{flowFailed, "connect_app_required", now, now}, appArgs(issuer, client, services)...)
	_, err := tx.ExecContext(ctx, "UPDATE mcp_oauth_flows SET outcome=?,outcome_code=?,verifier_ct='',expires_at_ms=?,finished_at_ms=? "+
		"WHERE issuer=? AND client_id=? AND service_id IN ("+mcpSQLSlots(len(services))+") AND (outcome IS NULL OR outcome=?)",
		append(args, flowExchanging)...)
	return err
}

func saveClientApp(ctx context.Context, tx *sql.Tx, id, audience, issuer, by string, row clientAppRow) error {
	now := mcpNow()
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_client_apps (id,audience,issuer,client_id,secret_ref,token_endpoint,revocation_endpoint,
		install_url,generation,updated_by,created_at_ms,updated_at_ms) VALUES (`+mcpSQLSlots(12)+`)
		ON DUPLICATE KEY UPDATE client_id=VALUES(client_id),secret_ref=VALUES(secret_ref),token_endpoint=VALUES(token_endpoint),
		revocation_endpoint=VALUES(revocation_endpoint),install_url=VALUES(install_url),generation=VALUES(generation),
		updated_by=VALUES(updated_by),updated_at_ms=VALUES(updated_at_ms)`,
		id, audience, issuer, row.ClientID, row.SecretRef, row.TokenEndpoint, mcpNullableString(row.RevocationEndpoint),
		mcpNullableString(row.InstallURL), row.Generation, by, now, now)
	return err
}

func deleteClientApp(ctx context.Context, tx *sql.Tx, audience, issuer string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM oauth_client_apps WHERE audience=? AND issuer=?", audience, issuer)
	return err
}

// The renewal and expiry sweep.

// renewalsDue picks the sign-ins ending soon that are not being left alone,
// longest waiting first, with a limit per authorization server.
func (s mcpStore) renewalsDue(ctx context.Context, now int64) ([]appConnection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT service_id,member FROM (
			SELECT service_id,member,COALESCE(renew_after_ms,0) AS due,grant_expires_at_ms AS grant_end,
				ROW_NUMBER() OVER (PARTITION BY issuer ORDER BY COALESCE(renew_after_ms,0),grant_expires_at_ms,service_id,member) AS place
			FROM mcp_bindings WHERE state='authorized' AND grant_expires_at_ms>? AND grant_expires_at_ms<=?
				AND (renew_after_ms IS NULL OR renew_after_ms<=?) AND updated_at_ms<=?
		) AS candidates WHERE place<=? ORDER BY due,grant_end,service_id,member LIMIT ?`,
		now, now+renewSweepWindow.Milliseconds(), now, now-renewSweepRest.Milliseconds(), renewSweepPerIssuer, renewSweepLimit)
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (appConnection, error) {
		var c appConnection
		return c, row.Scan(&c.ServiceID, &c.Member)
	})
}

// custodyDue lists custody connections whose end date is near, past or unknown
// and that are not being left alone.
func (s mcpStore) custodyDue(ctx context.Context, now int64) ([]mcpBinding, error) {
	rows, err := s.db.QueryContext(ctx, mcpBindingSelect+` WHERE b.credential_ref LIKE 'keytail:%' AND b.state IN ('authorized','expired')
		AND (b.expires_at_ms IS NULL OR b.expires_at_ms<=?) AND (b.renew_after_ms IS NULL OR b.renew_after_ms<=?)
		ORDER BY COALESCE(b.renew_after_ms,0),b.service_id,b.member LIMIT ?`,
		now+custodyRefreshWindow.Milliseconds(), now, renewSweepLimit)
	return mcpRows(rows, err, s.scanBinding)
}

// deadlinesToAnnounce lists working connections inside their notice period (see
// connectExpiring) whose current deadline has not been announced, soonest
// first. A sign-in still in the old column has no deadline (compat: T-27).
func (s mcpStore) deadlinesToAnnounce(ctx context.Context, now int64) ([]mcpBinding, error) {
	const deadline = "COALESCE(v.expires_at_ms,b.expires_at_ms)"
	rows, err := s.db.QueryContext(ctx, mcpBindingSelect+` WHERE b.state='authorized' AND `+deadline+`<=?
		AND (COALESCE(b.connected_at_ms,0)=0 OR `+deadline+`-?<=GREATEST(`+deadline+`-b.connected_at_ms,0) DIV 4)
		AND (b.expiry_notified_ms IS NULL OR b.expiry_notified_ms<>`+deadline+`)
		AND NOT (b.secret_ct IS NOT NULL AND EXISTS (SELECT 1 FROM mcp_services s WHERE s.id=b.service_id AND s.auth_kind='oauth'))
		ORDER BY `+deadline+`,b.service_id,b.member LIMIT ?`, now+connectExpiryNotice.Milliseconds(), now, expiryNoticeLimit)
	return mcpRows(rows, err, s.scanBinding)
}

// markExpiryNotified records the announced deadline; true for the one caller
// that records it first. Bookkeeping: updated_at_ms is left alone.
func (s mcpStore) markExpiryNotified(ctx context.Context, b mcpBinding, deadline int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE mcp_bindings SET expiry_notified_ms=? WHERE service_id=? AND member=? AND updated_at_ms=?
		AND (expiry_notified_ms IS NULL OR expiry_notified_ms<>?)`, deadline, b.ServiceID, b.Member, b.UpdatedAt, deadline)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}
