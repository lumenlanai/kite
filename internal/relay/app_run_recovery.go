package relay

import (
	"context"
	"time"

	"go.uber.org/zap"
)

func (a *App) recoverAppRuns() {
	if a.appRuns == nil || a.appRuns.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runs, _, err := a.appRuns.recovery.Get(ctx, "")
	if err != nil {
		if a.log != nil {
			a.log.Error("run recovery unavailable", zap.Error(err))
		}
		return
	}
	for _, run := range runs {
		key := run.Key
		if run.CallbackAckAt != nil && run.HasCredential {
			remaining := time.Until(run.CallbackAckAt.Add(24 * time.Hour))
			if remaining <= 0 {
				a.appRuns.purgeAppRunToken(key.Owner, key.ID)
			} else {
				// poll-ok: retain only the remaining acknowledgement retention interval.
				time.AfterFunc(remaining, func() { a.appRuns.purgeAppRunToken(key.Owner, key.ID) })
			}
		}
		if run.State == "running" {
			a.resumeRunningAppRun(ctx, key, run.Kind, run.CreatedAt)
		} else if a.runRecovery != nil && run.CallbackAckAt == nil && run.HasCredential {
			go a.runRecovery.DeliverRecoveredRun(context.Background(), key, false)
		}
	}
}

func (a *App) resumeRunningAppRun(ctx context.Context, key appRunKey, kind string, createdAt time.Time) {
	deadline := createdAt.Add(10 * time.Minute)
	switch {
	case kind == "site":
		go a.failRecoveredRun(key, "agent_failed")
	case !deadline.After(time.Now()):
		go a.failRecoveredRun(key, "timeout")
	default:
		// poll-ok: the original deadline must survive a failed provider detail read.
		timer := time.AfterFunc(time.Until(deadline), func() { a.failRecoveredRun(key, "timeout") })
		if a.runRecovery != nil {
			a.runRecovery.TrackRecoveredRun(ctx, key, deadline, timer)
		}
	}
}

func (a *App) failRecoveredRun(key appRunKey, code string) {
	ctx := context.Background()
	unlock, err := a.appRuns.locks.LockCtx(ctx, key.ID)
	if err != nil {
		return
	}
	changed, err := a.appRuns.failRunning(ctx, key, code)
	unlock()
	if err == nil && changed && a.runRecovery != nil {
		a.runRecovery.DeliverRecoveredRun(ctx, key, true)
	}
}
func (s *appRunStore) purgeAppRunToken(owner, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	unlock, e := s.locks.LockCtx(ctx, id)
	if e != nil {
		return
	}
	defer unlock()
	_ = s.clearAcknowledgedCredential(ctx, appRunKey{Owner: owner, ID: id}, time.Now().UTC().Add(-24*time.Hour))
}
