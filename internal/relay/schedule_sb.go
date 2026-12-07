package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

func init() {
	registerScheduleBound("sb", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "machine.update.recovery", Every: fleetUpdatePolicy.Heartbeat, IdleMax: fleetUpdatePolicy.Heartbeat, FixedInterval: true, Probe: a.machineUpdateRecoveryDueSB, Scope: schedule.Local, Budget: schedule.Budget{Reads: 600, Writes: 600, Tx: 600, RowsWritten: 3000}}, func(ctx context.Context) (schedule.Outcome, error) {
			a.sweepMachineUpdateRecovery(ctx, time.Now().UTC())
			return schedule.Worked, nil
		}
	}, func(a *App, h *schedule.Handle) { a.updateRecoverySchedule = h })
}
