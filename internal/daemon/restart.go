package daemon

import (
	"context"
	"errors"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// One worker owns the frozen spawn gate. A confirmed now command may replace a
// draining attempt; cancellation releases only this restart's gate, never an upgrade's.
type daemonRestartAttempt struct {
	cmd              wire.DaemonRestart
	phase            string
	force, cancel    bool
	cancelReason     string
	cancelRequestIDs []string
}

// Admission is serialized in wire order; the drain worker alone is asynchronous.
func (l *RelayLink) handleRestartAt(cmd wire.DaemonRestart, epoch uint64, async bool) {
	l.restartMu.Lock()
	l.applyRestartHelloLocked()
	if epoch != 0 && epoch != l.restartConnectionEpoch {
		l.restartUnlock()
		return
	}
	seen := func() {
		if !l.restartCoverageBlocked {
			l.restartSeenThrough = max(l.restartSeenThrough, cmd.DispatchSeq)
		}
		l.restartOutboxDirty.Store(true)
		l.signalEventOutbox()
	}
	if cmd.RequestID == "" || cmd.SessionIDs == nil || cmd.Mode != "now" && cmd.Mode != "drain" && cmd.Mode != "cancel" {
		if l.reportRestartLocked(cmd.RequestID, "rejected", "invalid_arguments") == nil {
			seen()
		}
		l.restartUnlock()
		return
	}
	current := l.restartAttempt
	reject := func(reason string) {
		if l.reportRestartLocked(cmd.RequestID, "rejected", reason) == nil {
			seen()
		}
		l.restartUnlock()
	}
	if current != nil {
		if cmd.RequestID == current.cmd.RequestID {
			seen()
			l.signalEventOutbox()
			l.restartUnlock()
			return
		}
		if current.phase != "draining" || current.cancel || cmd.Mode == "drain" {
			reject("restart_busy")
			return
		}
		if cmd.Mode == "cancel" {
			if cmd.TargetRequestID != current.cmd.RequestID {
				reject("preview_stale")
				return
			}
			if l.reportRestartLocked(cmd.RequestID, "accepted", "") != nil {
				l.restartUnlock()
				return
			}
			seen()
			current.cancel, current.cancelReason = true, "canceled"
			current.cancelRequestIDs = append(current.cancelRequestIDs, cmd.RequestID)
			l.restartUnlock()
			l.signalRestartRecheck()
			return
		}
		l.remoteWorkMu.Lock()
		allowed := l.remoteWorkAllowedLocked(cmd.RemoteCommandIDs)
		l.remoteWorkMu.Unlock()
		if !allowed || l.sup != nil && !l.sup.restartSessionsAllowed(cmd.SessionIDs, true) {
			reject("preview_stale")
			return
		}
		if l.persistRestartTransitionLocked(restartResult(current.cmd.RequestID, "canceled", "superseded"), restartResult(cmd.RequestID, "accepted", "")) != nil {
			l.restartUnlock()
			return
		}
		seen()
		current.cmd, current.force, current.phase = cmd, true, "accepted"
		l.restartUnlock()
		l.signalRestartRecheck()
		return
	}
	if cmd.Mode == "cancel" {
		reject("no_pending_restart")
		return
	}
	l.upgradeMu.Lock()
	upgrading := l.upgradeInFlight
	l.upgradeMu.Unlock()
	if upgrading {
		reject("upgrade_busy")
		return
	}
	l.remoteWorkMu.Lock()
	if !l.remoteWorkAllowedLocked(cmd.RemoteCommandIDs) {
		l.remoteWorkMu.Unlock()
		reject("preview_stale")
		return
	}
	if l.sup != nil && !l.sup.restartSessionsAllowed(cmd.SessionIDs, false) {
		l.remoteWorkMu.Unlock()
		reject("preview_stale")
		return
	}
	l.remoteRestartGate = true
	l.remoteWorkMu.Unlock()
	if m := l.watchMgr.Load(); m != nil {
		m.gateClosed(time.Now()) // 托管观察：排空最多再等 10 分钟
	}
	results := []wire.DaemonRestartResult{restartResult(cmd.RequestID, "accepted", "")}
	phase := "accepted"
	if cmd.Mode == "drain" {
		results = append(results, restartResult(cmd.RequestID, "draining", ""))
		phase = "draining"
	}
	if l.persistRestartTransitionLocked(results...) != nil {
		if l.sup != nil {
			l.sup.draining.Store(false)
		}
		l.remoteWorkMu.Lock()
		l.remoteRestartGate = false
		l.remoteWorkMu.Unlock()
		if m := l.watchMgr.Load(); m != nil {
			m.gateOpened()
		}
		l.restartUnlock()
		return
	}
	current = &daemonRestartAttempt{cmd: cmd, phase: phase, force: cmd.Mode == "now"}
	l.restartAttempt = current
	seen()
	l.restartUnlock()
	if async {
		go l.runRestart(current)
	} else {
		l.runRestart(current)
	}
}

func (l *RelayLink) runRestart(attempt *daemonRestartAttempt) {
	capDuration := 24 * time.Hour
	if l.cfg != nil {
		capDuration = min(capDuration, l.capDuration(wire.DaemonUpgrade{}, 0))
	}
	capTimer := time.NewTimer(capDuration)
	defer capTimer.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var canceled <-chan struct{}
	if l.ctx != nil {
		canceled = l.ctx.Done()
	}
	for {
		l.restartMu.Lock()
		if attempt.cancel {
			results := []wire.DaemonRestartResult{restartResult(attempt.cmd.RequestID, "canceled", attempt.cancelReason)}
			for _, id := range attempt.cancelRequestIDs {
				results = append(results, restartResult(id, "canceled", attempt.cancelReason))
			}
			if l.persistRestartTransitionLocked(results...) != nil {
				l.restartUnlock()
				// Bounded retry: cancellation cannot abandon an unpersisted terminal fact, but a
				// daemon that is shutting down stops retrying.
				select {
				case <-tick.C:
				case <-canceled:
					return
				}
				continue
			}
			if l.sup != nil {
				l.sup.draining.Store(false)
			}
			l.remoteWorkMu.Lock()
			l.remoteRestartGate = false
			l.remoteWorkMu.Unlock()
			if m := l.watchMgr.Load(); m != nil {
				m.gateOpened()
			}
			l.restartAttempt = nil
			l.restartOutboxDirty.Store(true)
			l.signalEventOutbox()
			l.restartUnlock()
			go l.retryPendingUpgrade()
			return
		}
		force := attempt.force
		l.restartUnlock()
		busy := false
		if !force {
			busy, _ = l.restartBusy()
		}
		if !busy {
			l.restartMu.Lock()
			if attempt.cancel {
				l.restartUnlock()
				continue
			}
			id := attempt.cmd.RequestID
			if err := l.reportRestartLocked(id, "exiting", ""); err != nil {
				// Host ruling: descriptor exhaustion must remain recoverable by restarting.
				if l.log != nil {
					l.log.Error("restart exiting receipt not durable; continuing emergency exit", zap.Error(err))
				}
			}
			attempt.phase = "exiting"
			l.restartOutboxDirty.Store(true)
			l.signalEventOutbox()
			l.restartUnlock()
			l.drainBeforeExit("restart")
			l.stopRemoteWorkBeforeRestart()
			l.killSessionsBeforeExit("restart")
			if l.restartExit != nil {
				l.restartExit()
			} else {
				os.Exit(0)
			}
			return
		}
		select {
		case <-canceled:
			l.cancelRestartAttempt(attempt, "context_canceled")
		case <-capTimer.C:
			// Preserve the user's drain intent: timeout cancels rather than killing busy work.
			l.cancelRestartAttempt(attempt, "drain_timeout")
		case <-l.restartWake:
		case <-tick.C:
		}
	}
}
func (l *RelayLink) cancelRestartAttempt(attempt *daemonRestartAttempt, reason string) {
	l.restartMu.Lock()
	defer l.restartUnlock()
	if reason == "drain_timeout" && attempt.force {
		return
	}
	attempt.cancel = true
	attempt.cancelReason = reason
}

// cancelRestartForUpgrade 撤销进行中的 restart_machine 等待，让升级关停与重启两条退出路径不再赛跑
// 撤销理由记 upgrade_started，由重启 worker 照常落取消回执并放开 spawn 闸。
func (l *RelayLink) cancelRestartForUpgrade() {
	l.restartMu.Lock()
	attempt := l.restartAttempt
	l.restartUnlock()
	if attempt == nil {
		return
	}
	l.cancelRestartAttempt(attempt, "upgrade_started")
	l.signalRestartRecheck()
}

// live ⊆ allowed: an already-finished conversation is harmless. The same lock
// guards child registration and closing the spawn gate; nil is never legacy consent.
func (p *ProcSupervisor) restartSessionsAllowed(ids []string, alreadyDraining bool) bool {
	if ids == nil {
		return false
	}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draining.Load() && !alreadyDraining {
		return false
	}
	for id, s := range p.sessions {
		if ended, ok := s.(runtimeEndedProbe); ok && ended.runtimeEnded() {
			continue
		}
		if !allowed[id] {
			return false
		}
	}
	p.draining.Store(true)
	return true
}
func (l *RelayLink) signalRestartRecheck() {
	if l.restartWake == nil {
		return
	}
	select {
	case l.restartWake <- struct{}{}:
	default:
	}
}

func restartResult(id, status, reason string) wire.DaemonRestartResult {
	return wire.DaemonRestartResult{RequestID: id, StartedAt: daemonStartedAt.Format(time.RFC3339Nano), Status: status, Reason: reason}
}
func (l *RelayLink) reportRestartLocked(id, status, reason string) error {
	return l.persistRestartTransitionLocked(restartResult(id, status, reason))
}

// Caller holds restartMu, also used by the hello snapshot. No volatile fallback.
func (l *RelayLink) persistRestartTransitionLocked(results ...wire.DaemonRestartResult) error {
	box := l.currentEventOutbox()
	if box == nil {
		var err error
		box, err = l.ensureEventOutbox(false)
		if err != nil {
			return err
		}
	}
	if box == nil {
		return errors.New("restart outbox unavailable")
	}
	frames := make([]wire.Frame, 0, len(results))
	for _, result := range results {
		f, err := wire.NewFrame(wire.TypeDaemonRestartResult, result)
		if err != nil {
			return err
		}
		frames = append(frames, f)
	}
	if _, err := box.EnqueueBatch(frames...); err != nil {
		l.restartCoverageBlocked = true
		if l.log != nil {
			l.log.Warn("restart receipt not durable", zap.Error(err))
		}
		return err
	}
	l.restartOutboxDirty.Store(true)
	l.signalEventOutbox()
	return nil
}

func (l *RelayLink) restartAttemptSnapshotLocked() wire.DaemonRestartOutbox {
	out := wire.DaemonRestartOutbox{RestartAttemptKnown: !l.restartCoverageBlocked, RestartSeenThrough: l.restartSeenThrough}
	if l.restartAttempt != nil {
		out.RestartAttempt = &wire.DaemonRestartAttempt{RequestID: l.restartAttempt.cmd.RequestID, Phase: l.restartAttempt.phase, CancelRequestIDs: append([]string{}, l.restartAttempt.cancelRequestIDs...)}
	}
	return out
}

func (l *RelayLink) withRestartOutboxPending(out wire.DaemonRestartOutbox) wire.DaemonRestartOutbox {
	if box := l.currentEventOutbox(); box != nil {
		pending := box.RestartPendingSnapshot()
		out.RestartOutboxKnown = pending.RestartOutboxKnown
		out.RestartOutboxPending = pending.RestartOutboxPending
	}
	return out
}

// restartUnlock publishes the attempt state for the write pump, then releases restartMu.
// A changed snapshot marks the outbox dirty only after it is visible, so the pump cannot
// consume the dirty flag and then send the previous state.
func (l *RelayLink) restartUnlock() {
	l.applyRestartHelloLocked()
	snapshot := l.restartAttemptSnapshotLocked()
	prev := l.restartSnap.Swap(&snapshot)
	l.restartMu.Unlock()
	if prev == nil {
		prev = &wire.DaemonRestartOutbox{RestartAttemptKnown: true}
	}
	if !sameRestartAttemptSnapshot(*prev, snapshot) {
		l.restartOutboxDirty.Store(true)
		l.signalEventOutbox()
	}
}

func sameRestartAttemptSnapshot(a, b wire.DaemonRestartOutbox) bool {
	if a.RestartAttemptKnown != b.RestartAttemptKnown || a.RestartSeenThrough != b.RestartSeenThrough || (a.RestartAttempt == nil) != (b.RestartAttempt == nil) {
		return false
	}
	return a.RestartAttempt == nil || a.RestartAttempt.RequestID == b.RestartAttempt.RequestID && a.RestartAttempt.Phase == b.RestartAttempt.Phase &&
		slices.Equal(a.RestartAttempt.CancelRequestIDs, b.RestartAttempt.CancelRequestIDs)
}

// restartStatusSnapshot is read by the write pump: it never waits for restartMu.
func (l *RelayLink) restartStatusSnapshot() wire.DaemonRestartOutbox {
	out := wire.DaemonRestartOutbox{RestartAttemptKnown: true}
	if snapshot := l.restartSnap.Load(); snapshot != nil {
		out = *snapshot
	}
	return l.withRestartOutboxPending(out)
}

// restartHelloSnapshot reads the published attempt state without restartMu, so a transition
// stuck in a durable commit cannot hold up the reconnect. The per-connection reset is applied
// by the next restartMu section; a transition that completes later republishes its state and
// marks it dirty for a status frame.
func (l *RelayLink) restartHelloSnapshot(epoch uint64) (*wire.DaemonRestartAttempt, wire.DaemonRestartOutbox) {
	l.restartHelloEpoch.Store(epoch)
	var attempt wire.DaemonRestartOutbox
	for {
		prev := l.restartSnap.Load()
		attempt = wire.DaemonRestartOutbox{}
		if prev != nil {
			attempt = *prev
		}
		attempt.RestartAttemptKnown, attempt.RestartSeenThrough = true, 0
		// The hello carries this state itself; publishing it must not request another status frame.
		if l.restartSnap.CompareAndSwap(prev, &attempt) {
			break
		}
	}
	snapshot := l.withRestartOutboxPending(attempt)
	return snapshot.RestartAttempt, snapshot
}

// applyRestartHelloLocked resets the per-connection restart state for a hello sent since the
// last restartMu section. Caller holds restartMu.
func (l *RelayLink) applyRestartHelloLocked() {
	if epoch := l.restartHelloEpoch.Load(); epoch != 0 && epoch != l.restartConnectionEpoch {
		l.restartConnectionEpoch = epoch
		l.restartSeenThrough = 0
		l.restartCoverageBlocked = false
	}
}

// Reserve all one-shot remote command work before any child can be started.
// Restart closes this gate, so work cannot race the final idle observation.
func (l *RelayLink) beginRemoteWork(summary string) (string, context.Context) {
	l.remoteWorkMu.Lock()
	defer l.remoteWorkMu.Unlock()
	if l.remoteRestartGate {
		return "", nil
	}
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	workCtx, cancel := context.WithCancel(parent)
	if l.remoteWorkCancels == nil {
		l.remoteWorkCancels = map[string]context.CancelFunc{}
	}
	id := uuid.NewString()
	l.remoteWorkCancels[id] = cancel
	if l.remoteWorks == nil {
		l.remoteWorks = map[string]wire.ActiveRemoteCommand{}
	}
	command := wire.ActiveRemoteCommand{ID: id, Summary: summary, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	l.remoteWorks[id] = command
	l.remoteWorkCount++
	l.publishRemoteWorkLocked(command, false)
	return id, workCtx
}
func (l *RelayLink) endRemoteWork(id string) {
	l.remoteWorkMu.Lock()
	command, ok := l.remoteWorks[id]
	if ok {
		if cancel := l.remoteWorkCancels[id]; cancel != nil {
			cancel()
		}
		delete(l.remoteWorkCancels, id)
		delete(l.remoteWorks, id)
		l.remoteWorkCount--
		l.publishRemoteWorkLocked(command, true)
	}
	l.remoteWorkMu.Unlock()
	l.signalRestartRecheck()
}
func (l *RelayLink) restartBusy() (bool, []string) {
	busy, active := l.upgradeBusy()
	l.remoteWorkMu.Lock()
	remote := l.remoteWorkCount
	l.remoteWorkMu.Unlock()
	if remote > 0 {
		active = append(active, "remote_commands")
	}
	return busy || remote > 0, active
}

func (l *RelayLink) remoteWorkAllowedLocked(ids []string) bool {
	allowed := map[string]bool{}
	for _, id := range ids {
		allowed[id] = true
	}
	for id := range l.remoteWorks {
		if !allowed[id] {
			return false
		}
	}
	return true
}
func (l *RelayLink) publishRemoteWorkLocked(command wire.ActiveRemoteCommand, ended bool) {
	l.remoteWorkSequence++
	f, _ := wire.NewFrame(wire.TypeDaemonRemoteWork, wire.DaemonRemoteWork{StartedAt: daemonStartedAt.Format(time.RFC3339Nano), Sequence: l.remoteWorkSequence, Command: command, Ended: ended})
	l.emit(f)
}
func (l *RelayLink) remoteWorkSnapshot() ([]wire.ActiveRemoteCommand, uint64) {
	l.remoteWorkMu.Lock()
	defer l.remoteWorkMu.Unlock()
	return l.remoteWorkSnapshotLocked()
}
func (l *RelayLink) remoteWorkSnapshotLocked() ([]wire.ActiveRemoteCommand, uint64) {
	out := make([]wire.ActiveRemoteCommand, 0, len(l.remoteWorks))
	for _, command := range l.remoteWorks {
		out = append(out, command)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, l.remoteWorkSequence
}

// Cancel only contexts belonging to commands started by this link. Existing
// process runners perform their normal bounded group cleanup and reap the child.
func (l *RelayLink) stopRemoteWorkBeforeRestart() {
	l.remoteWorkMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(l.remoteWorkCancels))
	for _, cancel := range l.remoteWorkCancels {
		cancels = append(cancels, cancel)
	}
	l.remoteWorkMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	timeout := time.NewTimer(remoteProcKillGrace + remoteReapHardSlack + time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		l.remoteWorkMu.Lock()
		remaining := l.remoteWorkCount
		l.remoteWorkMu.Unlock()
		if remaining == 0 {
			return
		}
		select {
		case <-timeout.C:
			return
		case <-tick.C:
		}
	}
}

// Close the hello-to-send-queue gap: commands may begin or end while hello is
// being written. Publish one ordered, complete snapshot as soon as the queue exists.
func (l *RelayLink) publishRemoteWorkSnapshot() {
	l.remoteWorkMu.Lock()
	defer l.remoteWorkMu.Unlock()
	commands, sequence := l.remoteWorkSnapshotLocked()
	f, _ := wire.NewFrame(wire.TypeDaemonRemoteWorkSnapshot, wire.DaemonRemoteWorkSnapshot{StartedAt: daemonStartedAt.Format(time.RFC3339Nano), Sequence: sequence, ActiveRemoteCommands: commands})
	l.emit(f)
}
