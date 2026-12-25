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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/release"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func TestUpdatePolicyIsPerApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		apps := [2]*App{newTestApp(), newTestApp()}
		want := [2]time.Duration{time.Second, 2 * time.Second}
		var every [2]time.Duration
		var probed [2]bool
		for i, a := range apps {
			a.updatePolicy.Heartbeat = want[i]
			go func() {
				for _, job := range a.controlJobsSB() {
					if job.Spec.Name != "sb.machine.upgrade_shutdown" {
						continue
					}
					every[i] = job.Spec.Every
					probe := job.Spec.Probe
					job.Spec.Probe = func(ctx context.Context) (bool, error) {
						probed[i] = true
						return probe(ctx)
					}
					scheduler := schedule.New(nil)
					if _, err := scheduler.Register(job.Spec, job.Run); err != nil {
						t.Error(err)
						return
					}
					scheduler.Start(ctx)
					return
				}
				t.Error("upgrade shutdown job is missing")
			}()
		}
		synctest.Wait()
		time.Sleep(2 * time.Second) // Virtual time: both upgrade timers have reached their first deadline.
		synctest.Wait()
		if every != want || probed != [2]bool{true, true} {
			t.Fatalf("upgrade jobs: intervals %v, want %v, probes ran %v", every, want, probed)
		}
	})
}

func readMachineUpdateWait(t *testing.T, a *App, machine string) []wire.UpdateWaitReason {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"machineId": machine})
	out, err := a.workbenchMachineToolCall(t.Context(), "userA", "user", sessiontools.GetMachineUpdateStatus, raw)
	if err != nil {
		t.Fatal(err)
	}
	reasons, ok := out.(map[string]any)["updateWaitingFor"].([]wire.UpdateWaitReason)
	if !ok {
		t.Fatalf("update status did not return structured wait reasons: %v", out)
	}
	return reasons
}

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
			dispatchUpgradeAfterHello(auto, "auto", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate, wire.CapContainerMode}})
			if frames := collectDaemonFrames(dc); len(frames) != 0 {
				t.Fatalf("container daemon got a fleet rollout: %v", frames)
			}
			dispatchUpgradeAfterHello(auto, "auto", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate}})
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
	// 智能体发起更新只得到一张卡；用户同意后按卡上冻结的计划执行一次，结局与回执写在卡上。
	seq := 0
	askUpdate := func(t *testing.T, app *App, args json.RawMessage) string {
		t.Helper()
		var m map[string]any
		mcpCheck.NoError(t, json.Unmarshal(args, &m))
		seq++
		m["idempotencyKey"] = fmt.Sprintf("manual-update-%d", seq)
		raw, _ := json.Marshal(m)
		out, err := app.workbenchMachineToolCall(context.Background(), "userA", "user", sessiontools.UpdateMachine, raw)
		id, _ := decodeJournalResult(out)["decisionId"].(string)
		if err != nil || id == "" || decodeJournalResult(out)["confirmationToken"] != nil {
			t.Fatalf("update card: %v %v", out, err)
		}
		return id
	}
	agree := func(t *testing.T, app *App, id string) map[string]any {
		t.Helper()
		if _, _, err := app.finishDecision(context.Background(), "userA", id, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
			t.Fatal(err)
		}
		ap, _ := app.approvalOf(id)
		if ap.Outcome == nil {
			t.Fatalf("no outcome on %s", id)
		}
		res := map[string]any{"status": ap.Outcome.Status, "code": ap.Outcome.Code}
		if run := ap.Outcome.Receipt["runId"]; run != "" {
			res["runId"] = run
		}
		return res
	}
	a := NewApp(&Config{DaemonAutoupdate: false, DaemonVersion: "v0.1.0", DaemonManualVersion: "v9.9.9"}, zap.NewNop())
	a.updateRunRepo = newMemoryMachineUpdateRunRepo()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	a.registry.SetDaemonVersion("m1", "v0.1.0", "")
	a.registry.SetUpgradeBlockers("m1", nil)
	dispatchUpgradeAfterHello(a, "m1", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate}})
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
	card, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, raw)
	cardID, _ := decodeJournalResult(card)["decisionId"].(string)
	if err != nil || cardID == "" {
		t.Fatalf("update card: %v %v", card, err)
	}
	m := agree(t, a, cardID)
	if m["status"] != "started" || m["runId"] == nil {
		t.Fatalf("approval: %v", m)
	}
	runID := m["runId"]
	if again, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, raw); err != nil || decodeJournalResult(again)["decisionId"] != cardID {
		t.Fatalf("repeated request must return the same card: %v %v", again, err)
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
			card := askUpdate(t, a, raw)
			if blockers == nil {
				a.registry.mu.Lock()
				a.registry.machines["m1"].UpgradeBlockersKnown = false
				a.registry.mu.Unlock()
			} else {
				a.registry.SetUpgradeBlockers("m1", blockers)
			}
			got := agree(t, a, card)
			if got["status"] != "failed" || got["code"] != "preview_stale" || a.hasOpenUpgradeShutdown("m1") {
				t.Fatalf("stale approval: %v", got)
			}
			if _, found, err := a.updateRunRepo.Load("userA", "m1", ""); err != nil || found {
				t.Fatalf("stale approval recorded a run: %v %v", found, err)
			}
			for _, frame := range collectDaemonFrames(dc) {
				if frame.Type == wire.TypeDaemonUpgrade {
					t.Fatal("stale approval dispatched an upgrade")
				}
			}
		}
		a.registry.SetUpgradeBlockers("m1", nil)
		seedTUISession(t, a, "m1", "sWorking", "codex")
		_, _, err := a.sessions.transitionPhase("sWorking", phaseTurnStarted, "", "turn", nil)
		mcpCheck.NoError(t, err)
		a.refreshMachineUpdateSnapshot("m1", time.Now())
		m, _ := a.registry.Get("m1")
		mcpCheck.Equal(t, "busy", m.UpdateState)
		for _, change := range []string{"pending start", "replacement connection", "working"} {
			preview, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
			mcpCheck.NoError(t, err)
			rows := preview.(map[string]any)["sessions"].([]map[string]any)
			mcpCheck.True(t, len(rows) == 1 && rows[0]["activity"] == "working" && rows[0]["workingReason"] == "turn", rows)
			card := askUpdate(t, a, raw)
			if change == "pending start" {
				a.upgradeScheduler.reserveStart("m1")
			} else if change == "replacement connection" {
				time.Sleep(time.Millisecond)
				dc = seedOwnedMachine(a, "userA", "m1", "")
				a.registry.SetDaemonVersion("m1", "v0.1.0", "")
				a.registry.SetUpgradeBlockers("m1", nil)
			}
			result := agree(t, a, card)
			if change == "pending start" {
				a.upgradeScheduler.completeStart("m1")
			}
			if change != "working" {
				mcpCheck.True(t, result["status"] == "failed" && result["code"] == "preview_stale", change, result)
				continue
			}
			n := 0
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeDaemonUpgrade {
					var cmd wire.DaemonUpgrade
					mcpCheck.True(t, f.Decode(&cmd) == nil && cmd.Force && cmd.RunID == result["runId"], cmd, result)
					n++
				}
			}
			mcpCheck.Equal(t, "started", result["status"])
			mcpCheck.Equal(t, 1, n, "busy approval Force count")
		}
		b := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9"}, zap.NewNop())
		b.updateRunRepo = newMemoryMachineUpdateRunRepo()
		b.upgradeShutdownForceDelay = time.Hour
		peer := seedOwnedMachine(b, "userA", "m1", "")
		b.registry.SetDaemonVersion("m1", "v0.1.0", "")
		b.registry.SetUpgradeBlockers("m1", nil)
		b.upgradeScheduler.observeReconnect("m1", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown}})
		seedTUISession(t, b, "m1", "sJoin", "codex")
		var out any
		before := askUpdate(t, b, raw)
		b.wakeUpgrade("m1")
		waitUpdateFrame(t, peer, wire.TypeSessionUpgradeDrain, "sJoin")
		joined := agree(t, b, before)
		mcpCheck.Equal(t, "started", joined["status"], "manual joins unforced automatic list")
		var cmd wire.DaemonUpgrade
		mcpCheck.NoError(t, waitUpdateFrame(t, peer, wire.TypeDaemonUpgrade, "").Decode(&cmd))
		mcpCheck.Equal(t, joined["runId"], cmd.RunID)
		forced := agree(t, b, askUpdate(t, b, raw))
		mcpCheck.True(t, forced["status"] == "failed" && forced["code"] == "update_in_progress", "already forced", forced)
		for _, f := range collectDaemonFrames(peer) {
			mcpCheck.True(t, f.Type != wire.TypeDaemonUpgrade, "second Force")
		}
		mcpCheck.Equal(t, "manual", mustResumeRecord(t, b, "sJoin").Owner, "the join is recorded on the list") // CR D4
		forces := func(dc *wsConn) (runIDs []string) {
			for _, f := range collectDaemonFrames(dc) {
				var cmd wire.DaemonUpgrade
				if f.Type == wire.TypeDaemonUpgrade && f.Decode(&cmd) == nil && cmd.Force {
					runIDs = append(runIDs, cmd.RunID)
				}
			}
			return runIDs
		}
		fixture := func(cfg *Config, hello wire.Hello, session string) (*App, *wsConn) {
			app := NewApp(cfg, zap.NewNop())
			app.updateRunRepo = newMemoryMachineUpdateRunRepo()
			app.upgradeShutdownForceDelay = time.Hour
			dc := seedOwnedMachine(app, "userA", "m1", "")
			app.registry.SetDaemonVersion("m1", "v0.1.0", "")
			app.registry.SetUpgradeBlockers("m1", nil)
			app.upgradeScheduler.observeReconnect("m1", hello)
			if session != "" {
				seedTUISession(t, app, "m1", session, "codex")
			}
			return app, dc
		}
		shutdownHello := wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown}}
		// CR D4: a relay restart rebuilds the attempt still bound to the manual run; a second confirmation
		// is told the install is in progress instead of inserting that run again.
		e, edc := fixture(&Config{DaemonManualVersion: "v9.9.9"}, shutdownHello, "sBound")
		first := agree(t, e, askUpdate(t, e, raw))
		mcpCheck.Equal(t, "started", first["status"])
		second := askUpdate(t, e, raw)
		unlock := e.lockMachineLifecycle("m1")
		e.setUpgradeAttemptLocked("m1", nil) // the in-memory attempt does not survive a relay restart
		e.upgradeScheduler.clearDrain("m1")
		unlock()
		e.registry.mu.Lock()
		e.registry.machines["m1"].UpgradeBlockersKnown = false
		e.registry.mu.Unlock()
		e.runUpgradeRound("m1", e.sessions.now())
		e.registry.SetUpgradeBlockers("m1", nil)
		again := agree(t, e, second)
		mcpCheck.True(t, again["status"] == "failed" && again["code"] == "update_in_progress", "approval after restart", again, first)
		mcpCheck.Equal(t, []string{first["runId"].(string)}, forces(edc), "Force frames after restart")
		// CR D2: an automatic attempt that has not sent Force ends when the rollout closes.
		gate := filepath.Join(t.TempDir(), "web-live")
		mcpCheck.NoError(t, os.WriteFile(gate, []byte("v9.9.9\n"), 0644))
		c, cdc := fixture(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9", DaemonManualVersion: "v9.9.9", ReleaseGateFile: gate, WebVersion: "v9.9.9"}, shutdownHello, "sClosing")
		c.readReleaseGate()
		c.wakeUpgrade("m1")
		waitUpdateFrame(t, cdc, wire.TypeSessionUpgradeDrain, "sClosing")
		// The drain frame goes out while the executor still holds the lifecycle lock and has yet
		// to decide on Force; take the lock once so that decision sees the session running and the
		// rollout open, then close the rollout.
		c.lockMachineLifecycle("m1")()
		mcpCheck.True(t, len(forces(cdc)) == 0, "Force sent before the rollout closed")
		mcpCheck.NoError(t, os.Remove(gate))
		c.readReleaseGate()
		_, _, err = c.sessions.DoneDurable("sClosing", wire.DSRErrorDaemonUpgrading, true)
		mcpCheck.NoError(t, err)
		c.wakeUpgrade("m1")
		waitFor(t, func() bool {
			return c.currentUpgradeAttempt("m1") == nil && slices.ContainsFunc(c.upgradeWaiting.updateWaitReasons("m1"), func(r wire.UpdateWaitReason) bool {
				return r.Scope == "auto" && r.Code == "rollout_closed"
			})
		}, "closed rollout did not end the automatic attempt")
		mcpCheck.Len(t, forces(cdc), 0)
		// Bad version: automatic install skips a version that failed on this computer;
		// a confirmed install-now retries it with one Force.
		d, ddc := fixture(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9", DaemonManualVersion: "v9.9.9"}, wire.Hello{}, "")
		dispatchUpgradeAfterHello(d, "m1", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate}, FailedVersions: []string{"v9.9.9"}})
		mcpCheck.True(t, slices.ContainsFunc(d.upgradeWaiting.updateWaitReasons("m1"), func(r wire.UpdateWaitReason) bool {
			return r.Scope == "auto" && r.Code == "target_failed_here"
		}), "bad version auto reason")
		mcpCheck.Len(t, forces(ddc), 0)
		out, err = d.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, true, decodeJournalResult(out)["failedHere"])
		retried := agree(t, d, askUpdate(t, d, raw))
		mcpCheck.Equal(t, "started", retried["status"])
		mcpCheck.Equal(t, []string{retried["runId"].(string)}, forces(ddc), "bad version retry Force frames")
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
		t0 := time.Now()
		var elapsed atomic.Int64
		a.sessions.now = func() time.Time { return t0.Add(time.Duration(elapsed.Load())) }
		dc := seedOwnedMachine(a, "userA", machineID, "")
		a.registry.SetDaemonVersion(machineID, "v0.4.3", "")
		a.registry.SetUpgradeBlockers(machineID, nil)
		a.upgradeScheduler.observeReconnect(machineID, wire.Hello{Version: "v0.4.3", Caps: []string{wire.CapAutoUpdate}})
		seedTUISession(t, a, machineID, "sFrozenIdle", "claude-code")
		seedTUISession(t, a, machineID, "sQuietPeer", "codex")
		raw, _ := json.Marshal(map[string]any{"machineId": machineID, "mode": "when_idle"})
		scheduled := agree(t, a, askUpdate(t, a, raw))
		runID, _ := scheduled["runId"].(string)
		if scheduled["status"] != "started" || runID == "" {
			t.Fatalf("schedule: %v", scheduled)
		}
		assertWait := func(code, session string) wire.UpdateWaitReason {
			t.Helper()
			waitUpgradeExecutorIdle(t, a, machineID)
			var scheduled []wire.UpdateWaitReason
			for _, r := range readMachineUpdateWait(t, a, machineID) {
				if r.Scope == "scheduled" {
					scheduled = append(scheduled, r)
				}
			}
			if len(scheduled) != 1 || scheduled[0].Code != code || scheduled[0].SessionID != session ||
				scheduled[0].RunID != runID || scheduled[0].Target != "v9.9.9" {
				t.Fatalf("status: scheduled wait reasons = %+v, want %s for session %q", scheduled, code, session)
			}
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeDaemonUpgrade {
					t.Fatalf("update dispatched while waiting for %s", code)
				}
			}
			return scheduled[0]
		}
		_, _, err = a.sessions.transitionPhase("sFrozenIdle", phaseTurnStarted, "", "first", nil)
		mcpCheck.NoError(t, err)
		a.sessions.SetBlocked("sFrozenIdle", true, "request_user_input")
		s, _ := a.sessions.Get("sFrozenIdle")
		mcpCheck.True(t, s.Phase == wire.PhaseTurnRunning && s.PhaseWaiting, "fixture not waiting for input")
		waitReason := func(code string) wire.UpdateWaitReason {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				for _, reason := range a.upgradeWaiting.updateWaitReasons(machineID) {
					if reason.Scope == "scheduled" && reason.Code == code {
						return reason
					}
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatalf("missing scheduled reason %s: %+v", code, a.upgradeWaiting.updateWaitReasons(machineID))
			return wire.UpdateWaitReason{}
		}
		a.sweepMachineUpdateRecovery(ctx, t0)
		waitReason("stability")
		assertWait("stability", "")
		mcpCheck.NoError(t, a.phaseTurnDone(wire.TurnDone{SessionID: "sFrozenIdle", Generation: "first"}))
		a.sessions.SetBlocked("sFrozenIdle", false, "")
		_, _, err = a.sessions.transitionPhase("sFrozenIdle", phaseTurnStarted, "", "second", nil)
		mcpCheck.NoError(t, err)
		a.sweepMachineUpdateRecovery(ctx, t0)
		waitReason("turn")
		assertWait("turn", "sFrozenIdle")
		elapsed.Store(int64(119 * time.Second))
		mcpCheck.NoError(t, a.phaseTurnDone(wire.TurnDone{SessionID: "sFrozenIdle", Generation: "second"}))
		a.sweepMachineUpdateRecovery(ctx, a.sessions.now())
		waitReason("stability")
		mcpCheck.True(t, assertWait("stability", "").NextAt.Equal(t0.Add(120*time.Second)), "quiet period must end at t0+120s")
		elapsed.Store(int64(120 * time.Second))
		// CR F1: a turn that starts after the claim but before the final recheck puts the schedule back.
		var raced atomic.Bool
		a.upgradeRecheckHook = func(string) {
			if raced.CompareAndSwap(false, true) {
				if _, _, err := a.sessions.transitionPhase("sFrozenIdle", phaseTurnStarted, "", "third", nil); err != nil {
					t.Error(err)
				}
				if err := a.phaseTurnDone(wire.TurnDone{SessionID: "sFrozenIdle", Generation: "third"}); err != nil {
					t.Error(err)
				}
			}
		}
		a.sweepMachineUpdateRecovery(ctx, a.sessions.now())
		waitFor(t, func() bool {
			return slices.ContainsFunc(a.upgradeWaiting.updateWaitReasons(machineID), func(r wire.UpdateWaitReason) bool {
				return r.Scope == "scheduled" && r.Code == "stability" && r.NextAt.Equal(t0.Add(240*time.Second))
			})
		}, "restored schedule must wait for a new quiet period")
		scheduleRunID := runID
		restored, found, err := a.loadMachineUpdateRun(ctx, "userA", machineID, scheduleRunID)
		mcpCheck.True(t, err == nil && found && restored.Outcome == "scheduled" && a.upgradeWaiting.schedule(machineID).ScheduleRunID == scheduleRunID, "claimed schedule was not restored", restored, err)
		mcpCheck.True(t, assertWait("stability", "").NextAt.Equal(t0.Add(240*time.Second)), "quiet period did not restart")
		elapsed.Store(int64(240 * time.Second))
		a.sweepMachineUpdateRecovery(ctx, a.sessions.now())
		frame := waitUpdateFrame(t, dc, wire.TypeDaemonUpgrade, "")
		var cmd wire.DaemonUpgrade
		mcpCheck.True(t, frame.Decode(&cmd) == nil && cmd.Force && cmd.TargetVersion == "v9.9.9" && cmd.RunID == runID, cmd, runID)
		row, _ := a.sessions.Get("sFrozenIdle")
		mcpCheck.True(t, row.AutoUpgradeResume != nil && row.AutoUpgradeResume.Result == upgradeResumePlanned, "idle conversation missing from shutdown list")
	})
}

// Production fleet shape: auto updates frozen, manual target ahead of every daemon.
func TestFrozenFleetEveryOwnedComputerCanUpdate(t *testing.T) {
	const rcTarget = "v0.29.7-rc.2"
	ctx := context.Background()
	a := newTestApp()
	a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion, a.cfg.DaemonManualVersion = false, "v0.29.5", "v0.29.7"
	t.Run("external MCP", func(t *testing.T) {
		a := NewApp(&Config{DaemonManualVersion: "v0.29.7"}, zap.NewNop())
		a.updateRunRepo = newMemoryMachineUpdateRunRepo()
		seedOwnedMachine(a, "userA", "rpc-machine", "")
		a.registry.SetDaemonVersion("rpc-machine", "v0.29.5", "")
		a.registry.SetUpgradeBlockers("rpc-machine", nil)
		a.upgradeScheduler.observeReconnect("rpc-machine", wire.Hello{Version: "v0.29.5", Caps: []string{wire.CapAutoUpdate}})
		mcpCheck.NoError(t, a.agentAuth.createCredential(ctx, agentCredential{ID: "ac_update_fixture", Owner: "userA", Scopes: []string{"machines.read", "sessions.write"}, ExpiresAt: time.Now().Add(time.Hour)}))
		router := gin.New()
		router.POST("/v1/mcp", func(c *gin.Context) {
			c.Set("identity", Identity{Actor: "userA", Kind: credentialWeb})
			c.Set("agentCredential", ext.AgentCredential{ID: "ac_update_fixture", Owner: "userA", Scopes: []string{"machines.read", "sessions.write"}})
			a.postSessionMCP(c)
		})
		rpc := func(method string, params any) json.RawMessage {
			t.Helper()
			body, _ := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
			req := httptest.NewRequest(http.MethodPost, "/v1/mcp", bytes.NewReader(body))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			var response struct{ Result json.RawMessage }
			mcpCheck.Equal(t, http.StatusOK, w.Code, w.Body.String())
			mcpCheck.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			return response.Result
		}
		var list struct{ Tools []sessiontools.Tool }
		mcpCheck.NoError(t, json.Unmarshal(rpc("tools/list", nil), &list))
		for _, name := range []string{"kite_list_machines", sessiontools.GetMachineUpdateStatus, sessiontools.PreviewMachineUpdate, sessiontools.UpdateMachine} {
			mcpCheck.True(t, slices.ContainsFunc(list.Tools, func(tool sessiontools.Tool) bool { return tool.Name == name }), "tools/list missing", name)
		}
		for _, tool := range list.Tools {
			if tool.Name == sessiontools.PreviewMachineUpdate {
				props := tool.InputSchema["properties"].(map[string]any)
				mcpCheck.Equal(t, []any{"now", "when_idle", "cancel", "skip"}, props["mode"].(map[string]any)["enum"])
			} else if tool.Name == sessiontools.UpdateMachine {
				props := tool.InputSchema["properties"].(map[string]any)
				mcpCheck.True(t, props["machineId"] != nil && props["mode"] != nil, "update asks with machineId and mode", props)
			}
		}
		call := func(name string, args gin.H) map[string]any {
			t.Helper()
			var out sessiontools.ToolResult
			mcpCheck.NoError(t, json.Unmarshal(rpc("tools/call", gin.H{"name": name, "arguments": args}), &out))
			mcpCheck.True(t, !out.IsError && len(out.Content) != 0, name, out)
			var result map[string]any
			mcpCheck.NoError(t, json.Unmarshal([]byte(out.Content[0].Text), &result))
			return result
		}
		card := call(sessiontools.UpdateMachine, gin.H{"machineId": "rpc-machine", "mode": "now"})
		cardID, _ := card["decisionId"].(string)
		mcpCheck.True(t, card["status"] == "user_decision_required" && cardID != "", "update card", card)
		_, _, err := a.finishDecision(context.Background(), "userA", cardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web")
		mcpCheck.NoError(t, err)
		approved, _ := a.approvalOf(cardID)
		mcpCheck.True(t, approved.Outcome != nil && approved.Outcome.Status == "started" && approved.Outcome.Receipt["runId"] != "", "update outcome", approved.Outcome)
	})
	wantTarget := a.cfg.DaemonManualVersion
	conns := map[string]*wsConn{}
	heartbeat := func(id string) {
		a.registry.SetUpgradeBlockers(id, nil)
		a.refreshMachineUpdateSnapshot(id, time.Now())
	}
	for _, id := range []string{"ready", "idle", "busy", "offline", "unknown"} {
		conns[id] = seedOwnedMachine(a, "userA", id, "")
		a.registry.SetDaemonVersion(id, "v0.29.2", "")
		a.upgradeScheduler.observeReconnect(id, wire.Hello{Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}})
	}
	conns["manual"] = seedOwnedMachine(a, "userA", "manual", "")
	a.registry.SetDaemonVersion("manual", "v0.29.2", "")
	a.upgradeScheduler.observeReconnect("manual", wire.Hello{Version: "v0.29.2"})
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
		rec.IdleSince = time.Now().Add(-a.updatePolicy.Stability - time.Second)
		rec.Since = time.Now().Add(-a.updatePolicy.BusyNotice - time.Hour)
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
		view := fleetMachine(a.buildFleetSnapshotForKeeping(nil, "userA", fleetSnapshotRecentEnded, false), id)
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
	check("busy", "busy", "", []string{"now", "when_idle"})
	check("offline", "unavailable", "offline", []string{})
	check("unknown", "unavailable", "activity_unknown", []string{})
	check("manual", "unavailable", "connector_too_old", []string{})
	for _, id := range []string{"busy", "unknown"} {
		raw, _ := json.Marshal(map[string]any{"machineId": id, "mode": "now"})
		out, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.PreviewMachineUpdate, raw)
		if id == "busy" {
			mcpCheck.True(t, err == nil && decodeJournalResult(out)["mode"] == "now", "busy now preview", out, err)
		} else {
			mcpCheck.True(t, err != nil && err.Error() == "request_unavailable", "unknown now preview", out, err)
		}
	}
	// 不带 mode 时按「现在更新」发卡（兼容旧调用）。
	preview, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, json.RawMessage(`{"machineId":"busy"}`))
	card, _ := decodeJournalResult(preview)["preview"].(map[string]any)
	if err != nil || decodeJournalResult(preview)["status"] != "user_decision_required" || card["mode"] != "now" {
		t.Fatalf("default busy card=%v err=%v", preview, err)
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
		{"scheduled", "", []string{"now", "cancel"}}, {"installing", "", []string{}},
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
	check("busy", "busy", "", []string{"now", "when_idle"})
	check("manual", "unavailable", "connector_too_old", []string{})
	if _, ok := a.upgradeWaiting.sinceOf("busy", rcTarget); !ok {
		t.Error("C4: busy computer lost its RC waiting record")
	}
	a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion = true, rcTarget
	seedOwnedMachine(a, "userA", "current", "")
	a.registry.SetDaemonVersion("current", rcTarget, "")
	fleet := a.buildFleetSnapshotForKeeping(nil, "userA", fleetSnapshotRecentEnded, false)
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
	// 发卡并由用户同意，返回卡上的结局（status / code）与回执里的 runId。
	asked := 0
	confirmUpdate := func(t *testing.T, a *App, id, mode string) map[string]any {
		t.Helper()
		asked++
		raw, _ := json.Marshal(map[string]any{"machineId": id, "mode": mode, "idempotencyKey": fmt.Sprintf("fleet-update-%d", asked)})
		card, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, raw)
		cardID, _ := decodeJournalResult(card)["decisionId"].(string)
		if err != nil || cardID == "" {
			t.Fatalf("update card: %v %v", card, err)
		}
		if _, _, err := a.finishDecision(ctx, "userA", cardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
			t.Fatal(err)
		}
		ap, _ := a.approvalOf(cardID)
		if ap.Outcome == nil {
			t.Fatalf("no outcome on %s", cardID)
		}
		out := map[string]any{"status": ap.Outcome.Status, "code": ap.Outcome.Code, "decisionId": cardID}
		if run := ap.Outcome.Receipt["runId"]; run != "" {
			out["runId"] = run
		}
		return out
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
		a.upgradeScheduler.observeReconnect(id, wire.Hello{Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}})
		seedTUISession(t, a, id, id+"-busy", "codex")
		if _, _, err := a.sessions.transitionPhase(id+"-busy", phaseTurnStarted, "", "g-scheduled", nil); err != nil {
			t.Fatal(err)
		}
		heartbeat(id)
		if out := confirmUpdate(t, a, id, "when_idle"); out["status"] != "started" || out["runId"] == nil {
			t.Fatalf("schedule=%v", out)
		}
		heartbeat(id)
		heartbeat(id)
		a.sweepUpgradeWaitingSB(ctx, time.Now())
		check(id, "scheduled", "", []string{"now", "cancel"})
		var state, runID string
		if err := pg.db.QueryRowContext(ctx, "SELECT state,schedule_run_id FROM machine_upgrade_waiting WHERE machine_id=?", id).Scan(&state, &runID); err != nil || state != "scheduled" || runID == "" {
			t.Fatalf("queue state=%q run=%q err=%v", state, runID, err)
		}

		for _, scenario := range []string{"automatic", "cancel", "cancel_waits", "expired"} {
			t.Run(scenario, func(t *testing.T) {
				auto := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9"}, zap.NewNop())
				auto.upgradeWaiting.db = pg.db
				auto.upgradeShutdownForceDelay = time.Millisecond
				var offset atomic.Int64
				auto.sessions.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
				machine := id + "-" + scenario
				defer func() {
					_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_update_runs WHERE machine_id=?", machine)
					_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_upgrade_waiting WHERE machine_id=?", machine)
				}()
				dc := seedOwnedMachine(auto, "userA", machine, "")
				auto.registry.SetDaemonVersion(machine, "v0.29.2", "")
				auto.upgradeScheduler.observeReconnect(machine, wire.Hello{Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown}})
				seedTUISession(t, auto, machine, "s-"+scenario, "codex")
				auto.registry.SetUpgradeBlockers(machine, []wire.UpgradeBlocker{{JobID: "J1"}})
				r := confirmUpdate(t, auto, machine, "when_idle")
				rid, ok := r["runId"].(string)
				mcpCheck.True(t, r["status"] == "started" && ok, scenario, r)
				auto.registry.SetUpgradeBlockers(machine, []wire.UpgradeBlocker{{JobID: "J2"}})
				auto.wakeUpgrade(machine)
				waitAuto := func(code, job string) {
					t.Helper()
					for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
						if slices.ContainsFunc(auto.upgradeWaiting.updateWaitReasons(machine), func(r wire.UpdateWaitReason) bool {
							return r.Scope == "auto" && r.Code == code && r.JobID == job
						}) {
							return
						}
					}
					t.Fatalf("%s missing auto reason %s (%s)", scenario, code, job)
				}
				waitAuto("release_job", "J2")
				waitUpgradeExecutorIdle(t, auto, machine) // the confirmation's own wake may still be running
				auto.registry.SetUpgradeBlockers(machine, nil)
				if scenario == "cancel_waits" {
					auto.registry.SetUpgradeBlockers(machine, []wire.UpgradeBlocker{{JobID: "J3"}})
				}
				switch scenario {
				case "automatic":
					auto.wakeUpgrade(machine)
				case "cancel", "cancel_waits":
					if result := confirmUpdate(t, auto, machine, "cancel"); result["status"] != "applied" {
						t.Fatalf("cancel: %v", result)
					}
				case "expired":
					auto.sweepMachineUpdateRecovery(ctx, time.Now().Add(24*time.Hour))
				}
				if scenario == "cancel_waits" {
					waitAuto("release_job", "J3")
					waitUpgradeExecutorIdle(t, auto, machine)
					reasons := readMachineUpdateWait(t, auto, machine)
					mcpCheck.True(t, slices.ContainsFunc(reasons, func(r wire.UpdateWaitReason) bool {
						return r.Scope == "auto" && r.Code == "release_job" && r.JobID == "J3"
					}), "cancel did not expose the current automatic wait reason", reasons)
					for _, f := range collectDaemonFrames(dc) {
						mcpCheck.True(t, f.Type != wire.TypeDaemonUpgrade, "cancel sent an update while a release job was active")
					}
					return
				}
				frame := waitUpdateFrame(t, dc, wire.TypeDaemonUpgrade, "")
				var cmd wire.DaemonUpgrade
				mcpCheck.True(t, frame.Decode(&cmd) == nil && cmd.Force && cmd.RunID != "", scenario, cmd)
				run, found, err := auto.loadMachineUpdateRun(ctx, "userA", machine, rid)
				want := map[string]string{"automatic": "dispatched", "cancel": "cancelled", "expired": "expired"}[scenario]
				mcpCheck.True(t, err == nil && found && run.Outcome == want && auto.upgradeWaiting.schedule(machine).ScheduleRunID == "", scenario, run, err)
				if scenario != "automatic" {
					return
				}
				mcpCheck.Equal(t, "automatic", run.Reason)
				mcpCheck.Equal(t, rid, cmd.RunID)
				offset.Store(int64(31 * time.Minute))
				auto.cancelTimedOutUpgrade(ctx, machine, auto.sessions.now())
				waitAuto("backoff", "")
				var cancellation wire.DaemonUpgrade
				mcpCheck.NoError(t, waitUpdateFrame(t, dc, wire.TypeDaemonUpgrade, "").Decode(&cancellation))
				mcpCheck.True(t, cancellation.Cancel, "install timeout did not send Cancel")
				offset.Store(int64(time.Hour))
				auto.wakeUpgrade(machine)
				var next wire.DaemonUpgrade
				mcpCheck.NoError(t, waitUpdateFrame(t, dc, wire.TypeDaemonUpgrade, "").Decode(&next))
				mcpCheck.True(t, next.Force && next.RunID != "" && next.RunID != cmd.RunID, "retry reused timed-out RunID")
			})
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
		var skew atomic.Int64
		a.sessions.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
		var timersMu sync.Mutex
		var retries []func()
		a.upgradeAfterFunc = func(d time.Duration, fn func()) *time.Timer {
			if d < 5*time.Second {
				return time.AfterFunc(d, fn)
			}
			if d <= 90*time.Second {
				timersMu.Lock()
				retries = append(retries, fn)
				timersMu.Unlock()
			}
			timer := time.AfterFunc(time.Hour, func() {})
			timer.Stop()
			return timer
		}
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
		if out := confirmUpdate(t, a, id, "now"); out["status"] != "started" {
			t.Fatalf("C6: approval=%v", out)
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
		// CR F2: with the new version connected, new conversations are admitted right after hello, and
		// without a healthy report the attempt ends as updated at the 90-second backstop, not as a timeout.
		waitFor(t, func() bool { return !a.upgradeScheduler.isDraining(id) }, "F2: admission stayed closed after the update")
		mcpCheck.True(t, a.upgradeScheduler.reserveStart(id), "F2: a new conversation was refused after the update")
		a.upgradeScheduler.completeStart(id)
		skew.Store(int64(91 * time.Second))
		timersMu.Lock()
		armed := slices.Clone(retries) // superseded retries return without waking
		timersMu.Unlock()
		for _, retry := range armed {
			retry()
		}
		waitFor(t, func() bool { return a.currentUpgradeAttempt(id) == nil }, "F2: the attempt did not end at the backstop")
		a.cancelTimedOutUpgrade(ctx, id, time.Now().Add(31*time.Minute))
		a.refreshMachineUpdateSnapshot(id, time.Now().Add(32*time.Minute))
		if m, _ := a.registry.Get(id); m.UpdateLastRun != nil && m.UpdateLastRun.Outcome == "not_in_time" {
			t.Fatalf("F2: a finished update was reported as not in time: %+v", m.UpdateLastRun)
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
		// 3a / CR D1: after the daemon reports a failed install, asking again with the same request returns the same card and run.
		failedID, jobsID := id+"-failed", id+"-jobs"
		t.Cleanup(func() {
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_update_runs WHERE machine_id IN (?,?)", failedID, jobsID)
			_, _ = pg.db.ExecContext(ctx, "DELETE FROM machine_upgrade_waiting WHERE machine_id IN (?,?)", failedID, jobsID)
		})
		seedOwnedMachine(a, "userA", failedID, "")
		failedConn := openDaemonWS(t, a, failedID)
		failedFrames := startDaemonFrameLog(failedConn)
		writeDaemonFrame(t, failedConn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: failedID, Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}}))
		writeDaemonFrame(t, failedConn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
		waitDaemonUpgradeObservation(t, a, failedID, "ready", func(m Machine) bool { return m.UpdateState == "ready" })
		started := confirmUpdate(t, a, failedID, "now")
		var forced wire.DaemonUpgrade
		failedFrames.wait(t, func(f wire.Frame) bool {
			return f.Type == wire.TypeDaemonUpgrade && f.Decode(&forced) == nil && forced.RunID != ""
		}, time.Second)
		mcpCheck.True(t, started["status"] == "started" && started["runId"] == forced.RunID, started, forced)
		writeDaemonFrame(t, failedConn, mustFrame(t, wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{RunID: forced.RunID, TargetVersion: rcTarget, Event: "signature-invalid"}))
		waitFor(t, func() bool {
			var outcome string
			return pg.db.QueryRowContext(ctx, "SELECT outcome FROM machine_update_runs WHERE run_id=?", forced.RunID).Scan(&outcome) == nil && outcome == "failed"
		}, "D1: the failed install was not recorded")
		again, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, json.RawMessage(`{"machineId":"`+failedID+`","mode":"now","idempotencyKey":"`+fmt.Sprintf("fleet-update-%d", asked)+`"}`))
		mcpCheck.True(t, err == nil && decodeJournalResult(again)["decisionId"] == started["decisionId"], "D1: same request after a failed install", again, started)
		// C1: the same release jobs reported in another order still confirm (wait for the job, not stale).
		seedOwnedMachine(a, "userA", jobsID, "")
		a.registry.SetDaemonVersion(jobsID, "v0.29.2", "")
		a.upgradeScheduler.observeReconnect(jobsID, wire.Hello{Version: "v0.29.2", Caps: []string{wire.CapAutoUpdate}})
		a.registry.SetUpgradeBlockers(jobsID, []wire.UpgradeBlocker{{JobID: "job-b"}, {JobID: "job-a"}})
		asked++
		jobsCard, err := a.workbenchMachineToolCall(ctx, "userA", "user", sessiontools.UpdateMachine, json.RawMessage(`{"machineId":"`+jobsID+`","mode":"now"}`))
		jobsCardID, _ := decodeJournalResult(jobsCard)["decisionId"].(string)
		mcpCheck.True(t, err == nil && jobsCardID != "", "jobs card", jobsCard, err)
		a.registry.SetUpgradeBlockers(jobsID, []wire.UpgradeBlocker{{JobID: "job-a"}, {JobID: "job-b"}})
		_, _, err = a.finishDecision(ctx, "userA", jobsCardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web")
		mcpCheck.NoError(t, err)
		reordered, _ := a.approvalOf(jobsCardID)
		mcpCheck.True(t, reordered.Outcome != nil && reordered.Outcome.Status == "started", "reordered release jobs", reordered.Outcome)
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
		// 自动更新关着的站点上只会有手动发起的关停名单；旧式名单会被恢复成自动尝试，在发布关闭时直接结掉，测不到「目标还在核验」。
		s.AutoUpgradeResume = &autoUpgradeResume{ListKey: upgradeShutdownListKey(machine, target), Result: upgradeResumePlanned, DecidedAt: now, To: target, From: from,
			AttemptID: "attempt-manual-checking", ListSize: 1, Owner: "manual", RunID: "run-manual-checking"}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	manual.sweepUpgradeShutdownLists(t.Context(), now.Add(2*time.Minute))
	waitUpgradeExecutorIdle(t, manual, machine) // 名单由唤醒的执行器判定，等它这一轮跑完再看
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
	a.runUpgradeRound(machine, a.sessions.now())
	assertFrames(a, frames, 0)
	// I8 / CR D6: a forced attempt is not held forever; the 30-minute install timeout ends it.
	unlock := a.lockMachineLifecycle(machine)
	attempt := a.currentUpgradeAttempt(machine)
	phase := ""
	if attempt != nil {
		phase = attempt.Phase
	}
	unlock()
	if phase != "forced" {
		t.Fatalf("C1.2: attempt phase after Force = %q", phase)
	}
	if a.upgradeScheduler.expiredDrain(machine, attempt.ReservedAt.Add(30*time.Minute-time.Second), a.updatePolicy.InstallTimeout) != "" ||
		a.upgradeScheduler.expiredDrain(machine, attempt.ReservedAt.Add(30*time.Minute), a.updatePolicy.InstallTimeout) != target {
		t.Fatal("C1.2: the forced attempt is not bounded by the 30-minute install timeout")
	}
	a.upgradeScheduler.cancelRetry(machine)
	status(wire.UpgradeEventDeltaFallback, "delta_disabled")
	if !upgradeShutdownForced(a, machine) || !hasRetry() {
		t.Fatalf("C1.3: fallback changed Force or retry state: forced=%t retry=%t", upgradeShutdownForced(a, machine), hasRetry())
	}
	a.upgradeBackoff.mark(machine, target, time.Now().Add(-upgradeDispatchBackoff))
	a.runUpgradeRound(machine, a.sessions.now())
	assertFrames(a, frames, 0) // I1: the same attempt is not resent once the send backoff has passed
	status("binary-fetch-failed", "fixture")
	status("download-retry-wait", "更新下载未完成，稍后自动再试")
	if m, _ := a.registry.Get(machine); m.UpgradeStatus != "failed" || m.UpgradeFailure != "download" || m.UpgradeRetryAt == nil ||
		time.Until(a.upgradeScheduler.failureBackoff(machine, target).nextAt) <= 9*time.Minute {
		t.Fatalf("C1.5: a failed update reads %q (%q, retry %v); it must say so and back off about 10 minutes",
			m.UpgradeStatus, m.UpgradeFailure, m.UpgradeRetryAt)
	}
	assertFrames(a, frames, 0)
	if count := a.upgradeScheduler.updateFailureCount(machine, target); count != 1 {
		t.Fatalf("C1.6: a download reported by its reason and then as waiting counted %d times", count)
	}
	status("self-check-failed", "fixture")
	if next := a.upgradeScheduler.failureBackoff(machine, target).nextAt; time.Until(next) <= 19*time.Minute {
		t.Fatalf("C1.7: a second failure with its own event did not lengthen the wait: %s", time.Until(next))
	}
	until := time.Now().Add(2 * time.Hour).Format(time.RFC3339Nano)
	status("download-retry-wait", "waiting "+until)
	counted := a.upgradeScheduler.updateFailureCount(machine, target)
	status("download-retry-wait", "still waiting "+until)
	if count := a.upgradeScheduler.updateFailureCount(machine, target); count != counted {
		t.Fatalf("C1.9: the same wait reported again counted as a failure: %d, was %d", count, counted)
	}
	a.recordUpgradeHalt(machine, target)
	a.recordUpgradeHalt("another-machine", target)
	if m, _ := a.registry.Get(machine); m.UpgradeFailure != "selfcheck" || m.UpgradeRetryAt != nil {
		t.Fatalf("C1.8: a halted version still reads %q with a retry at %v", m.UpgradeFailure, m.UpgradeRetryAt)
	}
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
