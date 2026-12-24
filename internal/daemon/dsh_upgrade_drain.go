package daemon

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// R3: the DSH carrier of a daemon-upgrade drain. Every step is a flag flip or a
// bounded state change under s.mu; the hold itself is a flag, never a lock kept
// across steps. emitWaitSnapshot and emitTerminal are never called under s.mu.

// errDSHUpgrading rejects a local REPL submission after the drain froze writes.
var errDSHUpgrading = errors.New("dsh: daemon upgrading")

const dshUpgradeDoneMessage = "云鸢正在升级，对话已暂停。"

var _ upgradeDrainCarrier = (*acpSession)(nil)

func (s *acpSession) lifecycleRun() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lifecycleRunID
}

// holdIdleForUpgrade reports idle only when nothing can still be written or
// answered: no turn, no in-flight input, no unanswered permission request.
func (s *acpSession) holdIdleForUpgrade(*ProcSupervisor, *termDeliveryQueue) (release func(), idle bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != dshIdle || s.configuring || s.upgradeHold || s.inflight != nil || len(s.turnPrompts) != 0 || len(s.held) != 0 || s.steering != nil || s.turn != nil {
		return nil, false
	}
	if s.hasBlockingPermissionLocked() {
		return nil, false
	}
	s.upgradeHold = true
	return s.releaseUpgradeHold, true
}

// releaseUpgradeHold gives admission back. A closed session keeps its flags:
// the object is absorbing and nothing reads them any more.
func (s *acpSession) releaseUpgradeHold() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return
	}
	s.upgradeHold, s.upgradeFrozen, s.retainWaitsOnClose = false, false, false
	s.pumpLocked()
}

// freezeAndSettleForUpgrade stops all further writes and settles what was
// accepted but never written as failed/daemon_upgrading, and what may have been
// written without a result as not_confirmed/daemon_upgrading. The reducer is
// monotonic, so a repeated drain never produces a second receipt.
func (s *acpSession) freezeAndSettleForUpgrade(context.Context, *RelayLink) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed || !s.upgradeHold {
		return errPhaseDrainNotHeld
	}
	if s.inflight != nil {
		return errPhaseDrainNotIdle
	}
	s.upgradeFrozen = true
	core := s.deliveryCoreLocked()
	for len(s.fifo) > 0 {
		it := s.fifo[0]
		core.remove(it)
		s.finishItemLocked(it, wire.DeliverFailed, wire.DSRErrorDaemonUpgrading, !it.repl)
	}
	now := s.clock.Now()
	for i := range s.led.Entries {
		e := &s.led.Entries[i]
		if deliveryHasResult(e.Outcome) || (e.Stage != deliveryStageWriting && e.Stage != deliveryStageWritten) {
			continue
		}
		if advanceDelivery(e, wire.DeliverNotConfirmed, wire.DSRErrorDaemonUpgrading, now, false) && e.Source != "repl" {
			s.emitDelivered(e.report(s.id))
		}
	}
	return s.saveLedgerLocked()
}

// retainWaitsForUpgrade keeps unanswered asks open through the close and sends
// the whole wait set once, so the relay carries them over instead of withdrawing.
func (s *acpSession) retainWaitsForUpgrade(context.Context) error {
	s.mu.Lock()
	if s.state == dshClosed || !s.upgradeHold {
		s.mu.Unlock()
		return errPhaseDrainNotHeld
	}
	for _, w := range s.waits {
		if w.kind == dshWaitPermission && !w.taken {
			s.mu.Unlock()
			return errPhaseDrainNotIdle
		}
	}
	s.retainWaitsOnClose = true
	s.mu.Unlock()
	s.emitWaitSnapshot()
	return nil
}

// holdForShutdown 是关停模式的第一步：不判空闲，直接挡住新输入，让随后的 closeForUpgrade 通过
// errPhaseDrainNotHeld when the drain lock is missing. Unlike holdIdleForUpgrade, it does not require idle sessions.
func (s *acpSession) holdForShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return
	}
	s.upgradeHold = true
}

// dshProcessExitLimit 是关停时等 ACP 进程退出的上限（与关闭看门总时限一致）：
// 到点如实记 step=process_exit，进程交给 killProcess 的兜底，不再让关停等下去。
const dshProcessExitLimit = 10 * time.Second

// closeForUpgrade closes the object with daemon_upgrading, ends the process and
// returns once it has exited. It reports whether the conversation can resume.
func (s *acpSession) closeForUpgrade(ctx context.Context) (resumable bool, err error) {
	s.mu.Lock()
	if !s.upgradeHold && s.state != dshClosed {
		s.mu.Unlock()
		return false, errPhaseDrainNotHeld
	}
	s.closeLocked(dshCloseViaUpgrade, wire.DSRErrorDaemonUpgrading, dshUpgradeDoneMessage, nil)
	closedByUpgrade := s.closeCode == wire.DSRErrorDaemonUpgrading
	resumable = s.closeResumable
	s.mu.Unlock()
	if !closedByUpgrade {
		// The session ended for another reason first; its own session.done is the end fact.
		return false, errPhaseDrainNotIdle
	}
	s.killProcess()
	timer := time.NewTimer(dshProcessExitLimit)
	defer timer.Stop()
	select {
	case <-s.processDone:
		return resumable, nil
	case <-timer.C:
		if s.log != nil {
			s.log.Warn("会话收尾超时", zap.String("session", s.id), zap.String("step", "process_exit"),
				zap.Duration("took", dshProcessExitLimit))
		}
		return resumable, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (s *acpSession) upgradeDone() (frame wire.Frame, committed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.doneFrame, s.doneCommitted
}
