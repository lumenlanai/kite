package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

const addonDefaultInstallOp = "kite.default_plugin"

const builtinPluginSource wire.PluginSource = "builtin"

func addonDefaultKey(name string) string { return "builtin-default:" + name }

// addonDefaultCall is the credential-free receipt that a built-in default was
// handled for this member, either by installing it or by finding it already
// installed.
func addonDefaultCall(member, serviceID string, scope wire.MCPSource, scopeID, version string) opsCall {
	call := newOpsCall(member, "", "", "internal", json.RawMessage(`{}`))
	call.ServiceID, call.Tool, call.Scope, call.ScopeID = serviceID, addonDefaultInstallOp, scope, scopeID
	call.Risk, call.Status, call.AddonVersion = "write", "succeeded", version
	call.FinishedAt = call.CreatedAt
	return call
}

func (a *App) recordAddonDefaultHandled(ctx context.Context, actor, name, version string) error {
	serviceID := addonServiceID(actor, addonDefaultKey(name))
	err := insertOpsCall(ctx, a.opsCalls().db, addonDefaultCall(actor, serviceID, "user", actor, version))
	if err != nil && mcpDuplicate(err) {
		return nil
	}
	return err
}

// addonDefaultRelease picks the newest non-revoked built-in release for a
// default app that this core can install. A failed revocation lookup skips the
// app, and so does a directory with only newer-core releases.
func (a *App) addonDefaultRelease(ctx context.Context, index *addon.Index, name string) (addon.Release, bool) {
	if index == nil {
		return addon.Release{}, false
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	release, found, _ := a.latestAddonReleaseForCore(index, name, builtinPluginSource, revoked)
	if *failed || !found {
		return addon.Release{}, false
	}
	return release, true
}

// builtinDefaultAddon is one built-in package installed by default when the
// deployment has what it needs.
type builtinDefaultAddon struct {
	name    string
	enabled func(*App) bool
}

// builtinDefaultAddons is the data table of built-in default applications and
// the deployment capability each one requires. The whole table is still gated
// on opsEnabled.
var builtinDefaultAddons = []builtinDefaultAddon{
	{name: "ops", enabled: func(a *App) bool { return a.opsEnabled() }},
	{name: "action-insights", enabled: func(*App) bool { return true }},
	{name: "debug-pages", enabled: func(a *App) bool { return a.tunnelEdge != nil && a.tunnelEdge.enabled() }},
	{name: "cloud-computers", enabled: func(a *App) bool { return a.containerProduct.CallTool != nil }},
}

// defaultAddonNames lists the default packages for this deployment. The
// edition-provided list stays in front of the built-in table.
func (a *App) defaultAddonNames() []string {
	if !a.opsEnabled() {
		return nil
	}
	out := slices.Clone(a.addonDefaults)
	for _, item := range builtinDefaultAddons {
		if item.enabled(a) && !slices.Contains(out, item.name) {
			out = append(out, item.name)
		}
	}
	return out
}

// appPins returns the built-in application package pins, with a test override.
func (a *App) appPins() []addonpins.Pin {
	if a.addonAppPinsForTest != nil {
		return slices.Clone(a.addonAppPinsForTest)
	}
	return slices.Clone(addonpins.Apps)
}

// addonDirectoryNow returns the directory to use right now. Once the real
// directory has been read it always wins; before that (no directory configured
// or not read yet) a local directory is assembled from verified preloaded app
// pins. The bool reports whether the result is the local directory.
func (a *App) addonDirectoryNow() (*addon.Index, bool) {
	if !a.opsEnabled() {
		return nil, false
	}
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index != nil {
		return index, false
	}
	local := &addon.Index{}
	for _, pin := range a.appPins() {
		release, err := a.readAppPinnedRelease(pin)
		if err != nil {
			continue
		}
		local.Plugins = append(local.Plugins, release)
		local.Builtin = append(local.Builtin, addon.Builtin{Name: release.Name})
	}
	if len(local.Plugins) == 0 {
		return nil, false
	}
	return local, true
}

func (a *App) readAppPinnedRelease(pin addonpins.Pin) (addon.Release, error) {
	release, err := a.readPinnedRelease(pin, "builtin")
	if err != nil {
		return addon.Release{}, err
	}
	return release, nil
}

func (a *App) localAppPin(name, version string) (addonpins.Pin, bool) {
	for _, pin := range a.appPins() {
		if pin.Name == name && pin.Version == version {
			return pin, true
		}
	}
	return addonpins.Pin{}, false
}

func (a *App) localAddonOrigin(release addon.Release) string {
	if a.cfg.addonIndexURL != "" {
		return a.cfg.addonIndexURL + "#" + release.Name
	}
	return addon.PackageOrigin + "/v1/packages/" + release.Name + "/" + release.Version + "/release.json"
}

func (a *App) startAddonDefaults(ctx context.Context, actor string) {
	if actor == "" || a.addons.db == nil {
		return
	}
	defaults := a.defaultAddonNames()
	if len(defaults) == 0 {
		return
	}
	pending := make([]string, 0, len(defaults))
	for _, name := range defaults {
		handled, err := a.opsCalls().addonDefaultInstalled(ctx, actor, addonServiceID(actor, addonDefaultKey(name)))
		if err != nil || handled {
			continue
		}
		pending = append(pending, name)
	}
	if len(pending) == 0 {
		return
	}
	index, _ := a.addonDirectoryNow()
	wanted := false
	for _, name := range pending {
		if _, found := a.addonDefaultRelease(ctx, index, name); found {
			wanted = true
			break
		}
		if _, err := a.addonInstallNamed(ctx, "user", actor, name); err == nil {
			wanted = true
			break
		}
	}
	if !wanted {
		return
	}
	if _, running := a.addons.defaultLoads.LoadOrStore(actor, struct{}{}); running {
		return
	}
	go func() {
		defer a.addons.defaultLoads.Delete(actor)
		ctx, cancel := context.WithTimeout(a.backgroundParent(), time.Minute)
		defer cancel()
		a.installAddonDefaults(ctx, actor)
	}()
}

func (a *App) installAddonDefaults(ctx context.Context, actor string) {
	if actor == "" || !a.opsEnabled() || a.addons.db == nil {
		return
	}
	index, _ := a.addonDirectoryNow()
	installed := false
	for _, name := range a.defaultAddonNames() {
		handled, err := a.opsCalls().addonDefaultInstalled(ctx, actor, addonServiceID(actor, addonDefaultKey(name)))
		if err != nil || handled {
			continue
		}
		existing, err := a.addonInstallNamed(ctx, "user", actor, name)
		if err == nil {
			if err := a.recordAddonDefaultHandled(ctx, actor, name, existing.Version); err != nil {
				a.log.Debug("unable to record a handled default plugin", zap.String("plugin", name), zap.Error(err))
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			continue
		}
		release, found := a.addonDefaultRelease(ctx, index, name)
		if !found {
			continue
		}
		input := addonInstallInput{Name: name, Version: release.Version, Scope: "user", ScopeID: actor,
			IdempotencyKey: addonDefaultKey(name), RunOn: wire.PluginRunOn{Kind: "remote"}, defaultInstall: true}
		candidate, err := a.resolveAddonCandidate(ctx, input)
		if err != nil || candidate.Release.Source != string(builtinPluginSource) || !slices.Contains(addonRunOptions(candidate), "remote") {
			continue
		}
		input.Version = candidate.Manifest.Version
		input.PreviewHash = candidate.preview(input).PreviewHash
		if result, err := a.installAddon(ctx, mcpCaller{member: actor, via: "internal"}, input); err != nil {
			a.log.Debug("unable to install a default plugin", zap.String("plugin", name), zap.Error(err))
		} else if result.Status == "installed" {
			installed = true
		}
	}
	if installed {
		a.broadcastAppsChanged(actor)
	}
}

// broadcastAppsChanged tells actor's online web connections that the installed
// app list changed, so every open tab refreshes its top bar.
func (a *App) broadcastAppsChanged(actor string) {
	if a == nil || a.hub == nil || actor == "" {
		return
	}
	frame, err := wire.NewFrame(wire.TypeAppsChanged, struct{}{})
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(frame, func(c *wsConn) bool {
		return c.userWeb && c.actor == actor
	})
}

// latestAddonRelease picks the newest release of a plugin that revoked does not
// reject; callers pass a check backed by addonReleaseRevoked.
func latestAddonRelease(index *addon.Index, name string, source wire.PluginSource, revoked func(name, version string) bool) (addon.Release, bool) {
	var latest addon.Release
	for _, release := range index.Plugins {
		if release.Name != name || source != "" && release.Source != string(source) {
			continue
		}
		if latest.Version != "" && !newerAddonVersion(release.Version, latest.Version) {
			continue
		}
		if revoked(name, release.Version) {
			continue
		}
		latest = release
	}
	return latest, latest.Version != ""
}

// latestAddonReleaseForCore picks the newest non-revoked release of a plugin
// that this core can install. When none is installable but the directory still
// has non-revoked releases of the name, it returns the newest one and its
// MinCore so callers can say which core is needed.
func (a *App) latestAddonReleaseForCore(index *addon.Index, name string, source wire.PluginSource, revoked func(name, version string) bool) (addon.Release, bool, string) {
	var latest, usable addon.Release
	for _, release := range index.Plugins {
		if release.Name != name || source != "" && release.Source != string(source) {
			continue
		}
		newerLatest := latest.Version == "" || newerAddonVersion(release.Version, latest.Version)
		newerUsable := usable.Version == "" || newerAddonVersion(release.Version, usable.Version)
		if !newerLatest && !newerUsable {
			continue
		}
		if revoked(name, release.Version) {
			continue
		}
		if newerLatest {
			latest = release
		}
		if newerUsable && !a.addonNeedsNewerCore(release.MinCore) {
			usable = release
		}
	}
	if usable.Version != "" {
		return usable, true, ""
	}
	if latest.Version != "" {
		return latest, false, latest.MinCore
	}
	return addon.Release{}, false, ""
}
