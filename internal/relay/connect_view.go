package relay

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

const connectExpiryNotice = 7 * 24 * time.Hour

// connectExpiring reports whether a connection is inside its notice period: a
// week, or a quarter of its lifetime when that is shorter.
func connectExpiring(deadline, connectedAt, now int64) bool {
	if deadline == 0 {
		return false
	}
	notice := connectExpiryNotice.Milliseconds()
	if connectedAt > 0 {
		notice = min(notice, max(0, deadline-connectedAt)/4)
	}
	return deadline-now <= notice
}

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
	deadline := bindingDeadline(b)
	switch {
	case deadline != 0 && deadline <= now:
		return "expired"
	case connectExpiring(deadline, b.ConnectedAt, now):
		return "expiring"
	}
	return "connected"
}

func bindingDeadline(b mcpBinding) int64 {
	if b.ItemExpiresAt.Valid {
		return b.ItemExpiresAt.Int64
	}
	return b.ExpiresAt.Int64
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
	site, ok := manifest.ConnectSite()
	methods := manifest.ConnectMethods()
	if !ok {
		return
	}
	name := wire.LocalText(site.Name)
	view.Permissions.ConnectSite = &name
	target := connectTarget{actor: actor, install: install, service: service, manifest: manifest}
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
			a.describeSignIn(ctx, install, method, &out)
		} else {
			kind := vaultType(manifest, method)
			out.Label, out.Fields, out.VaultType, out.Checked = kind.Type, kind.Fields, kind.Key, a.connectCheckable(ctx, target)
		}
		if out.Unavailable == "" && a.needsOutdatedHost(ctx, install, manifest, method) {
			out.Unavailable = "connect_host_update_required"
		}
		view.Permissions.Connect = append(view.Permissions.Connect, out)
	}
	view.Connection = a.pluginConnection(ctx, actor, install, service, manifest)
}

// needsOutdatedHost reports a method whose requests the plugin's computer or
// runner would have to send and cannot.
func (a *App) needsOutdatedHost(ctx context.Context, install addonInstall, manifest *addon.Manifest, method addon.ConnectMethod) bool {
	for server := range manifest.Servers {
		if _, ok := hostFetch(manifest, server, method.ID); ok {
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
func (a *App) describeSignIn(ctx context.Context, install addonInstall, method addon.ConnectMethod, out *wire.PluginConnectMethod) {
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
	if o.Discover {
		return
	}
	app, err := a.clientAppFor(ctx, o.Issuer, install)
	clear(app.ClientSecret)
	out.App = &wire.PluginConnectApp{Ready: err == nil}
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
		a.describeConnection(ctx, actor, install, manifest, binding, out)
	}
	flow, err := a.mcp.store.memberFlow(ctx, service.ID, actor)
	switch {
	case err != nil:
	case flow.open() && flow.ExpiresAt > now:
		out.Status, out.MethodID, out.FlowID = "authorizing", flow.MethodID, flow.ID
		return out
	case flow.Code != flowEndedByDisconnect && flow.result(now) != flowDone:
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

func (a *App) describeConnection(ctx context.Context, actor string, install addonInstall, manifest *addon.Manifest, b mcpBinding, out *wire.PluginConnection) {
	out.MethodID, out.Account = b.MethodID, b.Account
	out.ConnectedAt, out.ExpiresAt = rfc3339Milli(b.ConnectedAt), rfc3339Milli(bindingDeadline(b))
	if b.ItemID != "" {
		if row, err := a.mcp.store.getVaultItem(ctx, "member", actor, b.ItemID); err == nil && row.Kind == "secret" {
			out.VaultItem = &wire.VaultRef{ID: row.ID, Name: row.Name}
		}
	}
	method, ok := oauthMethod(manifest, b.MethodID)
	if !ok || method.OAuth.App == nil || method.OAuth.App.InstallPage == nil {
		return
	}
	app, err := a.clientAppFor(ctx, b.Issuer, install)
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
