package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

func init() {
	for _, policy := range []dbpolicy.Table{
		{
			Name: "addon_notify_subscriptions", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
			Retention: "Removed when the plugin is uninstalled or the owner is deleted.",
			Note:      "Stores each owner's subscription to one installed notification plugin, last delivery time and redacted error code.",
			CrossCut: []dbpolicy.CrossRef{
				{File: "addon_store.go", Kind: dbpolicy.CrossMigration, Note: "Remove subscriptions and mark legacy rows in the same transaction as uninstalling a plugin."},
				{File: "mcp_store.go", Kind: dbpolicy.CrossPurge, Note: "Account deletion removes the owner's subscriptions in the same transaction."},
				{File: "connect_release.go", Kind: dbpolicy.CrossMigration, Note: "User disconnect disables the subscription in the binding deletion transaction."},
			},
		},
		{
			Name: "mcp_services", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine,
			Retention: "Removed when withdrawn or when its personal owner is deleted.", Note: "Resolve current service visibility and state on each call.",
			CrossCut: []dbpolicy.CrossRef{
				{File: "addon_store.go", Kind: dbpolicy.CrossRead, Note: "Resolve linked service IDs when loading plugin prefixes or resuming remote plugin preparation."},
				{File: "addon_backfill.go", Kind: dbpolicy.CrossRead, Note: "Read connections that need plugin installation links."},
				{File: "addon_backfill.go", Kind: dbpolicy.CrossMigration, Note: "Link migrated connections and clear dangling plugin references."},
				{File: "notify_channels_http.go", Kind: dbpolicy.CrossMigration, Note: "Subscription writes lock the linked service before the binding and subscription."},
				{File: "connect_release.go", Kind: dbpolicy.CrossRead, Note: "Disconnect locks the linked service before deleting the binding."},
			},
		},
		{Name: "mcp_service_tools", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine, Retention: "Removed on catalog refresh or service withdrawal.", Note: "Read current tool access on each call."},
		{
			Name: "mcp_bindings", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.Secret,
			Retention: "Removed on disconnect, service withdrawal, or account deletion.", Note: "Member credentials are stored as identity-bound ciphertext.",
			CrossCut: []dbpolicy.CrossRef{{File: "addon_store.go", Kind: dbpolicy.CrossRead, Note: "Check the installer's binding state before resuming remote plugin preparation."}},
		},
		{Name: "mcp_oauth_flows", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.Secret, Retention: "Single use, expires in ten minutes. Removed with the service or account.", Note: "Stores encrypted PKCE verifiers."},
		{Name: "oauth_client_apps", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine, Retention: "Removed with the registration or the install it belongs to.", Note: "App registrations; the secret is only a vault reference."},
		{Name: "vault_items", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.Secret, Retention: "Removed by its owner, with the connection or install it serves, or on account deletion.", Note: "Account keys and grants are stored as identity-bound ciphertext.",
			CrossCut: []dbpolicy.CrossRef{{File: "addon_store.go", Kind: dbpolicy.CrossRead, Note: "Check that the installer's referenced key still exists before resuming preparation."}, {File: "addon_notify_backfill.go", Kind: dbpolicy.CrossRead, Note: "Verify the staged notification secret reads back before committing the migrated binding."}}},
		{Name: "mcp_call_counters", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine, Retention: "Swept after two days, on window disable, or when the member is deleted.", Note: "Only configured quota windows are incremented."},
		{Name: "mcp_limit_settings", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine, Retention: "Deployment configuration independent of owner deletion.", Note: "A single versioned row; no row means unlimited."},
		{Name: "skills", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine, Retention: "Removed when withdrawn or when its personal owner is deleted.", Note: "Resolve effective skill state on each read.",
			CrossCut: []dbpolicy.CrossRef{{File: "addon_backfill.go", Kind: dbpolicy.CrossMigration, Note: "Remove plugin guides whose installation no longer exists."}}},
	} {
		dbpolicy.Register(policy)
	}
}

var errBindingStateChanged = errors.New("mcp binding state changed")

type mcpStore struct {
	// externalItems: bindings refer to items the edition keeps.
	externalItems bool
	db            *sql.DB
	addons        *addonStore
}

type mcpAuthConfig struct {
	TrustCerts         string            `json:"trustCerts,omitempty"`
	ServerKey          *ext.OpsServerKey `json:"serverKey,omitempty"`
	TokenHeader        string            `json:"tokenHeader,omitempty"`
	TokenPrefix        string            `json:"tokenPrefix,omitempty"`
	ClientID           string            `json:"clientId,omitempty"`
	AuthorizationURL   string            `json:"authorizationUrl,omitempty"`
	TokenURL           string            `json:"tokenUrl,omitempty"`
	RegistrationURL    string            `json:"registrationUrl,omitempty"`
	Resource           string            `json:"resource,omitempty"`
	OAuthScope         string            `json:"oauthScope,omitempty"`
	ClientAuthMethod   string            `json:"clientAuthMethod,omitempty"`
	RegistrationHash   string            `json:"registrationHash,omitempty"`
	EgressPendingHosts []string          `json:"egressPendingHosts,omitempty"`
	ConfiguredClientID string            `json:"configuredClientId,omitempty"`
	Issuer             string            `json:"issuer,omitempty"`
	IssParameter       bool              `json:"issParameter,omitempty"`
	RevocationURL      string            `json:"revocationUrl,omitempty"`
}

type mcpService struct {
	CatalogID                                                            string
	AddonInstallID                                                       string
	addonHeaders                                                         map[string]string
	addonHosts                                                           []string
	addonSessionKey                                                      string
	Policy                                                               wire.OpsPolicy
	EgressMachineID                                                      string
	label                                                                addon.LocalText
	EgressHosts                                                          []string
	ID, ScopeID, Name, DisplayName, Endpoint, AuthKind, State, CreatedBy string
	Scope                                                                wire.MCPSource
	Auth                                                                 mcpAuthConfig
	ClientSecretCT                                                       []byte
	CatalogNeedsBinding                                                  bool
	CatalogAt, CreatedAt, UpdatedAt                                      int64
}

type mcpCatalogTool struct {
	Name, ExposedName, Title, Description, Access string
	Risk, WriteMode                               string
	InputSchema                                   json.RawMessage
	ReadOnly                                      bool
}

type mcpBinding struct {
	CredentialRef                       string
	ServiceID, Member, State, RevokedBy string
	SecretCT                            []byte
	ExpiresAt                           sql.NullInt64
	RevokedAt, CreatedAt, UpdatedAt     int64
	// Stored is the state in the row; State is what it amounts to once the
	// referenced item is taken into account. Writes compare Stored.
	Stored, MethodID, Recipient, Account, ItemID string
	AuthEpoch, ItemGen, ConnectedAt              int64
	Rejected, ItemExpiresAt                      sql.NullInt64
	// Set for a signed-in account.
	AuthKind, Issuer, ClientID, Scopes string
	RefreshAttempts                    int
	RenewAfter                         int64
}

// version changes whenever the credential behind a binding does: sessions,
// caches and confirmation previews are tied to it.
func (b mcpBinding) version() int64 {
	if b.ItemID == "" {
		return b.UpdatedAt
	}
	hash := fnv.New64a()
	generation := b.ItemGen
	// Every renewal replaces the grant's value; only another authorization
	// makes it another credential.
	if b.AuthKind == "oauth" {
		generation = 0
	}
	_, _ = fmt.Fprintf(hash, "%d|%s|%d", b.AuthEpoch, b.ItemID, generation)
	return int64(hash.Sum64() >> 1)
}

type mcpSkill struct {
	AddonInstallID                                                       string
	ID, ScopeID, Name, Title, Summary, Body, State, CreatedBy, UpdatedBy string
	Scope                                                                wire.MCPSource
	ToolRefs                                                             []string
	Version                                                              int
	CreatedAt, UpdatedAt                                                 int64
}

const mcpServiceColumns = "id,scope,scope_id,name,display_name,endpoint,auth_kind,auth_json,client_secret_ct,state,catalog_at_ms,catalog_needs_binding,created_by,created_at_ms,updated_at_ms,egress_machine_id,egress_hosts,catalog_id,write_mode,read_mode,cost_mode,delete_mode,unrated_mode,addon_install_id"
const mcpToolColumns = "tool_name,exposed_name,title,description,input_schema,read_only,access,risk,write_mode"
const mcpBindingColumns = "service_id,member,state,secret_ct,expires_at_ms,revoked_by,revoked_at_ms,created_at_ms,updated_at_ms,credential_ref"
const mcpSkillColumns = "id,scope,scope_id,name,title,summary,body,tool_refs,state,version,created_by,updated_by,created_at_ms,updated_at_ms,addon_install_id"

func scanMCPService(row interface{ Scan(...any) error }) (mcpService, error) {
	var s mcpService
	var auth, hosts []byte
	var machine, catalog, install sql.NullString
	err := row.Scan(&s.ID, &s.Scope, &s.ScopeID, &s.Name, &s.DisplayName, &s.Endpoint, &s.AuthKind, &auth, &s.ClientSecretCT, &s.State, &s.CatalogAt, &s.CatalogNeedsBinding, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt, &machine, &hosts, &catalog, &s.Policy.Write, &s.Policy.Read, &s.Policy.Cost, &s.Policy.Delete, &s.Policy.Unrated, &install)
	if err == nil {
		err = json.Unmarshal(auth, &s.Auth)
	}
	s.EgressMachineID = machine.String
	s.CatalogID = catalog.String
	s.AddonInstallID = install.String
	if err == nil && len(hosts) != 0 {
		err = json.Unmarshal(hosts, &s.EgressHosts)
	}
	return s, err
}

func scanMCPSkill(row interface{ Scan(...any) error }) (mcpSkill, error) {
	var s mcpSkill
	var refs []byte
	var install sql.NullString
	err := row.Scan(&s.ID, &s.Scope, &s.ScopeID, &s.Name, &s.Title, &s.Summary, &s.Body, &refs, &s.State, &s.Version, &s.CreatedBy, &s.UpdatedBy, &s.CreatedAt, &s.UpdatedAt, &install)
	s.AddonInstallID = install.String
	if err == nil {
		err = json.Unmarshal(refs, &s.ToolRefs)
	}
	return s, err
}

func mcpRows[T any](rows *sql.Rows, err error, scan func(interface{ Scan(...any) error }) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]T, 0)
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func mcpDuplicate(err error) bool {
	var duplicate *mysql.MySQLError
	return errors.As(err, &duplicate) && duplicate.Number == 1062
}

func mcpSQLSlots(n int) string {
	return strings.Repeat("?,", n-1) + "?"
}

func (s mcpStore) getService(ctx context.Context, id string) (mcpService, error) {
	return scanMCPService(s.db.QueryRowContext(ctx, "SELECT "+mcpServiceColumns+" FROM mcp_services WHERE id=?", id))
}

func (s mcpStore) bindingCount(ctx context.Context, id string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings WHERE service_id=?", id).Scan(&count)
	return count, err
}

func (s mcpStore) listServices(ctx context.Context, scope wire.MCPSource, scopeID string, visibleIDs []string, team string) ([]mcpService, error) {
	where, args := mcpScopeWhere(scope, scopeID, visibleIDs, team)
	rows, err := s.db.QueryContext(ctx, "SELECT "+mcpServiceColumns+" FROM mcp_services WHERE "+where+" ORDER BY name,id", args...)
	return mcpRows(rows, err, scanMCPService)
}

func (s mcpStore) findServicesNamed(ctx context.Context, name string, teamIDs []string) ([]mcpService, error) {
	query := "SELECT id,scope,scope_id,name,display_name,state FROM mcp_services WHERE scope='team' AND name=?"
	args := []any{name}
	if len(teamIDs) > 0 {
		query += " AND scope_id IN (" + mcpSQLSlots(len(teamIDs)) + ")"
		for _, id := range teamIDs {
			args = append(args, id)
		}
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY scope_id,id", args...)
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (mcpService, error) {
		var service mcpService
		err := row.Scan(&service.ID, &service.Scope, &service.ScopeID, &service.Name, &service.DisplayName, &service.State)
		return service, err
	})
}

// Plugin-provided IDs supplement the exact personal scope. The scope guard
// prevents one edition's policy from selecting another person's private rows.
func mcpScopeWhere(scope wire.MCPSource, scopeID string, visibleIDs []string, team string) (string, []any) {
	args := []any{scope, scopeID}
	where := "(scope=? AND scope_id=?)"
	if len(visibleIDs) > 0 {
		where += " OR (scope IN ('org','team') AND id IN (" + mcpSQLSlots(len(visibleIDs)) + "))"
		for _, id := range visibleIDs {
			args = append(args, id)
		}
	}
	if team != "" {
		where += " OR (scope='team' AND scope_id=?)"
		args = append(args, team)
	}
	return where, args
}

func (s mcpStore) nameVisibleConflict(ctx context.Context, scope wire.MCPSource, scopeID, name string, visibleIDs []string) (mcpService, error) {
	if scope != "team" {
		visibleIDs = nil
	}
	where, args := mcpScopeWhere(scope, scopeID, visibleIDs, "")
	return scanMCPService(s.db.QueryRowContext(ctx, "SELECT "+mcpServiceColumns+
		" FROM mcp_services WHERE name=? AND ("+where+") AND scope IN (?,'org') ORDER BY scope=? DESC LIMIT 1",
		append(append([]any{name}, args...), scope, scope)...))
}

func (s mcpStore) createService(ctx context.Context, v mcpService, tools []mcpCatalogTool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		return insertMCPService(ctx, tx, v, tools)
	})
}

func insertMCPService(ctx context.Context, tx *sql.Tx, v mcpService, tools []mcpCatalogTool) error {
	auth, err := json.Marshal(v.Auth)
	if err != nil {
		return err
	}
	hosts, err := mcpEgressHostsValue(v.EgressHosts)
	if err != nil {
		return err
	}
	if v.Policy == (wire.OpsPolicy{}) {
		v.Policy = defaultOpsPolicy()
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO mcp_services ("+mcpServiceColumns+") VALUES ("+mcpSQLSlots(24)+")",
		v.ID, v.Scope, v.ScopeID, v.Name, v.DisplayName, v.Endpoint, v.AuthKind, auth, v.ClientSecretCT, v.State, v.CatalogAt, v.CatalogNeedsBinding, v.CreatedBy, v.CreatedAt, v.UpdatedAt,
		mcpNullableString(v.EgressMachineID), hosts, mcpNullableString(v.CatalogID), v.Policy.Write, v.Policy.Read, v.Policy.Cost, v.Policy.Delete, v.Policy.Unrated, mcpNullableString(v.AddonInstallID))
	if err != nil {
		return err
	}
	return writeMCPCatalog(ctx, tx, v.ID, tools)
}

func mcpNullableString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

func mcpEgressHostsValue(hosts []string) ([]byte, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	return json.Marshal(hosts)
}

// setEgress installs the checked catalog, credentials and destination set
// together. The service version prevents publishing a stale inspection.
func (s mcpStore) setEgress(ctx context.Context, v mcpService, patch MCPServicePatch, tools []mcpCatalogTool, moved bool) error {
	auth, err := json.Marshal(v.Auth)
	if err != nil {
		return err
	}
	hosts, err := mcpEgressHostsValue(v.EgressHosts)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE mcp_services SET egress_machine_id=?,egress_hosts=?,auth_json=?,
			client_secret_ct=?,catalog_needs_binding=?,catalog_at_ms=?,
			display_name=COALESCE(?,display_name),state=COALESCE(?,state),
			updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE id=? AND updated_at_ms=? AND scope='user' AND scope_id=?`,
			mcpNullableString(v.EgressMachineID), hosts, auth, v.ClientSecretCT, v.CatalogNeedsBinding, v.CatalogAt,
			patch.DisplayName, patch.State, mcpNow(), v.ID, v.UpdatedAt, v.ScopeID)
		if err := mcpRequireWrite(result, err); err != nil {
			return err
		}
		if moved {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_bindings WHERE service_id=? AND member=?`, v.ID, v.ScopeID); err != nil {
				return err
			}
			if err := s.deleteMemberOAuthFlow(ctx, tx, v.ID, v.ScopeID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_service_tools WHERE service_id=?`, v.ID); err != nil {
			return err
		}
		return writeMCPCatalog(ctx, tx, v.ID, tools)
	})
}

func (s mcpStore) lockServiceVersion(ctx context.Context, tx *sql.Tx, service mcpService) error {
	var version int64
	if err := tx.QueryRowContext(ctx, `SELECT updated_at_ms FROM mcp_services WHERE id=? FOR UPDATE`, service.ID).Scan(&version); err != nil {
		return err
	}
	if version != service.UpdatedAt {
		return errBindingStateChanged
	}
	return nil
}

func (s mcpStore) updateService(ctx context.Context, v mcpService, patch MCPServicePatch) error {
	auth, err := json.Marshal(v.Auth)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE mcp_services SET display_name=COALESCE(?,display_name),state=COALESCE(?,state),
			client_secret_ct=IF(?, ?, client_secret_ct),auth_json=IF(?, ?, auth_json),updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE id=? AND updated_at_ms=?`,
			patch.DisplayName, patch.State, patch.OAuthClientSecret != nil, v.ClientSecretCT, patch.OAuthClientSecret != nil || patch.TrustCerts != nil, auth,
			time.Now().UnixMilli(), v.ID, v.UpdatedAt)
		if err := mcpRequireWrite(result, err); err != nil {
			return err
		}
		return s.setTools(ctx, tx, v.ID, patch.Tools)
	})
}

func lockOpsPolicyService(ctx context.Context, tx *sql.Tx, svc mcpService) (mcpService, error) {
	current, err := scanMCPService(tx.QueryRowContext(ctx, "SELECT "+mcpServiceColumns+" FROM mcp_services WHERE id=? FOR UPDATE", svc.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return current, mcpFailure("mcp_service_not_found", "")
	}
	if err == nil && (current.Scope != svc.Scope || current.ScopeID != svc.ScopeID || current.CatalogID != svc.CatalogID) {
		err = mcpFailure("ops_preview_stale", "")
	}
	return current, err
}

func updateMCPServicePolicy(ctx context.Context, tx *sql.Tx, id string, policy wire.OpsPolicy) error {
	result, err := tx.ExecContext(ctx, `UPDATE mcp_services SET read_mode=?,write_mode=?,cost_mode=?,delete_mode=?,unrated_mode=?,
		updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE id=?`,
		policy.Read, policy.Write, policy.Cost, policy.Delete, policy.Unrated, mcpNow(), id)
	return mcpRequireWrite(result, err)
}

func deleteService(ctx context.Context, tx *sql.Tx, id string, expected int64) error {
	result, err := tx.ExecContext(ctx, "DELETE FROM mcp_services WHERE id=? AND (?=0 OR updated_at_ms=?)", id, expected, expected)
	return mcpRequireWrite(result, err)
}

func scanMCPCatalogTool(row interface{ Scan(...any) error }) (mcpCatalogTool, error) {
	var tool mcpCatalogTool
	var risk, writeMode sql.NullString
	err := row.Scan(&tool.Name, &tool.ExposedName, &tool.Title, &tool.Description, &tool.InputSchema, &tool.ReadOnly, &tool.Access, &risk, &writeMode)
	tool.Risk, tool.WriteMode = risk.String, writeMode.String
	return tool, err
}

func (s mcpStore) listTools(ctx context.Context, serviceID string) ([]mcpCatalogTool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+mcpToolColumns+" FROM mcp_service_tools WHERE service_id=? ORDER BY exposed_name", serviceID)
	return mcpRows(rows, err, scanMCPCatalogTool)
}

func writeMCPCatalog(ctx context.Context, tx *sql.Tx, id string, tools []mcpCatalogTool) error {
	for _, tool := range tools {
		risk := mcpNullableString(tool.Risk)
		if tool.Risk == "unrated" {
			// The catalog represents unrated tools with NULL risk and read_only=false.
			risk, tool.ReadOnly = sql.NullString{}, false
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO mcp_service_tools (service_id,"+mcpToolColumns+") VALUES ("+mcpSQLSlots(10)+")",
			id, tool.Name, tool.ExposedName, tool.Title, tool.Description, []byte(tool.InputSchema), tool.ReadOnly, tool.Access,
			risk, mcpNullableString(tool.WriteMode)); err != nil {
			return err
		}
	}
	return nil
}

func (s mcpStore) replaceCatalog(ctx context.Context, v mcpService, incoming []mcpCatalogTool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		result, err := tx.ExecContext(ctx, "UPDATE mcp_services SET catalog_at_ms=?,catalog_needs_binding=FALSE,updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE id=? AND updated_at_ms=?",
			now, now, v.ID, v.UpdatedAt)
		if err := mcpRequireWrite(result, err); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+mcpToolColumns+" FROM mcp_service_tools WHERE service_id=?", v.ID)
		stored, err := mcpRows(rows, err, scanMCPCatalogTool)
		if err != nil {
			return err
		}
		byName := make(map[string]mcpCatalogTool, len(stored))
		for _, tool := range stored {
			byName[tool.Name] = tool
		}
		for i := range incoming {
			if old, ok := byName[incoming[i].Name]; ok {
				incoming[i].Access = old.Access
				incoming[i].ReadOnly = old.ReadOnly
				incoming[i].ExposedName = old.ExposedName
				incoming[i].Risk = old.Risk
				incoming[i].WriteMode = old.WriteMode
			}
		}
		if err := assignExposedNames(v.Name, incoming, byName); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_service_tools WHERE service_id=?", v.ID); err != nil {
			return err
		}
		return writeMCPCatalog(ctx, tx, v.ID, incoming)
	})
}

func (s mcpStore) setTools(ctx context.Context, tx *sql.Tx, id string, tools []MCPToolInput) error {
	if len(tools) != 0 {
		var install sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT addon_install_id FROM mcp_services WHERE id=? FOR UPDATE", id).Scan(&install); err != nil {
			return err
		}
		if install.Valid {
			return addonProblem{Code: "mcp_service_managed_by_plugin", Use: "kite_set_plugin_state"}
		}
	}
	for _, tool := range tools {
		if _, err := tx.ExecContext(ctx, "UPDATE mcp_service_tools SET access=?,read_only=? WHERE service_id=? AND tool_name=?",
			tool.Access, tool.ReadOnly, id, tool.Name); err != nil {
			return err
		}
	}
	return nil
}

func (s mcpStore) scanBinding(row interface{ Scan(...any) error }) (mcpBinding, error) {
	var b mcpBinding
	var ref, method, raw, recipient, account, item sql.NullString
	var connected, generation, renewAfter sql.NullInt64
	var kind, issuer, client, scopes sql.NullString
	err := row.Scan(&b.ServiceID, &b.Member, &b.State, &b.SecretCT, &b.ExpiresAt, &b.RevokedBy, &b.RevokedAt, &b.CreatedAt, &b.UpdatedAt, &ref,
		&method, &b.AuthEpoch, &raw, &b.Rejected, &recipient, &account, &connected, &item, &generation, &b.ItemExpiresAt,
		&kind, &issuer, &client, &scopes, &b.RefreshAttempts, &renewAfter)
	b.AuthKind, b.Issuer, b.ClientID, b.Scopes, b.RenewAfter = kind.String, issuer.String, client.String, scopes.String, renewAfter.Int64
	b.CredentialRef, b.MethodID, b.Recipient, b.Account = ref.String, method.String, recipient.String, account.String
	b.ConnectedAt, b.ItemID, b.ItemGen, b.Stored = connected.Int64, item.String, generation.Int64, b.State
	// The edition's custody holds the item a reference names, not this database.
	if b.ItemID == "" && s.externalItems && len(b.SecretCT) == 0 && b.CredentialRef == "" {
		b.ItemID = raw.String
	}
	b.settle(mcpNow())
	return b, err
}

// settle derives the state: a reference to nothing is no connection, and a
// refused or expired item needs connecting again.
func (b *mcpBinding) settle(now int64) {
	if b.Stored != "authorized" || len(b.SecretCT) != 0 || b.CredentialRef != "" {
		return
	}
	switch {
	case b.ItemID == "":
		b.State = ""
	case b.Rejected.Valid && b.Rejected.Int64 == b.ItemGen,
		b.ItemExpiresAt.Valid && b.ItemExpiresAt.Int64 <= now:
		b.State = "expired"
	}
}

func (s mcpStore) getBinding(ctx context.Context, id, member string) (mcpBinding, error) {
	return s.scanBinding(s.db.QueryRowContext(ctx, mcpBindingSelect+" WHERE b.service_id=? AND b.member=?", id, member))
}

func (s mcpStore) listBindings(ctx context.Context, serviceID string, members []string) ([]mcpBinding, error) {
	args := make([]any, 1, len(members)+1)
	args[0] = serviceID
	for _, member := range members {
		args = append(args, member)
	}
	rows, err := s.db.QueryContext(ctx, mcpBindingSelect+" WHERE b.service_id=? AND b.member IN ("+mcpSQLSlots(len(members))+")", args...)
	return mcpRows(rows, err, s.scanBinding)
}

// bindingForUpdate locks the connection alone. Locking the item it refers to as
// well would let two plugins that exchange their keys wait for each other.
func (s mcpStore) bindingForUpdate(ctx context.Context, tx *sql.Tx, id, member string) (mcpBinding, error) {
	return s.scanBinding(tx.QueryRowContext(ctx, mcpBindingSelect+" WHERE b.service_id=? AND b.member=? FOR UPDATE OF b", id, member))
}

func (s mcpStore) deleteMemberOAuthFlow(ctx context.Context, tx *sql.Tx, id, member string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM mcp_oauth_flows WHERE service_id=? AND member=?", id, member)
	return err
}

func (s mcpStore) insertBinding(ctx context.Context, q mcpSQLWriter, v mcpBinding) error {
	_, err := q.ExecContext(ctx, "INSERT INTO mcp_bindings ("+mcpBindingColumns+") VALUES (?,?,?,?,?,?,?,?,?,?)",
		v.ServiceID, v.Member, v.State, v.SecretCT, v.ExpiresAt, v.RevokedBy, v.RevokedAt, v.CreatedAt, v.UpdatedAt, mcpNullableString(v.CredentialRef))
	if mcpDuplicate(err) {
		return errBindingStateChanged
	}
	return err
}

func (s mcpStore) transitionBinding(ctx context.Context, q mcpSQLWriter, b mcpBinding, from []string, to string, ct []byte, expires sql.NullInt64) error {
	return s.transitionBindingCredential(ctx, q, b, from, to, ct, expires, "")
}

func (s mcpStore) transitionBindingCredential(ctx context.Context, q mcpSQLWriter, b mcpBinding, from []string, to string, ct []byte, expires sql.NullInt64, ref string) error {
	if len(from) == 0 || slices.Contains(from, "revoked") {
		return errBindingStateChanged
	}
	args := []any{to, ct, expires, mcpNullableString(ref), time.Now().UnixMilli(), b.ServiceID, b.Member, b.UpdatedAt}
	for _, state := range from {
		args = append(args, state)
	}
	result, err := q.ExecContext(ctx, `UPDATE mcp_bindings SET state=?,secret_ct=?,expires_at_ms=?,credential_ref=?,vault_item_id=NULL,rejected_generation=NULL,updated_at_ms=GREATEST(updated_at_ms+1,?)
		WHERE service_id=? AND member=? AND updated_at_ms=? AND state IN (`+mcpSQLSlots(len(from))+")", args...)
	return mcpRequireWrite(result, err)
}

// setCustodyExpiry records the end date custody reports without changing the
// connection's version, and lets the new date be announced again.
func (s mcpStore) setCustodyExpiry(ctx context.Context, q mcpSQLWriter, b mcpBinding, expires sql.NullInt64) error {
	result, err := q.ExecContext(ctx, `UPDATE mcp_bindings SET expires_at_ms=?,expiry_notified_ms=NULL,renew_after_ms=NULL
		WHERE service_id=? AND member=? AND updated_at_ms=?`, expires, b.ServiceID, b.Member, b.UpdatedAt)
	return mcpRequireWrite(result, err)
}

func (s mcpStore) upsertRevoked(ctx context.Context, q mcpSQLWriter, id, member, by string) error {
	now := time.Now().UnixMilli()
	_, err := q.ExecContext(ctx, `INSERT INTO mcp_bindings (service_id,member,state,revoked_by,revoked_at_ms,created_at_ms,updated_at_ms)
			VALUES (?,?,'revoked',?,?,?,?) ON DUPLICATE KEY UPDATE state='revoked',secret_ct=NULL,credential_ref=NULL,expires_at_ms=NULL,vault_item_id=NULL,rejected_generation=NULL,auth_epoch=auth_epoch+1,
			revoked_by=VALUES(revoked_by),revoked_at_ms=VALUES(revoked_at_ms),updated_at_ms=GREATEST(updated_at_ms+1,VALUES(updated_at_ms))`,
		id, member, by, now, now, now)
	return err
}

func (s mcpStore) deleteRevoked(ctx context.Context, id, member string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM mcp_bindings WHERE service_id=? AND member=? AND state='revoked'", id, member)
		if err := mcpRequireWrite(result, err); err != nil {
			if errors.Is(err, errBindingStateChanged) {
				return nil
			}
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM mcp_oauth_flows WHERE service_id=? AND member=?", id, member)
		return err
	})
}

func (s mcpStore) deleteBinding(ctx context.Context, q mcpSQLWriter, v mcpBinding, from []string) error {
	if len(from) == 0 || slices.Contains(from, "revoked") {
		return errBindingStateChanged
	}
	args := []any{v.ServiceID, v.Member, v.UpdatedAt}
	for _, state := range from {
		args = append(args, state)
	}
	result, err := q.ExecContext(ctx, "DELETE FROM mcp_bindings WHERE service_id=? AND member=? AND updated_at_ms=? AND state IN ("+mcpSQLSlots(len(from))+")", args...)
	return mcpRequireWrite(result, err)
}

type mcpSQLWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func mcpRequireWrite(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errBindingStateChanged
	}
	return nil
}

func (s mcpStore) transaction(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s mcpStore) getSkill(ctx context.Context, id string) (mcpSkill, error) {
	return scanMCPSkill(s.db.QueryRowContext(ctx, "SELECT "+mcpSkillColumns+" FROM skills WHERE id=?", id))
}

func (s mcpStore) getSkillNamed(ctx context.Context, scope wire.MCPSource, scopeID, name string) (mcpSkill, error) {
	return scanMCPSkill(s.db.QueryRowContext(ctx, "SELECT "+mcpSkillColumns+" FROM skills WHERE scope=? AND scope_id=? AND name=?", scope, scopeID, name))
}

func (s mcpStore) listSkills(ctx context.Context, scope wire.MCPSource, scopeID string, visibleIDs []string, team string) ([]mcpSkill, error) {
	where, args := mcpScopeWhere(scope, scopeID, visibleIDs, team)
	rows, err := s.db.QueryContext(ctx, "SELECT "+mcpSkillColumns+" FROM skills WHERE "+where+" ORDER BY name,id", args...)
	return mcpRows(rows, err, scanMCPSkill)
}

func (s mcpStore) createSkill(ctx context.Context, v mcpSkill) error {
	return insertMCPSkill(ctx, s.db, v)
}

func insertMCPSkill(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, v mcpSkill) error {
	refs, err := json.Marshal(v.ToolRefs)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO skills ("+mcpSkillColumns+") VALUES ("+mcpSQLSlots(15)+")",
		v.ID, v.Scope, v.ScopeID, v.Name, v.Title, v.Summary, v.Body, refs, v.State, v.Version, v.CreatedBy, v.UpdatedBy, v.CreatedAt, v.UpdatedAt, mcpNullableString(v.AddonInstallID))
	return err
}

func (s mcpStore) updateSkill(ctx context.Context, v mcpSkill) error {
	refs, err := json.Marshal(v.ToolRefs)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE skills SET title=?,summary=?,body=?,tool_refs=?,state=?,version=version+1,updated_by=?,updated_at_ms=?
		WHERE id=? AND version=?`, v.Title, v.Summary, v.Body, refs, v.State, v.UpdatedBy, time.Now().UnixMilli(), v.ID, v.Version)
	return mcpRequireWrite(result, err)
}

func (s mcpStore) deleteSkill(ctx context.Context, id string, expected int) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM skills WHERE id=? AND (?=0 OR version=?)", id, expected, expected)
	return mcpRequireWrite(result, err)
}

// lockOwnerRows takes everything purgeOwner deletes in the order every other
// transaction takes it, so none of them waits for the other.
func lockOwnerRows(ctx context.Context, tx *sql.Tx, owner string, installs []addonInstall) error {
	audiences, args := "''", make([]any, len(installs))
	for i, install := range installs {
		args[i] = install.ID
	}
	if len(args) > 0 {
		audiences = mcpSQLSlots(len(args))
	}
	for _, step := range []struct {
		query string
		args  []any
	}{
		{"SELECT id FROM mcp_services WHERE scope='user' AND scope_id=? ORDER BY id FOR UPDATE", []any{owner}},
		{"SELECT service_id FROM mcp_bindings WHERE member=? ORDER BY service_id FOR UPDATE", []any{owner}},
		{"SELECT state FROM mcp_oauth_flows WHERE member=? ORDER BY state FOR UPDATE", []any{owner}},
		{"SELECT id FROM oauth_client_apps WHERE audience IN (" + audiences + ") ORDER BY id FOR UPDATE", args},
		{addonOwnerTargetsLock, []any{owner}},
		{"SELECT ext FROM addon_file_handler_prefs WHERE owner=? ORDER BY ext FOR UPDATE", []any{owner}},
		{"SELECT id FROM vault_items WHERE scope='member' AND scope_id=? OR scope='install' AND scope_id IN (" + audiences + ") ORDER BY id FOR UPDATE",
			append([]any{owner}, args...)},
		{"SELECT install_id FROM addon_notify_subscriptions WHERE owner=? ORDER BY install_id FOR UPDATE", []any{owner}},
		{"SELECT id FROM notify_outbound_channel WHERE owner=? ORDER BY id FOR UPDATE", []any{owner}},
	} {
		rows, err := tx.QueryContext(ctx, step.query, step.args...)
		if _, err = mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
			var id string
			return id, row.Scan(&id)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s mcpStore) purgeOwner(ctx context.Context, owner string) error {
	var addons []addonInstall
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if s.addons != nil {
			var err error
			addons, err = deleteOwnerAddonInstalls(ctx, tx, owner)
			if err != nil {
				return err
			}
		}
		if err := lockOwnerRows(ctx, tx, owner, addons); err != nil {
			return err
		}
		for _, install := range addons {
			for _, query := range []string{
				"DELETE FROM oauth_client_apps WHERE audience=?",
				"DELETE FROM vault_items WHERE scope='install' AND scope_id=?",
			} {
				if _, err := tx.ExecContext(ctx, query, install.ID); err != nil {
					return err
				}
			}
		}
		for _, query := range []string{
			"DELETE FROM mcp_call_counters WHERE member=?",
			"DELETE FROM mcp_oauth_flows WHERE member=?",
			"DELETE FROM mcp_bindings WHERE member=?",
			"DELETE FROM vault_items WHERE scope='member' AND scope_id=?",
			"DELETE FROM mcp_services WHERE scope='user' AND scope_id=?",
			"DELETE FROM skills WHERE scope='user' AND scope_id=?",
			"DELETE FROM addon_notify_subscriptions WHERE owner=?",
			"DELETE FROM notify_outbound_channel WHERE owner=?",
		} {
			if _, err := tx.ExecContext(ctx, query, owner); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		for _, install := range addons {
			s.addons.release(addonPrefixKey{scope: install.Scope, scopeID: owner, prefix: install.ToolPrefix}, install.ID)
		}
	}
	return err
}

func (s mcpStore) serviceForAddon(ctx context.Context, install string) (mcpService, error) {
	return scanMCPService(s.db.QueryRowContext(ctx, "SELECT "+mcpServiceColumns+
		" FROM mcp_services WHERE addon_install_id=?", install))
}

func (s mcpStore) servicesByInstall(ctx context.Context, scope wire.MCPSource, scopeID string) (map[string]mcpService, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+mcpServiceColumns+
		" FROM mcp_services WHERE scope=? AND scope_id=? AND addon_install_id IS NOT NULL ORDER BY id", scope, scopeID)
	services, err := mcpRows(rows, err, scanMCPService)
	if err != nil {
		return nil, err
	}
	out := make(map[string]mcpService, len(services))
	for _, service := range services {
		out[service.AddonInstallID] = service
	}
	return out, nil
}

func (s mcpStore) serviceScopeNameID(ctx context.Context, scope wire.MCPSource, scopeID, name string) string {
	var id string
	_ = s.db.QueryRowContext(ctx, `SELECT id FROM mcp_services WHERE scope=? AND scope_id=? AND name=?`,
		scope, scopeID, name).Scan(&id)
	return id
}

func setAddonLinkedState(ctx context.Context, tx *sql.Tx, service, install, state string) error {
	now := mcpNow()
	if _, err := tx.ExecContext(ctx, "UPDATE mcp_services SET state=?,updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE id=?",
		state, now, service); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE skills SET state=?,updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE addon_install_id=?",
		state, now, install)
	return err
}

// testHookAddonCatalogWritten runs only in tests: it pauses a preparation
// transaction after the child catalog rows are written, before the service row
// is updated.
var testHookAddonCatalogWritten func()

func replaceAddonCatalog(ctx context.Context, tx *sql.Tx, serviceID, installID, state string, tools []mcpCatalogTool) error {
	if err := lockServiceRow(ctx, tx, serviceID); err != nil {
		return err
	}
	// An empty DELETE would take the supremum gap lock under REPEATABLE READ
	// and deadlock with another service's catalog insert. The parent row is
	// already locked, so deciding whether to delete is race-free. Callers in
	// the same transaction must not do a plain non-locking SELECT before
	// entering replaceAddonCatalog: the parent row lock must come first.
	var found int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM mcp_service_tools WHERE service_id=? LIMIT 1", serviceID).Scan(&found)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_service_tools WHERE service_id=?", serviceID); err != nil {
			return err
		}
	}
	if err := writeMCPCatalog(ctx, tx, serviceID, tools); err != nil {
		return err
	}
	if testHookAddonCatalogWritten != nil {
		testHookAddonCatalogWritten()
	}
	return setAddonLinkedState(ctx, tx, serviceID, installID, state)
}

func replaceAddonSkill(ctx context.Context, tx *sql.Tx, install addonInstall, service mcpService, candidate addonCandidate, state string) error {
	if candidate.Skill == "" {
		_, err := tx.ExecContext(ctx, "DELETE FROM skills WHERE addon_install_id=?", install.ID)
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE skills SET body=?,title=?,summary=?,version=version+1 WHERE addon_install_id=?",
		candidate.Skill, service.DisplayName, candidate.Manifest.Description, install.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 0 {
		return err
	}
	return insertMCPSkill(ctx, tx, mcpSkill{
		ID: "skill_" + newOpsID(time.Now())[3:], Name: install.Name, AddonInstallID: install.ID, Scope: install.Scope, ScopeID: install.ScopeID,
		Title: service.DisplayName, Summary: candidate.Manifest.Description, Body: candidate.Skill, ToolRefs: []string{},
		State: state, Version: 1, CreatedBy: install.InstalledBy, UpdatedBy: install.InstalledBy,
		CreatedAt: install.UpdatedAtMS, UpdatedAt: install.UpdatedAtMS,
	})
}
func updateAddonServiceManifest(ctx context.Context, tx *sql.Tx, service mcpService) error {
	auth, err := json.Marshal(service.Auth)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE mcp_services SET name=?,display_name=?,endpoint=?,auth_kind=?,auth_json=?,catalog_id=?
		WHERE id=? AND addon_install_id=?`, service.Name, service.DisplayName, service.Endpoint, service.AuthKind, auth,
		mcpNullableString(service.CatalogID), service.ID, service.AddonInstallID)
	return err
}
func lockAddonService(ctx context.Context, tx *sql.Tx, id, install string) error {
	return tx.QueryRowContext(ctx, "SELECT id FROM mcp_services WHERE id=? AND addon_install_id=? FOR UPDATE",
		id, install).Scan(&id)
}

func deleteAddonService(ctx context.Context, tx *sql.Tx, serviceID, installID string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM skills WHERE addon_install_id=?", installID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mcp_services WHERE id=? AND addon_install_id=?", serviceID, installID); err != nil {
		return err
	}
	return deleteConnectData(ctx, tx, serviceID, installID)
}
