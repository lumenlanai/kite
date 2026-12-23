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
	method, ok := secretMethod(manifest, b.MethodID)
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

// addConnectView fills in the entering-a-secret half of the account
// connection. Plugins that connect nothing get none of these fields.
func (a *App) addConnectView(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest, view *wire.PluginView) {
	site, ok := manifest.ConnectSite()
	methods := manifest.SecretMethods()
	if !ok || len(methods) == 0 {
		return
	}
	name := wire.LocalText(site.Name)
	view.Permissions.ConnectSite = &name
	target := connectTarget{actor: actor, install: install, service: service, manifest: manifest}
	for _, method := range methods {
		target.method = method
		kind := vaultType(manifest, method)
		recipient := recipientOf(install, manifest, method)
		out := wire.PluginConnectMethod{
			ID: method.ID, Kind: "secret", Label: kind.Type, Fields: kind.Fields, VaultType: kind.Key,
			Recipients: []wire.PluginRecipient{{Kind: recipient.Kind, Hosts: recipient.Hosts}},
			Checked:    a.connectCheckable(ctx, target),
		}
		if help := wire.LocalText(method.Help); help != (wire.LocalText{}) {
			out.Help = &help
		}
		// The guide is the manifest's own text in the same shape.
		if method.Guide != nil {
			raw, err := json.Marshal(method.Guide)
			if err == nil {
				err = json.Unmarshal(raw, &out.Guide)
			}
			if err != nil {
				out.Guide = nil
			}
		}
		view.Permissions.Connect = append(view.Permissions.Connect, out)
	}
	view.Connection = a.pluginConnection(ctx, actor, install, service, manifest)
}

func (a *App) pluginConnection(ctx context.Context, actor string, install addonInstall, service mcpService, manifest *addon.Manifest) *wire.PluginConnection {
	out := &wire.PluginConnection{Status: "not_connected"}
	binding, err := a.mcpReadBinding(ctx, service.ID, actor)
	if err != nil {
		return out
	}
	out.Status = connectionStatus(install, manifest, service, binding, mcpNow())
	if out.Status == "not_connected" || out.Status == "revoked" {
		return out
	}
	out.MethodID, out.Account = binding.MethodID, binding.Account
	out.ConnectedAt, out.ExpiresAt = rfc3339Milli(binding.ConnectedAt), rfc3339Milli(bindingDeadline(binding))
	if binding.ItemID != "" {
		if row, err := a.mcp.store.getVaultItem(ctx, "member", actor, binding.ItemID); err == nil && row.Kind == "secret" {
			out.VaultItem = &wire.VaultRef{ID: row.ID, Name: row.Name}
		}
	}
	return out
}

// admitRecipient refuses to send a credential anywhere the member did not agree
// to, and records the agreement for connections made before it was kept.
func (a *App) admitRecipient(ctx context.Context, install addonInstall, manifest *addon.Manifest, b mcpBinding) error {
	if b.Stored == "" || !manifest.TakesConnection() {
		return nil
	}
	method, ok := secretMethod(manifest, b.MethodID)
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
