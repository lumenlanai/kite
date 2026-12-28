package relay

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const (
	abandonFrom   = "v0.4.2"
	abandonTarget = "v9.9.9"
)

var abandonCaps = []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat}

func waitUpgradeForce(t *testing.T, frames *daemonFrameLog) wire.DaemonUpgrade {
	t.Helper()
	frame := frames.wait(t, func(f wire.Frame) bool {
		var cmd wire.DaemonUpgrade
		return f.Type == wire.TypeDaemonUpgrade && f.Decode(&cmd) == nil && cmd.Force && !cmd.Cancel
	}, 5*time.Second)
	var cmd wire.DaemonUpgrade
	if err := frame.Decode(&cmd); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func waitUpgradeAttemptState(t *testing.T, app *App, machine string, check func(*upgradeAttempt) bool, msg string) {
	t.Helper()
	waitFor(t, func() bool {
		unlock := app.lockMachineLifecycle(machine)
		defer unlock()
		return check(app.currentUpgradeAttempt(machine))
	}, msg)
}

func expectForcedAttempt(t *testing.T, app *App, machine, runID string) {
	t.Helper()
	waitUpgradeAttemptState(t, app, machine, func(at *upgradeAttempt) bool {
		return at != nil && at.Phase == "forced" && at.RunID == runID && !at.ForcedAt.IsZero()
	}, "forced attempt was not registered")
}

func upgradeForceFrames(frames *daemonFrameLog) []wire.DaemonUpgrade {
	frames.mu.Lock()
	defer frames.mu.Unlock()
	var out []wire.DaemonUpgrade
	for _, frame := range frames.frames {
		var cmd wire.DaemonUpgrade
		if frame.Type == wire.TypeDaemonUpgrade && frame.Decode(&cmd) == nil && cmd.Force && !cmd.Cancel {
			out = append(out, cmd)
		}
	}
	return out
}

func hasUpdateWaitReason(app *App, machine, code string) bool {
	return slices.ContainsFunc(app.upgradeWaiting.updateWaitReasons(machine), func(r wire.UpdateWaitReason) bool {
		return r.Code == code
	})
}

func forcedTestUpgrade(t *testing.T, app *App, machine string, manual bool) wire.DaemonUpgrade {
	t.Helper()
	t.Cleanup(func() {
		app.upgradeScheduler.cancelRetry(machine)
		app.upgradeScheduler.forget(machine)
	})
	seedOwnedMachine(app, "userA", machine, "")
	_, frames := dialShutdownDaemon(t, app, machine, abandonFrom, nil)
	var started machineUpgradeResult
	if manual {
		started = app.startMachineUpgrade("userA", machine, true, auditOrigin{}, nil)
		if started.Code != 0 || started.Err != "" || started.RunID == "" {
			t.Fatalf("manual update did not start: %+v", started)
		}
	}
	force := waitUpgradeForce(t, frames)
	if force.TargetVersion != abandonTarget || force.RunID == "" ||
		manual && (force.RunID != started.RunID || force.Reason != wire.UpgradeReasonUserForced) {
		t.Fatalf("force frame = %+v, started run = %+v", force, started)
	}
	expectForcedAttempt(t, app, machine, force.RunID)
	return force
}

func expectAttemptCleared(t *testing.T, app *App, machine string) {
	t.Helper()
	waitUpgradeAttemptState(t, app, machine, func(at *upgradeAttempt) bool { return at == nil }, "abandoned forced attempt stayed alive")
	waitFor(t, func() bool { return !app.upgradeScheduler.isDraining(machine) }, "abandoned forced attempt kept the drain")
	waitUpgradeExecutorIdle(t, app, machine)
}

func expectAbandoned(t *testing.T, app *App, machine, runID string) *daemonFrameLog {
	t.Helper()
	_, frames := dialShutdownDaemonHello(t, app, machine, abandonFrom, nil, wire.Hello{UpgradeRunID: runID})
	expectAttemptCleared(t, app, machine)
	return frames
}

func expectInstallingClosed(t *testing.T, app *App, machine string) {
	t.Helper()
	app.sweepUpgradeWaitingSB(context.Background(), app.sessions.now())
	if m, _ := app.registry.Get(machine); m.UpdateState == "installing" || m.UpgradeStatus == "upgrading" {
		t.Fatalf("abandoned forced attempt left state: %+v", m)
	}
	if hasUpdateWaitReason(app, machine, "update_in_progress") {
		t.Fatalf("abandoned forced attempt still reports update_in_progress: %+v", app.upgradeWaiting.updateWaitReasons(machine))
	}
}

func testForcedUpgradeAbandonment(t *testing.T) {
	t.Run("automatic", func(t *testing.T) {
		const machine = "m-abandon-auto"
		app := newTestApp()
		app.cfg.DaemonAutoupdate, app.cfg.DaemonVersion = true, abandonTarget
		force := forcedTestUpgrade(t, app, machine, false)
		now := app.sessions.now()
		app.upgradeWaiting.mu.Lock()
		if app.upgradeWaiting.rows == nil {
			app.upgradeWaiting.rows = map[string]upgradeWaitRecord{}
		}
		app.upgradeWaiting.rows[machine] = upgradeWaitRecord{Since: now, State: "installing", StateSince: now}
		app.upgradeWaiting.mu.Unlock()
		app.sweepUpgradeWaitingSB(context.Background(), now)
		if m, _ := app.registry.Get(machine); m.UpdateState != "installing" {
			t.Fatalf("before restart update state = %q, want installing", m.UpdateState)
		}
		// A wake on the same connection must keep the forced attempt: the hello's
		// progress snapshot may predate Force and is not evidence of a failed install.
		app.runUpgradeRound(machine, now)
		waitUpgradeExecutorIdle(t, app, machine)
		expectForcedAttempt(t, app, machine, force.RunID)
		if !hasUpdateWaitReason(app, machine, "update_in_progress") {
			t.Fatal("forced attempt did not report update_in_progress before the restart")
		}
		frames2 := expectAbandoned(t, app, machine, force.RunID)
		expectInstallingClosed(t, app, machine)
		if blocked := app.startMachineUpgrade("userA", machine, true, auditOrigin{}, nil); blocked.Err == "update_in_progress" {
			t.Fatalf("manual update still reports update_in_progress after abandonment: %+v", blocked)
		}
		if forces := upgradeForceFrames(frames2); len(forces) != 0 {
			t.Fatalf("abandoned forced attempt dispatched Force again: %+v", forces)
		}
		// The automatic path continues once the dispatch cooldown passes.
		app.upgradeBackoff.mark(machine, abandonTarget, time.Now().Add(-upgradeDispatchBackoff))
		app.runUpgradeRound(machine, app.sessions.now())
		next := waitUpgradeForce(t, frames2)
		if next.TargetVersion != abandonTarget || next.RunID == force.RunID {
			t.Fatalf("automatic retry after abandonment = %+v, old RunID %q", next, force.RunID)
		}
	})

	t.Run("manual", func(t *testing.T) {
		const machine = "m-abandon-manual"
		app := newTestApp()
		app.cfg.DaemonManualVersion = abandonTarget
		force := forcedTestUpgrade(t, app, machine, true)
		frames2 := expectAbandoned(t, app, machine, force.RunID)
		expectInstallingClosed(t, app, machine)
		run, found, err := app.loadMachineUpdateRun(context.Background(), "userA", machine, force.RunID)
		if err != nil || !found || run.Outcome != "unknown" || run.Reason != upgradeFinishReasonDeviceIdle {
			t.Fatalf("abandoned manual run = %+v found=%t err=%v", run, found, err)
		}
		blocked := app.startMachineUpgrade("userA", machine, true, auditOrigin{}, nil)
		if blocked.Err == "update_in_progress" {
			t.Fatalf("manual update still reports update_in_progress: %+v", blocked)
		}
		app.upgradeBackoff.mark(machine, abandonTarget, time.Now().Add(-upgradeDispatchBackoff))
		retried := app.startMachineUpgrade("userA", machine, true, auditOrigin{}, nil)
		if retried.Code != 0 || retried.Err != "" || retried.RunID == "" || retried.RunID == force.RunID {
			t.Fatalf("manual retry after abandonment = %+v", retried)
		}
		next := waitUpgradeForce(t, frames2)
		if next.RunID != retried.RunID || next.TargetVersion != abandonTarget {
			t.Fatalf("manual retry force = %+v, started run = %q", next, retried.RunID)
		}
	})

	t.Run("with shutdown list", func(t *testing.T) {
		const machine, sid = "m-abandon-list", "s-abandon-list"
		app := newTestApp()
		app.cfg.DaemonAutoupdate, app.cfg.DaemonVersion = true, abandonTarget
		t.Cleanup(func() {
			app.upgradeScheduler.cancelRetry(machine)
			app.upgradeScheduler.forget(machine)
		})
		seedOwnedMachine(app, "userA", machine, "")
		seedTUISession(t, app, machine, sid, "claude-code")
		app.registry.SetDaemonVersion(machine, abandonFrom, "")
		app.registry.SetUpgradeBlockers(machine, nil)
		dispatchUpgradeAfterHello(app, machine, wire.Hello{
			Version: abandonFrom, Caps: abandonCaps, HasRunningSessions: true, RunningSessions: []string{sid},
		})
		waitFor(t, func() bool {
			s, ok := app.sessions.Get(sid)
			return ok && s.AutoUpgradeResume != nil && s.AutoUpgradeResume.Result == upgradeResumePlanned
		}, "shutdown list was not planned")
		if _, _, err := app.sessions.DoneDurable(sid, wire.DSRErrorDaemonUpgrading, true); err != nil {
			t.Fatal(err)
		}
		app.runUpgradeRound(machine, app.sessions.now())
		var forced string
		waitFor(t, func() bool {
			unlock := app.lockMachineLifecycle(machine)
			defer unlock()
			at := app.currentUpgradeAttempt(machine)
			if at == nil || at.Phase != "forced" || at.ForcedAt.IsZero() {
				return false
			}
			forced = at.RunID
			return true
		}, "shutdown list did not send Force")
		_, frames := dialShutdownDaemonHello(t, app, machine, abandonFrom, nil, wire.Hello{UpgradeRunID: forced})
		expectAttemptCleared(t, app, machine)
		waitFor(t, func() bool {
			s, ok := app.sessions.Get(sid)
			return ok && s.AutoUpgradeResume != nil && s.AutoUpgradeResume.Outcome == upgradeOutcomeNotRun &&
				s.AutoUpgradeResume.Result != upgradeResumePlanned
		}, "abandoned shutdown list was not settled as not_run")
		if forces := upgradeForceFrames(frames); len(forces) != 0 {
			t.Fatalf("abandoned list attempt dispatched Force again: %+v", forces)
		}
	})

	t.Run("healthy old version", func(t *testing.T) {
		const machine = "m-abandon-healthy"
		app := newTestApp()
		app.cfg.DaemonAutoupdate, app.cfg.DaemonVersion = true, abandonTarget
		force := forcedTestUpgrade(t, app, machine, false)
		conn, frames := dialShutdownDaemonHello(t, app, machine, abandonFrom, nil, wire.Hello{UpgradeInProgress: true, UpgradeRunID: force.RunID})
		waitUpgradeExecutorIdle(t, app, machine)
		current, _ := app.hub.DaemonConn(machine)
		current.upgradeProgress.Store(&upgradeProgress{InProgress: false})
		sendHealthyFrame(t, conn, abandonFrom)
		expectAttemptCleared(t, app, machine)
		expectInstallingClosed(t, app, machine)
		if forces := upgradeForceFrames(frames); len(forces) != 0 {
			t.Fatalf("healthy old version dispatched Force again: %+v", forces)
		}
	})

	t.Run("still installing keeps drain", func(t *testing.T) {
		const machine = "m-still-installing"
		app := newTestApp()
		app.cfg.DaemonAutoupdate, app.cfg.DaemonVersion = true, abandonTarget
		force := forcedTestUpgrade(t, app, machine, false)
		// Waking right after Force, before the next heartbeat, must not use the
		// pre-Force hello snapshot as evidence that nothing is installing.
		app.runUpgradeRound(machine, app.sessions.now())
		waitUpgradeExecutorIdle(t, app, machine)
		expectForcedAttempt(t, app, machine, force.RunID)
		// The disconnect window before the replacement hello has no evidence yet.
		if current, ok := app.hub.DaemonConn(machine); ok {
			current.close()
		}
		waitFor(t, func() bool { return !app.hub.DaemonOnline(machine) }, "daemon disconnect was not observed")
		app.runUpgradeRound(machine, app.sessions.now())
		waitUpgradeExecutorIdle(t, app, machine)
		expectForcedAttempt(t, app, machine, force.RunID)
		if !app.upgradeScheduler.isDraining(machine) {
			t.Fatal("disconnect window cleared the upgrade drain")
		}
		_, frames2 := dialShutdownDaemonHello(t, app, machine, abandonFrom, nil, wire.Hello{UpgradeInProgress: true, UpgradeRunID: force.RunID})
		waitUpgradeExecutorIdle(t, app, machine)
		expectForcedAttempt(t, app, machine, force.RunID)
		if !app.upgradeScheduler.isDraining(machine) {
			t.Fatal("installing reconnect cleared the upgrade drain")
		}
		app.sweepUpgradeWaitingSB(context.Background(), app.sessions.now())
		if m, _ := app.registry.Get(machine); m.UpdateState != "installing" {
			t.Fatalf("installing reconnect changed update state to %q", m.UpdateState)
		}
		if !hasUpdateWaitReason(app, machine, "update_in_progress") {
			t.Fatalf("installing reconnect lost update_in_progress: %+v", app.upgradeWaiting.updateWaitReasons(machine))
		}
		// A healthy report for the old version can arrive while the same install is
		// still downloading; it must not clear the forced attempt.
		current, _ := app.hub.DaemonConn(machine)
		app.handleUpgradeStatus(machine, wire.DaemonUpgradeStatus{Event: wire.UpgradeEventHealthy, TargetVersion: abandonFrom}, current)
		waitUpgradeExecutorIdle(t, app, machine)
		expectForcedAttempt(t, app, machine, force.RunID)
		time.Sleep(100 * time.Millisecond)
		if forces := upgradeForceFrames(frames2); len(forces) != 0 {
			t.Fatalf("installing reconnect dispatched Force again: %+v", forces)
		}
		// A reconnecting daemon still waiting to retry its download reports
		// InProgress=false but keeps its pending run ID in the heartbeat.
		conn3, frames3 := dialShutdownDaemonHello(t, app, machine, abandonFrom, nil, wire.Hello{UpgradeInProgress: true, UpgradeRunID: force.RunID})
		writeDaemonFrame(t, conn3, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true, UpgradeInProgress: false, UpgradeRunID: force.RunID}))
		waitFor(t, func() bool {
			current, ok := app.hub.DaemonConn(machine)
			if !ok || current == nil {
				return false
			}
			progress := current.upgradeProgress.Load()
			return progress != nil && !progress.InProgress && progress.RunID == force.RunID
		}, "download retry heartbeat was not applied")
		waitUpgradeExecutorIdle(t, app, machine)
		expectForcedAttempt(t, app, machine, force.RunID)
		time.Sleep(100 * time.Millisecond)
		if forces := upgradeForceFrames(frames3); len(forces) != 0 {
			t.Fatalf("download retry reconnect dispatched Force again: %+v", forces)
		}
	})

	t.Run("mysql state", func(t *testing.T) {
		ctx := context.Background()
		pg, err := OpenMySQL(ctx, requireMySQLDSN(t), zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pg.Close)
		machine := fmt.Sprintf("m-abandon-mysql-%d", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = pg.db.ExecContext(context.Background(), `DELETE FROM machine_update_runs WHERE machine_id=?`, machine)
			_, _ = pg.db.ExecContext(context.Background(), `DELETE FROM machine_upgrade_waiting WHERE machine_id=?`, machine)
		})
		app := newTestApp()
		app.cfg.DaemonManualVersion = abandonTarget
		app.upgradeWaiting.db = pg.db
		now := time.Now().UTC().Truncate(time.Microsecond)
		if _, err := pg.db.ExecContext(ctx, `INSERT INTO machine_upgrade_waiting (machine_id,since,updated_at,state,state_since) VALUES (?,?,?,?,?)`,
			machine, now, now, "installing", now); err != nil {
			t.Fatal(err)
		}
		app.upgradeWaiting.mu.Lock()
		app.upgradeWaiting.rows = map[string]upgradeWaitRecord{machine: {Since: now, State: "installing", StateSince: now}}
		app.upgradeWaiting.mu.Unlock()
		writer, stopWriter := context.WithCancel(ctx)
		t.Cleanup(stopWriter)
		go app.writeUpdateWaitReasons(writer)
		force := forcedTestUpgrade(t, app, machine, true)
		expectAbandoned(t, app, machine, force.RunID)
		app.sweepUpgradeWaitingSB(ctx, app.sessions.now())
		waitFor(t, func() bool {
			var outcome, reason string
			return pg.db.QueryRowContext(ctx, `SELECT outcome,reason FROM machine_update_runs WHERE run_id=?`, force.RunID).Scan(&outcome, &reason) == nil &&
				outcome == "unknown" && reason == upgradeFinishReasonDeviceIdle
		}, "abandoned MySQL run was not closed")
		waitFor(t, func() bool {
			var state string
			return pg.db.QueryRowContext(ctx, `SELECT state FROM machine_upgrade_waiting WHERE machine_id=?`, machine).Scan(&state) == nil &&
				state != "installing" && state != ""
		}, "abandoned MySQL waiting state stayed installing")
	})
}
