package schedule

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// BackgroundJob applies the shared background cadence, timeout and scope.
func BackgroundJob(name string, every time.Duration, budget Budget, probe ProbeFunc, run RunFunc) Job {
	return Job{Spec: Spec{Name: name, Every: every, IdleMax: every * 8, Timeout: 30 * time.Second, Scope: Local, Budget: budget, Probe: probe}, Run: run}
}

// ProbeExists reads a SQL EXISTS result on a configured database.
func ProbeExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error) {
	if db == nil {
		return false, nil
	}
	var ready bool
	err := db.QueryRowContext(ctx, query, args...).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return ready, err
}

// RunError adapts a job that reports work by returning only an error.
func RunError(run func(context.Context) error) RunFunc {
	return func(ctx context.Context) (Outcome, error) {
		if err := run(ctx); err != nil {
			return Failed, err
		}
		return Worked, nil
	}
}

// RunWork adapts a job that performs work and observes context cancellation.
func RunWork(run func(context.Context)) RunFunc {
	return func(ctx context.Context) (Outcome, error) {
		run(ctx)
		return Worked, ctx.Err()
	}
}

// WorkResult maps a count of processed rows to the scheduler outcome.
func WorkResult(n int, err error) (Outcome, error) {
	if err != nil {
		return Failed, err
	}
	if n == 0 {
		return Idle, nil
	}
	return Worked, nil
}

// Budgets bound one minute at the configured cadence and maximum existing
// batch size. They are observable soft limits; idle enforcement is independent.
func SAJob(name string, every time.Duration, budget Budget, probe ProbeFunc, run RunFunc) Job {
	spec := Spec{Name: name, Every: every, IdleMax: every,
		Timeout: 30 * time.Second, Scope: Local, Budget: budget, Probe: probe}
	if every < time.Second {
		spec.FastReason = "Retain the bounded notification batch cadence; read-only probe gates lease transactions and idle backoff."
	}
	return Job{Spec: spec, Run: run}
}
