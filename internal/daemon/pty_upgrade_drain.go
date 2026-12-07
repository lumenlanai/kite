package daemon

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/lumenlanai/kite/wire"
)

// R3: the PTY carrier of a daemon-upgrade drain. A PTY session has no ACP
// object: its inputs live in the per-session lane of termDeliveryQueue and in
// the delivery ledger. The hold is a flag in that queue, never a lock.

var _ upgradeDrainCarrier = (*ptySession)(nil)

// ptyUpgradeState is the drain bookkeeping of one PTY session. Its zero value is
// usable, so sessions built from struct literals (tests) need no constructor.
type ptyUpgradeState struct {
	endCode  atomic.Pointer[string]
	chOnce   sync.Once
	ch       chan struct{}
	doneOnce sync.Once
	mu       sync.Mutex
	frame    wire.Frame
}

func (s *ptySession) upgradeEnd() string {
	if p := s.upgrade.endCode.Load(); p != nil {
		return *p
	}
	return ""
}

func (s *ptySession) upgradeDoneCh() chan struct{} {
	s.upgrade.chOnce.Do(func() { s.upgrade.ch = make(chan struct{}) })
	return s.upgrade.ch
}

// recordUpgradeDone remembers the durably published session.done and wakes closeForUpgrade.
func (s *ptySession) recordUpgradeDone(f wire.Frame) {
	s.upgrade.mu.Lock()
	s.upgrade.frame = f
	s.upgrade.mu.Unlock()
	s.upgrade.doneOnce.Do(func() { close(s.upgradeDoneCh()) })
}

func (s *ptySession) lifecycleRun() string { return s.lifecycleRunID }

func (s *ptySession) holdIdleForUpgrade(p *ProcSupervisor, q *termDeliveryQueue) (release func(), idle bool) {
	if p == nil || q == nil || s.waitDone.Load() || s.closed.Load() {
		return nil, false
	}
	p.mu.Lock()
	act := p.sessActivity[s.sessionID]
	p.mu.Unlock()
	if act != nil && act.Load() > timeNow().Add(-phaseDrainPTYQuiet).UnixNano() {
		return nil, false
	}
	if s.awaitingInput() {
		return nil, false
	}
	sid := s.sessionID
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held[sid] || len(q.lanes[sid]) != 0 {
		return nil, false
	}
	if q.held == nil {
		q.held = map[string]bool{}
	}
	q.held[sid] = true
	return func() {
		q.mu.Lock()
		delete(q.held, sid)
		q.mu.Unlock()
	}, true
}

// freezeAndSettleForUpgrade settles every unfinished ledger entry. deliveryMu is
// taken first so a write already in progress finishes before the ledger is read;
// that is the same order the pairing path uses (deliveryMu, then the queue lock).
func (s *ptySession) freezeAndSettleForUpgrade(_ context.Context, l *RelayLink) error {
	if l == nil || l.sup == nil {
		return errPhaseDrainNotHeld
	}
	sid := s.sessionID
	q := &l.termDeliveries
	s.deliveryMu.Lock()
	q.mu.Lock()
	if !q.held[sid] {
		q.mu.Unlock()
		s.deliveryMu.Unlock()
		return errPhaseDrainNotHeld
	}
	if len(q.lanes[sid]) != 0 {
		q.mu.Unlock()
		s.deliveryMu.Unlock()
		return errPhaseDrainNotIdle
	}
	dir := l.sup.deliveryDir(sid)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		q.mu.Unlock()
		s.deliveryMu.Unlock()
		return err
	}
	now := l.sup.deliveryTime()
	var changed []wire.TermDelivered
	for i := range ledger.Entries {
		e := &ledger.Entries[i]
		if deliveryHasResult(e.Outcome) {
			continue
		}
		var outcome string
		switch e.Stage {
		case deliveryStageAccepted:
			outcome = wire.DeliverFailed
		case deliveryStageWriting, deliveryStageWritten:
			outcome = wire.DeliverNotConfirmed
		default:
			continue
		}
		if advanceDelivery(e, outcome, wire.DSRErrorDaemonUpgrading, now, false) && e.Source != "repl" {
			res := e.report(sid)
			res.Via = "pty"
			changed = append(changed, res)
		}
	}
	if len(changed) > 0 {
		if err := saveDeliveryLedger(dir, ledger); err != nil {
			q.mu.Unlock()
			s.deliveryMu.Unlock()
			return err
		}
	}
	q.mu.Unlock()
	s.deliveryMu.Unlock()
	for _, res := range changed {
		l.emitDelivery(res)
	}
	return nil
}

// retainWaitsForUpgrade (D6): a PTY question is drawn on the old process's
// screen and cannot be answered by a new one, so there is nothing to carry over.
// It succeeds only when no question or menu is waiting.
func (s *ptySession) retainWaitsForUpgrade(context.Context) error {
	if s.askOpen.Load() || s.awaitingInput() {
		return errPhaseDrainNotIdle
	}
	return nil
}

// closeForUpgrade makes the session's own terminal path publish
// session.done{daemon_upgrading}, then waits until that fact is durable.
func (s *ptySession) closeForUpgrade(ctx context.Context) (resumable bool, err error) {
	code := wire.DSRErrorDaemonUpgrading
	s.upgrade.endCode.Store(&code)
	_ = s.Close()
	go s.sup.watchKill(s.sessionID, s, killWatchTimings{force: killForceAfter, abandon: killAbandonAfter, poll: killWatchPoll})
	select {
	case <-s.upgradeDoneCh():
	case <-ctx.Done():
		return false, ctx.Err()
	}
	s.upgrade.mu.Lock()
	frame := s.upgrade.frame
	s.upgrade.mu.Unlock()
	var done wire.SessionDone
	if err := frame.Decode(&done); err != nil {
		return false, err
	}
	return done.Resumable, nil
}

func (s *ptySession) upgradeDone() (frame wire.Frame, committed bool) {
	s.upgrade.mu.Lock()
	defer s.upgrade.mu.Unlock()
	return s.upgrade.frame, s.upgrade.frame.Type != ""
}
