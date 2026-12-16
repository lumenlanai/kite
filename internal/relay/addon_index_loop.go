package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type addonCatalog struct {
	index    *addon.Index
	names    addonCatalogNames
	keys     addonsig.KeySet
	listings map[string]wire.PluginListing
}

func init() {
	registerLoop("addon", "runAddonIndex", loopPhase("main.runAddonIndex"),
		func(ctx context.Context, a *App) { a.runAddonIndex(ctx) })
}

func (a *App) runAddonIndex(ctx context.Context) {
	if a.cfg.addonIndexURL == "" {
		return
	}
	scheduler := schedule.New(nil)
	spec := schedule.Spec{Name: "addon.index", Every: 6 * time.Hour, FixedInterval: true, Scope: schedule.Local,
		Timeout: 5 * time.Minute, Budget: schedule.Budget{Reads: 2000, Writes: 1000, Tx: 200, RowsWritten: 2000}}
	handle, err := scheduler.Register(spec, schedule.RunError(func(ctx context.Context) error {
		return a.refreshAddonIndex(ctx, nil, addonsig.Official())
	}))
	if err != nil {
		a.log.Error("unable to register the plugin directory schedule", zap.Error(err))
		return
	}
	scheduler.Start(ctx)
	handle.Kick()
	scheduler.Wait()
}

func (a *App) refreshAddonIndex(ctx context.Context, client *http.Client, keys addonsig.KeySet) error {
	if a.cfg.addonIndexURL == "" {
		return nil
	}
	if client == nil {
		client = a.addonDownload()
		ctx = context.WithValue(ctx, mcpOutboundRouteKey{}, mcpOutboundRoute{scope: "user"})
	}
	index, err := addon.FetchIndex(ctx, client, a.cfg.addonIndexURL, keys)
	if err != nil {
		return err
	}
	names := make(addonCatalogNames, 2*len(index.Reserved)+len(index.Plugins)+len(index.Builtin))
	for _, item := range index.Reserved {
		names[item.Name] = struct{}{}
		names[item.ToolPrefix] = struct{}{}
	}
	for _, item := range index.Plugins {
		names[item.Name] = struct{}{}
	}
	for _, item := range index.Builtin {
		names[item.Name] = struct{}{}
	}
	a.addons.mu.Lock()
	a.addons.catalog = addonCatalog{index: index, names: names, keys: keys}
	a.addons.download = client
	a.addons.mu.Unlock()
	if a.addons.db == nil {
		return nil
	}
	now := mcpNow()
	for _, revoked := range index.Revocations {
		for _, version := range revoked.Versions {
			if err := a.addons.putRevocation(ctx, addonRevocation{
				Name: revoked.Name, Version: version, Reason: revoked.Reason, SeenAtMS: now,
			}); err != nil {
				return err
			}
		}
	}
	a.sweepAddonRevocations(ctx)
	a.refreshOfficialAddonUpdates(ctx, index)
	return nil
}

func (a *App) refreshOfficialAddonUpdates(ctx context.Context, index *addon.Index) {
	installed, err := a.addons.listUpdatable(ctx)
	if err != nil {
		a.log.Warn("unable to check installed plugin updates", zap.Error(err))
		return
	}
	for _, install := range installed {
		release, found := latestAddonRelease(index, install.Name, install.Source)
		if !found || !newerAddonVersion(release.Version, install.Version) {
			continue
		}
		old, err := install.manifest()
		if err != nil {
			continue
		}
		candidate, diff, err := a.addonUpdateCandidate(ctx, install, old, release.Version)
		if err != nil {
			continue
		}
		if install.AvailableVersion.String != release.Version {
			previous := install.UpdatedAtMS
			install.UpdatedAtMS = mcpNow()
			install.AvailableVersion = mcpNullableString(release.Version)
			install.AvailableDiff, _ = json.Marshal(diff.Wire())
			if err := a.addons.updateInstall(ctx, install, previous, nil); err != nil {
				continue
			}
		}
		if install.Source == "builtin" && !diff.Widens() {
			hash := candidate.preview(addonInstallInput{}).PreviewHash
			_, _ = a.upgradeAddon(ctx, install.InstalledBy, install.ID, release.Version, hash, true)
		}
	}
}

func officialAddonOrigin(u *url.URL) bool {
	return addonHTTPS(u) && (u.Port() == "" || u.Port() == "443") &&
		strings.EqualFold(u.Hostname(), "plugins.lumenlan.com")
}

func (a *App) addonCatalogNamesNow() (addonCatalogNames, bool) {
	if a.cfg.addonIndexURL == "" {
		return nil, true
	}
	a.addons.mu.RLock()
	defer a.addons.mu.RUnlock()
	return a.addons.catalog.names, a.addons.catalog.index != nil
}
