package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/ext"
)

// connectVault is where account keys and grants are kept. The deployment picks
// one implementation at startup; callers do not ask which.
type connectVault interface {
	// Use reads what a binding refers to. The caller clears it.
	Use(ctx context.Context, b mcpBinding) (heldSecret, error)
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
}

type heldSecret struct {
	vaultMaterial
	Generation int64
}

type stagedSecret struct {
	Ref    string
	Gen    int64
	Commit func(*sql.Tx) error
}

// unsupportedConnectVault refuses every operation. Nothing calls it yet.
type unsupportedConnectVault struct{}

var _ connectVault = unsupportedConnectVault{}

func (unsupportedConnectVault) Use(context.Context, mcpBinding) (heldSecret, error) {
	return heldSecret{}, mcpFailure("connect_method_unavailable", "")
}

func (unsupportedConnectVault) Stage(context.Context, vaultKey, vaultMaterial, int64) (stagedSecret, error) {
	return stagedSecret{}, mcpFailure("connect_method_unavailable", "")
}

func (unsupportedConnectVault) Drop(context.Context, vaultKey, string) error {
	return mcpFailure("connect_method_unavailable", "")
}
