package relay

import (
	"context"
	"time"
)

func (a *App) machineUpdateRecoveryDueSB(ctx context.Context) (bool, error) {
	if a.upgradeWaiting.db == nil {
		return false, nil
	}
	a.upgradeWaiting.mu.Lock()
	pending := len(a.upgradeWaiting.rows) > 0
	a.upgradeWaiting.mu.Unlock()
	if pending && len(a.registry.List()) > 0 {
		return true, nil
	}
	now := time.Now().UTC()
	return sbExists(ctx, a.upgradeWaiting.db, `SELECT EXISTS(SELECT 1 FROM machine_update_runs WHERE (outcome='dispatched' AND dispatched_at IS NOT NULL AND dispatched_at<=?) OR (outcome='scheduled' AND started_at IS NOT NULL AND started_at<=?) LIMIT 1)`, now.Add(-fleetUpdatePolicy.InstallTimeout), now.Add(-fleetUpdatePolicy.ScheduleWindow))
}
