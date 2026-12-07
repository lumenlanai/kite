package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

const (
	usageCheckpointNameUS  = "us.usage.checkpoint"
	usageCheckpointEveryUS = time.Minute
	usageCheckpointAgeUS   = 50 * time.Minute
)

func init() {
	registerScheduleGroup("us", func(a *App, s *schedule.Scheduler) {
		ledger, err := cache.NewLedger(a.cache, s, cache.LedgerSpec{Name: usageCheckpointNameUS, Table: "action_usage_summaries", Mode: cache.Revisioned, Checkpoint: usageCheckpointEveryUS, ReplicaTTL: 30 * time.Second, ReadTimeout: 50 * time.Millisecond, WriteTimeout: 100 * time.Millisecond, LossNote: "Daemon keeps the authoritative local ledger; Redis loss requests absolute resync. During a Redis outage running checkpoints pause; final summaries still commit directly to SQL."}, usageBackendUS{LedgerBackend: a.usageBackend, a: a}, a.usageSettler)
		if err != nil {
			panic(err)
		}
		a.usageLedger = ledger
	})
	registerSchedule("us", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "us.usage.recovery", Every: time.Second, FixedInterval: true, IdleMax: time.Second, Scope: schedule.Local, NoDB: true, Probe: func(context.Context) (bool, error) { return a.usageRedis != nil, nil }}, func(ctx context.Context) (schedule.Outcome, error) {
			recovered, err := a.usageRedis.Probe(ctx)
			value := float64(0)
			if !a.usageRedis.Healthy() {
				value = 1
			}
			infUsageRedisBreaker.WithLabelValues().Set(value)
			if recovered {
				a.markAllUsageResyncUS()
			}
			if err != nil {
				return schedule.Failed, err
			}
			if a.usageRedis.Healthy() && a.drainUsageResyncUS(20) > 0 {
				return schedule.Worked, nil
			}
			return schedule.Idle, nil
		}
	})
	registerSchedule("us", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "us.usage.retention", Every: 24 * time.Hour, FixedInterval: true, IdleMax: 24 * time.Hour, Scope: schedule.Local, Timeout: 5 * time.Minute, Budget: schedule.Budget{Reads: 100000, Writes: 10000, RowsWritten: 10000}, Probe: a.usageRetentionProbeUS}, func(ctx context.Context) (schedule.Outcome, error) {
			n, err := a.pruneUsageUS(ctx, time.Now())
			if err != nil {
				return schedule.Failed, err
			}
			if n > 0 {
				return schedule.Worked, nil
			}
			return schedule.Idle, nil
		}
	})

}
