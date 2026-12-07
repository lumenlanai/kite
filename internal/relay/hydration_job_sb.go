package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

func (a *App) hydrationJobSB() schedule.Job {
	every := sessionHydrationRetryInterval
	if every <= 0 {
		every = 30 * time.Second
	}
	job := sbSpec("sb.session.hydration", every, schedule.Budget{Reads: 600, Writes: 600, Tx: 300, RowsWritten: 6000}, func(context.Context) (bool, error) { return a.sessions != nil && !a.sessions.HydrationReady(), nil }, func(ctx context.Context) (schedule.Outcome, error) {
		if err := a.sessions.RecoverHydration(); err != nil {
			return schedule.Failed, err
		}
		a.convergeRecoveredDaemonEnds()
		a.hydrationDoneOnceSB.Do(func() { close(a.hydrationDoneSB) })
		return schedule.Worked, nil
	})
	if every < time.Second {
		job.Spec.FastReason = "Only tests shorten sessionHydrationRetryInterval; the production retry interval is 30 seconds."
	}
	return job
}
