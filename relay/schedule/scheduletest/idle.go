// Package scheduletest contains assertions for relay scheduling integrations.
package scheduletest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

type outcome struct {
	result schedule.Outcome
	err    error
}

// CheckIdleZero runs three idle iterations and rejects probe writes or idle transactions.
func CheckIdleZero(ctx context.Context, db *sql.DB, spec schedule.Spec, run schedule.RunFunc) error {
	if db == nil || run == nil {
		return errors.New("schedule: db and run are required")
	}
	ctx, count := schedule.WithCounts(ctx)
	results := make(chan outcome, 1)
	originalProbe := spec.Probe
	spec.Every = time.Hour
	spec.IdleMax = time.Hour
	spec.Timeout = 5 * time.Second
	spec.Scope = schedule.Local
	spec.Probe = func(ctx context.Context) (bool, error) {
		// The sentinel must be refused before reaching the driver; this rejects an uninstrumented pool.
		if _, err := db.ExecContext(ctx, ""); !errors.Is(err, schedule.ErrProbeWrite) {
			err = fmt.Errorf("probe guard not installed: %v", err)
			results <- outcome{schedule.Failed, err}
			return false, err
		}
		if originalProbe == nil {
			return true, nil
		}
		ready, err := originalProbe(ctx)
		if err != nil || !ready {
			results <- outcome{schedule.Idle, err}
		}
		return ready, err
	}
	scheduler := schedule.New(nil)
	h, err := scheduler.Register(spec, func(ctx context.Context) (schedule.Outcome, error) {
		out, err := run(ctx)
		results <- outcome{out, err}
		return out, err
	})
	if err != nil {
		return err
	}
	work, cancel := context.WithCancel(ctx)
	scheduler.Start(work)
	defer func() { cancel(); scheduler.Wait() }()
	for i := 0; i < 3; i++ {
		h.Kick()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-results:
			if r.err != nil {
				return r.err
			}
			if r.result != schedule.Idle {
				return errors.New("expected idle outcome")
			}
		case <-time.After(6 * time.Second):
			return errors.New("idle check timed out")
		}
	}
	_, writes, begins, rows := count.Snapshot()
	if begins != 0 || writes != 0 || rows != 0 {
		return fmt.Errorf("idle database calls: begin=%d write=%d rows=%d", begins, writes, rows)
	}
	return nil
}
func AssertIdleZero(t testing.TB, db *sql.DB, spec schedule.Spec, run schedule.RunFunc) {
	t.Helper()
	if err := CheckIdleZero(context.Background(), db, spec, run); err != nil {
		t.Fatalf("idle check: %v", err)
	}
}
