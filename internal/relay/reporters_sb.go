package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

type reportTask struct {
	every time.Duration
	probe schedule.ProbeFunc
	flush func(context.Context)
	start func(context.Context)
}

func (a *App) startReport(ctx context.Context, name string) {
	if t, ok := a.reportTasks[name]; ok {
		t.start(ctx)
	}
}

func (a *App) reporterJobsSB() []schedule.Job {
	budget := schedule.Budget{Reads: 1200, Writes: 2400, Tx: 1200, RowsWritten: 12000}
	var jobs []schedule.Job
	for _, name := range []string{"ops", "usage", "exception", "audit"} {
		t, ok := a.reportTasks[name]
		if !ok {
			t.every = 10 * time.Second
			if name == "audit" {
				t.every = time.Minute
			}
			t.probe = func(context.Context) (bool, error) { return false, nil }
			t.flush = func(context.Context) {}
		}
		jobs = append(jobs, sbSpec("sb.report."+name, t.every, budget, t.probe, sbWork(t.flush)))
	}
	return jobs
}
