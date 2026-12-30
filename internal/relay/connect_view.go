package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

// connectionStatus is the one derivation of a connection's status. install and
// manifest are the plugin the binding belongs to.
func connectionStatus(install addonInstall, manifest *addon.Manifest, service mcpService, b mcpBinding, now int64) string {
	switch mcpBindingAccess(service, b, now) {
	case "revoked":
		return "revoked"
	case "expired":
		return "expired"
	case "authorized":
	default:
		return "not_connected"
	}
	method, ok := bindingMethod(manifest, b.MethodID)
	if !ok {
		return "not_connected"
	}
	if !consented(b.Recipient, recipientOf(install, manifest, method)) {
		return "expired"
	}
	deadline := connectionDeadline(service, b)
	switch {
	case deadline != 0 && deadline <= now:
		return "expired"
	case connectExpiring(deadline, b.ConnectedAt, now):
		return "expiring"
	}
	return "connected"
}

// connectedCredentialState tells a credential that ran out from one that still
// works but was not agreed to for where this version sends it.
func connectedCredentialState(status string, deadline, now int64) string {
	switch {
	case status == "expired" && deadline != 0 && deadline <= now:
		return "expired"
	case status == "expired" || status == "not_connected":
		return "needs_binding"
	default:
		return "ready"
	}
}

// withServiceLabel adds the plugin's name in every language it has; the stored
// row keeps only one.
func (a *App) withServiceLabel(ctx context.Context, svc mcpService) mcpService {
	if svc.AddonInstallID == "" || svc.label != (addon.LocalText{}) {
		return svc
	}
	if install, err := a.addons.getInstall(ctx, svc.AddonInstallID); err == nil {
		if manifest, err := install.manifest(); err == nil {
			svc.label = manifest.DisplayName
		}
	}
	return svc
}

// nameFor is the service's name in the reader's language.
func (svc mcpService) nameFor(locale agenttext.Locale) string {
	if svc.label == (addon.LocalText{}) {
		return svc.DisplayName
	}
	return addOnLabelFor(svc.label, locale)
}

// opsAgentName names the agent behind a request: the title of its conversation,
// or what the member called its connection.
func (a *App) opsAgentName(locale agenttext.Locale, sessionID, askerName string) string {
	if session, ok := a.sessions.Get(sessionID); ok && sessionID != "" {
		if title := strings.TrimSpace(a.sessionDisplayTitle(session)); title != "" {
			return title
		}
	}
	if askerName != "" {
		return askerName
	}
	return agenttext.T(locale, "ops.who.agent", nil)
}

func rfc3339Milli(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// addConnectView fills in the account connection. Plugins that connect nothing
// get none of these fields.
func (a *App) addConnectView(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest, view *wire.PluginView) {
	target := connectTarget{actor: actor, install: install, service: service, manifest: manifest}
	if a.addConnectMethods(ctx, target, &view.Permissions) {
		view.Connection = a.pluginConnection(ctx, actor, install, service, manifest)
	}
}

// addConnectMethods says how a plugin can be connected, for its detail and,
// before it is installed, for its preview. It reports whether it takes a
// connection at all.
func (a *App) addConnectMethods(ctx context.Context, target connectTarget, permissions *wire.PluginPermissions) bool {
	actor, install, manifest := target.actor, target.install, target.manifest
	site, ok := manifest.ConnectSite()
	methods := manifest.ConnectMethods()
	if !ok {
		return false
	}
	ctx = a.withRunnerAskedOnce(ctx)
	name := wire.LocalText(site.Name)
	permissions.ConnectSite = &name
	for _, method := range methods {
		target.method = method
		recipient := recipientOf(install, manifest, method)
		out := wire.PluginConnectMethod{ID: method.ID, Kind: method.Type,
			Recipients: []wire.PluginRecipient{{Kind: recipient.Kind, Hosts: recipient.Hosts}}}
		if help := wire.LocalText(method.Help); help != (wire.LocalText{}) {
			out.Help = &help
		}
		out.Guide = connectGuide(method)
		if method.Type == "oauth" && method.OAuth != nil {
			a.describeSignIn(ctx, actor, install, method, &out)
		} else {
			kind := vaultType(manifest, method)
			out.Label, out.Fields, out.VaultType, out.Checked = kind.Type, kind.Fields, kind.Key, a.connectCheckable(ctx, target)
			if a.custodyRefuses(ctx, manifest, method) {
				out.Unavailable = "connect_method_unavailable"
			}
		}
		if out.Unavailable == "" && a.needsOutdatedHost(ctx, install, manifest, method) {
			out.Unavailable = "connect_host_update_required"
		}
		permissions.Connect = append(permissions.Connect, out)
	}
	return true
}

// custodyRefuses reports that an edition's key custody cannot take a method's
// key: its form knows two kinds of key and the services it says it knows.
func (a *App) custodyRefuses(ctx context.Context, manifest *addon.Manifest, method addon.ConnectMethod) bool {
	// Plugins from before connect declared other types and keep working as is.
	if a.mcpCredentialVault() == nil || manifest.Connect == nil {
		return false
	}
	webhook := method.CredentialType == "webhook_url" || method.CredentialType == "webhook_signed"
	if method.CredentialType != "api_token" && method.CredentialType != "access_key" && !webhook {
		return true
	}
	custody := installedProvider[ext.OpsCredentialSupport](a.plugins, nil)
	if custody == nil {
		// Old custody has no capability negotiation; a webhook key must never
		// fall back to local storage or silently pretend to be supported.
		return webhook
	}
	site, _ := manifest.ConnectSite()
	taken, known := custody.TakesOpsCredential(ctx, site.ID, method.CredentialType)
	if webhook {
		return !known || !taken
	}
	return known && !taken
}

// describePreviewConnect is addConnectMethods for a plugin not yet installed.
// There is no install to own an app registration, so only official and built-in
// plugins can find one ready, and where it would run is judged only when the
// default is certain.
func (a *App) describePreviewConnect(ctx context.Context, actor string, input addonInstallInput, candidate addonCandidate,
	permissions *wire.PluginPermissions) {
	install := addonInstall{Source: wire.PluginSource(candidate.Release.Source), Scope: input.Scope, ScopeID: input.ScopeID}
	// Only the member's own computer is looked at.
	if addonLocalMachine(candidate.Origin) != "" && input.MachineID != "" && slices.Contains(addonRunOptions(candidate), "machine") &&
		a.authorizeAddonRunOn(actor, wire.PluginRunOn{Kind: "machine", MachineID: input.MachineID}) == nil {
		install.RunKind, install.RunMachineID = "machine", mcpNullableString(input.MachineID)
	}
	// The app lookup reads the manifest from the install.
	install.ManifestJSON, _ = json.Marshal(candidate.Manifest)
	a.addConnectMethods(ctx, connectTarget{actor: actor, install: install, manifest: candidate.Manifest}, permissions)
}

// needsOutdatedHost reports a method whose requests the plugin's computer or
// runner would have to send and cannot.
func (a *App) needsOutdatedHost(ctx context.Context, install addonInstall, manifest *addon.Manifest, method addon.ConnectMethod) bool {
	for server := range manifest.Servers {
		if _, ok := hostFetch(manifest, server, method.ID); ok {
			if asked, ok := ctx.Value(runnerAskedOnceKey{}).(func() error); ok && install.RunKind == "cloud" {
				return asked() != nil
			}
			return a.addonFetchReady(ctx, install) != nil
		}
	}
	return false
}

// connectGuide is the manifest's own text in the same shape.
func connectGuide(method addon.ConnectMethod) *wire.ConnectGuide {
	if method.Guide == nil {
		return nil
	}
	var out *wire.ConnectGuide
	raw, err := json.Marshal(method.Guide)
	if err != nil || json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

// describeSignIn fills in what signing in would grant and whether it can start.
func (a *App) describeSignIn(ctx context.Context, actor string, install addonInstall, method addon.ConnectMethod, out *wire.PluginConnectMethod) {
	o := method.OAuth
	out.Label = methodLabel(method)
	for _, scope := range o.Scopes {
		out.Scopes = append(out.Scopes, wire.PluginScope{Label: wire.LocalText(scope.Label)})
	}
	if len(o.Scopes) == 0 {
		for _, grant := range o.Grants {
			out.Scopes = append(out.Scopes, wire.PluginScope{Label: wire.LocalText(grant)})
		}
	}
	if !a.oauthAvailable() {
		out.Unavailable = "connect_method_unavailable"
	}
	if !o.Discover {
		out.App = a.describeApp(ctx, actor, install, method)
	}
}

// pluginConnection reports the member's connection, an authorization under way,
// and how the last one ended.
func (a *App) pluginConnection(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest) *wire.PluginConnection {
	out := &wire.PluginConnection{Status: "not_connected"}
	binding, err := a.mcpReadBinding(ctx, service.ID, actor)
	if err != nil {
		return out
	}
	now := mcpNow()
	out.Status = connectionStatus(install, manifest, service, binding, now)
	if out.Status == "revoked" {
		return out
	}
	if out.Status != "not_connected" {
		a.describeConnection(ctx, actor, install, service, manifest, binding, out)
	}
	flow, err := a.mcp.store.memberFlow(ctx, service.ID, actor)
	switch {
	case err != nil:
	case flow.open() && flow.ExpiresAt > now:
		out.Status, out.MethodID, out.FlowID = "authorizing", flow.MethodID, flow.ID
		return out
	case flow.Code == flowEndedByDisconnect || flow.Code == flowEndedByConnect || flow.result(now) == flowDone:
	case binding.Stored != "" && binding.ConnectedAt >= flow.ExpiresAt: // connected since that one ended
	default:
		out.LastOutcome = flow.result(now)
	}
	// The server ended it: the row keeps whether that was ever answered.
	if out.LastOutcome == "" && binding.Stored == "expired" && binding.AuthKind == "oauth" {
		out.LastOutcome = "rejected"
		if binding.RefreshAttempts > 1 {
			out.LastOutcome = "renew_unknown"
		}
	}
	return out
}

func (a *App) describeConnection(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest, b mcpBinding, out *wire.PluginConnection) {
	out.MethodID, out.Account = b.MethodID, b.Account
	out.ConnectedAt, out.ExpiresAt = rfc3339Milli(b.ConnectedAt), rfc3339Milli(connectionDeadline(service, b))
	if b.ItemID != "" {
		if row, err := a.mcp.store.getVaultItem(ctx, "member", actor, b.ItemID); err == nil && row.Kind == "secret" {
			out.VaultItem = &wire.VaultRef{ID: row.ID, Name: row.Name}
		}
	}
	method, ok := bindingMethod(manifest, b.MethodID)
	if ok {
		out.MethodID = method.ID // as this version names it
	}
	if !ok || method.OAuth == nil || method.OAuth.App == nil || method.OAuth.App.InstallPage == nil {
		return
	}
	app, err := a.clientAppFor(ctx, b.Issuer, install, method)
	clear(app.ClientSecret)
	if err == nil && app.InstallURL != "" {
		out.InstallPage = &wire.PluginLink{Label: wire.LocalText(*method.OAuth.App.InstallPage), URL: app.InstallURL}
	}
}

// admitRecipient refuses to send a credential anywhere the member did not agree
// to, and records the agreement for connections made before it was kept.
func (a *App) admitRecipient(ctx context.Context, install addonInstall, manifest *addon.Manifest, b mcpBinding) error {
	if b.Stored == "" || !manifest.TakesConnection() {
		return nil
	}
	method, ok := bindingMethod(manifest, b.MethodID)
	if !ok {
		return mcpFailure("mcp_binding_required", "")
	}
	recipient := recipientOf(install, manifest, method)
	if !consented(b.Recipient, recipient) {
		return mcpFailure("mcp_binding_expired", "")
	}
	if b.Recipient != "" {
		return nil
	}
	raw, err := json.Marshal(recipient)
	if err != nil {
		return err
	}
	return a.mcp.store.recordRecipient(ctx, b, string(raw))
}

// recordAgreedRecipients writes, for every member connected before recipients
// were kept, what the installed version sends their credential to, so that a
// newer version is compared with it rather than taken as agreed
// (compat: T-27).
func (a *App) recordAgreedRecipients(ctx context.Context, install addonInstall, service mcpService) error {
	manifest, err := install.manifest()
	if err != nil {
		return err
	}
	bindings, err := a.mcp.store.unrecordedBindings(ctx, service.ID)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		// With no method to read it from, nothing counts as agreed.
		var recipient connectRecipient
		if method, ok := bindingMethod(manifest, b.MethodID); ok {
			recipient = recipientOf(install, manifest, method)
		}
		raw, err := json.Marshal(recipient)
		if err != nil {
			return err
		}
		if err := a.mcp.store.recordRecipient(ctx, b, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

// installerAgreed reports whether the installer's connection, if any, covers
// where this version would send it.
func (a *App) installerAgreed(ctx context.Context, install addonInstall, service mcpService, manifest *addon.Manifest) (bool, error) {
	b, err := a.mcpReadBinding(ctx, service.ID, install.InstalledBy)
	if err != nil || b.Stored == "" || !manifest.TakesConnection() {
		return true, err
	}
	method, ok := bindingMethod(manifest, b.MethodID)
	return ok && consented(b.Recipient, recipientOf(install, manifest, method)), nil
}

// sweepConnectOrphans removes grants and app secrets nothing can reach any more.
// Members' secrets are never removed automatically.
func (a *App) sweepConnectOrphans(ctx context.Context) {
	if !a.mcpEnabled() {
		return
	}
	grants, err := a.mcp.store.orphanGrants(ctx)
	for _, grant := range grants {
		if err != nil {
			break
		}
		err = a.mcp.store.dropOrphanGrant(ctx, grant)
	}
	if err == nil {
		err = a.mcp.store.dropOrphanApps(ctx)
	}
	if err != nil {
		a.log.Warn("unable to clean up unreferenced connection data")
	}
}
