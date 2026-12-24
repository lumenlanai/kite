package relay

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

// Registering the app a plugin signs members in with. Official and built-in
// plugins share the deployment's registration; any other plugin has its own.
// The secret goes into the vault and is never returned, logged or audited.

type connectAppInput struct {
	MethodID     string `json:"methodId"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	InstallURL   string `json:"installUrl,omitempty"`
	Confirm      bool   `json:"confirm,omitempty"`
}

// appEndpoints is who a registration is made with. Its secret is only ever
// sent to these two addresses.
type appEndpoints struct{ issuer, token, revocation string }

// canManageApp: the shared registration is a deployment setting; a plugin's
// own belongs to whoever manages the install.
func (a *App) canManageApp(ctx context.Context, actor string, install addonInstall, method addon.ConnectMethod) bool {
	if sharesApp(install, method) {
		return a.hasRole(actor, RoleSystemAdmin)
	}
	return a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(install.Scope), install.ScopeID)
}

// appRegistrable says whether a registration made here would be used. An
// edition that keeps keys elsewhere has to keep the secret too, and one that
// supplies the app for official plugins leaves nothing to register.
func (a *App) appRegistrable(ctx context.Context, install addonInstall, method addon.ConnectMethod, issuer string) (bool, error) {
	if a.mcpCredentialVault() != nil && installedProvider[ext.OAuthVault](a.plugins, nil) == nil {
		return false, nil
	}
	apps := installedProvider[ext.OAuthClientApps](a.plugins, nil)
	if apps == nil || !sharesApp(install, method) {
		return true, nil
	}
	app, found, err := apps.OAuthClientApp(ctx, issuer)
	clear(app.ClientSecret)
	return err == nil && !found, err
}

// describeApp is the registration as the plugin view shows it. Only those who
// can change it see more than whether there is one.
func (a *App) describeApp(ctx context.Context, actor string, install addonInstall, method addon.ConnectMethod) *wire.PluginConnectApp {
	o := method.OAuth
	app, err := a.clientAppFor(ctx, o.Issuer, install, method)
	clear(app.ClientSecret)
	view := &wire.PluginConnectApp{Ready: err == nil}
	if install.ID == "" {
		return view // a preview: there is nothing to register an app for yet
	}
	if ok, err := a.appRegistrable(ctx, install, method, o.Issuer); err != nil || !ok || !a.canManageApp(ctx, actor, install, method) {
		return view
	}
	view.CanManage, view.RedirectURI = true, a.issuerCallbackURL(o.Issuer)
	if guide := o.App; guide != nil {
		view.ConsoleURL = guide.ConsoleURL
		for _, step := range guide.Steps {
			view.Steps = append(view.Steps, wire.LocalText(step))
		}
		if guide.InstallPage != nil {
			page := wire.LocalText(*guide.InstallPage)
			view.InstallPage = &page
		}
	}
	if row, err := a.mcp.store.clientAppRow(ctx, appAudience(install, method), o.Issuer); err == nil {
		view.ClientID = row.ClientID
	}
	return view
}

func appAudience(install addonInstall, method addon.ConnectMethod) string {
	if sharesApp(install, method) {
		return officialAudience
	}
	return install.ID
}

// audienceInstalls lists the installs that use a registration.
func (a *App) audienceInstalls(ctx context.Context, audience string) ([]string, error) {
	if audience != officialAudience {
		return []string{audience}, nil
	}
	return a.addons.listFirstPartyIDs(ctx)
}

func (a *App) appEndpointsFor(ctx context.Context, t connectTarget) (appEndpoints, error) {
	o := t.method.OAuth
	if !o.Discover {
		out := appEndpoints{issuer: o.Issuer, token: o.TokenEndpoint}
		if o.Revocation != nil {
			out.revocation = o.Revocation.URL
		}
		return out, nil
	}
	s, err := a.discoverService(withMCPEgressActor(ctx, t.actor, "oauth"), t)
	return appEndpoints{issuer: s.Auth.Issuer, token: s.Auth.TokenURL, revocation: s.Auth.RevocationURL}, err
}

func validAppInput(in connectAppInput, method addon.ConnectMethod) error {
	if !validMCPToken(in.ClientID) || len(in.ClientID) > 255 {
		return mcpFailure("mcp_input_invalid", "clientId")
	}
	if in.ClientSecret != "" && !validMCPToken(in.ClientSecret) {
		return mcpFailure("mcp_input_invalid", "clientSecret")
	}
	wanted := method.OAuth.App != nil && method.OAuth.App.InstallPage != nil
	address, err := url.Parse(in.InstallURL)
	if wanted != (in.InstallURL != "") || wanted && (err != nil || address.Scheme != "https" || address.Host == "" ||
		address.User != nil || len(in.InstallURL) > 1024) {
		return mcpFailure("mcp_input_invalid", "installUrl")
	}
	return nil
}

// appChange is one registration being written or removed.
type appChange struct {
	audience, actor string
	installs        []string
	endpoints       appEndpoints
	in              connectAppInput
	remove          bool
	previous        clientAppRow
	exists          bool
}

// replaces reports whether connections made with the previous app stop being
// renewable. A corrected secret leaves them alone.
func (c appChange) replaces() bool {
	return c.exists && (c.remove || c.previous.ClientID != c.in.ClientID || c.previous.TokenEndpoint != c.endpoints.token ||
		c.previous.RevocationEndpoint != c.endpoints.revocation)
}

// setClientApp registers, changes or removes the app of one sign-in method.
func (a *App) setClientApp(ctx context.Context, t connectTarget, in connectAppInput, remove bool) error {
	if !a.canManageApp(ctx, t.actor, t.install, t.method) {
		return mcpFailure("connect_app_forbidden", "")
	}
	endpoints, err := a.appEndpointsFor(ctx, t)
	if err != nil {
		return err
	}
	ok, err := a.appRegistrable(ctx, t.install, t.method, endpoints.issuer)
	if err != nil {
		return err
	}
	if !ok {
		return mcpFailure("connect_method_unavailable", "")
	}
	change := appChange{audience: appAudience(t.install, t.method), actor: t.actor, endpoints: endpoints, in: in, remove: remove}
	release, err := a.mcp.registrationLocks.LockCtx(ctx, endpoints.issuer)
	if err != nil {
		return err
	}
	defer release()
	change.previous, err = a.mcp.store.clientAppRow(ctx, change.audience, endpoints.issuer)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	change.exists = err == nil
	if remove && !change.exists {
		return nil
	}
	if change.installs, err = a.audienceInstalls(ctx, change.audience); err != nil {
		return err
	}
	// Ask before anything is written, the vault included.
	if change.replaces() && !in.Confirm {
		if err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			_, _, err := affectedByApp(ctx, tx, change)
			return err
		}); err != nil {
			return err
		}
	}
	key := clientAppKey(change.audience, endpoints.issuer)
	staged, err := a.stageAppSecret(ctx, key, change)
	if err != nil {
		return err
	}
	var affected []appConnection
	if err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		affected, err = writeClientApp(ctx, tx, change, staged)
		return err
	}); err != nil {
		return err
	}
	if staged == nil && change.previous.SecretRef != "" {
		if err := a.mcp.vault.Drop(context.WithoutCancel(ctx), key, change.previous.SecretRef); err != nil {
			a.log.Warn("unable to remove a stored app secret", zap.String("install", t.install.ID))
		}
	}
	members := []string{t.actor}
	for _, connection := range affected {
		a.mcp.upstream.dropSession(connection.ServiceID, connection.Member)
		members = append(members, connection.Member)
	}
	slices.Sort(members)
	a.notifyMCPChanged(ctx, slices.Compact(members))
	kind, client := AuditMCPConnectAppSet, in.ClientID
	if remove {
		kind, client = AuditMCPConnectAppDelete, change.previous.ClientID
	}
	a.auditConnect(kind, t.actor, t.install.ID, map[string]any{"issuer": endpoints.issuer, "clientId": client})
	return nil
}

// stageAppSecret prepares the new secret; nil when there is none to keep.
func (a *App) stageAppSecret(ctx context.Context, key vaultKey, c appChange) (*stagedSecret, error) {
	if c.remove || c.in.ClientSecret == "" {
		return nil, nil
	}
	var expect int64
	// An edition's custody keeps one reference per subject and replaces its value.
	if a.mcpCredentialVault() != nil && c.previous.SecretRef != "" {
		if held, err := a.mcp.vault.Open(ctx, key, c.previous.SecretRef); err == nil {
			expect = held.Generation
			held.clear()
		}
	}
	secret := []byte(c.in.ClientSecret)
	defer clear(secret)
	staged, err := a.mcp.vault.Stage(ctx, key, vaultMaterial{OAuth: &ext.OAuthMaterial{ClientSecret: secret}}, expect)
	if err != nil {
		return nil, err
	}
	return &staged, nil
}

// affectedByApp locks the services and connections resting on the previous app.
// Without confirmation, any such connection stops the change.
func affectedByApp(ctx context.Context, tx *sql.Tx, c appChange) ([]string, []appConnection, error) {
	services, err := lockAudienceServices(ctx, tx, c.installs)
	if err != nil || !c.replaces() {
		return services, nil, err
	}
	connections, err := lockAppConnections(ctx, tx, services, c.endpoints.issuer, c.previous.ClientID)
	if err == nil && len(connections) > 0 && !c.in.Confirm {
		err = mcpError{code: "connect_app_in_use", affected: len(connections)}
	}
	return services, connections, err
}

// writeClientApp changes the registration, ends what rested on the previous one
// and stores the secret, all at once.
func writeClientApp(ctx context.Context, tx *sql.Tx, c appChange, staged *stagedSecret) ([]appConnection, error) {
	services, connections, err := affectedByApp(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	if err := expireAppConnections(ctx, tx, connections); err != nil {
		return nil, err
	}
	// A sign-in under way was sent to the previous registration.
	if c.exists {
		if err := failAppFlows(ctx, tx, services, c.endpoints.issuer, c.previous.ClientID); err != nil {
			return nil, err
		}
	}
	if c.remove {
		return connections, deleteClientApp(ctx, tx, c.audience, c.endpoints.issuer)
	}
	row := clientAppRow{ClientID: c.in.ClientID, TokenEndpoint: c.endpoints.token, RevocationEndpoint: c.endpoints.revocation,
		InstallURL: c.in.InstallURL, Generation: c.previous.Generation + 1}
	if !c.exists {
		// Not 1: a flow started before a removal must not match the new one.
		row.Generation = mcpNow()
	}
	if staged != nil {
		row.SecretRef = staged.Ref
	}
	err = saveClientApp(ctx, tx, "ca_"+newOpsID(time.Now())[3:], c.audience, c.endpoints.issuer, c.actor, row)
	if err == nil && staged != nil {
		err = staged.Commit(tx)
	}
	return connections, err
}

// ---- HTTP ----

// appTarget resolves the sign-in method a registration request is about.
func (a *App) appTarget(c *gin.Context, methodID string, actor string, install addonInstall, service mcpService, manifest *addon.Manifest) (connectTarget, bool) {
	method, found := oauthMethod(manifest, methodID)
	if !found {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "methodId"))
		return connectTarget{}, false
	}
	return connectTarget{actor: actor, install: install, service: service, manifest: manifest, method: method}, true
}

func (a *App) replyClientApp(c *gin.Context, t connectTarget, in connectAppInput, remove bool) {
	ctx := c.Request.Context()
	if err := a.setClientApp(ctx, t, in, remove); err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, a.addonView(ctx, t.actor, t.install, t.service, t.manifest))
}

func (a *App) putConnectionApp(c *gin.Context) {
	actor, install, service, manifest, ok := a.connectionRequest(c)
	if !ok {
		return
	}
	var in connectAppInput
	if decodeStrictJSONBody(c, 40<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	t, ok := a.appTarget(c, in.MethodID, actor, install, service, manifest)
	if !ok {
		return
	}
	if err := validAppInput(in, t.method); err != nil {
		writeMCPError(c, err)
		return
	}
	a.replyClientApp(c, t, in, false)
}

func (a *App) deleteConnectionApp(c *gin.Context) {
	actor, install, service, manifest, ok := a.connectionRequest(c)
	if !ok {
		return
	}
	in := connectAppInput{MethodID: c.Query("methodId"), Confirm: c.Query("confirm") == "true"}
	if t, ok := a.appTarget(c, in.MethodID, actor, install, service, manifest); ok {
		a.replyClientApp(c, t, in, true)
	}
}
