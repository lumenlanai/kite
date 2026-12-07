package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

func init() {
	registerScheduleGroup("ca1", func(a *App, s *schedule.Scheduler) {
		if err := a.bindMachineRuntimeCA1(s); err != nil {
			panic(err)
		}
		used, err := cache.NewRuntime(a.cache, s, cache.RuntimeSpec[ca1OwnerID, time.Time]{Name: "ca1.credentials.used", Table: "agent_credentials", Column: "last_used_at", Every: time.Minute, Changed: changedCA1Time, Owner: func(k ca1OwnerID) string { return k.Owner }, LossNote: "Unflushed last-used observations may be lost after abrupt exit; the shared scheduler controls flush timing and authorization never depends on this display value.", Load: func(ctx context.Context, k ca1OwnerID) (time.Time, bool, error) {
			c, ok, err := a.agentAuth.loadCredentialCA1(ctx, ca1CredentialKey{k.ID, k.Owner, false})
			if err != nil || !ok || c.LastUsedAt == nil {
				return time.Time{}, false, err
			}
			return *c.LastUsedAt, true, nil
		}, Flush: a.agentAuth.flushUsedCA1,
		})
		if err != nil {
			panic(err)
		}
		a.agentAuth.used = used
	})
	registerSchedule("ca1", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "ca1.agent.keys", Every: time.Second, Scope: schedule.Local, Budget: schedule.Budget{Reads: 10000, Writes: 10000, Tx: 10000, RowsWritten: 100000}, Probe: func(context.Context) (bool, error) {
				return a.agentKeys != nil && len(a.agentKeys.dueCardOwners()) != 0, nil
			}}, func(ctx context.Context) (schedule.Outcome, error) {
				a.agentKeys.tickOwnersCA1(ctx, a.agentKeys.dueCardOwners())
				return schedule.Worked, nil
			}
	})
}
