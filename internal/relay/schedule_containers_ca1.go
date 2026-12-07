package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
)

type containerProviderProbe interface {
	ProbeDue(time.Time) bool
	Probe(context.Context)
}

func init() {
	registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
		gate := func() containerProviderProbe {
			if containers := a.Operations(); containers != nil {
				g, _ := containers.provider.(containerProviderProbe)
				return g
			}
			return nil
		}
		return schedule.Spec{Name: "ca1.container.provider.check", Every: time.Minute, Scope: schedule.Local, Budget: schedule.Budget{}, Probe: func(context.Context) (bool, error) { g := gate(); return g != nil && g.ProbeDue(time.Now()), nil }}, func(ctx context.Context) (schedule.Outcome, error) {
			if g := gate(); g != nil {
				g.Probe(ctx)
			}
			return schedule.Worked, nil
		}
	})
	registerScheduleGroup("ca1", func(a *App, s *schedule.Scheduler) {
		state := a.containerState.Load()
		if state == nil || state.service == nil {
			return
		}
		ctx, cancel := context.WithTimeout(schedule.WithSource(a.backgroundParent(), "ca1.container.restore"), 30*time.Second)
		if err := a.restoreContainerRuntime(ctx, *state); err != nil {
			// A recovery failure applies only to the installation being recovered.
			unavailable := *state
			unavailable.ready = false
			a.containerState.CompareAndSwap(state, &unavailable)
			a.log.Warn("container recovery unavailable; new starts disabled")
		}
		cancel()
		ctx, cancel = context.WithTimeout(schedule.WithSource(a.backgroundParent(), "ca1.container.run.recover"), 30*time.Second)
		if err := a.recoverHostedRuns(ctx); err != nil {
			a.log.Warn("hosted run recovery pending")
		}
		cancel()
	})
	registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "ca1.container.deadlines", Every: time.Second, Scope: schedule.Local, Budget: schedule.Budget{Reads: 200, Writes: 200, Tx: 100, RowsWritten: 200}, Probe: func(context.Context) (bool, error) {
			control := a.Timers()
			return control != nil && control.due(time.Now().UnixMilli()), nil
		}}, func(ctx context.Context) (schedule.Outcome, error) { return a.containerDeadlineRound(ctx) }
	})
	registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "ca1.container.storage.check", Every: time.Hour, Scope: schedule.Local, Budget: schedule.Budget{Reads: 1}, Probe: func(context.Context) (bool, error) { return a.containerStorage != nil, nil }}, func(ctx context.Context) (schedule.Outcome, error) {
			return schedule.Worked, a.containerStorage.selfCheck(ctx)
		}
	})
	registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
		runner, installed := installedOperation[ext.WorkloadScheduler](a.plugins)
		return schedule.Spec{Name: "ca1.container.run.queue", Every: 10 * time.Second, Scope: schedule.Global, Budget: schedule.Budget{Reads: 1000, Writes: 1000, Tx: 1000, RowsWritten: 1000}, Probe: func(context.Context) (bool, error) {
				return installed && a.containerRuns != nil && a.containerRuns.Due(), nil
			}}, func(ctx context.Context) (schedule.Outcome, error) {
				if !installed {
					return schedule.Idle, nil
				}
				return schedule.Worked, runner.RunWorkloadQueue(ctx)
			}
	})
	registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "ca1.container.outputs", Every: 24 * time.Hour, Scope: schedule.Global, Budget: schedule.Budget{Reads: 10000, Writes: 10000, Tx: 10000, RowsWritten: 10000}, Probe: func(context.Context) (bool, error) { return a.containerRuns != nil, nil }}, func(ctx context.Context) (schedule.Outcome, error) {
			return schedule.Worked, a.containerRuns.SweepOutputs(ctx, time.Now())
		}
	})
	for _, job := range []struct {
		name, kind string
		every      time.Duration
	}{{"release", "release", 10 * time.Minute}, {"archive", "archive", 24 * time.Hour}} {
		registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
			return schedule.Spec{Name: "ca1.container." + job.name, Every: job.every, Scope: schedule.Global, Budget: schedule.Budget{Reads: 10000, Writes: 10000, Tx: 10000, RowsWritten: 10000}, Probe: func(context.Context) (bool, error) { return a.Operations() != nil, nil }}, func(ctx context.Context) (schedule.Outcome, error) {
				return schedule.Worked, a.sweepContainers(ctx, job.kind)
			}
		})
	}
}
