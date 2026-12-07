package schedule

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

// RetryPolicy bounds a request's attempts and elapsed time. MaxAttempts counts
// the first call; zero is allowed only with a positive Budget. Now and Sleep
// are optional deterministic test hooks; production uses a cancellable timer.
type RetryPolicy struct {
	MaxAttempts     int
	InitialInterval time.Duration
	Multiplier      float64
	MaxInterval     time.Duration
	Budget          time.Duration
	Now             func() time.Time
	Sleep           func(context.Context, time.Duration) error
}

// Retry executes fn until success, a non-retryable error, cancellation, or a
// policy limit. Exhaustion preserves the last operation error; caller
// cancellation returns ctx.Err(). The callback must honor its context.
// Each attempt reuses Observer.Run and Duration (schedule_runs_total and
// schedule_run_seconds), with the stable name and existing outcome labels.
func Retry(ctx context.Context, name string, policy RetryPolicy, fn func(context.Context) (bool, error)) error {
	if !namePattern.MatchString(name) || fn == nil || policy.MaxAttempts < 0 || policy.Budget < 0 ||
		(policy.MaxAttempts == 0 && policy.Budget == 0) || policy.InitialInterval < 0 || policy.MaxInterval < 0 ||
		math.IsNaN(policy.Multiplier) || math.IsInf(policy.Multiplier, 0) || (policy.Multiplier != 0 && policy.Multiplier < 1) {
		return fmt.Errorf("schedule: invalid retry policy or name %q", name)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := policy.Now
	if now == nil {
		now = time.Now
	}
	sleep := policy.Sleep
	if sleep == nil {
		sleep = retrySleep
	}
	multiplier := policy.Multiplier
	if multiplier == 0 {
		multiplier = 1
	}
	delay := policy.InitialInterval
	if policy.MaxInterval > 0 {
		delay = min(delay, policy.MaxInterval)
	}
	var deadline time.Time
	runCtx := ctx
	if policy.Budget > 0 {
		deadline = now().Add(policy.Budget)
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, policy.Budget)
		defer cancel()
	}
	runCtx = WithSource(runCtx, TaskSource(name))
	var last error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if (!deadline.IsZero() && !now().Before(deadline)) || runCtx.Err() != nil {
			if last != nil {
				return last
			}
			return context.DeadlineExceeded
		}
		started := now()
		again, err := fn(runCtx)
		last = err
		outcome := "failed"
		if err == nil {
			outcome = "worked"
		}
		if runCtx.Err() != nil {
			outcome = "timeout"
		}
		if o := observer(); o != nil {
			o.Run(name, outcome)
			o.Duration(name, max(0, now().Sub(started).Seconds()))
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err == nil || !again || (policy.MaxAttempts > 0 && attempt+1 >= policy.MaxAttempts) {
			return err
		}
		wait := delay
		if !deadline.IsZero() {
			remaining := deadline.Sub(now())
			if remaining <= 0 {
				return last
			}
			wait = min(wait, remaining)
		}
		if err := sleep(runCtx, wait); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) && last != nil {
				return last
			}
			return err
		}
		// Saturate before converting to Duration, including uncapped policies.
		next := float64(delay) * multiplier
		limit := time.Duration(math.MaxInt64)
		if policy.MaxInterval > 0 {
			limit = policy.MaxInterval
		}
		if next >= float64(limit) {
			delay = limit
		} else {
			delay = time.Duration(next)
		}
	}
}

func retrySleep(ctx context.Context, wait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
