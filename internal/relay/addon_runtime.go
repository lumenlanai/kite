package relay

import (
	"context"
	"sync/atomic"

	"github.com/lumenlanai/kite/ext"
)

type addonRuntime struct {
	addons               addonStore
	addonInvokes         addonPendingCalls
	addonDefaults        []string
	addonFirstPartyHosts []string
	addonOpsOverlay      func([]ext.OpsCatalogEntry) []ext.OpsCatalogEntry
	addonRunner          atomic.Pointer[addonRunnerClient]
}

func (a *App) initAddonRuntime(parent context.Context) {
	a.installAddonCapabilities()
	a.initAddonStore(parent)
	a.mcp.store.addons = &a.addons
}
