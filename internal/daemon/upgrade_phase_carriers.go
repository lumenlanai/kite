package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// R3: the adapter that implements all four seams of phaseUpgradeDrainer for the
// real session carriers. One object, dispatching per session to an
// upgradeDrainCarrier (DSH or PTY): run validation, single flight and the
// idempotent done table are written once.

var (
	errPhaseDrainNotIdle    = errors.New("phase drain: session is not idle")
	errPhaseDrainNotHeld    = errors.New("phase drain: idle hold is not held")
	errPhaseDrainStaleRun   = errors.New("phase drain: run does not match the live session")
	errPhaseDrainNotDurable = errors.New("phase drain: session.done is not durable")
)

// phaseDrainPTYQuiet is how long a PTY session must have produced no bytes
// before it counts as idle. Silent background work (Claude Code background
// commands and subagents) prints nothing; the turn arbiter holds that case.
const phaseDrainPTYQuiet = 30 * time.Second

// phaseDrainResendEvery is how often an unpersisted session.done is retried.
const phaseDrainResendEvery = 200 * time.Millisecond

type upgradeDrainCarrier interface {
	lifecycleRun() string
	holdIdleForUpgrade(p *ProcSupervisor, q *termDeliveryQueue) (release func(), idle bool)
	freezeAndSettleForUpgrade(ctx context.Context, l *RelayLink) error
	retainWaitsForUpgrade(ctx context.Context) error
	closeForUpgrade(ctx context.Context) (resumable bool, err error)
	upgradeDone() (frame wire.Frame, committed bool)
}

type phaseDrainClosed struct {
	carrier   upgradeDrainCarrier
	resumable bool
}

// procPhaseDrainer keeps four tables keyed by sessionID+"\x00"+runID. Its lock
// guards the tables only and is never held while a carrier method runs.
type procPhaseDrainer struct {
	l        *RelayLink
	mu       sync.Mutex
	inflight map[string]bool
	done     map[string]bool // value: the resumable the published session.done carried
	held     map[string]upgradeDrainCarrier
	last     map[string]phaseDrainClosed
}

var (
	_ drainDeliveryQueue = (*procPhaseDrainer)(nil)
	_ drainArbiter       = (*procPhaseDrainer)(nil)
	_ drainWaitRetainer  = (*procPhaseDrainer)(nil)
	_ drainProcess       = (*procPhaseDrainer)(nil)
)

func newProcPhaseDrainer(l *RelayLink) *procPhaseDrainer {
	return &procPhaseDrainer{l: l, inflight: map[string]bool{}, done: map[string]bool{}, held: map[string]upgradeDrainCarrier{}, last: map[string]phaseDrainClosed{}}
}

func phaseDrainKey(sessionID, runID string) string { return sessionID + "\x00" + runID }

// begin makes a (session, run) drain single flight.
func (d *procPhaseDrainer) begin(sessionID, runID string) bool {
	key := phaseDrainKey(sessionID, runID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inflight[key] {
		return false
	}
	d.inflight[key] = true
	return true
}

func (d *procPhaseDrainer) end(sessionID, runID string) {
	d.mu.Lock()
	delete(d.inflight, phaseDrainKey(sessionID, runID))
	d.mu.Unlock()
}

// carrier finds the live carrier of the session and checks that it is this run.
func (d *procPhaseDrainer) carrier(sessionID, runID string) (upgradeDrainCarrier, error) {
	if d.l == nil || d.l.sup == nil {
		return nil, errPhaseDrainNotIdle
	}
	d.l.sup.mu.Lock()
	sess := d.l.sup.sessions[sessionID]
	d.l.sup.mu.Unlock()
	c, ok := sess.(upgradeDrainCarrier)
	if !ok {
		return nil, errPhaseDrainNotIdle
	}
	if c.lifecycleRun() != runID {
		return nil, errPhaseDrainStaleRun
	}
	return c, nil
}

func (d *procPhaseDrainer) heldCarrier(sessionID, runID string) (upgradeDrainCarrier, error) {
	key := phaseDrainKey(sessionID, runID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if c := d.held[key]; c != nil {
		return c, nil
	}
	if closed, ok := d.last[key]; ok {
		return closed.carrier, nil
	}
	return nil, errPhaseDrainNotHeld
}

func (d *procPhaseDrainer) closed(sessionID, runID string) (phaseDrainClosed, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.last[phaseDrainKey(sessionID, runID)]
	return c, ok
}

// HoldIdle takes the arbiter first, then the carrier; both are flags, so the
// returned release gives both back and nothing is held across the steps. A run
// whose process was already closed by an earlier attempt is reported idle with
// a no-op release, so the remaining steps can be retried idempotently.
func (d *procPhaseDrainer) HoldIdle(_ context.Context, sessionID, runID string) (func(), bool, error) {
	key := phaseDrainKey(sessionID, runID)
	if closed, ok := d.closed(sessionID, runID); ok {
		d.mu.Lock()
		d.held[key] = closed.carrier
		d.mu.Unlock()
		return d.releaseFunc(key, nil, nil), true, nil
	}
	c, err := d.carrier(sessionID, runID)
	if err != nil {
		return nil, false, err
	}
	arbiter := d.l.sup.sessionTurnArbiter(sessionID, "")
	releaseArbiter, idle := arbiter.holdIdle(runID)
	if !idle {
		return nil, false, nil
	}
	releaseCarrier, idle := c.holdIdleForUpgrade(d.l.sup, &d.l.termDeliveries)
	if !idle {
		releaseArbiter()
		return nil, false, nil
	}
	// A message being written as the drain took hold registers its turn all the same.
	if !arbiter.stillIdle(runID) {
		releaseCarrier()
		releaseArbiter()
		return nil, false, nil
	}
	d.mu.Lock()
	d.held[key] = c
	d.mu.Unlock()
	return d.releaseFunc(key, releaseCarrier, releaseArbiter), true, nil
}

func (d *procPhaseDrainer) releaseFunc(key string, releaseCarrier, releaseArbiter func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			delete(d.held, key)
			d.mu.Unlock()
			if releaseCarrier != nil {
				releaseCarrier()
			}
			if releaseArbiter != nil {
				releaseArbiter()
			}
		})
	}
}

func (d *procPhaseDrainer) FreezeAndSettle(ctx context.Context, sessionID, runID string) error {
	if _, ok := d.closed(sessionID, runID); ok {
		return nil // the process is already gone; its inputs were settled before it closed
	}
	c, err := d.heldCarrier(sessionID, runID)
	if err != nil {
		return err
	}
	return c.freezeAndSettleForUpgrade(ctx, d.l)
}

func (d *procPhaseDrainer) RetainForUpgrade(ctx context.Context, sessionID, runID string) error {
	if _, ok := d.closed(sessionID, runID); ok {
		return nil
	}
	c, err := d.heldCarrier(sessionID, runID)
	if err != nil {
		return err
	}
	return c.retainWaitsForUpgrade(ctx)
}

// CloseAndWait closes the process of a (session, run) at most once; a retry
// after the close returns the resumable of the first close.
func (d *procPhaseDrainer) CloseAndWait(ctx context.Context, sessionID, runID string) (bool, error) {
	if closed, ok := d.closed(sessionID, runID); ok {
		return closed.resumable, nil
	}
	c, err := d.heldCarrier(sessionID, runID)
	if err != nil {
		return false, err
	}
	resumable, err := c.closeForUpgrade(ctx)
	if err != nil {
		return false, err
	}
	d.mu.Lock()
	d.last[phaseDrainKey(sessionID, runID)] = phaseDrainClosed{carrier: c, resumable: resumable}
	d.mu.Unlock()
	return resumable, nil
}

// PublishDone makes sure the session.done{daemon_upgrading} of this run is
// durable. The session's own terminal path already tried to publish it; when
// that did not reach the journal, the same frame is sent again until it does.
func (d *procPhaseDrainer) PublishDone(ctx context.Context, sessionID, runID, code string, resumable bool) error {
	if code != wire.DSRErrorDaemonUpgrading {
		return fmt.Errorf("phase drain: unsupported end code %q", code)
	}
	key := phaseDrainKey(sessionID, runID)
	d.mu.Lock()
	published, doneBefore := d.done[key]
	closed, haveClosed := d.last[key]
	d.mu.Unlock()
	if doneBefore && published == resumable {
		return nil
	}
	if !haveClosed {
		return errPhaseDrainNotHeld
	}
	frame, committed := closed.carrier.upgradeDone()
	if frame.Type == "" {
		return errPhaseDrainNotDurable
	}
	for !committed {
		if d.l.sup.emitTerminal(frame) {
			break
		}
		timer := time.NewTimer(phaseDrainResendEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errPhaseDrainNotDurable
		case <-timer.C:
		}
	}
	var end wire.SessionDone
	if err := frame.Decode(&end); err != nil {
		return err
	}
	if end.Code != wire.DSRErrorDaemonUpgrading || end.Resumable != resumable {
		return fmt.Errorf("phase drain: published session.done disagrees (code=%q resumable=%v)", end.Code, end.Resumable)
	}
	d.mu.Lock()
	d.done[key] = resumable
	d.mu.Unlock()
	return nil
}

// Shutdown closes one session for a daemon upgrade even if the session is active.
// The restart path is cancelled first so a pending restart_machine and the upgrade cannot race.
// An idle session still goes through the full drain (freeze + retain); a busy one closes directly —
// its in-flight turn is exactly what the notice tells the agent was interrupted.
func (d *procPhaseDrainer) Shutdown(ctx context.Context, sessionID, runID string) (bool, error) {
	if d.l == nil {
		return false, errPhaseDrainNotIdle
	}
	d.l.cancelRestartForUpgrade()
	if closed, ok := d.closed(sessionID, runID); ok {
		if err := d.PublishDone(ctx, sessionID, runID, wire.DSRErrorDaemonUpgrading, closed.resumable); err != nil {
			return false, err
		}
		return closed.resumable, nil
	}
	c, err := d.carrier(sessionID, runID)
	if err != nil {
		return false, err
	}
	idle := false
	if dsh, ok := c.(*acpSession); ok {
		// DSH 必须先挡住新输入，否则 closeForUpgrade 会以 errPhaseDrainNotHeld 拒绝。
		dsh.holdForShutdown()
	} else {
		release, held, err := d.HoldIdle(ctx, sessionID, runID)
		if err != nil {
			return false, err
		}
		if release != nil {
			defer release()
		}
		idle = held
	}
	if idle {
		if err := d.FreezeAndSettle(ctx, sessionID, runID); err != nil {
			return false, err
		}
		if err := d.RetainForUpgrade(ctx, sessionID, runID); err != nil {
			return false, err
		}
	} else {
		d.mu.Lock()
		if d.held == nil {
			d.held = map[string]upgradeDrainCarrier{}
		}
		d.held[phaseDrainKey(sessionID, runID)] = c
		d.mu.Unlock()
	}
	resumable, err := d.CloseAndWait(ctx, sessionID, runID)
	if err != nil {
		return false, err
	}
	if err := d.PublishDone(ctx, sessionID, runID, wire.DSRErrorDaemonUpgrading, resumable); err != nil {
		return false, err
	}
	return resumable, nil
}

// installPhaseDrainer wires the real seams and, with them, the capability.
func (l *RelayLink) installPhaseDrainer() {
	d := newProcPhaseDrainer(l)
	l.phaseDrains = d
	l.phaseDrainer = &phaseUpgradeDrainer{deliveries: d, arbiter: d, waits: d, process: d, shutdown: d}
}
