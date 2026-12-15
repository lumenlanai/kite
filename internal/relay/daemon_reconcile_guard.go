package relay

import (
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const (
	reconcileAbsentCode = "reconcile_absent"
	// Absence is weaker evidence than an actual exit. Same-machine live reports
	// can reverse this inference for 30 minutes; real terminal reasons never use it.
	reconcileReviveWindow = 30 * time.Minute
	// Replacement/flap reports must survive one continuous ten-second connection.
	reconcileSettleDelay = 10 * time.Second
)

func reconcileAbsentRecoverable(s Session, now time.Time) bool {
	return s.Code == reconcileAbsentCode && s.EndedAt != nil &&
		!now.Before(*s.EndedAt) && now.Sub(*s.EndedAt) <= reconcileReviveWindow
}

func helloStartingRuns(hello wire.Hello) map[string]string {
	starting := make(map[string]string, len(hello.StartingRuns))
	for _, run := range hello.StartingRuns {
		starting[run.SessionID] = run.RunID
	}
	return starting
}

func helloReportsStarting(s Session, starting map[string]string) bool {
	return s.Phase == wire.PhasePreparing && !s.PhaseLegacy && s.RunID != "" && starting[s.ID] == s.RunID
}

func (a *App) reconcileDaemonHello(machineID string, conn *wsConn, hello wire.Hello, suspect bool) bool {
	timer := time.NewTimer(reconcileSettleDelay)
	return a.reconcileDaemonHelloAfter(machineID, conn, hello, suspect, timer.C, func() { timer.Stop() })
}

// The settle channel is injected by tests: no real ten-second sleeps. Both the
// initial report and the deferred confirmation use the current-connection gate.
func (a *App) reconcileDaemonHelloAfter(machineID string, conn *wsConn, hello wire.Hello, suspect bool,
	settled <-chan time.Time, stop func(),
) bool {
	ok := true
	var absent map[string]Session
	current := a.hub.dispatchCurrentDaemon(machineID, conn, func() {
		select {
		case <-conn.closed:
			ok = false
			return
		default:
		}
		ok = a.reconcileDaemonSessions(machineID, hello, suspect, conn.admissionGen)
		if !ok || !suspect || !hello.HasRunningSessions {
			return
		}
		// Initial conservative reconciliation suspends absentees. Remember only
		// these lifecycles, never sessions started/resumed after this hello.
		absent = make(map[string]Session)
		live := make(map[string]bool)
		for _, id := range hello.RunningSessions {
			live[id] = true
		}
		starting := helloStartingRuns(hello)
		for _, s := range a.sessions.List() {
			if s.MachineID == machineID && s.EndedAt == nil && s.SuspendedAt != nil && !live[s.ID] && !helloReportsStarting(s, starting) && a.sessions.HelloMayJudge(s.ID, conn.admissionGen) {
				absent[s.ID] = s
			}
		}
	})
	if !current || !ok || len(absent) == 0 {
		stop()
		return current && ok
	}
	Metrics().reconcileDeferred.Inc()
	a.log.Info("daemon reconcile deferred until connection stabilizes", zap.String("machine", machineID),
		zap.Int("daemon_reported_live", len(hello.RunningSessions)), zap.Duration("delay", reconcileSettleDelay))
	go func() {
		defer stop()
		select {
		case <-conn.closed:
			return
		case <-settled:
		}
		if !a.confirmDaemonSessionAbsence(machineID, conn, absent, hello.ResumableSessions) {
			// Save-before-hot failed. Reconnect obtains a fresh authoritative report.
			conn.close()
		}
	}()
	return true
}

func (a *App) confirmDaemonSessionAbsence(machineID string, conn *wsConn, absent map[string]Session, resumable []string) bool {
	ok := true
	a.hub.dispatchCurrentDaemon(machineID, conn, func() {
		select {
		case <-conn.closed:
			return
		default:
		}
		// Capture and apply one report under the same machine fence. A reliable
		// start must not land between the live-set snapshot and absence decisions.
		unlockMachine := a.lockMachineLifecycle(machineID)
		defer unlockMachine()
		hello := wire.Hello{HasRunningSessions: true}
		for _, s := range a.sessions.List() {
			if s.MachineID != machineID || s.EndedAt != nil {
				continue
			}
			old, candidate := absent[s.ID]
			// Resume clears the suspension/code. New sessions and those explicitly
			// resumed since hello are protected from its now-stale absence set.
			if !candidate || s.Running != old.Running || s.Code != old.Code || !s.StartedAt.Equal(old.StartedAt) {
				hello.RunningSessions = append(hello.RunningSessions, s.ID)
			}
		}
		// Never replay the old live set: a real exit after hello must not become
		// an orphan kill or a resurrection when this timer fires.
		ok = a.reconcileDaemonSessionReportLocked(machineID, hello, false, false, conn.admissionGen)
		// This timer confirms only absence; it is not a fresh machine-wide
		// resumability report. Preserve real exits received since hello, and
		// apply the original resumable fact only to its own absent candidates.
		for _, id := range resumable {
			if _, candidate := absent[id]; !candidate {
				continue
			}
			if s, exists := a.sessions.Get(id); exists && s.Code == reconcileAbsentCode && s.EndedAt != nil {
				a.sessions.SetResumable(id, true)
			}
		}
		a.broadcastFleet()
	})
	return ok
}
