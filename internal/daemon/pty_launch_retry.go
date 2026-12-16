package daemon

import (
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type ptyBackendRef struct{ backend ptyBackend }

type ptyLaunchAttempt struct {
	flags launchFlags
	args  []string
	at    time.Time
	spawn func(args []string, cols, rows uint16) (ptyBackend, error)
}

func (s *ptySession) backend() ptyBackend {
	if current := s.replacement.Load(); current != nil {
		return current.backend
	}
	return s.be
}

func (s *ptySession) armLaunchAttempt(attempt *ptyLaunchAttempt) {
	s.launchAttempt.Store(attempt)
	// The one-time spawn closure holds the launch environment only for the startup window.
	// poll-ok: child Wait drives retry. This one-shot deadline only releases the launch environment.
	time.AfterFunc(time.Until(attempt.at.Add(flagRefusalWindow)), func() {
		s.launchAttempt.CompareAndSwap(attempt, nil)
	})
}

// retryLaunchFlag runs after the output reader has drained and Wait has reaped
// the rejected child. The session identity, output sequence and delivery ledger
// remain owned by the same ptySession.
func (s *ptySession) retryLaunchFlag(waitErr error) bool {
	attempt := s.launchAttempt.Swap(nil)
	if attempt == nil || waitErr == nil || s.closed.Load() || time.Since(attempt.at) > flagRefusalWindow {
		return false
	}
	s.ringMu.Lock()
	tail := append([]byte(nil), s.ring...)
	s.ringMu.Unlock()
	gate, reason := attempt.flags.refused(attempt.args, stripANSI(tail))
	if reason == "" {
		return false
	}
	if gate.unapplied == "kite_tools" {
		// 云鸢工具没装上是会话的连接状态，不是「设置没生效」。
		s.sup.mu.Lock()
		ident := s.sup.sessMeta[s.sessionID].mcpIdentity
		s.sup.mu.Unlock()
		s.sup.noteKiteToolsAttached(s.sessionID, ident, false)
	} else {
		s.sup.reportSessionUnapplied(s.sessionID, wire.UnappliedDetail{Code: gate.unapplied, Reason: reason})
	}
	if attempt.spawn == nil || attempt.flags.required(gate) || s.lastInputNano.Load() != 0 ||
		!envBool("KITE_DAEMON_FLAG_REFUSAL_RETRY", true) {
		s.startupFailure.Store(launchFlagRefused)
		s.sup.emitSessionError(s.sessionID, launchFlagRefused, gate.arg, "")
		return false
	}
	args := removeLaunchFlag(attempt.args, gate)
	s.restartMu.Lock()
	if s.closed.Load() || s.sup.ctx.Err() != nil {
		s.restartMu.Unlock()
		return false
	}
	s.emuMu.Lock()
	be, err := attempt.spawn(args, s.curCols, s.curRows)
	if err == nil {
		s.replacement.Store(&ptyBackendRef{backend: be})
	}
	s.emuMu.Unlock()
	s.restartMu.Unlock()
	if err != nil {
		s.startupFailure.Store(launchFlagRefused)
		s.sup.log.Warn("restart after rejected agent startup option failed", zap.String("arg", gate.arg), zap.Error(err))
		s.sup.emitSessionError(s.sessionID, launchFlagRefused, gate.arg, "")
		return false
	}
	s.emitOutput(s.out.Filter([]byte("\x1bc"), secretExitPTY), true)
	// poll-ok: reached after child Wait. The one-shot deadline drops refusal bookkeeping.
	s.armLaunchAttempt(&ptyLaunchAttempt{flags: attempt.flags, args: args, at: time.Now()})
	return true
}
