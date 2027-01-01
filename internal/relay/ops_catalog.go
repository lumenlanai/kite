package relay

import (
	"context"
	"maps"
	"slices"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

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

// opsViews lists the services that can be connected, from the directory's
// summaries. A pinned service without one is listed by its name.
func (a *App) opsViews(ctx context.Context) ([]wire.OpsCatalogItem, error) {
	items := []wire.OpsCatalogItem{}
	index, local := a.addonDirectoryNow()
	if index == nil {
		if a.cfg.addonIndexURL == "" {
			return items, nil
		}
		return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	names, pinned := map[string]bool{}, map[string]bool{}
	for _, release := range index.Plugins {
		names[release.Name] = true
	}
	for _, pin := range a.opsPins() {
		pinned[pin.Name] = true
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		release, found, _ := a.latestAddonReleaseForCore(index, name, "", revoked)
		if *failed {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if !found {
			continue
		}
		summary, described := a.releaseSummary(index, release, local)
		switch {
		case described && summary.OpsSource != "":
			items = append(items, wire.OpsCatalogItem{ID: name, Name: wire.LocalText(summary.DisplayName),
				Blurb: wire.LocalText(summary.Description), Source: summary.OpsSource})
		case !described && pinned[name]:
			items = append(items, wire.OpsCatalogItem{ID: name, Name: wire.LocalText{ZH: name, EN: name}})
		}
	}
	return items, nil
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
