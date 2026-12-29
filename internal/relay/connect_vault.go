package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// connectVault is where account keys and grants are kept. The deployment picks
// one implementation at startup; callers do not ask which.
type connectVault interface {
	// Use reads what a binding refers to. The caller clears it.
	Use(ctx context.Context, b mcpBinding) (heldSecret, error)
	// Open reads an item that no binding refers to, such as an app secret.
	Open(ctx context.Context, key vaultKey, ref string) (heldSecret, error)
	// Stage prepares a write; it takes effect when Commit runs in the caller's
	// transaction.
	Stage(ctx context.Context, key vaultKey, m vaultMaterial, expectGen int64) (stagedSecret, error)
	// Drop is idempotent.
	Drop(ctx context.Context, key vaultKey, ref string) error
}

type vaultKey struct {
	Scope   string // member | deploy | install
	ScopeID string
	Subject string // the service for a grant, the issuer for an app secret
}

// vaultMaterial is either the fields of a secret or an authorization grant.
type vaultMaterial struct {
	Fields    map[string][]byte
	OAuth     *ext.OAuthMaterial
	ExpiresAt int64 // unix milliseconds, 0 when unknown
	// Item describes a secret: a key with an empty Subject.
	Item *vaultItemMeta
}

// vaultItemMeta is what a member sees of a stored secret. An empty ID stores a
// new one; otherwise the item's value is replaced.
type vaultItemMeta struct {
	ID, Name, TypeKey string
	Labels            vaultLabels
}

type heldSecret struct {
	vaultMaterial
	Generation int64
}

func (h heldSecret) clear() {
	clearFields(h.Fields)
	if h.OAuth != nil {
		clear(h.OAuth.AccessToken)
		clear(h.OAuth.RefreshToken)
		clear(h.OAuth.ClientSecret)
	}
}

func clearFields(fields map[string][]byte) {
	for _, value := range fields {
		clear(value)
	}
}

type stagedSecret struct {
	Ref    string
	Gen    int64
	Commit func(*sql.Tx) error
}

// newConnectVault picks the implementation: an edition that keeps keys itself
// keeps grants too, or offers none. It never falls back to the built-in vault.
func (a *App) newConnectVault() connectVault {
	if a.mcpCredentialVault() == nil {
		return builtinConnectVault{app: a}
	}
	return externalConnectVault{oauth: installedProvider[ext.OAuthVault](a.plugins, nil)}
}

// builtinConnectVault keeps ciphertext bound to its owner and item number.
type builtinConnectVault struct{ app *App }

var _ connectVault = builtinConnectVault{}

func vaultItemAAD(scope, scopeID, id string) string {
	return "vault|" + scope + "|" + scopeID + "|" + id
}

type vaultEnvelope struct {
	Version int               `json:"v"`
	Fields  map[string]string `json:"fields,omitempty"`
	OAuth   *vaultGrant       `json:"oauth,omitempty"`
}

type vaultGrant struct {
	Access        []byte `json:"access,omitempty"`
	Refresh       []byte `json:"refresh,omitempty"`
	ClientSecret  []byte `json:"clientSecret,omitempty"`
	AccessExpires int64  `json:"accessExpiresAt,omitempty"`
	GrantExpires  int64  `json:"grantExpiresAt,omitempty"`
}

func (v builtinConnectVault) seal(aad string, m vaultMaterial) ([]byte, error) {
	if v.app.box == nil {
		return nil, mcpFailure("vault_storage_unconfigured", "")
	}
	envelope := vaultEnvelope{Version: 2}
	if m.OAuth != nil {
		envelope.OAuth = &vaultGrant{Access: m.OAuth.AccessToken, Refresh: m.OAuth.RefreshToken,
			ClientSecret: m.OAuth.ClientSecret, AccessExpires: m.OAuth.AccessExpiresAt, GrantExpires: m.OAuth.GrantExpiresAt}
	} else {
		envelope.Fields = make(map[string]string, len(m.Fields))
		for key, value := range m.Fields {
			envelope.Fields[key] = string(value)
		}
	}
	plain, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	sealed, err := v.app.box.SealBound(aad, string(plain))
	if errors.Is(err, ErrSecretBoxDisabled) {
		return nil, mcpFailure("vault_storage_unconfigured", "")
	}
	return sealed, err
}

func (v builtinConnectVault) open(aad string, ciphertext []byte) (vaultMaterial, error) {
	var out vaultMaterial
	text, ok, legacy := v.app.openMCP(ciphertext, aad)
	if !ok || legacy {
		return out, mcpFailure("vault_key_unavailable", "")
	}
	data := []byte(text)
	defer clear(data)
	var envelope vaultEnvelope
	if json.Unmarshal(data, &envelope) != nil {
		return out, mcpFailure("vault_key_unavailable", "")
	}
	if g := envelope.OAuth; g != nil {
		out.OAuth = &ext.OAuthMaterial{AccessToken: g.Access, RefreshToken: g.Refresh, ClientSecret: g.ClientSecret,
			AccessExpiresAt: g.AccessExpires, GrantExpiresAt: g.GrantExpires}
		return out, nil
	}
	out.Fields = make(map[string][]byte, len(envelope.Fields))
	for key, value := range envelope.Fields {
		out.Fields[key] = []byte(value)
	}
	return out, nil
}

func (v builtinConnectVault) Use(ctx context.Context, b mcpBinding) (heldSecret, error) {
	return v.Open(ctx, vaultKey{Scope: "member", ScopeID: b.Member}, b.ItemID)
}

func (v builtinConnectVault) Open(ctx context.Context, key vaultKey, ref string) (heldSecret, error) {
	row, err := v.app.mcp.store.getVaultItem(ctx, key.Scope, key.ScopeID, ref)
	if errors.Is(err, sql.ErrNoRows) {
		return heldSecret{}, mcpFailure("vault_item_not_found", "")
	}
	if err != nil {
		return heldSecret{}, err
	}
	material, err := v.open(vaultItemAAD(key.Scope, key.ScopeID, ref), row.Ciphertext)
	material.ExpiresAt = row.ExpiresAt.Int64
	return heldSecret{vaultMaterial: material, Generation: row.Generation}, err
}

// Stage only encrypts. A new authorization takes a new number; a renewal
// (expectGen > 0) and a replaced secret keep theirs.
func (v builtinConnectVault) Stage(ctx context.Context, key vaultKey, m vaultMaterial, expectGen int64) (stagedSecret, error) {
	now := mcpNow()
	row := vaultRow{Scope: key.Scope, ScopeID: key.ScopeID, Subject: key.Subject, Generation: expectGen + 1,
		ExpiresAt: sql.NullInt64{Int64: m.ExpiresAt, Valid: m.ExpiresAt != 0}, CreatedAt: now, UpdatedAt: now}
	switch {
	case key.Subject == "":
		if m.Item == nil {
			return stagedSecret{}, mcpFailure("mcp_input_invalid", "name")
		}
		labels, err := json.Marshal(m.Item.Labels)
		if err != nil {
			return stagedSecret{}, err
		}
		row.Kind, row.ID, row.Name, row.TypeKey, row.Labels = "secret", m.Item.ID, m.Item.Name, m.Item.TypeKey, labels
	case key.Scope == "member":
		row.Kind = "grant"
		if m.Item != nil {
			labels, err := json.Marshal(m.Item.Labels)
			if err != nil {
				return stagedSecret{}, err
			}
			row.Name, row.Labels = m.Item.Name, labels
		}
	default:
		row.Kind = "app"
	}
	if key.Subject != "" && expectGen > 0 {
		current, err := v.app.mcp.store.vaultItemBySubject(ctx, key, row.Kind)
		if err != nil {
			return stagedSecret{}, err
		}
		row.ID = current.ID
		// A renewal keeps what the member sees.
		row.Name, row.TypeKey, row.Labels = current.Name, current.TypeKey, current.Labels
	}
	replacing := row.ID != ""
	if !replacing {
		row.ID = newVaultItemID(time.Now())
		row.Generation = 1
	}
	sealed, err := v.seal(vaultItemAAD(key.Scope, key.ScopeID, row.ID), m)
	if err != nil {
		return stagedSecret{}, err
	}
	row.Ciphertext = sealed
	commit := func(tx *sql.Tx) error {
		if replacing {
			return replaceVaultValue(ctx, tx, row, expectGen)
		}
		return insertVaultItem(ctx, tx, row)
	}
	return stagedSecret{Ref: row.ID, Gen: row.Generation, Commit: commit}, nil
}

func (v builtinConnectVault) Drop(ctx context.Context, key vaultKey, ref string) error {
	return v.app.mcp.store.deleteVaultItem(ctx, key.Scope, key.ScopeID, ref)
}

// externalConnectVault keeps grants in the edition's custody. Secrets stay with
// the custody application and are bound by reference, not through here.
type externalConnectVault struct{ oauth ext.OAuthVault }

var _ connectVault = externalConnectVault{}

func (v externalConnectVault) Use(ctx context.Context, b mcpBinding) (heldSecret, error) {
	return v.Open(ctx, vaultKey{Scope: "member", ScopeID: b.Member, Subject: b.ServiceID}, b.ItemID)
}

func (v externalConnectVault) Open(ctx context.Context, key vaultKey, ref string) (heldSecret, error) {
	if v.oauth == nil {
		return heldSecret{}, mcpFailure("connect_method_unavailable", "")
	}
	material, generation, err := v.oauth.UseOAuth(ctx, ext.OAuthVaultKey(key), ref)
	if err != nil {
		return heldSecret{}, err
	}
	return heldSecret{vaultMaterial: vaultMaterial{OAuth: &material, ExpiresAt: material.GrantExpiresAt}, Generation: generation}, nil
}

// Stage writes to the custody first; the caller stores only the reference.
func (v externalConnectVault) Stage(ctx context.Context, key vaultKey, m vaultMaterial, expectGen int64) (stagedSecret, error) {
	if v.oauth == nil || m.OAuth == nil {
		return stagedSecret{}, mcpFailure("connect_method_unavailable", "")
	}
	ref, generation, err := v.oauth.PutOAuth(ctx, ext.OAuthVaultKey(key), *m.OAuth, expectGen)
	if err != nil {
		return stagedSecret{}, err
	}
	return stagedSecret{Ref: ref, Gen: generation, Commit: func(*sql.Tx) error { return nil }}, nil
}

func (v externalConnectVault) Drop(ctx context.Context, key vaultKey, ref string) error {
	if v.oauth == nil {
		return nil
	}
	return v.oauth.DropOAuth(ctx, ext.OAuthVaultKey(key), ref)
}

// sweepLegacyConnectSecrets converts legacy non-OAuth secret_ct rows into
// vault_items without touching OAuth rows or external custodial vaults.
// compat: T-27 (scripts/guards/transitions.md).
func (a *App) sweepLegacyConnectSecrets(ctx context.Context) (legacyConnectSweep, error) {
	return a.sweepLegacyConnectSecretsImpl(ctx)
}
