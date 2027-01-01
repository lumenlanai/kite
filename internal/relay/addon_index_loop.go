package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type addonCatalog struct {
	index *addon.Index
	names addonCatalogNames
	keys  addonsig.KeySet
}

func init() {
	registerLoop("addon", "runAddonIndex", loopPhase("main.runAddonIndex"),
		func(ctx context.Context, a *App) { a.runAddonIndex(ctx) })
}

func (a *App) runAddonIndex(ctx context.Context) {
	if a.cfg.addonIndexURL == "" {
		if a.opsEnabled() && a.addons.db != nil {
			if index, local := a.addonDirectoryNow(); local && index != nil {
				a.refreshOfficialAddonUpdates(ctx, index)
			}
		}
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
	index, err := a.loadAddonIndex(ctx, client, keys)
	if err == nil && index != nil && a.addons.db != nil {
		a.refreshOfficialAddonUpdates(ctx, index)
	}
	return err
}

// addonDirectoryEvery is how long one read of the directory serves everyone who
// checks for updates: a check and the update that follows share it, and repeated
// clicks do not reach the directory's host.
const addonDirectoryEvery = 30 * time.Second

// addonDirectoryRetry is how long a failed read is shared: the directory may be
// back a moment later.
const addonDirectoryRetry = 3 * time.Second

// addonDirectoryCheck joins the reads people ask for by checking for updates.
type addonDirectoryCheck struct {
	flights singleflight.Group
	mu      sync.Mutex
	at      time.Time
	err     error
}

// readAddonDirectory reads the directory again for someone checking for
// updates; reads close together share one.
func (a *App) readAddonDirectory(ctx context.Context) error {
	state := &a.addons.directory
	read := state.flights.DoChan("", func() (any, error) {
		state.mu.Lock()
		at, last := state.at, state.err
		state.mu.Unlock()
		shared := addonDirectoryEvery
		if last != nil {
			shared = addonDirectoryRetry
		}
		if !at.IsZero() && time.Since(at) < shared {
			return nil, last
		}
		// The read outlives a caller that gives up: others may be waiting on it.
		readCtx, cancel := context.WithTimeout(a.backgroundParent(), 20*time.Second)
		defer cancel()
		a.addons.mu.RLock()
		keys := a.addons.catalog.keys
		a.addons.mu.RUnlock()
		if keys == nil {
			keys = addonsig.Official()
		}
		_, err := a.loadAddonIndex(readCtx, nil, keys)
		if err != nil {
			a.log.Warn("unable to read the plugin directory for an update check", zap.Error(err))
		}
		state.mu.Lock()
		state.at, state.err = time.Now(), err
		state.mu.Unlock()
		return nil, err
	})
	select {
	case result := <-read:
		return result.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// checkAddonDirectory reads the directory again and returns the newest version
// it offers of an installed plugin. When it cannot be read, the copy at hand
// still offers what it has; only "nothing newer" is not claimed from it.
func (a *App) checkAddonDirectory(ctx context.Context, install addonInstall) (string, bool, error) {
	readErr := a.readAddonDirectory(ctx)
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	unavailable := addonProblem{Code: "plugin_unavailable", RetryAfterSec: int(addonDirectoryRetry / time.Second)}
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return "", false, unavailable
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	release, found := a.addonUpdateRelease(index, install, revoked)
	if *failed || readErr != nil && !found {
		return "", false, unavailable
	}
	return release.Version, found, nil
}

// addonUpdateRelease picks the release an installed plugin is offered: the
// newest one this core can run when it is newer than the installed version;
// otherwise the newest newer release so its required core can be reported and
// an earlier offer withdrawn.
func (a *App) addonUpdateRelease(index *addon.Index, install addonInstall,
	revoked func(name, version string) bool) (addon.Release, bool) {
	usable, found, _ := a.latestAddonReleaseForCore(index, install.Name, install.Source, revoked)
	if found && newerAddonVersion(usable.Version, install.Version) {
		return usable, true
	}
	latest, ok := latestAddonRelease(index, install.Name, install.Source, revoked)
	if !ok || !newerAddonVersion(latest.Version, install.Version) {
		return addon.Release{}, false
	}
	return latest, true
}

// checkAddonUpdate looks for a newer version where the plugin came from: the
// directory, the address it was added from, or its folder.
func (a *App) checkAddonUpdate(ctx context.Context, actor, id string) (wire.PluginView, error) {
	install, service, manifest, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return wire.PluginView{}, err
	}
	version, found := "", true
	if install.Source != "third_party" {
		if version, found, err = a.checkAddonDirectory(ctx, install); err != nil {
			return wire.PluginView{}, err
		}
		// Reading the directory takes a while and may revoke this version.
		if install, service, manifest, err = a.getAddon(ctx, actor, id, true); err != nil {
			return wire.PluginView{}, err
		}
		found = found && newerAddonVersion(version, install.Version)
	} else if addonLocalMachine(install.Origin) != "" {
		// What a folder's app depends on comes from the directory, so that is
		// read again too. The folder is still checked when the read fails.
		_ = a.readAddonDirectory(ctx)
		if ctx.Err() != nil {
			return wire.PluginView{}, ctx.Err()
		}
	}
	var candidate addonCandidate
	var diff addon.PluginDiff
	if found {
		if candidate, diff, err = a.addonUpdateCandidate(ctx, actor, install, manifest, version, false); err != nil {
			a.withdrawAddonUpdate(ctx, install, err)
			return wire.PluginView{}, err
		}
	}
	var offered sql.NullString
	var changes []byte
	if found && (newerAddonVersion(candidate.Manifest.Version, install.Version) || addonFolderEdited(install, candidate)) {
		offered = mcpNullableString(candidate.Manifest.Version)
		changes, _ = json.Marshal(diff.Wire())
	}
	known := offered == install.AvailableVersion && bytes.Equal(changes, install.AvailableDiff)
	install.AvailableVersion, install.AvailableDiff = offered, changes
	// A preparation under way commits against the row it started from: writing
	// here would make its result count as outdated.
	if !known && !install.PrepareID.Valid && !install.PendingVersion.Valid {
		err := a.addons.updateInstall(ctx, install, install.UpdatedAtMS, nil)
		if errors.Is(err, errAddonInstallChanged) {
			// The plugin changed meanwhile, and that stands: show it as it is now.
			install, service, manifest, err = a.getAddon(ctx, actor, id, true)
		}
		if err != nil {
			return wire.PluginView{}, err
		}
	}
	view := a.addonView(ctx, actor, install, service, manifest)
	if candidate.Manifest != nil && view.AvailableDiff != nil {
		// Which apps lose a tool is this person's answer, so it is not stored.
		if view.AvailableDiff.AffectedApps, err = a.affectedApps(ctx, actor, install, candidate.Manifest); err != nil {
			return wire.PluginView{}, err
		}
	}
	if offered.Valid && install.AvailableVersion == offered {
		// The person confirms exactly the update shown; it is not stored.
		view.AvailablePreviewHash = candidate.preview(addonInstallInput{}).PreviewHash
	}
	return view, nil
}

// loadAddonIndex reads and accepts the directory and applies its revocations. It
// returns no directory when none is configured or a newer one is already in use.
func (a *App) loadAddonIndex(ctx context.Context, client *http.Client, keys addonsig.KeySet) (*addon.Index, error) {
	if a.cfg.addonIndexURL == "" {
		return nil, nil
	}
	if client == nil {
		client = a.addonDownload()
		ctx = context.WithValue(ctx, mcpOutboundRouteKey{}, mcpOutboundRoute{scope: "user"})
	}
	index, err := addon.FetchIndex(ctx, client, a.cfg.addonIndexURL, keys)
	if err != nil {
		return nil, err
	}
	if a.addons.db != nil {
		if err := a.acceptAddonIndex(ctx, index, time.Now()); err != nil {
			var rejected addonIndexRejected
			if errors.As(err, &rejected) {
				a.log.Warn("plugin directory not accepted", zap.String("reason", rejected.Reason),
					zap.Time("generatedAt", rejected.GeneratedAt), zap.Time("floor", rejected.Floor))
			}
			return nil, err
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
	// Two reads may overlap: the one that got the older directory can be last.
	outdated := a.addons.catalog.index != nil && a.addons.catalog.index.GeneratedAt.After(index.GeneratedAt)
	if !outdated {
		a.addons.catalog = addonCatalog{index: index, names: names, keys: keys}
		a.addons.download = client
	}
	a.addons.mu.Unlock()
	if a.addons.db == nil {
		return index, nil
	}
	now := mcpNow()
	for _, revoked := range index.Revocations {
		for _, version := range revoked.Versions {
			if err := a.addons.putRevocation(ctx, addonRevocation{
				Name: revoked.Name, Version: version, Reason: revoked.Reason, SeenAtMS: now,
			}); err != nil {
				return nil, err
			}
		}
	}
	a.sweepAddonRevocations(ctx)
	if outdated {
		return nil, nil // nothing to look for updates in
	}
	return index, nil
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
		release, found := a.addonUpdateRelease(index, install, revoked)
		if *failed || !found {
			continue
		}
		old, err := install.manifest()
		if err != nil {
			continue
		}
		candidate, diff, err := a.addonUpdateCandidate(ctx, install.InstalledBy, install, old, release.Version, false)
		if err != nil {
			a.log.Warn("unable to check a plugin for an update", zap.String("install", install.ID), zap.Error(err))
			a.withdrawAddonUpdate(ctx, install, err)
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
			if _, err := a.upgradeAddon(ctx, install.InstalledBy, install.ID, release.Version, hash, true); err != nil {
				a.log.Warn("unable to update a built-in plugin", zap.String("install", install.ID), zap.Error(err))
			}
		}
	}
}

// withdrawAddonUpdate stops offering any update once the newest release turns
// out to need a later core: an older one still listed could no longer be
// installed. A preparation under way keeps the row it started from.
func (a *App) withdrawAddonUpdate(ctx context.Context, install addonInstall, cause error) {
	var problem addonProblem
	if !errors.As(cause, &problem) || problem.NeedCore == "" || !install.AvailableVersion.Valid ||
		install.PrepareID.Valid || install.PendingVersion.Valid {
		return
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = mcpNow()
	install.AvailableVersion, install.AvailableDiff = sql.NullString{}, nil
	if err := a.addons.updateInstall(ctx, install, previous, nil); err != nil && !errors.Is(err, errAddonInstallChanged) {
		a.log.Warn("unable to withdraw a plugin update", zap.String("install", install.ID), zap.Error(err))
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
