package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
)

// officialAudience is the registration shared by official and built-in plugins.
const officialAudience = "official"

func officialAddon(install addonInstall) bool {
	return install.Source == "official" || install.Source == "builtin"
}

// clientAppKey is where a registered app's secret is kept: the deployment's for
// the official registration, the install's own for any other.
func clientAppKey(audience, issuer string) vaultKey {
	if audience == officialAudience {
		return vaultKey{Scope: "deploy", ScopeID: officialAudience, Subject: issuer}
	}
	return vaultKey{Scope: "install", ScopeID: audience, Subject: issuer}
}

// sharesApp is the one judgment of whose registration a sign-in method uses.
// Official and built-in plugins share one where the manifest names the
// endpoints. Where they are learned from the service, every install registers
// for itself: an account service keeps one grant per user, client and audience,
// so a shared client would let one plugin's sign-in end another's.
func sharesApp(install addonInstall, method addon.ConnectMethod) bool {
	return officialAddon(install) && (method.OAuth == nil || !method.OAuth.Discover)
}

// clientAppFor finds the app install may use with issuer for method: the one
// the edition or the deployment registered for official plugins, or the one
// registered for this install alone. Where the manifest declares the endpoints, they have to
// be the ones registered. No match is connect_app_required. The caller clears
// ClientSecret and sends it only to the returned endpoints.
func (a *App) clientAppFor(ctx context.Context, issuer string, install addonInstall, signIn addon.ConnectMethod) (ext.OAuthClientApp, error) {
	var none ext.OAuthClientApp
	manifest, err := install.manifest()
	if err != nil {
		return none, err
	}
	required := mcpFailure("connect_app_required", "")
	declared, matched := false, func(app ext.OAuthClientApp) bool {
		for _, method := range manifest.ConnectMethods() {
			o := method.OAuth
			if o == nil || o.Discover || o.Issuer != issuer || o.TokenEndpoint != app.TokenEndpoint {
				continue
			}
			revocation := ""
			if o.Revocation != nil {
				revocation = o.Revocation.URL
			}
			if revocation == app.RevocationEndpoint {
				return true
			}
		}
		return false
	}
	for _, method := range manifest.ConnectMethods() {
		declared = declared || method.OAuth != nil && !method.OAuth.Discover && method.OAuth.Issuer == issuer
	}
	audience := appAudience(install, signIn)
	if sharesApp(install, signIn) {
		if apps := installedProvider[ext.OAuthClientApps](a.plugins, nil); apps != nil {
			app, found, err := apps.OAuthClientApp(ctx, issuer)
			if err != nil {
				return none, err
			}
			if found {
				if declared && !matched(app) {
					clear(app.ClientSecret)
					return none, required
				}
				return app, nil
			}
		}
	}
	row, err := a.mcp.store.clientAppRow(ctx, audience, issuer)
	if errors.Is(err, sql.ErrNoRows) {
		return none, required
	}
	if err != nil {
		return none, err
	}
	app := ext.OAuthClientApp{ClientID: row.ClientID, TokenEndpoint: row.TokenEndpoint,
		RevocationEndpoint: row.RevocationEndpoint, InstallURL: row.InstallURL, Generation: row.Generation}
	if declared && !matched(app) {
		return none, required
	}
	if row.SecretRef != "" {
		held, err := a.mcp.vault.Open(ctx, clientAppKey(audience, issuer), row.SecretRef)
		if err != nil {
			return none, err
		}
		defer held.clear()
		if held.OAuth != nil {
			app.ClientSecret = append([]byte(nil), held.OAuth.ClientSecret...)
		}
	}
	return app, nil
}
