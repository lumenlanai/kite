package daemon

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// These seams are integrated with DC, TA and WT on the batch branch. Operations
// must be idempotent for a (sessionID, runID), including after a retry.
type drainDeliveryQueue interface {
	// FreezeAndSettle prevents new writes, waits for a write already in progress,
	// and durably settles accepted and written inputs with daemon_upgrading.
	FreezeAndSettle(context.Context, string, string) error
}

type drainArbiter interface {
	// HoldIdle serializes the idle observation with turn admission. The returned
	// release must remain held through process exit and publication of session.done.
	HoldIdle(context.Context, string, string) (release func(), idle bool, err error)
}

type drainWaitRetainer interface {
	// RetainForUpgrade preserves unanswered waits without answering or retiring them.
	RetainForUpgrade(context.Context, string, string) error
}

type drainProcess interface {
	// CloseAndWait returns only after this run's process has actually exited.
	CloseAndWait(context.Context, string, string) (resumable bool, err error)
	// PublishDone durably publishes the end fact, and is idempotent per run.
	PublishDone(context.Context, string, string, string, bool) error
}

// drainShutdown 是关停模式的入口：不要求会话空闲，直接关掉这一个会话。
type drainShutdown interface {
	Shutdown(context.Context, string, string) (resumable bool, err error)
}

type phaseUpgradeDrainer struct {
	deliveries drainDeliveryQueue
	arbiter    drainArbiter
	waits      drainWaitRetainer
	process    drainProcess
	shutdown   drainShutdown
}

var errPhaseDrainUnavailable = errors.New("phase drain integration unavailable")

func (l *RelayLink) handlePhaseUpgradeDrain(frame wire.Frame) {
	var cmd wire.SessionUpgradeDrain
	if l.phaseDrainer == nil || frame.Decode(&cmd) != nil || cmd.SessionID == "" {
		return
	}
	// A repeated request for the same (session, run) while one drain is running is dropped.
	if l.phaseDrains != nil && !l.phaseDrains.begin(cmd.SessionID, cmd.RunID) {
		return
	}
	go func() {
		if l.phaseDrains != nil {
			defer l.phaseDrains.end(cmd.SessionID, cmd.RunID)
		}
		// 每个会话的关停有上限（I2）：到点照常交结束，relay 截止点照常下发 Force。
		parent := l.ctx
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, wire.UpgradeShutdownCloseLimit)
		defer cancel()
		if cmd.Shutdown {
			if _, err := l.phaseDrainer.Shutdown(ctx, cmd.SessionID, cmd.RunID); err != nil {
				l.log.Warn("升级关停尚未完成", zap.String("session", cmd.SessionID), zap.Error(err))
			}
			return
		}
		if _, err := l.phaseDrainer.DrainIdle(ctx, cmd.SessionID, cmd.RunID, wire.PhaseReady); err != nil {
			l.log.Warn("升级排空尚未完成", zap.String("session", cmd.SessionID), zap.Error(err))
		}
	}()
}

// Shutdown closes one session for a daemon upgrade without requiring it to be idle.
func (d phaseUpgradeDrainer) Shutdown(ctx context.Context, sessionID, runID string) (bool, error) {
	if d.shutdown == nil {
		return false, errPhaseDrainUnavailable
	}
	return d.shutdown.Shutdown(ctx, sessionID, runID)
}

// DrainIdle never turns a phase into ended itself: the process exit and durable
// session.done are facts that the relay consumes through its state machine.
// false means this run still blocks the drain, or was already ended.
func (d phaseUpgradeDrainer) DrainIdle(ctx context.Context, sessionID, runID string, phase wire.SessionPhaseValue) (bool, error) {
	if phase.BlocksDrain() || phase == wire.PhaseEnded {
		return false, nil
	}
	if phase != wire.PhaseReady && phase != wire.PhaseTurnFailed {
		return false, errPhaseDrainUnavailable
	}
	if d.deliveries == nil || d.arbiter == nil || d.waits == nil || d.process == nil {
		return false, errPhaseDrainUnavailable
	}
	release, idle, err := d.arbiter.HoldIdle(ctx, sessionID, runID)
	if err != nil {
		return false, err
	}
	if !idle {
		if release != nil {
			release()
		}
		return false, nil
	}
	if release == nil {
		return false, errPhaseDrainUnavailable
	}
	defer release()
	if err := d.deliveries.FreezeAndSettle(ctx, sessionID, runID); err != nil {
		return false, err
	}
	if err := d.waits.RetainForUpgrade(ctx, sessionID, runID); err != nil {
		return false, err
	}
	resumable, err := d.process.CloseAndWait(ctx, sessionID, runID)
	if err != nil {
		return false, err
	}
	if err := d.process.PublishDone(ctx, sessionID, runID, wire.DSRErrorDaemonUpgrading, resumable); err != nil {
		return false, err
	}
	return true, nil
}
