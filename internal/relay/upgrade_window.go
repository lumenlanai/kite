package relay

import (
	"time"

	"go.uber.org/zap"

	"github.com/google/uuid"
)

type updateWindow struct {
	id, target           string
	until, cooldownUntil time.Time
	handedOff            bool
}

type updateWindowClose string

const (
	updateWindowDeadline   updateWindowClose = "deadline"
	updateWindowSkipped    updateWindowClose = "skipped"
	updateWindowTargetGone updateWindowClose = "target_gone"
	updateWindowHandedOff  updateWindowClose = "handed_off"
)

func (s *daemonUpgradeScheduler) activeUpdateWindow(machineID string) updateWindow {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.machines[machineID]; state != nil && !state.window.handedOff {
		return state.window
	}
	return updateWindow{}
}

// This timer is separate from composing and upgrade backoff retries, which can
// be rescheduled independently while the window is open.
func (a *App) scheduleUpdateWindowRetryLocked(machineID string, delay time.Duration) {
	s := a.upgradeScheduler
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateLocked(machineID)
	if state.windowRetry != nil {
		state.windowRetry.Stop()
	}
	// poll-ok: activity changes drive dispatch; open, expiry and cooldown have one-shot deadlines.
	state.windowRetry = a.upgradeAfterFunc(delay, func() { a.wakeUpgrade(machineID) })
}

func (a *App) maybeOpenUpdateWindowLocked(machineID, target string, now time.Time) {
	if a.upgradeScheduler.isDraining(machineID) {
		return
	}
	since, ok := a.upgradeWaiting.sinceOf(machineID, target)
	if !ok {
		return
	}
	s := a.upgradeScheduler
	s.mu.Lock()
	state := s.stateLocked(machineID)
	if state.window.id != "" && !state.window.handedOff {
		s.mu.Unlock()
		return
	}
	openAt := since.Add(fleetUpdatePolicy.WindowAfter)
	if state.window.cooldownUntil.After(openAt) {
		openAt = state.window.cooldownUntil
	}
	if now.Before(openAt) {
		s.mu.Unlock()
		a.log.Info("机器更新窗口尚未到期", zap.String("machine", machineID), zap.String("target", target), zap.Time("nextAt", openAt))
		a.scheduleUpdateWindowRetryLocked(machineID, openAt.Sub(now))
		return
	}
	state.window = updateWindow{id: uuid.NewString(), target: target, until: now.Add(fleetUpdatePolicy.WindowLength)}
	s.mu.Unlock()
	a.scheduleUpdateWindowRetryLocked(machineID, fleetUpdatePolicy.WindowLength)
}

func (a *App) closeUpdateWindowLocked(machineID string, reason updateWindowClose, now time.Time) {
	s := a.upgradeScheduler
	s.mu.Lock()
	state := s.machines[machineID]
	if state == nil {
		s.mu.Unlock()
		return
	}
	window := state.window
	if window.id == "" || window.handedOff {
		if reason == updateWindowTargetGone && state.windowRetry != nil {
			state.windowRetry.Stop()
			state.windowRetry = nil
		}
		s.mu.Unlock()
		return
	}
	if state.windowRetry != nil {
		state.windowRetry.Stop()
		state.windowRetry = nil
	}
	switch reason {
	case updateWindowHandedOff:
		state.window.handedOff = true
	case updateWindowSkipped:
		state.window = updateWindow{cooldownUntil: now.Add(fleetUpdatePolicy.WindowCooldown)}
	default:
		state.window = updateWindow{}
	}
	if reason != updateWindowHandedOff {
		state.windowReleases = append(state.windowReleases, window.id)
	}
	s.mu.Unlock()
	if reason == updateWindowSkipped {
		a.scheduleUpdateWindowRetryLocked(machineID, fleetUpdatePolicy.WindowCooldown)
	}
}

func (a *App) flushUpgradeWindowReleases(machineID string) {
	s := a.upgradeScheduler
	s.mu.Lock()
	state := s.stateLocked(machineID)
	windows := state.windowReleases
	state.windowReleases = nil
	s.mu.Unlock()
	for _, id := range windows {
		for _, sid := range a.sessions.RunningByMachine(machineID) {
			session, ok := a.sessions.Get(sid)
			if ok {
				if kind, _ := a.shutdownKindOf(session); kind != "" {
					a.stagedKick(sid, "window:"+id, true)
				}
			}
		}
	}
}

func (a *App) closeExpiredUpdateWindow(machineID string, expected updateWindow, now time.Time) {
	unlock := a.lockMachineLifecycle(machineID)
	window := a.upgradeScheduler.activeUpdateWindow(machineID)
	if window.id == expected.id && !now.Before(window.until) {
		a.closeUpdateWindowLocked(machineID, updateWindowDeadline, now)
	}
	unlock()
	a.flushUpgradeWindowReleases(machineID)
}

// updateWindowHolds returns the window gating ordinary sends to this idle
// session. Delivery, including explicit interjection, uses its own gate.
func (a *App) updateWindowHolds(session Session) updateWindow {
	if turnStartBlockedReason(session, false) != turnStartOK {
		return updateWindow{}
	}
	window := a.upgradeScheduler.activeUpdateWindow(session.MachineID)
	if window.id == "" || !a.sessions.now().Before(window.until) {
		return updateWindow{}
	}
	if kind, _ := a.shutdownKindOf(session); kind == "" {
		return updateWindow{}
	}
	return window
}
