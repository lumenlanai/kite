package relay

import (
	"context"
	"database/sql"
)

// Storage for authorizations in progress and for the connections they produce.
// A member has at most one flow per service.

const (
	flowExchanging = "exchanging" // the code is being exchanged
	flowDone       = "done"
	flowCanceled   = "canceled"
	flowFailed     = "failed"
	flowScopeShort = "scope_short"
	flowTimeout    = "timeout" // derived from the time, never stored

	// Recorded on flows that ended because the connection did; not shown.
	flowEndedByDisconnect = "disconnected"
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
