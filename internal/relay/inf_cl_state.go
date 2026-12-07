package relay

import (
	"sync"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

type infCLState struct {
	scheduleLanes   map[string]string
	scheduleBinders map[string]func(*App, *schedule.Handle)
	cache           *cache.Registry
	sessionWritesCL *cache.Resident
	infMu           sync.Mutex
}

func (s *infCLState) init(a *App) error {
	if s.cache == nil {
		s.cache = cache.NewRegistry(cache.NoopBus(), relayCacheObserver{})
	}
	a.bindResidentsCL()
	return nil
}
func (a *App) initInfStates() error {
	if err := a.infCLState.init(a); err != nil {
		return err
	}
	if err := a.infINState.init(a); err != nil {
		return err
	}
	if err := a.infDMState.init(a); err != nil {
		return err
	}
	if err := a.infUSState.init(a); err != nil {
		return err
	}
	if err := a.infSAState.init(a); err != nil {
		return err
	}
	if err := a.infSBState.init(a); err != nil {
		return err
	}
	if err := a.infCA1State.init(a); err != nil {
		return err
	}
	if err := a.infCA2State.init(a); err != nil {
		return err
	}
	// Runtime and Ledger bind to the active scheduler in lane groups.
	// Verify runs after those groups, before main starts any scheduled work.
	return nil
}

func newInfCLState(db any) infCLState {
	if pg, ok := db.(*MySQLStore); ok && pg != nil && pg.startup != nil && !pg.startup.ready.Load() {
		panic("relay: cache initialization before schema migrations completed")
	}
	return infCLState{cache: cache.NewRegistry(cache.NoopBus(), relayCacheObserver{})}
}
