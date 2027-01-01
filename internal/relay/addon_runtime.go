package relay

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
)

type addonRuntime struct {
	addons               addonStore
	addonInvokes         addonPendingCalls
	addonDefaults        []string
	addonFirstPartyHosts []string
	addonOpsOverlay      func([]ext.OpsCatalogEntry) []ext.OpsCatalogEntry
	addonRunner          atomic.Pointer[addonRunnerClient]
	// runnerLife, when set, ends the child runner; shutdown keeps it past the signal.
	runnerLife          context.Context
	addonPinsForTest    []addonpins.Pin
	addonAppPinsForTest []addonpins.Pin
	addonKeysForTest    addonsig.KeySet
	addonBackfill       addonBackfillState
	addonLocal          addonLocalCalls
	appTickets          appTicketStore
	appCallRate         appRateLimiter
	appStateRate        appRateLimiter
	appNews             appNews // application change notices
}

func (a *App) opsPins() []addonpins.Pin {
	if a.addonPinsForTest != nil {
		return slices.Clone(a.addonPinsForTest)
	}
	return slices.Clone(addonpins.Official)
}

func (a *App) initAddonRuntime(parent context.Context) {
	a.installAddonCapabilities()
	a.initAddonStore(parent)
	a.mcp.store.addons = &a.addons
}

func addonRunOptions(candidate addonCandidate) []string {
	return candidate.Manifest.RunOptions(candidate.Release.Source)
}
