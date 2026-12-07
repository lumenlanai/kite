package daemon

import (
	"errors"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// guardDeliveryInput checks at admission AND immediately before the first paste.
// Actual input paths serialize on withTUIInputEpoch. Viewer input buffered while
// the transaction owns the terminal uses inputLock.mu and advances lastInputNano
// on receipt, rather than waiting until replay. These two locks close both gaps.
var errGuardNoWrite = errors.New("guard read only")

func (p *ProcSupervisor) guardDeliveryInput(ps *ptySession, vendor string, guard *wire.DeliverGuard, write func() error) string {
	reason := "ended"
	err := p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		ps.inputLock.mu.Lock()
		defer ps.inputLock.mu.Unlock()
		reason = ""
		if guard.NoInputAfter != "" {
			cutoff, err := time.Parse(time.RFC3339Nano, guard.NoInputAfter)
			if err != nil || ps.lastInputNano.Load() > cutoff.UnixNano() {
				reason = wire.DeliverReasonGuardInput
				return errGuardNoWrite
			}
		}
		if guard.NoWait {
			var snap inputSnap
			reason, snap = p.deliveryWait(ps, vendor)
			if reason == "" && snap.box != "" {
				reason = wire.WaitDraft
			}
			if reason == "" && len(ps.inputLock.buf) != 0 {
				reason = wire.DeliverReasonGuardInput
			}
			if reason != "" {
				return errGuardNoWrite
			}
		}
		if write != nil {
			return write()
		}
		return errGuardNoWrite
	})
	if err != nil && !errors.Is(err, errGuardNoWrite) {
		return "paste_failed"
	}
	return reason
}
