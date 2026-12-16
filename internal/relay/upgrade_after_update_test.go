package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/release"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 「更新后这个对话怎么样」只有一个判据：同一台电脑上的 Claude / codex 交互对话、终端、行动执行位，
// 经更新预览、立即更新的回执、更新后的续接计划三处读回，逐条相同，汇总数就是「可继续」的行数。
func TestAfterUpdateJudgementIsTheSameEverywhere(t *testing.T) {
	a := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9"}, zap.NewNop())
	a.updateRunRepo = newMemoryMachineUpdateRunRepo()
	seedOwnedMachine(a, "userA", "m1", "")
	a.registry.SetDaemonVersion("m1", "v0.1.0", "")
	a.registry.SetUpgradeBlockers("m1", nil)
	seedTUISession(t, a, "m1", "sClaude", "claude-code")
	seedTUISession(t, a, "m1", "sCodex", "codex")
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "sShell", MachineID: "m1", Agent: "shell", Kind: wire.SessionKindShell, StartedBy: "userA"})
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "sSlot", MachineID: "m1", Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA", ActionRole: wire.ActionRoleWorker})
	want := map[string][2]string{
		"sClaude": {"auto_resume", ""},
		"sCodex":  {"auto_resume", ""},
		"sShell":  {"not_resumed", "shell"},
		"sSlot":   {"not_resumed", "action_role"},
	}

	raw, _ := json.Marshal(map[string]any{"machineId": "m1", "mode": "when_idle"})
	out, err := a.workbenchMachineToolCall(context.Background(), "userA", "user", sessiontools.PreviewMachineUpdate, raw)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	preview := out.(map[string]any)
	rows := preview["sessions"].([]map[string]any)
	if len(rows) != len(want) {
		t.Fatalf("preview rows = %d, want %d", len(rows), len(want))
	}
	continuable := 0
	for _, row := range rows {
		id := row["sessionId"].(string)
		reason, _ := row["notResumedReason"].(string)
		if got := [2]string{row["afterUpdate"].(string), reason}; got != want[id] {
			t.Fatalf("preview %s = %v, want %v", id, got, want[id])
		}
		if row["afterUpdate"] == "auto_resume" {
			continuable++
		}
	}
	if preview["resumedAfterUpdate"] != continuable || preview["notResumedAfterUpdate"] != len(rows)-continuable {
		t.Fatalf("preview summary = %v / %v, rows say %d / %d", preview["resumedAfterUpdate"], preview["notResumedAfterUpdate"], continuable, len(rows)-continuable)
	}

	if res := a.startMachineUpgrade("userA", "m1", true, auditOrigin{}, nil); res.Code != http.StatusConflict || res.Err != "preview_stale" {
		t.Fatalf("legacy immediate update with an open terminal: %+v", res)
	}
	planned, resumes := a.updateRunSessionRows("m1")
	if len(planned) != len(want) || len(resumes) != continuable {
		t.Fatalf("shutdown plan = %+v, resume = %v", planned, resumes)
	}
	for _, row := range planned {
		if got := [2]string{row.AfterUpdate, row.NotResumedReason}; got != want[row.SessionID] {
			t.Fatalf("run %s = %v, want %v", row.SessionID, got, want[row.SessionID])
		}
	}
	t.Run("automatic delta switch", func(t *testing.T) {
		for _, enabled := range []bool{false, true} {
			auto := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9", UpdateDelta: enabled}, zap.NewNop())
			auto.updateRunRepo = newMemoryMachineUpdateRunRepo()
			dc := seedOwnedMachine(auto, "userA", "auto", "")
			auto.registry.SetDaemonVersion("auto", "v0.1.0", "")
			auto.registry.SetUpgradeBlockers("auto", nil)
			auto.maybeDispatchUpgrade("auto", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate, wire.CapContainerMode}})
			if frames := collectDaemonFrames(dc); len(frames) != 0 {
				t.Fatalf("container daemon got a fleet rollout: %v", frames)
			}
			auto.maybeDispatchUpgrade("auto", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate}})
			var got *wire.DaemonUpgrade
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeDaemonUpgrade {
					var up wire.DaemonUpgrade
					if err := f.Decode(&up); err != nil {
						t.Fatal(err)
					}
					got = &up
				}
			}
			if got == nil || got.NoDelta == enabled {
				t.Fatalf("UpdateDelta=%v: frame %+v", enabled, got)
			}
		}
	})
}

func TestFrozenFleetManualUpdateDispatchesOnce(t *testing.T) {
	a := NewApp(&Config{DaemonAutoupdate: false, DaemonVersion: "v0.1.0", DaemonManualVersion: "v9.9.9"}, zap.NewNop())
	a.updateRunRepo = newMemoryMachineUpdateRunRepo()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	a.registry.SetDaemonVersion("m1", "v0.1.0", "")
	a.registry.SetUpgradeBlockers("m1", nil)
	a.maybeDispatchUpgrade("m1", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate}})
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeDaemonUpgrade {
			t.Fatal("frozen fleet auto-dispatched")
		}
	}
	view, err := a.ownedMachine("userA", "m1")
	if err != nil || !view.UpdateHeld || view.UpgradePendingTarget != "v9.9.9" {
		t.Fatalf("frozen view: %+v err=%v", view, err)
	}
	ctx := context.Background()
	raw, _ := json.Marshal(map[string]any{"machineId": "m1", "mode": "now"})
	result, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
	if err != nil {
		t.Fatal(err)
	}
	preview := decodeJournalResult(result)
	if preview["held"] != true {
		t.Fatalf("preview: %v", preview)
	}
	confirm, _ := json.Marshal(map[string]any{"confirmationToken": preview["confirmationToken"]})
	var runID any
	for i := 0; i < 2; i++ {
		out, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, confirm)
		if err != nil {
			t.Fatal(err)
		}
		m := decodeJournalResult(out)
		if m["status"] != "update_started" || m["runId"] == nil {
			t.Fatalf("confirmation: %v", m)
		}
		if i == 0 {
			runID = m["runId"]
		} else if runID != m["runId"] {
			t.Fatal("retry created a second run")
		}
	}
	n := 0
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeDaemonUpgrade {
			n++
			var cmd wire.DaemonUpgrade
			if frame.Decode(&cmd) != nil || cmd.TargetVersion != "v9.9.9" || !cmd.Force || cmd.RunID != runID || cmd.Reason != wire.UpgradeReasonUserForced {
				t.Fatalf("manual update: %+v", cmd)
			}
		}
	}
	if n != 1 {
		t.Fatalf("manual update frames: %d", n)
	}
	t.Run("activity changes after preview", func(t *testing.T) {
		a := NewApp(&Config{DaemonManualVersion: "v9.9.9"}, zap.NewNop())
		a.updateRunRepo = newMemoryMachineUpdateRunRepo()
		dc := seedOwnedMachine(a, "userA", "m1", "")
		a.registry.SetDaemonVersion("m1", "v0.1.0", "")
		a.registry.SetUpgradeBlockers("m1", nil)
		for _, blockers := range [][]wire.UpgradeBlocker{{{JobID: "new-job"}}, nil} {
			a.registry.SetUpgradeBlockers("m1", nil)
			preview, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
			if err != nil {
				t.Fatal(err)
			}
			if blockers == nil {
				a.registry.mu.Lock()
				a.registry.machines["m1"].UpgradeBlockersKnown = false
				a.registry.mu.Unlock()
			} else {
				a.registry.SetUpgradeBlockers("m1", blockers)
			}
			token, _ := json.Marshal(map[string]any{"confirmationToken": decodeJournalResult(preview)["confirmationToken"]})
			got, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, token)
			if err != nil || decodeJournalResult(got)["status"] != "preview_stale" || a.hasOpenUpgradeShutdown("m1") {
				t.Fatalf("stale confirmation: %v, %v", got, err)
			}
			if _, found, err := a.updateRunRepo.Load("userA", "m1", ""); err != nil || found {
				t.Fatalf("stale confirmation recorded a run: %v %v", found, err)
			}
			for _, frame := range collectDaemonFrames(dc) {
				if frame.Type == wire.TypeDaemonUpgrade {
					t.Fatal("stale confirmation dispatched an upgrade")
				}
			}
		}
	})
	t.Run("when_idle_MySQL", func(t *testing.T) {
		ctx := context.Background()
		pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		defer pg.Close()
		machineID := fmt.Sprintf("frozen-scheduled-%d", time.Now().UnixNano())
		defer func() {
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_update_runs WHERE machine_id=?", machineID)
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_upgrade_waiting WHERE machine_id=?", machineID)
		}()
		a := NewApp(&Config{DaemonAutoupdate: false, DaemonVersion: "v0.4.3", DaemonManualVersion: "v9.9.9"}, zap.NewNop())
		a.upgradeWaiting.db = pg.db
		dc := seedOwnedMachine(a, "userA", machineID, "")
		a.registry.SetDaemonVersion(machineID, "v0.4.3", "")
		a.registry.SetUpgradeBlockers(machineID, nil)
		a.upgradeScheduler.rememberHello(machineID, wire.Hello{Version: "v0.4.3", Caps: []string{wire.CapAutoUpdate}})
		seedTUISession(t, a, machineID, "sFrozenIdle", "claude-code")
		raw, _ := json.Marshal(map[string]any{"machineId": machineID, "mode": "when_idle"})
		out, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
		if err != nil {
			t.Fatal(err)
		}
		preview := decodeJournalResult(out)
		confirm, _ := json.Marshal(map[string]any{"confirmationToken": preview["confirmationToken"]})
		out, err = a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, confirm)
		if err != nil || decodeJournalResult(out)["status"] != "scheduled" {
			t.Fatalf("schedule: %v %v", out, err)
		}
		now := time.Now()
		a.dispatchScheduledMachineUpdate(ctx, machineID, now)
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeDaemonUpgrade {
				t.Fatal("scheduled update ran before conversation closed")
			}
		}
		a.sessions.Done("sFrozenIdle", "completed")
		a.dispatchScheduledMachineUpdate(ctx, machineID, now)
		a.dispatchScheduledMachineUpdate(ctx, machineID, now.Add(fleetUpdatePolicy.Stability+time.Second))
		a.dispatchScheduledMachineUpdate(ctx, machineID, now.Add(fleetUpdatePolicy.Stability+2*time.Second))
		n := 0
		for _, frame := range collectDaemonFrames(dc) {
			if frame.Type == wire.TypeDaemonUpgrade {
				n++
				var cmd wire.DaemonUpgrade
				if frame.Decode(&cmd) != nil || cmd.TargetVersion != "v9.9.9" {
					t.Fatalf("scheduled target: %+v", cmd)
				}
			}
		}
		if n != 1 {
			t.Fatalf("scheduled update frames: %d", n)
		}
	})
}

// Production fleet shape: auto updates frozen, manual target ahead of every daemon.
func TestFrozenFleetEveryOwnedComputerCanUpdate(t *testing.T) {
	const rcTarget = "v0.29.7-rc.2"
	ctx := context.Background()
	a := newTestApp()
	a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion, a.cfg.DaemonManualVersion = false, "v0.29.5", "v0.29.7"
	wantTarget := a.cfg.DaemonManualVersion
	conns := map[string]*wsConn{}
	heartbeat := func(id string) {
		a.registry.SetUpgradeBlockers(id, nil)
		a.refreshMachineUpdateSnapshot(id, time.Now())
	}
	for _, id := range []string{"ready", "idle", "busy", "offline", "unknown"} {
		conns[id] = seedOwnedMachine(a, "userA", id, "")
		a.registry.SetDaemonVersion(id, "v0.29.2", "")
		a.upgradeScheduler.rememberHello(id, wire.Hello{Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}})
	}
	conns["manual"] = seedOwnedMachine(a, "userA", "manual", "")
	a.registry.SetDaemonVersion("manual", "v0.29.2", "")
	a.upgradeScheduler.rememberHello("manual", wire.Hello{Version: "v0.29.2"})
	seedTUISession(t, a, "idle", "sIdle", "codex")
	seedTUISession(t, a, "busy", "sBusy", "codex")
	if _, _, err := a.sessions.transitionPhase("sBusy", phaseTurnStarted, "", "g-busy", nil); err != nil {
		t.Fatal(err)
	}
	for id := range conns {
		if id != "unknown" {
			heartbeat(id)
		}
	}
	a.registry.Disconnect("offline")
	// Backdate observations so the live MCP clock sees a full stable interval.
	a.upgradeWaiting.mu.Lock()
	for id, rec := range a.upgradeWaiting.rows {
		rec.IdleSince = time.Now().Add(-fleetUpdatePolicy.Stability - time.Second)
		rec.Since = time.Now().Add(-upgradeWaitingNoticeAfter - time.Hour)
		a.upgradeWaiting.rows[id] = rec
	}
	a.upgradeWaiting.mu.Unlock()
	a.sweepUpgradeWaitingSB(ctx, time.Now())
	fleetMachine := func(fleet fleetSnapshot, id string) Machine {
		for _, m := range fleet.Machines {
			if m.ID == id {
				return m
			}
		}
		return Machine{}
	}
	check := func(id, state, reason string, actions []string) {
		t.Helper()
		view := fleetMachine(a.buildWebFleetSnapshotFor("userA"), id)
		raw, _ := json.Marshal(map[string]any{"machineId": id})
		result, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.GetMachineUpdateStatus, raw)
		if err != nil {
			t.Fatal(err)
		}
		status := decodeJournalResult(result)
		if view.UpdateState != state || view.UpdateUnavailable != reason || !view.UpdateHeld || view.UpgradePendingTarget != wantTarget {
			t.Errorf("%s fleet=%+v want state=%s reason=%s target=%s", id, view, state, reason, wantTarget)
		}
		waitingJSON, _ := json.Marshal(status["waitingSince"])
		if view.UpdateWaitingSince != nil || string(waitingJSON) != "null" {
			t.Errorf("%s frozen waitingSince: fleet=%v MCP=%v", id, view.UpdateWaitingSince, status["waitingSince"])
		}
		if status["state"] != view.UpdateState || status["held"] != view.UpdateHeld || status["targetVersion"] != view.UpgradePendingTarget || status["unavailableReason"] != reason {
			t.Errorf("%s MCP=%v fleet=%+v", id, status, view)
		}
		encoded, _ := json.Marshal(status["actions"])
		want, _ := json.Marshal(actions)
		if string(encoded) != string(want) {
			t.Errorf("%s actions=%s want=%s", id, encoded, want)
		}
	}
	check("ready", "ready", "", []string{"now"})
	check("idle", "idle", "", []string{"now"})
	check("busy", "busy", "", []string{"when_idle"})
	check("offline", "unavailable", "offline", []string{})
	check("unknown", "unavailable", "activity_unknown", []string{})
	check("manual", "unavailable", "connector_too_old", []string{})
	for id, code := range map[string]string{"busy": "preview_stale", "unknown": "request_unavailable"} {
		raw, _ := json.Marshal(map[string]any{"machineId": id, "mode": "now"})
		if _, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw); err == nil || err.Error() != code {
			t.Fatalf("%s: now preview error = %v, want %s", id, err, code)
		}
	}
	preview, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, json.RawMessage(`{"machineId":"busy"}`))
	if err != nil || decodeJournalResult(preview)["mode"] != "when_idle" {
		t.Fatalf("default busy preview=%v err=%v", preview, err)
	}
	notices, err := testLocalNotificationCenter(t, a.notifyStore).List(ctx, "userA", notify.CategorySession, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notices {
		if n.Type == TypeUpgradeWaiting {
			t.Fatalf("frozen fleet notified: %+v", n)
		}
	}
	for _, dc := range conns {
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeDaemonUpgrade {
				t.Fatal("frozen fleet dispatched automatically")
			}
		}
	}
	// Full action table, including states not reached by the three production machines.
	for _, tc := range []struct {
		state, reason string
		want          []string
	}{
		{"scheduled", "", []string{"cancel"}}, {"installing", "", []string{}},
		{"unavailable", "paused", []string{}}, {"unavailable", "bad_version", []string{"now"}},
		{"unavailable", "connector_too_old", []string{}}, {"", "", []string{}},
	} {
		if got := machineUpdateActions(Machine{Online: true, UpgradeBlockersKnown: true, UpdateState: tc.state, UpdateUnavailable: tc.reason}); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s/%s: %v", tc.state, tc.reason, got)
		}
	}
	a.cfg.DaemonManualVersion, wantTarget = rcTarget, rcTarget
	for _, id := range []string{"ready", "idle", "busy", "manual"} {
		heartbeat(id)
	}
	a.sweepUpgradeWaitingSB(ctx, time.Now())
	check("ready", "ready", "", []string{"now"})
	check("busy", "busy", "", []string{"when_idle"})
	check("manual", "unavailable", "connector_too_old", []string{})
	if _, ok := a.upgradeWaiting.sinceOf("busy", rcTarget); !ok {
		t.Error("C4: busy computer lost its RC waiting record")
	}
	a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion = true, rcTarget
	seedOwnedMachine(a, "userA", "current", "")
	a.registry.SetDaemonVersion("current", rcTarget, "")
	fleet := a.buildWebFleetSnapshotFor("userA")
	if busy := fleetMachine(fleet, "busy"); busy.UpgradePendingTarget != rcTarget || busy.UpdateHeld {
		t.Errorf("C5: busy computer did not get the automatic RC target: %+v", busy)
	}
	if manual := fleetMachine(fleet, "manual"); manual.UpdateUnavailable != "connector_too_old" {
		t.Errorf("C5: manual computer lost its update reason: %+v", manual)
	}
	if current := fleetMachine(fleet, "current"); current.ID == "" || current.UpgradePendingTarget != "" || current.UpdateState != "" {
		t.Errorf("C5: current computer missing or still offered an RC update: %+v", current)
	}
	a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion, a.cfg.DaemonManualVersion, wantTarget = false, "v0.29.5", "v0.29.7", "v0.29.7"
	confirmUpdate := func(t *testing.T, a *App, id, mode string) (any, error) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"machineId": id, "mode": mode})
		preview, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
		if err != nil {
			t.Fatal(err)
		}
		confirm, _ := json.Marshal(map[string]any{"confirmationToken": decodeJournalResult(preview)["confirmationToken"]})
		return a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, confirm)
	}
	t.Run("when_idle_MySQL", func(t *testing.T) {
		pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		defer pg.Close()
		id := fmt.Sprintf("frozen-observation-%d", time.Now().UnixNano())
		defer func() {
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_update_runs WHERE machine_id=?", id)
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_upgrade_waiting WHERE machine_id=?", id)
		}()
		a.upgradeWaiting.db = pg.db
		conns[id] = seedOwnedMachine(a, "userA", id, "")
		a.registry.SetDaemonVersion(id, "v0.29.2", "")
		a.upgradeScheduler.rememberHello(id, wire.Hello{Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}})
		seedTUISession(t, a, id, id+"-busy", "codex")
		if _, _, err := a.sessions.transitionPhase(id+"-busy", phaseTurnStarted, "", "g-scheduled", nil); err != nil {
			t.Fatal(err)
		}
		heartbeat(id)
		out, err := confirmUpdate(t, a, id, "when_idle")
		if err != nil || decodeJournalResult(out)["status"] != "scheduled" {
			t.Fatalf("schedule=%v err=%v", out, err)
		}
		heartbeat(id)
		heartbeat(id)
		a.sweepUpgradeWaitingSB(ctx, time.Now())
		check(id, "scheduled", "", []string{"cancel"})
		var state, runID string
		if err := pg.db.QueryRowContext(ctx, "SELECT state,schedule_run_id FROM machine_upgrade_waiting WHERE machine_id=?", id).Scan(&state, &runID); err != nil || state != "scheduled" || runID == "" {
			t.Fatalf("queue state=%q run=%q err=%v", state, runID, err)
		}
	})
	t.Run("now_rc_MySQL", func(t *testing.T) {
		pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pg.Close)
		a := newTestApp()
		a.cfg.DaemonManualVersion, a.upgradeWaiting.db = rcTarget, pg.db
		id := fmt.Sprintf("frozen-rc-%d", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_update_runs WHERE machine_id=?", id)
		})
		seedOwnedMachine(a, "userA", id, "")
		conn := openDaemonWS(t, a, id)
		frames := startDaemonFrameLog(conn)
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: id, Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}}))
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
		waitDaemonUpgradeObservation(t, a, id, "C6: ready state", func(m Machine) bool { return m.UpdateState == "ready" })
		if out, err := confirmUpdate(t, a, id, "now"); err != nil || decodeJournalResult(out)["status"] != "update_started" {
			t.Fatalf("C6: confirmation=%v err=%v", out, err)
		}
		var upgrade wire.DaemonUpgrade
		frames.wait(t, func(f wire.Frame) bool {
			return f.Type == wire.TypeDaemonUpgrade && f.Decode(&upgrade) == nil && upgrade.RunID != ""
		}, time.Second)
		conn = openDaemonWS(t, a, id)
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: id, Version: rcTarget}))
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			var outcome string
			err := pg.db.QueryRowContext(ctx, "SELECT outcome FROM machine_update_runs WHERE run_id=?", upgrade.RunID).Scan(&outcome)
			if err == nil && outcome == "updated" {
				break
			}
			if err != nil || outcome != "dispatched" || time.Now().After(deadline) {
				t.Fatalf("C6: reconnected RC outcome=%q, want updated (err=%v)", outcome, err)
			}
		}
		var unresolved int
		if err := pg.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM machine_update_runs WHERE machine_id=? AND outcome IN ('dispatched','unknown')", id).Scan(&unresolved); err != nil || unresolved != 0 {
			t.Fatalf("C6: reconciled RC update unresolved=%d err=%v", unresolved, err)
		}
		// A run report whose SQL waits on the run row must not stall the daemon read loop.
		tx, err := pg.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		var locked string
		if err := tx.QueryRowContext(ctx, "SELECT run_id FROM machine_update_runs WHERE run_id=? FOR UPDATE", upgrade.RunID).Scan(&locked); err != nil {
			t.Fatal(err)
		}
		pong := make(chan struct{}, 1)
		conn.SetPongHandler(func(string) error {
			select {
			case pong <- struct{}{}:
			default:
			}
			return nil
		})
		startDaemonFrameLog(conn)
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{RunID: upgrade.RunID, TargetVersion: rcTarget, Event: "lost"}))
		if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-pong:
		case <-time.After(2 * time.Second):
			t.Fatal("an upgrade report waiting on SQL stalled the daemon read loop")
		}
	})
}

func TestReleaseGateOrdersWebBeforeDaemons(t *testing.T) {
	a := newTestApp()
	a.cfg.DaemonAutoupdate = true
	a.cfg.DaemonVersion = "v9.9.9"
	a.cfg.DaemonManualVersion = "v9.9.9"
	a.cfg.WebVersion = "v9.9.9"
	a.cfg.WebMinVersion = "v9.9.8"
	a.cfg.ReleaseGateFile = filepath.Join(t.TempDir(), "web-live")
	seedOwnedMachine(a, "userA", "m-gate", "")
	daemon := openDaemonWS(t, a, "m-gate")
	daemonFrames := startDaemonFrameLog(daemon)
	a.registry.SetUpgradeBlockers("m-gate", nil)
	hello := wire.Hello{MachineID: "m-gate", Hostname: "release-gate", Version: "v0.1.0", HasRunningSessions: true, Caps: []string{wire.CapAutoUpdate}}
	writeDaemonFrame(t, daemon, mustFrame(t, wire.TypeHello, hello))
	daemonFrames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, time.Second)
	writeDaemonFrame(t, daemon, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
	if a.webVersionPayload() != nil || a.releaseHooks().RolloutOpen() {
		t.Fatal("missing marker opened rollout")
	}
	// Web uses an actual authenticated websocket; the release marker is a real host file.
	a.cfg.DevAllowNoWebAuth = true
	useTestWebAuthn(a, disabledWebAuthn{})
	router := gin.New()
	router.GET("/v1/web/connect", a.handleWebConnect)
	server := httptest.NewServer(router)
	defer server.Close()
	web, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect", http.Header{"X-Kite-User": []string{"userA"}})
	if err != nil {
		t.Fatal(err)
	}
	defer web.Close()
	frames := startDaemonFrameLog(web)
	oldPoll := releaseGatePoll
	releaseGatePoll = time.Second
	defer func() { releaseGatePoll = oldPoll }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); a.runReleaseGate(ctx) }()
	defer func() { cancel(); <-done }()

	if err := os.WriteFile(a.cfg.ReleaseGateFile, []byte("v9.9.7\n"), 0644); err != nil {
		t.Fatal(err)
	}
	frames.wait(t, func(f wire.Frame) bool {
		var v wire.WebVersion
		return f.Type == wire.TypeWebVersion && f.Decode(&v) == nil && v.Current == "v9.9.7"
	}, 2*time.Second)
	p := a.webVersionPayload()
	if p.Current != "v9.9.7" || p.MinCompatible != "" || a.releaseHooks().RolloutOpen() {
		t.Fatalf("old marker=%+v", p)
	}
	if err := os.WriteFile(a.cfg.ReleaseGateFile, []byte("v9.9.9\n"), 0644); err != nil {
		t.Fatal(err)
	}
	frames.wait(t, func(f wire.Frame) bool {
		var v wire.WebVersion
		return f.Type == wire.TypeWebVersion && f.Decode(&v) == nil && v.Current == "v9.9.9"
	}, 2*time.Second)
	daemonFrames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeDaemonUpgrade }, time.Second)
	if err := os.Remove(a.cfg.ReleaseGateFile); err != nil {
		t.Fatal(err)
	}
	for limit := time.Now().Add(time.Second); a.releaseHooks().RolloutOpen() && time.Now().Before(limit); time.Sleep(time.Millisecond) {
	}
	seedOwnedMachine(a, "userA", "m-manual", "")
	a.registry.SetDaemonVersion("m-manual", "v0.1.0", "")
	a.registry.SetUpgradeBlockers("m-manual", nil)
	if result := a.startMachineUpgrade("userA", "m-manual", true, auditOrigin{}, nil); result.Code != 0 {
		t.Fatalf("manual blocked by marker: %+v", result)
	}
}

func TestUnverifiedDaemonReleaseIsNotOffered(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("../../lib/release/testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	publicPEM := read("release_signing_pubkey.pem")
	if err := ApplyOptions(Options{DaemonReleasePublicKeyPEM: publicPEM}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	originalKey := bytes.Clone(daemonReleaseKey)
	if err := ApplyOptions(Options{DaemonReleasePublicKeyPEM: []byte("bad PEM")}); err == nil || !bytes.Equal(daemonReleaseKey, originalKey) {
		t.Fatal("bad PEM changed the configured release key or was accepted")
	}
	block, _ := pem.Decode(read("DEV_ONLY_signing_key.pem"))
	if block == nil {
		t.Fatal("invalid development PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	const machine, from, target = "m-release", "v0.42.2", "v0.43.0"
	manifest := release.Manifest{Version: target, MinVersion: target, Artifacts: map[string]string{"kite-daemon-linux-amd64": strings.Repeat("0", 64)}}
	raw, err := manifest.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	signature := release.SignBytes(key.(ed25519.PrivateKey), raw)
	var ready atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download/" + target + "/manifest.json":
			_, _ = w.Write(raw)
		case "/download/" + target + "/manifest.json.sig":
			if ready.Load() {
				_, _ = w.Write(signature)
			} else {
				_, _ = w.Write(make([]byte, ed25519.SignatureSize))
			}
		case "/mirror/download/" + target + "/manifest.json":
			http.Redirect(w, r, "https://other.example.test"+r.URL.Path, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	now := time.Now()
	start := func(auto bool, base string) (*App, *daemonFrameLog, *websocket.Conn) {
		t.Helper()
		a := NewApp(&Config{DaemonAutoupdate: auto, DaemonVersion: target, DaemonManualVersion: target, DaemonReleaseBase: base}, zap.NewNop())
		a.updateRunRepo = newMemoryMachineUpdateRunRepo()
		if a.daemonRelease != nil {
			a.daemonRelease.now = func() time.Time { return now }
			a.daemonRelease.client.Transport = srv.Client().Transport
		}
		seedOwnedMachine(a, "userA", machine, "")
		conn := openDaemonWS(t, a, machine)
		frames := startDaemonFrameLog(conn)
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Hostname: "release-test", Version: from, Caps: []string{wire.CapAutoUpdate}}))
		frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, time.Second)
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
		waitDaemonUpgradeObservation(t, a, machine, "known heartbeat blockers", func(m Machine) bool { return m.UpgradeBlockersKnown })
		return a, frames, conn
	}
	isUpgrade := func(f wire.Frame) bool { return f.Type == wire.TypeDaemonUpgrade }
	assertFrames := func(a *App, frames *daemonFrameLog, want int) {
		t.Helper()
		if err := a.hub.SendToDaemonChecked(machine, wire.Frame{Type: wire.TypeHeartbeat}); err != nil {
			t.Fatal(err)
		}
		isUpgradeOrMarker := func(f wire.Frame) bool { return isUpgrade(f) || f.Type == wire.TypeHeartbeat }
		got := 0
		for frame := frames.wait(t, isUpgradeOrMarker, time.Second); isUpgrade(frame); frame = frames.wait(t, isUpgradeOrMarker, time.Second) {
			var upgrade wire.DaemonUpgrade
			if err := frame.Decode(&upgrade); err != nil || !upgrade.Force || upgrade.TargetVersion != target || upgrade.Reason != "" {
				t.Fatalf("unexpected Force frame: %+v (err=%v)", upgrade, err)
			}
			got++
		}
		if got != want {
			t.Fatalf("new upgrade frames=%d, want %d", got, want)
		}
	}
	a, frames, conn := start(true, srv.URL)
	for range 4 {
		a.checkDaemonReleases(t.Context())
		now = now.Add(time.Minute)
	}
	if a.targetVersionFor(machine) != "" || a.daemonReleaseChecking(target) {
		t.Fatal("bad signature offered an automatic target or left the check pending")
	}
	assertFrames(a, frames, 0)
	manual, _, _ := start(false, srv.URL)
	m, _ := manual.registry.Get(machine)
	if manual.manualTargetFor(machine) != "" || manual.manualPendingTargetFor(&m) != "" {
		t.Fatal("unverified manual target was offered")
	}
	seedTUISession(t, manual, machine, "s-waiting", "claude-code")
	if _, err := manual.sessions.updateSession("s-waiting", sessionUpdateAutoUpgradeResume, func(s *Session) bool {
		s.AutoUpgradeResume = &autoUpgradeResume{ListKey: upgradeShutdownListKey(machine, target), Result: upgradeResumePlanned, DecidedAt: now, To: target, From: from}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	manual.sweepUpgradeShutdownLists(t.Context(), now.Add(2*time.Minute))
	if len(manual.openUpgradeShutdownRecords(machine)) != 1 {
		t.Fatal("shutdown list was settled while its target was still being checked")
	}
	ready.Store(true)
	now = now.Add(10 * time.Minute)
	a.checkDaemonReleases(t.Context())
	var upgrade wire.DaemonUpgrade
	if err := frames.wait(t, isUpgrade, time.Second).Decode(&upgrade); err != nil || upgrade.TargetVersion != target || !upgrade.Force {
		t.Fatalf("verified upgrade = %+v, error = %v", upgrade, err)
	}
	status := func(event, detail string) {
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{TargetVersion: target, Event: event, Level: "warn", Detail: detail}))
		waitDaemonUpgradeDetail(t, a, machine, detail)
	}
	hasRetry := func() bool {
		a.upgradeScheduler.mu.Lock()
		defer a.upgradeScheduler.mu.Unlock()
		return a.upgradeScheduler.machines[machine].retryTimer != nil
	}
	remaining := func() time.Duration { return a.upgradeBackoff.remaining(machine, target, time.Now()) }
	t.Cleanup(func() { a.upgradeScheduler.cancelRetry(machine) })
	if delay := remaining(); delay <= 9*time.Minute {
		t.Fatalf("C1.1: first Force left only %s of backoff", delay)
	}
	a.checkDaemonReleases(t.Context())
	a.maybeDispatchDeferredUpgrade(machine)
	assertFrames(a, frames, 0)
	if !hasRetry() {
		t.Fatal("C1.2: dispatch blocked by backoff did not schedule a retry")
	}
	a.upgradeScheduler.cancelRetry(machine)
	status(wire.UpgradeEventDeltaFallback, "delta_disabled")
	if !a.upgradeScheduler.shutdownForced(machine) || !hasRetry() {
		t.Fatalf("C1.3: fallback changed Force or retry state: forced=%t retry=%t", a.upgradeScheduler.shutdownForced(machine), hasRetry())
	}
	a.upgradeBackoff.mark(machine, target, time.Now().Add(-upgradeDispatchBackoff))
	a.maybeDispatchDeferredUpgrade(machine)
	assertFrames(a, frames, 1)
	status("download-retry-wait", "更新下载未完成，稍后自动再试")
	if m, _ := a.registry.Get(machine); m.UpgradeStatus != "failed" || remaining() <= 9*time.Minute {
		t.Fatalf("C1.5: status=%s backoff=%s after failed Force", m.UpgradeStatus, remaining())
	}
	assertFrames(a, frames, 0)
	mirrored, redirected, _ := start(true, srv.URL+"/mirror")
	for range 4 {
		mirrored.checkDaemonReleases(t.Context())
		now = now.Add(time.Minute)
	}
	if reason := mirrored.daemonRelease.targets[target].reason; mirrored.targetVersionFor(machine) != "" || reason.code != "fetch_failed" || reason.status != http.StatusFound {
		t.Fatalf("cross-origin redirect was not rejected: %+v", reason)
	}
	assertFrames(mirrored, redirected, 0)
	if err := ApplyOptions(Options{}); err != nil {
		t.Fatal(err)
	}
	unkeyed, unrestricted, _ := start(true, "")
	if unkeyed.daemonRelease != nil {
		t.Fatal("unkeyed relay unexpectedly installed a checker")
	}
	unrestricted.wait(t, isUpgrade, time.Second)
}

func waitDaemonUpgradeDetail(t *testing.T, a *App, machine, detail string) {
	t.Helper()
	waitDaemonUpgradeObservation(t, a, machine, detail, func(m Machine) bool { return m.UpgradeDetail == detail })
}

func waitDaemonUpgradeObservation(t *testing.T, a *App, machine, want string, observed func(Machine) bool) {
	t.Helper()
	gate := a.hub.daemonIngressLock(machine) // Observe registry state after the ingress handler finishes.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		gate.Lock()
		m, ok := a.registry.Get(machine)
		conn, online := a.hub.DaemonConn(machine)
		gate.Unlock()
		if ok && observed(m) && (!online || upgradeReportsSettled(&conn.upgradeStatus)) { // upgrade reports apply off the read loop
			return
		}
	}
	t.Fatalf("%s did not report %q", machine, want)
}

// upgradeReportsSettled reports whether every upgrade report the connection read has been applied.
func upgradeReportsSettled(q *upgradeStatusQueue) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending) == 0
}
