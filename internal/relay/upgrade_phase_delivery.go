package relay

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/wire"
)

var errDeliveryUpgradeDraining = errors.New("daemon_upgrading")

func (a *App) wakePhaseDrain(sessionID string) {
	s, ok := a.sessions.Get(sessionID)
	if ok && a.upgradeScheduler.isDraining(s.MachineID) {
		go a.maybeDispatchDeferredUpgrade(s.MachineID)
	}
}

// reservePhaseDelivery serializes admission with the drain flag. A drain may
// begin while a reserved operation is in flight, but it must wait for it.
func (s *daemonUpgradeScheduler) reservePhaseDelivery(machineID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.drainingTarget != "" {
		return false
	}
	state.pendingDeliveries++
	return true
}

func (s *daemonUpgradeScheduler) completePhaseDelivery(machineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil && state.pendingDeliveries > 0 {
		state.pendingDeliveries--
	}
}

func (s *daemonUpgradeScheduler) pendingPhaseDeliveries(machineID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil {
		return state.pendingDeliveries
	}
	return 0
}

func (a *App) createPhaseDelivery(ctx context.Context, machineID string, d sessionDelivery) (sessionDelivery, error) {
	if !a.upgradeScheduler.reservePhaseDelivery(machineID) {
		return sessionDelivery{}, errDeliveryUpgradeDraining
	}
	defer a.releasePhaseDelivery(machineID)
	if s, ok := a.sessions.Get(d.SessionID); ok && s.Phase == wire.PhasePreparing {
		now := a.deliveries.timeNow().UTC()
		d.Outcome, d.Reason, d.WaitingSince, d.Revision = wire.DeliverWaiting, wire.WaitStart, &now, 1
	}
	return a.deliveries.create(ctx, d)
}

func (a *App) releasePhaseDelivery(machineID string) {
	a.upgradeScheduler.completePhaseDelivery(machineID)
	if a.upgradeScheduler.isDraining(machineID) {
		go a.maybeDispatchDeferredUpgrade(machineID)
	}
}

func (a *App) reservePhaseDeliveryDispatch(sessionID string) (func(), bool) {
	s, ok := a.sessions.Get(sessionID)
	if !ok || !a.upgradeScheduler.reservePhaseDelivery(s.MachineID) {
		return nil, false
	}
	return func() { a.releasePhaseDelivery(s.MachineID) }, true
}
