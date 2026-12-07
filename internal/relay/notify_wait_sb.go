package relay

import (
	"context"
	"errors"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

var errWaitingSB = errors.New("condition pending")

// Reuse the lifecycle notifier already notified after committed end/suspend/
// removal. SB adds committed-start and menu transitions. No fallback poll.
func (a *App) waitSessionSB(ctx context.Context, id string, ready func(Session, bool) bool) (Session, bool, error) {
	var observed Session
	var found bool
	err := sessionTidyNotifierSA.Wait(ctx, sessionTidyKeySA{&a.sessions.turnWatch, id}, func(context.Context) (bool, error) {
		observed, found = a.sessions.Get(id)
		return ready(observed, found), nil
	}, 0)
	return observed, found, err
}
func retryConditionSB(ctx context.Context, name string, budget, interval time.Duration, fn func(context.Context) bool) error {
	return retryConditionPolicySB(ctx, name, schedule.RetryPolicy{Budget: budget, InitialInterval: interval, MaxInterval: interval}, fn)
}
func retryConditionPolicySB(ctx context.Context, name string, policy schedule.RetryPolicy, fn func(context.Context) bool) error {
	return schedule.Retry(ctx, name, policy, func(ctx context.Context) (bool, error) {
		if fn(ctx) {
			return false, nil
		}
		return true, errWaitingSB
	})
}
