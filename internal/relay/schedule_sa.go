package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

func init() {
	registerScheduleGroup("sa", func(a *App, scheduler *schedule.Scheduler) {
		s := &a.infSAState
		s.scheduleMu.Lock()
		s.scheduler = scheduler
		s.handles = make(map[string]*schedule.Handle)
		if s.enabled == nil {
			s.enabled = make(map[string]bool)
		}
		s.scheduleMu.Unlock()
		for _, job := range a.saJobs() {
			spec := job.Spec
			probe := spec.Probe
			spec.Probe = func(ctx context.Context) (bool, error) {
				s.scheduleMu.Lock()
				enabled := s.enabled[spec.Name]
				s.scheduleMu.Unlock()
				if !enabled {
					return false, nil
				}
				return probe(ctx)
			}
			h, err := scheduler.Register(spec, job.Run)
			if err != nil {
				panic(err)
			}
			s.scheduleMu.Lock()
			s.handles[spec.Name] = h
			s.scheduleMu.Unlock()
		}
	})
}

func saJobSpec(name string, every time.Duration, budget schedule.Budget, probe schedule.ProbeFunc, run schedule.RunFunc) schedule.Job {
	return schedule.SAJob(name, every, budget, probe, run)
}

func saWorked(fn func(context.Context)) schedule.RunFunc {
	return schedule.RunWork(fn)
}

func saDrain(fn func(context.Context) int) schedule.RunFunc {
	return func(ctx context.Context) (schedule.Outcome, error) {
		if n := fn(ctx); n > 0 {
			return schedule.Worked, ctx.Err()
		}
		return schedule.Idle, ctx.Err()
	}
}

func (a *App) saJobs() []schedule.Job {
	a.infSAState.jobsOnce.Do(func() { a.infSAState.jobs = a.buildSAJobs() })
	return a.infSAState.jobs
}

// Per-minute soft limits retain each queue's existing cadence and batch cap.
// Reads include one cheap probe, the status streams where applicable, and the
// per-record storage work; a renewal remains part of its enclosing job budget.
func saBatchBudget(every time.Duration, batch, extraReads int) schedule.Budget {
	runs := int((time.Minute + every - 1) / every)
	return schedule.Budget{Reads: runs * (1 + extraReads + batch*8), Writes: runs * batch * 8, Tx: runs * batch, RowsWritten: runs * batch * 16}
}
