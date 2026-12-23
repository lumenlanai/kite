package ext

import "context"

// OAuthVault is implemented by an edition's key custody to hold authorization
// grants and app secrets. Without it, an edition that keeps keys elsewhere
// offers no authorization sign-in: nothing falls back to the built-in vault.
type OAuthVault interface {
	// PutOAuth stores m and returns a reference that stays the same across
	// later writes. expectGen is the generation being replaced, 0 for none.
	PutOAuth(ctx context.Context, key OAuthVaultKey, m OAuthMaterial, expectGen int64) (ref string, gen int64, err error)
	UseOAuth(ctx context.Context, key OAuthVaultKey, ref string) (OAuthMaterial, int64, error)
	// DropOAuth is idempotent.
	DropOAuth(ctx context.Context, key OAuthVaultKey, ref string) error
}

// OAuthVaultKey says who a stored item belongs to.
type OAuthVaultKey struct {
	Scope   string // member | deploy | install
	ScopeID string
	Subject string // the service for a grant, the issuer for an app secret
}

// OAuthMaterial is secret: the caller clears it and it is never logged. Times
// are unix milliseconds, 0 when unknown.
type OAuthMaterial struct {
	AccessToken, RefreshToken, ClientSecret []byte
	AccessExpiresAt, GrantExpiresAt         int64
}

// OAuthClientApps supplies apps an edition registered once for everyone.
type OAuthClientApps interface {
	OAuthClientApp(ctx context.Context, issuer string) (OAuthClientApp, bool, error)
}

// OAuthClientApp is one registration. The secret is sent only to these
// endpoints; the caller clears it and it is never logged.
type OAuthClientApp struct {
	ClientID           string
	ClientSecret       []byte
	TokenEndpoint      string
	RevocationEndpoint string // empty when there is none
	InstallURL         string // empty when there is none
	Generation         int64
}
