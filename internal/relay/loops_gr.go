package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

func init() {
	registerLoop("gr", "runGroupWorker", loopPhase("main.runGroupWorker"), func(ctx context.Context, a *App) { a.runGroupWorker(ctx) })
	registerSchedule("gr", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{
			Name: "gr.groups.reconcile", Every: groupReconcileInterval, FixedInterval: true, Scope: schedule.Local,
			Budget: schedule.Budget{Reads: 12000, Writes: 4000, Tx: 1000, RowsWritten: 10000},
		}, schedule.RunWork(a.groupReconcile)
	})
	registerSchedule("gr", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{
			Name: "gr.objects.probe", Every: 5 * time.Minute, FixedInterval: true, Scope: schedule.Local, NoDB: true,
			Probe: func(context.Context) (bool, error) { return a.groupObjects.store != nil, nil },
		}, schedule.RunError(a.groupObjects.probe)
	})
	registerSchedule("gr", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{
			Name: "gr.objects.sweep", Every: 24 * time.Hour, FixedInterval: true, Scope: schedule.Global, Timeout: 5 * time.Minute,
			Budget: schedule.Budget{Reads: 12000},
		}, schedule.RunWork(a.groupSweepOrphanObjects)
	})
}
