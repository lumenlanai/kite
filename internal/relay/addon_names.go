package relay

// addon_names.go: whether a plugin's name and tool prefix are free to take.

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

// addonCanInstall checks that the names are free, unless the plugin is installed
// here already: the install then answers with it.
func (a *App) addonCanInstall(ctx context.Context, m *addon.Manifest, source wire.PluginSource, scope wire.MCPSource, scopeID string) error {
	_, err := a.addonInstallNamed(ctx, scope, scopeID, m.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return a.addonCanClaim(m, source, scope, scopeID, "", false)
	}
	return err
}

func (a *App) addonCanClaim(m *addon.Manifest, source wire.PluginSource, scope wire.MCPSource, scopeID, except string, preserveName bool) error {
	if err := a.addons.ready(); err != nil {
		return addonLoadProblem(err)
	}
	names, available := a.addonCatalogNamesNow()
	if preserveName {
		names, available = nil, true
	}
	if source == "third_party" && !available {
		return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
	}
	return addonLoadProblem(a.addonPrefixFree(m, scope, scopeID, except, source, names))
}

func (a *App) addonPrefixFree(m *addon.Manifest, scope wire.MCPSource, scopeID, exceptID string, source wire.PluginSource, catalogNames addonCatalogNames) error {
	if err := a.addons.ready(); err != nil {
		return err
	}
	if source != "official" && source != "builtin" &&
		(daemonext.IsHubProductName(m.ToolPrefix) || daemonext.IsHubProductName(m.Name)) {
		return &addon.PrefixConflict{}
	}
	if source == "third_party" {
		_, nameReserved := catalogNames[m.Name]
		_, prefixReserved := catalogNames[m.ToolPrefix]
		if nameReserved || prefixReserved {
			return &addon.PrefixConflict{}
		}
	}
	registered := a.descriptionNames()
	return addon.CheckPrefix(m, func(name string) bool {
		return slices.Contains(registered, name)
	}, func(prefix string) *addon.PrefixConflict {
		return a.addons.prefixConflict(scope, scopeID, prefix, exceptID)
	})
}
