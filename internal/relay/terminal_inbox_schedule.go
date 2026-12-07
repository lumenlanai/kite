package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

func terminalInboxScheduleSpecs() []schedule.Spec {
	return []schedule.Spec{
		// Preserve the 1s fallback, batch of 128 and immediate event wakeups. A
		// durable event remains retryable if the existing lease-sized run expires.
		{Name: "terminal.inbox.apply", Every: time.Second, IdleMax: time.Second, FixedInterval: true, Timeout: terminalInboxLease, Scope: schedule.Local,
			Budget: schedule.Budget{Reads: 32768, Writes: 32768, Tx: 8192, RowsWritten: 65536}},
		// Keep the hotfix's 5m stored-metric tick and independent 30s Counts floor.
		{Name: "terminal.inbox.metrics", Every: 5 * time.Minute, IdleMax: 5 * time.Minute, FixedInterval: true, Timeout: 10 * time.Second, Scope: schedule.Local,
			Budget: schedule.Budget{Reads: 4}},
		// Keep the per-minute pruning tick. Prune retains its own global lock,
		// one-second operation deadline and original per-minute row ceiling.
		{Name: "terminal.inbox.prune", Every: terminalInboxPruneInterval, IdleMax: terminalInboxPruneInterval, FixedInterval: true, Timeout: time.Second, Scope: schedule.Local,
			Budget: terminalInboxPruneBudget()},
	}
}

func (a *App) registerTerminalInboxSchedule(s *schedule.Scheduler) {
	for _, spec := range terminalInboxScheduleSpecs() {
		name := spec.Name
		h, err := s.Register(spec, func(ctx context.Context) (schedule.Outcome, error) { return a.runTerminalInboxScheduled(ctx, name) })
		if err != nil {
			panic(err)
		}
		if name == "terminal.inbox.apply" {
			a.terminalInboxSchedule.Store(h)
		}
	}
}

func (a *App) runTerminalInboxScheduled(ctx context.Context, name string) (schedule.Outcome, error) {
	if !a.terminalInboxScheduleStarted.Load() || !a.terminalInboxScheduledReady() {
		return schedule.Idle, nil
	}
	switch name {
	case "terminal.inbox.apply":
		if a.drainTerminalEventInbox(ctx, 128) == 0 {
			return schedule.Idle, nil
		}
		return schedule.Worked, nil
	case "terminal.inbox.metrics":
		a.refreshTerminalInboxStored(ctx)
		return schedule.Idle, nil
	case "terminal.inbox.prune":
		now := time.Now()
		n, err := a.terminalInbox.Prune(ctx, now.Add(-terminalInboxAppliedRetention), now.Add(-terminalInboxDeadRetention), 50)
		if err != nil {
			a.log.Warn("relay: terminal inbox retention failed", zap.Error(err))
			return schedule.Failed, err
		}
		if n == 0 {
			return schedule.Idle, nil
		}
		return schedule.Worked, nil
	}
	panic("unknown terminal inbox scheduled task: " + name)
}
