package relay

import (
	"context"
	"encoding/json"
	"errors"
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
	if a.addons.db != nil {
		if err := a.acceptAddonIndex(ctx, index, time.Now()); err != nil {
			var rejected addonIndexRejected
			if errors.As(err, &rejected) {
				a.log.Warn("plugin directory not accepted", zap.String("reason", rejected.Reason),
					zap.Time("generatedAt", rejected.GeneratedAt), zap.Time("floor", rejected.Floor))
			}
			return err
		}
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

// addonIndexRejected is returned when a verified directory is older than, or
// conflicts with, the newest one this deployment has accepted.
type addonIndexRejected struct {
	Reason      string
	GeneratedAt time.Time
	Floor       time.Time
}

func (e addonIndexRejected) Error() string {
	return "plugin directory not accepted: " + e.Reason
}

// acceptAddonIndex checks a verified directory against the stored floor and
// raises the floor when the directory is newer.
func (a *App) acceptAddonIndex(ctx context.Context, index *addon.Index, now time.Time) error {
	generated := index.GeneratedAt
	if generated.IsZero() {
		return addonIndexRejected{Reason: "index_generated_at_missing"}
	}
	if generated.After(now.Add(time.Hour)) {
		return addonIndexRejected{Reason: "index_from_future", GeneratedAt: generated}
	}
	generatedMS := generated.UnixMilli()
	// Each write that affects no row means another relay accepted a directory
	// first; read the floor again and judge once more.
	for attempt := 0; attempt < 3; attempt++ {
		floorMS, digest, found, err := a.addons.indexFloor(ctx)
		if err != nil {
			return err
		}
		floor := time.UnixMilli(floorMS).UTC()
		switch {
		case !found:
		case generatedMS < floorMS:
			return addonIndexRejected{Reason: "index_rollback", GeneratedAt: generated, Floor: floor}
		case generatedMS == floorMS && digest == index.SHA256:
			return nil
		case generatedMS == floorMS:
			return addonIndexRejected{Reason: "index_equivocation", GeneratedAt: generated, Floor: floor}
		}
		written, err := a.addons.acceptIndexFloor(ctx, generatedMS, index.SHA256, !found)
		if err != nil {
			return err
		}
		if written {
			return nil
		}
	}
	return errors.New("plugin directory floor kept changing")
}

func (a *App) refreshOfficialAddonUpdates(ctx context.Context, index *addon.Index) {
	installed, err := a.addons.listUpdatable(ctx)
	if err != nil {
		a.log.Warn("unable to check installed plugin updates", zap.Error(err))
		return
	}
	for _, install := range installed {
		revoked, failed := a.addonRevokedCheck(ctx)
		release, found := latestAddonRelease(index, install.Name, install.Source, revoked)
		if *failed || !found || !newerAddonVersion(release.Version, install.Version) {
			continue
		}
		old, err := install.manifest()
		if err != nil {
			continue
		}
		candidate, diff, err := a.addonUpdateCandidate(ctx, install.InstalledBy, install, old, release.Version)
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
