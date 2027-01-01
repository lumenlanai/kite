package relay

// Looking at a plugin reads what the directory publishes about it, never its
// package: a signed summary for lists, and one detail file for a single plugin.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

const (
	// addonLookWait bounds everything one look, card or recheck reads.
	addonLookWait    = 20 * time.Second
	addonDetailWait  = 10 * time.Second
	addonDetailLimit = 4 << 20
	addonDetailsKept = 64
)

// addonDetails keeps verified detail files, never whether they can be used.
type addonDetails struct {
	mu      sync.Mutex
	rows    map[string][]byte
	order   []string
	flights singleflight.Group
	// local are the summaries of preloaded packages, by manifest digest.
	local cache.Pending[string, addon.Summary]
}

var errDirectoryDigest = errors.New("plugin directory file does not match its digest")

// fetchDirectoryFile reads details or an icon by content digest.
func (a *App) fetchDirectoryFile(ctx context.Context, kind, digest string, limit int64) ([]byte, error) {
	name := kind + "/" + digest
	if kind == "details" {
		name += ".json"
	}
	ctx = context.WithValue(ctx, mcpOutboundRouteKey{}, mcpOutboundRoute{scope: "user"})
	data, err := addon.FetchDirectoryFile(ctx, a.addonDownload(), a.cfg.addonIndexURL, name, limit)
	if err == nil && !addonMatchesDigest(data, digest) {
		err = errDirectoryDigest
	}
	return data, err
}

// addonDetail returns one detail file. Requests for the same one share a read
// that outlives a caller who gives up; a failed read is not kept.
func (a *App) addonDetail(ctx context.Context, digest string) (addon.Detail, error) {
	var detail addon.Detail
	details := &a.addons.details
	details.mu.Lock()
	data := details.rows[digest]
	details.mu.Unlock()
	if data == nil {
		read := details.flights.DoChan(digest, func() (any, error) {
			readCtx, cancel := context.WithTimeout(a.backgroundParent(), addonDetailWait)
			defer cancel()
			data, err := a.fetchDirectoryFile(readCtx, "details", digest, addonDetailLimit)
			if err != nil {
				return nil, err
			}
			details.mu.Lock()
			defer details.mu.Unlock()
			if details.rows == nil {
				details.rows = make(map[string][]byte)
			}
			if details.rows[digest] == nil {
				details.rows[digest] = data
				details.order = append(details.order, digest)
				if len(details.order) > addonDetailsKept {
					delete(details.rows, details.order[0])
					details.order = details.order[1:]
				}
			}
			return data, nil
		})
		select {
		case result := <-read:
			if errors.Is(result.Err, errDirectoryDigest) {
				return detail, addonProblem{Code: "plugin_package_mismatch"}
			}
			if result.Err != nil {
				return detail, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
			}
			data, _ = result.Val.([]byte)
		case <-ctx.Done():
			return detail, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	}
	if json.Unmarshal(data, &detail) != nil {
		return detail, addonProblem{Code: "plugin_package_mismatch"}
	}
	return detail, nil
}

// releaseSummary is what the directory says about a release. With only the
// preloaded packages it is worked out from them.
func (a *App) releaseSummary(index *addon.Index, release addon.Release, local bool) (addon.Summary, bool) {
	if !local {
		return index.Summary(release.Name, release.Version)
	}
	if summary, found := a.addons.details.local.Load(release.ManifestSHA256); found {
		return summary, true
	}
	candidate, err := a.localPackageCandidate(release, "")
	if err != nil {
		return addon.Summary{}, false
	}
	summary := candidate.Manifest.Summary(release.Source)
	a.addons.details.local.Store(release.ManifestSHA256, summary)
	return summary, true
}

// localPackageCandidate reads a preloaded package and nothing else.
func (a *App) localPackageCandidate(release addon.Release, origin string) (addonCandidate, error) {
	artifact, found := addonPackageArtifact(release)
	if !found {
		return addonCandidate{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	data, found := a.readLocalAddonArtifact(artifact.SHA256)
	if !found {
		return addonCandidate{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	return a.addonPackageCandidate(release, origin, data)
}

// readAddonDetail is the candidate a person or an agent looks at: the same
// checks and preview hash as the package, without its views and icon bytes.
// An address, a folder or a release without a summary has only its package.
func (a *App) readAddonDetail(ctx context.Context, input addonInstallInput) (addonCandidate, error) {
	if input.Name == "" || input.URL != "" || input.Path != "" {
		return a.resolveAddonCandidate(ctx, input)
	}
	release, origin, local, err := a.pickAddonRelease(ctx, input.Name, input.Version)
	if err != nil {
		return addonCandidate{}, err
	}
	if a.addonNeedsNewerCore(release.MinCore) {
		return addonCandidate{}, addonProblem{Code: "plugin_protocol_unsupported", NeedCore: release.MinCore}
	}
	if local {
		return a.localPackageCandidate(release, origin)
	}
	index, _ := a.addonDirectoryNow()
	summary, found := index.Summary(release.Name, release.Version)
	if !found {
		return a.resolveAddonCandidate(ctx, input)
	}
	detail, err := a.addonDetail(ctx, summary.DetailSHA256)
	if err != nil {
		return addonCandidate{}, err
	}
	files := addonFiles{PluginJSON: []byte(detail.Plugin), Skill: detail.Skill}
	if detail.MCP != "" {
		files.MCPJSON = []byte(detail.MCP)
	}
	manifest, err := a.checkAddonFiles(release, files)
	if err != nil {
		return addonCandidate{}, err
	}
	if summary.Icon != nil {
		icon := *summary.Icon
		manifest.Icon = &icon
	}
	said := manifest.Summary(release.Source)
	said.DetailSHA256 = summary.DetailSHA256
	if !reflect.DeepEqual(said, summary) {
		a.log.Warn("plugin summary differs from its manifest", zap.String("plugin", release.Name), zap.String("version", release.Version))
	}
	return addonCandidate{Release: release, Origin: origin, Manifest: manifest, Skill: detail.Skill}, nil
}

// addonHasDetail reports whether the directory has a detail file to look at
// before a package is read: not for an address, a folder, a preloaded package or
// a release without a summary.
func (a *App) addonHasDetail(ctx context.Context, input addonInstallInput) (bool, error) {
	if input.Name == "" || input.URL != "" || input.Path != "" {
		return false, nil
	}
	release, _, local, err := a.pickAddonRelease(ctx, input.Name, input.Version)
	if err != nil || local {
		return false, err
	}
	index, _ := a.addonDirectoryNow()
	_, found := index.Summary(release.Name, release.Version)
	return found, nil
}

// previewMismatch says why a package does not match what was shown. When the
// directory still shows exactly that, looking again cannot help.
func (a *App) previewMismatch(ctx context.Context, input addonInstallInput, shown string) error {
	ctx, cancel := context.WithTimeout(ctx, addonLookWait)
	defer cancel()
	if detailed, err := a.addonHasDetail(ctx, input); err == nil && detailed {
		if now, err := a.readAddonDetail(ctx, input); err == nil && now.preview(input).PreviewHash == shown {
			return addonProblem{Code: "plugin_package_mismatch"}
		}
	}
	return addonProblem{Code: "plugin_preview_stale"}
}

// directoryIcon fetches an icon the directory names and keeps it.
func (a *App) directoryIcon(ctx context.Context, digest string) (addon.Icon, error) {
	index, local := a.addonDirectoryNow()
	if index == nil {
		return addon.Icon{}, addonProblem{Code: "not_found"}
	}
	if local {
		return a.preloadedIcon(ctx, index, digest)
	}
	named, found := index.Icon(digest)
	if !found {
		return addon.Icon{}, addonProblem{Code: "not_found"}
	}
	body, err := a.fetchDirectoryFile(ctx, "icons", digest, addon.MaxIconBytes)
	if errors.Is(err, errDirectoryDigest) {
		return addon.Icon{}, addonProblem{Code: "not_found"}
	}
	if err != nil {
		return addon.Icon{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	file := "assets/icon.png"
	if named.Type == "image/svg+xml" {
		file = "assets/icon.svg"
	}
	icon, ok := addon.SelectIcon(map[string][]byte{file: body})
	if !ok {
		return addon.Icon{}, addonProblem{Code: "not_found"}
	}
	if err := a.addons.putIcon(ctx, icon, true, time.Now()); err != nil {
		return addon.Icon{}, err
	}
	return icon, nil
}

// preloadedIcon takes an icon from the preloaded packages, without the network.
func (a *App) preloadedIcon(ctx context.Context, index *addon.Index, digest string) (addon.Icon, error) {
	for _, release := range index.Plugins {
		summary, found := a.releaseSummary(index, release, true)
		if !found || summary.Icon == nil || summary.Icon.SHA256 != digest {
			continue
		}
		candidate, err := a.localPackageCandidate(release, "")
		if err != nil {
			return addon.Icon{}, err
		}
		if candidate.Icon == nil {
			break
		}
		return *candidate.Icon, a.addons.putIcon(ctx, *candidate.Icon, true, time.Now())
	}
	return addon.Icon{}, addonProblem{Code: "not_found"}
}

// addonListing is a list entry from the summary. Without one only what the
// release entry itself says is known, and no package is read for it.
func (a *App) addonListing(index *addon.Index, release addon.Release, local bool) wire.PluginListing {
	listing := wire.PluginListing{
		Name: release.Name, DisplayName: wire.LocalText{ZH: release.Name, EN: release.Name},
		Version: release.Version, Source: wire.PluginSource(release.Source),
		App: release.App != nil && *release.App, FileExtensions: release.FileExtensions, NotifyEvents: release.NotifyEvents,
	}
	summary, found := a.releaseSummary(index, release, local)
	if !found {
		return listing
	}
	listing.DisplayName, listing.Description = wire.LocalText(summary.DisplayName), wire.LocalText(summary.Description)
	listing.Category, listing.App, listing.Connects = summary.Category, summary.App, &summary.Connects
	if len(summary.FileExtensions) > 0 || !summary.App {
		listing.FileExtensions = slices.Clone(summary.FileExtensions)
	}
	if len(summary.NotifyEvents) > 0 {
		listing.NotifyEvents = slices.Clone(summary.NotifyEvents)
	}
	if summary.Icon != nil {
		listing.IconSHA256 = summary.Icon.SHA256
	}
	return listing
}
