package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

type writerRenewRequestSB struct{ result chan error }

// Writer leases deliberately outlive the relay root scheduler: shutdown still
// performs writes after root cancellation. The lease therefore owns a public
// scheduler on its existing WithoutCancel lifetime, joined by stopHeartbeat.
// StartRenewer supplies the periodic trigger; actual DB work runs under the
// registered lease Spec, so its transactions and writes count against Budget.
func (w *lightActionWriter) heartbeatSB(ctx context.Context, interval time.Duration, lastOK time.Time, renew func(context.Context) error) {
	defer close(w.done)
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	local := schedule.New(nil)
	requests := make(chan writerRenewRequestSB, 1)
	var mu sync.Mutex
	var lostOnce sync.Once
	margin := w.ttl / 3
	deadline := func() time.Time { mu.Lock(); defer mu.Unlock(); return lastOK.Add(w.ttl - margin) }
	lose := func(err error) {
		lostOnce.Do(func() {
			if ctx.Err() == nil {
				select {
				case w.lost <- err:
				default:
				}
			}
			cancel()
		})
	}
	var watchdog *schedule.Handle
	jobs := w.writerJobsSB(ctx, interval, requests, renew, writerLeaseCallbacksSB{
		deadline: deadline, lose: lose,
		renewed: func(started time.Time) {
			mu.Lock()
			lastOK = started
			next := lastOK.Add(w.ttl - margin)
			mu.Unlock()
			watchdog.WakeAt(next)
		},
		wake: func(at time.Time) {
			if watchdog != nil {
				watchdog.WakeAt(at)
			}
		},
	})
	lease, err := local.Register(jobs[0].Spec, jobs[0].Run)
	if err != nil {
		lose(err)
		return
	}
	watchdog, err = local.Register(jobs[1].Spec, jobs[1].Run)
	if err != nil {
		lose(err)
		return
	}
	watchdog.WakeAt(deadline())
	local.Start(work)
	stopRenewer, err := schedule.StartRenewer(work, "sb.writer.renew", w.ttl, interval, func(ctx context.Context) error {
		request := writerRenewRequestSB{result: make(chan error, 1)}
		select {
		case requests <- request:
		case <-ctx.Done():
			return ctx.Err()
		}
		lease.Kick()
		select {
		case err := <-request.result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		lose(err)
		local.Wait()
		return
	}
	<-work.Done()
	stopRenewer()
	local.Wait()
}

type writerLeaseCallbacksSB struct {
	deadline func() time.Time
	renewed  func(time.Time)
	lose     func(error)
	wake     func(time.Time)
}

// Both production registration and idle accounting use these actual Specs and
// Runs. The lifetime and renewal/loss callbacks remain owned by heartbeatSB.
func (w *lightActionWriter) writerJobsSB(ctx context.Context, interval time.Duration, requests <-chan writerRenewRequestSB, renew func(context.Context) error, callbacks writerLeaseCallbacksSB) []schedule.Job {
	margin := w.ttl / 3
	every := max(interval, time.Nanosecond)
	budgetN := int((time.Minute + every - 1) / every)
	leaseSpec := schedule.Spec{Name: "sb.writer.lease", Every: every, IdleMax: every, Timeout: 2 * time.Second, FixedInterval: true, Scope: schedule.Local, Budget: schedule.Budget{Reads: budgetN, Writes: budgetN, Tx: budgetN, RowsWritten: budgetN}, Probe: func(context.Context) (bool, error) { return len(requests) > 0, nil }}
	watchSpec := schedule.Spec{Name: "sb.writer.watchdog", Every: max(w.ttl-margin, time.Nanosecond), IdleMax: max(w.ttl-margin, time.Nanosecond), FixedInterval: true, NoDB: true, Scope: schedule.Local, Probe: func(context.Context) (bool, error) {
		at := callbacks.deadline()
		if time.Now().Before(at) {
			callbacks.wake(at)
			return false, nil
		}
		return true, nil
	}}
	if leaseSpec.Every < time.Second {
		leaseSpec.FastReason = "Lease-derived cadence; shortened test leases retain the production TTL/4 safety ratio."
	}
	if watchSpec.Every < time.Second {
		watchSpec.FastReason = "The safety deadline must fire before a shortened lease's shutdown margin."
	}
	leaseRun := func(runCtx context.Context) (schedule.Outcome, error) {
		var request writerRenewRequestSB
		select {
		case request = <-requests:
		default:
			return schedule.Idle, nil
		}
		remaining := time.Until(callbacks.deadline())
		if remaining <= 0 {
			request.result <- errLightWriterLost
			callbacks.lose(errLightWriterLost)
			return schedule.Failed, errLightWriterLost
		}
		started := time.Now()
		call, stop := context.WithTimeout(runCtx, min(2*time.Second, remaining))
		err := renew(call)
		stop()
		if ctx.Err() != nil {
			request.result <- ctx.Err()
			return schedule.Failed, ctx.Err()
		}
		if errors.Is(err, errLightWriterLost) {
			request.result <- err
			callbacks.lose(err)
			return schedule.Failed, err
		}
		if err != nil {
			if w.log != nil {
				w.log.Warn("relay: writer lease renewal failed; retrying before expiry", zap.Error(err))
			}
			request.result <- err
			return schedule.Failed, err
		}
		callbacks.renewed(started)
		request.result <- nil
		return schedule.Worked, nil
	}
	watchRun := func(context.Context) (schedule.Outcome, error) {
		callbacks.lose(errLightWriterLost)
		return schedule.Worked, nil
	}
	return []schedule.Job{{Spec: leaseSpec, Run: leaseRun}, {Spec: watchSpec, Run: watchRun}}
}
