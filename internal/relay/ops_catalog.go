package relay

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

const (
	// opsCatalogWait is how long a request waits for plugins not read yet. Each
	// is read on its own, so a slow one costs no other its place.
	opsCatalogWait = 3 * time.Second
	// opsCatalogRead bounds one read, which goes on after the request stopped
	// waiting so that the next one finds it.
	opsCatalogRead = 20 * time.Second
)

// opsCatalogCache keeps what each plugin's published package says. A release is
// pinned by digests, so it is read again only when the directory offers another.
type opsCatalogCache struct {
	mu      sync.Mutex
	rows    map[string]opsCatalogRow
	flights singleflight.Group
}

type opsCatalogRow struct {
	release string
	offered bool // an operations service that has something to connect
	entry   ext.OpsCatalogEntry
}

// opsCatalog is the services that can be connected. unknown names the plugins
// that could not be read and were never read before, so whether they belong
// here is not known.
type opsCatalog struct {
	entries []wire.OpsCatalogEntry
	unknown []string
}

// opsNeedsConnection reports whether there is anything to connect: a plugin with
// no server, no credential and no account connection only shows things.
func opsNeedsConnection(manifest *addon.Manifest) bool {
	return len(manifest.Servers) > 0 || manifest.CredentialSpec("") != nil || manifest.Connect != nil
}

// opsConnectable keeps a plugin with nothing to connect, such as the
// operations app itself, out of the connected services. Every install has a
// service record, so having one does not tell.
func (a *App) opsConnectable(ctx context.Context, service mcpService) bool {
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return false
	}
	manifest, err := install.manifest()
	return err == nil && opsNeedsConnection(manifest)
}

func (a *App) opsViews(ctx context.Context) opsCatalog {
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	listings := maps.Clone(a.addons.catalog.listings)
	a.addons.mu.RUnlock()
	result := opsCatalog{entries: []wire.OpsCatalogEntry{}}
	if index == nil && a.cfg.addonIndexURL == "" {
		return result
	}
	names, pinned := map[string]bool{}, map[string]bool{}
	if index != nil {
		for _, release := range index.Plugins {
			names[release.Name] = true
		}
		for _, builtin := range index.Builtin {
			names[builtin.Name] = true
		}
	}
	for _, pin := range a.opsPins() {
		names[pin.Name], pinned[pin.Name] = true, true
	}
	ordered := slices.Sorted(maps.Keys(names))
	type answer struct {
		row    opsCatalogRow
		known  bool // row holds something read earlier or now
		unread bool
	}
	answers := make([]answer, len(ordered))
	deadline, cancel := context.WithTimeout(ctx, opsCatalogWait)
	defer cancel()
	var group sync.WaitGroup
	for i, name := range ordered {
		group.Go(func() {
			row, known, err := a.opsCatalogRow(deadline, index, name)
			answers[i] = answer{row: row, known: known, unread: err != nil && !opsCatalogRefused(err)}
		})
	}
	group.Wait()
	for i, name := range ordered {
		got := answers[i]
		switch {
		case got.known && got.row.offered:
			result.entries = append(result.entries, a.opsCatalogView(a.opsOverlay(got.row.entry)))
		case got.known || !got.unread:
		case listings[name].Category == "ops" && !listings[name].App, listings[name].Name == "" && pinned[name]:
			result.entries = append(result.entries, opsUnreadView(name, listings[name]))
		case listings[name].Name == "":
			result.unknown = append(result.unknown, name)
		}
	}
	return result
}

// opsCatalogRow reads one plugin, waiting no longer than ctx. known reports
// that row is of the release the directory offers now; what an earlier one said
// is never given in its place.
func (a *App) opsCatalogRow(ctx context.Context, index *addon.Index, name string) (opsCatalogRow, bool, error) {
	cache := &a.mcp.catalog
	cache.mu.Lock()
	old, known := cache.rows[name]
	cache.mu.Unlock()
	if index == nil {
		return opsCatalogRow{}, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	release, found, needCore := a.latestAddonReleaseForCore(index, name, "", revoked)
	if *failed {
		return opsCatalogRow{}, false, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if !found {
		if needCore != "" {
			return opsCatalogRow{}, false, addonProblem{Code: "plugin_protocol_unsupported", NeedCore: needCore}
		}
		return opsCatalogRow{}, false, addonProblem{Code: "not_found"}
	}
	identity, err := json.Marshal(release)
	if err != nil {
		return opsCatalogRow{}, false, err
	}
	if known && old.release == string(identity) {
		return old, true, nil
	}
	read := cache.flights.DoChan(name+"\x00"+string(identity), func() (any, error) {
		readCtx, cancel := context.WithTimeout(a.backgroundParent(), opsCatalogRead)
		defer cancel()
		candidate, err := a.resolveAddonCandidate(readCtx, addonInstallInput{Name: name, Version: release.Version})
		if err != nil {
			return nil, err
		}
		row := opsCatalogRow{release: string(identity)}
		if options := addonRunOptions(candidate); candidate.Manifest.Category == "ops" && len(options) > 0 && opsNeedsConnection(candidate.Manifest) {
			row.offered = true
			row.entry = candidate.Manifest.OpsEntry(wire.PluginSource(candidate.Release.Source), options[0])
		}
		cache.mu.Lock()
		if cache.rows == nil {
			cache.rows = make(map[string]opsCatalogRow)
		}
		cache.rows[name] = row
		cache.mu.Unlock()
		return row, nil
	})
	select {
	case result := <-read:
		if result.Err != nil {
			return opsCatalogRow{}, false, result.Err
		}
		row, _ := result.Val.(opsCatalogRow)
		return row, true, nil
	case <-ctx.Done():
		return opsCatalogRow{}, false, ctx.Err()
	}
}

// opsCatalogRefused reports a plugin this server cannot offer at all, as opposed
// to one it could not read this time.
func opsCatalogRefused(err error) bool {
	var problem addonProblem
	if !errors.As(err, &problem) {
		return false
	}
	switch problem.Code {
	case "not_found", "plugin_revoked", "plugin_protocol_unsupported", "plugin_requires_unsupported":
		return true
	}
	return false
}

func (a *App) opsCatalogView(entry ext.OpsCatalogEntry) wire.OpsCatalogEntry {
	_, cloud := a.mcpCredentialVault().(ext.OpsVaultBinding)
	view := wire.OpsCatalogEntry{
		ID: entry.ID, Name: entry.Name, Blurb: entry.Blurb, Source: entry.Source,
		AuthKind: entry.Auth.Kind, Fields: make([]wire.OpsCredField, 0, len(entry.Auth.Fields)),
		Provides: entry.Provides, Help: entry.Auth.Help, CloudServers: cloud && entry.Standard["create_server"] != "",
		Tools: make([]wire.OpsToolView, 0, len(entry.Tools)),
	}
	for _, field := range entry.Auth.Fields {
		view.Fields = append(view.Fields, field.OpsCredField)
	}
	for _, tool := range entry.Tools {
		if !tool.Internal {
			view.Tools = append(view.Tools, wire.OpsToolView{Name: tool.Name, Label: tool.Label, Risk: tool.Risk})
		}
	}
	return view
}

func opsUnreadView(name string, listing wire.PluginListing) wire.OpsCatalogEntry {
	view := wire.OpsCatalogEntry{
		ID: name, Name: listing.DisplayName, Blurb: listing.Description, Unread: true,
		Fields: []wire.OpsCredField{}, Provides: []string{}, Tools: []wire.OpsToolView{},
	}
	if listing.Name == "" {
		view.Name = wire.LocalText{ZH: name, EN: name}
	}
	return view
}

// withConnected fills in what the directory could not be read for from the
// installed plugins behind the connections, so a connected service keeps its
// sections.
func (c opsCatalog) withConnected(views []wire.OpsCatalogEntry) opsCatalog {
	for _, view := range views {
		if i := slices.IndexFunc(c.entries, func(e wire.OpsCatalogEntry) bool { return e.ID == view.ID }); i >= 0 {
			if c.entries[i].Unread {
				c.entries[i] = view
			}
		} else if i := slices.Index(c.unknown, view.ID); i >= 0 {
			c.entries = append(c.entries, view)
			c.unknown = slices.Delete(c.unknown, i, i+1)
		}
	}
	return c
}
