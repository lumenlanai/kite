package relay

import (
	"slices"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

// addonCatalogNames contains names and prefixes reserved by the official directory.
type addonCatalogNames map[string]struct{}

func (a *App) addonPrefixFree(m *addon.Manifest, scope wire.MCPSource, scopeID, exceptID string, source wire.PluginSource, catalogNames addonCatalogNames) error {
	if a.addons.loadErr != nil {
		return a.addons.loadErr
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
