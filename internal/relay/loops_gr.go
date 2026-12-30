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
		return objectProbeSpec(a, 5*time.Minute), schedule.RunError(a.groupObjects.probe)
	})
	registerSchedule("gr", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{
			Name: "gr.objects.sweep", Every: 24 * time.Hour, FixedInterval: true, Scope: schedule.Global, Timeout: 5 * time.Minute,
			Budget: schedule.Budget{Reads: 12000},
		}, schedule.RunWork(a.groupSweepOrphanObjects)
	})
}

// objectProbeSpec 构造对象存储探测任务；ObjectStoreOptional 下显式把 IdleMax 设为 Every，
// 让连续失败也保持每 5 分钟重试一次，不退避到默认的 8 倍间隔。
func objectProbeSpec(a *App, every time.Duration) schedule.Spec {
	spec := schedule.Spec{
		Name: "gr.objects.probe", Every: every, FixedInterval: true, Scope: schedule.Local, NoDB: true,
		Probe: func(context.Context) (bool, error) { return a.groupObjects.store != nil, nil },
	}
	if a.caps.ObjectStoreOptional {
		spec.IdleMax = every
	}
	return spec
}
