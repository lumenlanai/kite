package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

// Each connection owns a registered Spec. Only in-memory due/wake state is
// probed; the scheduler owns all timers and cancels the active hydrate on close.
type restartRecoveryScheduleCL struct {
	mu             sync.Mutex
	due            time.Time
	woken          bool
	delay, initial time.Duration
	now            func() time.Time
	jitter         func(time.Duration, error) time.Duration
	hydrate        func(context.Context) error
	wakeAt         func(time.Time)
}

func newRestartRecoveryScheduleCL(initial, budget time.Duration, hydrate func(context.Context) error) (*restartRecoveryScheduleCL, schedule.Spec, schedule.RunFunc) {
	r := &restartRecoveryScheduleCL{delay: initial, initial: initial, now: time.Now, jitter: restartRetryDelay, hydrate: hydrate}
	r.due = r.now()
	spec := schedule.Spec{
		Name: "restart.connection.recovery", Every: 24 * time.Hour, IdleMax: 24 * time.Hour,
		Timeout: 2 * budget, Scope: schedule.Local,
		Budget: schedule.Budget{Reads: 200, Writes: 200, Tx: 100, RowsWritten: 1000},
		Probe: func(context.Context) (bool, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.due.IsZero() {
				return false, nil
			}
			if r.now().Before(r.due) {
				// A wake received during hydrate can be consumed before this later
				// anti-spin deadline. Re-arm the remaining wait after that early probe;
				// Handle.WakeAt only retains the earliest outstanding deadline.
				r.wakeAt(r.due)
				return false, nil
			}
			return true, nil
		},
	}
	return r, spec, r.run
}

func (r *restartRecoveryScheduleCL) wake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	// An ingress wake still observes the original anti-spin floor, even after a
	// successful hydrate. Keep the earlier automatic retry when it is already due.
	r.woken = true
	due := r.now().Add(restartRetryFloor)
	if r.due.IsZero() || due.Before(r.due) {
		r.due = due
	}
	r.wakeAt(r.due)
}

func (r *restartRecoveryScheduleCL) run(ctx context.Context) (schedule.Outcome, error) {
	r.mu.Lock()
	r.due = time.Time{}
	r.woken = false
	r.mu.Unlock()
	err := r.hydrate(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.delay = r.initial
	} else {
		due := r.now().Add(r.jitter(r.delay, err))
		if r.due.IsZero() || due.Before(r.due) {
			r.due = due
		}
		r.delay = min(30*time.Second, r.delay*2)
	}
	if r.woken {
		r.due = r.now().Add(restartRetryFloor)
	}
	if !r.due.IsZero() {
		r.wakeAt(r.due)
	}
	if err != nil {
		return schedule.Failed, err
	}
	return schedule.Worked, nil
}
