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
	// A notification plugin is sent from the service, so it runs on the cloud
	// runner only, whatever its servers are; other sources cannot run there.
	if candidate.Manifest.Notify != nil {
		if source := candidate.Release.Source; source == "builtin" || source == "third_party" {
			return []string{}
		}
		return []string{"cloud"}
	}
	for _, server := range candidate.Manifest.Servers {
		if server.Command != "" {
			switch {
			case candidate.Release.Source == "builtin":
				// Built-in plugins run only as remote services (A9).
				return []string{}
			case candidate.Release.Source == "third_party":
				return []string{"machine"}
			default:
				return []string{"machine", "cloud"}
			}
		}
	}
	return []string{"remote"}
}
