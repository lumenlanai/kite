package relay

import (
	"context"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

const addonDefaultInstallOp = "kite.default_plugin"

func addonDefaultKey(name string) string { return "builtin-default:" + name }

func (a *App) builtinDefaultAddons() []string {
	out := slices.Clone(a.addonDefaults)
	if a.opsEnabled() && !slices.Contains(out, "ops") {
		out = append(out, "ops")
	}
	return out
}

func (a *App) startAddonDefaults(actor string) {
	if actor == "" || len(a.builtinDefaultAddons()) == 0 || !a.opsEnabled() || a.addons.db == nil {
		return
	}
	defaults := a.builtinDefaultAddons()
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return
	}
	wanted := false
	for _, builtin := range index.Builtin {
		if slices.Contains(defaults, builtin.Name) {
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
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return
	}
	defaults := a.builtinDefaultAddons()
	for _, builtin := range index.Builtin {
		if !slices.Contains(defaults, builtin.Name) {
			continue
		}
		input := addonInstallInput{Name: builtin.Name, Scope: "user", ScopeID: actor,
			IdempotencyKey: addonDefaultKey(builtin.Name), RunOn: wire.PluginRunOn{Kind: "remote"}, defaultInstall: true}
		found, err := a.opsCalls().addonDefaultInstalled(ctx, actor, addonServiceID(actor, input.IdempotencyKey))
		if err != nil || found {
			continue
		}
		candidate, err := a.resolveAddonCandidate(ctx, input)
		if err != nil || candidate.Release.Source != "builtin" || !slices.Contains(addonRunOptions(candidate), "remote") {
			continue
		}
		input.Version = candidate.Manifest.Version
		input.PreviewHash = candidate.preview(input).PreviewHash
		if _, err := a.installAddon(ctx, mcpCaller{member: actor, via: "internal"}, input); err != nil {
			a.log.Debug("unable to install a default plugin", zap.String("plugin", builtin.Name), zap.Error(err))
		}
	}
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
