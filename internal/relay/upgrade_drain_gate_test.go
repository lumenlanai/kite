package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	metricpb "github.com/prometheus/client_model/go"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/release"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestDaemonBelowMinVersionAdmission(t *testing.T) {
	// The configured minimum may not admit daemons without install state in heartbeats.
	for version, accepted := range map[string]bool{"v0.48.9": false, "v0.49.0": true} {
		t.Setenv("KITE_RELAY_DAEMON_MIN_VERSION", version)
		if _, err := LoadConfig(ext.Edition{Name: "solo"}); (err == nil) != accepted {
			t.Fatalf("minimum %s: accepted=%t, err=%v", version, err == nil, err)
		}
	}
	// A target without a minimum starts with the floor; a target below it names the fix.
	for _, c := range []struct{ target, minimum, failure string }{
		{target: ""},
		{target: "v0.50.0", minimum: daemonMinVersionFloor},
		{target: "v0.47.8", failure: "set KITE_RELAY_DAEMON_VERSION to " + daemonMinVersionFloor + " or newer"},
	} {
		t.Setenv("KITE_RELAY_DAEMON_MIN_VERSION", "")
		t.Setenv("KITE_RELAY_DAEMON_VERSION", c.target)
		cfg, err := LoadConfig(ext.Edition{Name: "solo"})
		if c.failure != "" {
			if err == nil || !strings.Contains(err.Error(), c.failure) {
				t.Fatalf("target %s: err=%v", c.target, err)
			}
		} else if err != nil || cfg.DaemonMinVersion != c.minimum {
			t.Fatalf("target %q: want minimum %q, err=%v", c.target, c.minimum, err)
		}
	}
	const machine, below, minimum, target, via = "m-min-version", "v0.49.0", "v0.50.0", "v0.51.0", "v0.50.5"
	for _, scenario := range []string{"upgrade and backoff", "cannot self-update", "at minimum", "incomparable", "intermediate", "wait for manifest"} {
		t.Run(scenario, func(t *testing.T) {
			key, signingKey, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			manifest := release.Manifest{Version: target}
			if scenario == "intermediate" {
				manifest.DataVia = via
			}
			files := make(map[string][]byte)
			for path, m := range map[string]release.Manifest{"/latest/download/manifest.json": manifest, "/download/" + via + "/manifest.json": {Version: via}} {
				raw, err := m.MarshalCanonical()
				if err != nil {
					t.Fatal(err)
				}
				files[path], files[path+".sig"] = raw, release.SignBytes(signingKey, raw)
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if body, ok := files[r.URL.Path]; ok {
					_, _ = w.Write(body)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			a := NewApp(&Config{DaemonMinVersion: minimum}, zap.NewNop())
			a.daemonRelease = newDaemonReleaseCheck(key, server.URL, []string{latestDaemonRelease}, time.Now)
			a.daemonRelease.client.Transport = server.Client().Transport
			a.registry.PublishEnrollment(machine, "fixture")
			if scenario != "wait for manifest" {
				a.checkDaemonReleases(t.Context())
			}
			url, token := daemonWSEndpoint(t, a, machine)
			dial := func(version string, caps ...string) (*websocket.Conn, *daemonFrameLog) {
				t.Helper()
				conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": []string{"Bearer " + token}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				frames := startDaemonFrameLog(conn)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Version: version, Caps: caps}))
				return conn, frames
			}
			assertClosed := func(frames *daemonFrameLog) {
				t.Helper()
				waitFor(t, func() bool {
					frames.mu.Lock()
					defer frames.mu.Unlock()
					if frames.err == nil {
						return false
					}
					if !websocket.IsCloseError(frames.err, 4409) || len(frames.frames) != 0 {
						t.Fatalf("restricted connection closed with frames=%v error=%v", frames.frames, frames.err)
					}
					return true
				}, "restricted connection did not close")
			}
			assertSilent := func(frames *daemonFrameLog) {
				t.Helper()
				time.Sleep(30 * time.Millisecond)
				frames.mu.Lock()
				defer frames.mu.Unlock()
				if len(frames.frames) != 0 || frames.err != nil {
					t.Fatalf("restricted connection sent frames=%v, err=%v", frames.frames, frames.err)
				}
			}
			heartbeat := func(c *websocket.Conn) { writeDaemonFrame(t, c, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{})) }
			assertUpgrade := func(frames *daemonFrameLog, want string) {
				t.Helper()
				frame := frames.wait(t, func(wire.Frame) bool { return true }, time.Second)
				var upgrade wire.DaemonUpgrade
				if frame.Type != wire.TypeDaemonUpgrade || frame.Decode(&upgrade) != nil || !upgrade.Force || upgrade.TargetVersion != want {
					t.Fatalf("expected forced upgrade to %s, got %+v", want, frame)
				}
				if a.routeToDaemon(machine, wire.Frame{Type: wire.TypeHeartbeat}) {
					t.Fatal("restricted daemon admitted into hub")
				}
			}
			switch scenario {
			case "at minimum", "incomparable":
				version := minimum
				if scenario == "incomparable" {
					version = "dev"
				}
				_, frames := dial(version, wire.CapAutoUpdate)
				if first := frames.wait(t, func(wire.Frame) bool { return true }, time.Second); first.Type != wire.TypeHelloAck || !a.hub.DaemonOnline(machine) {
					t.Fatalf("normal admission: %+v", first)
				}
			case "cannot self-update":
				counter := func(memo string) float64 {
					var metric metricpb.Metric
					_ = a.metrics.belowMinRejections.WithLabelValues("cannot_self_update", memo).Write(&metric)
					return metric.GetCounter().GetValue()
				}
				hit, miss := counter("hit"), counter("miss")
				for range 2 {
					_, frames := dial(below)
					assertClosed(frames)
				}
				m, _ := a.registry.Get(machine)
				a.populateMachineUpdateView(&m, time.Now())
				want := wire.UpdateWaitReason{Code: "below_min_version", Cause: "cannot_self_update", Version: below, MinVersion: minimum, Target: target}
				if m.Online || !slices.Equal(m.UpdateWaitingFor, []wire.UpdateWaitReason{want}) || counter("hit")-hit != 1 || counter("miss")-miss != 1 {
					t.Fatalf("restricted view or memo mismatch: %+v online=%t", m.UpdateWaitingFor, m.Online)
				}
			case "intermediate":
				if a.releaseHooks().RolloutOpen() {
					t.Fatal("fixture requires a closed rollout")
				}
				for _, step := range [][2]string{{below, via}, {via, target}} {
					conn, frames := dial(step[0], wire.CapAutoUpdate)
					heartbeat(conn)
					assertUpgrade(frames, step[1])
					_ = conn.Close()
				}
			case "wait for manifest":
				conn, frames := dial(below, wire.CapAutoUpdate)
				heartbeat(conn)
				assertSilent(frames)
				a.checkDaemonReleases(t.Context())
				assertUpgrade(frames, target)
			case "upgrade and backoff":
				_, live := dial(minimum, wire.CapAutoUpdate)
				live.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, time.Second)
				conn, frames := dial(below, wire.CapAutoUpdate)
				waitFor(t, func() bool {
					live.mu.Lock()
					defer live.mu.Unlock()
					return live.err != nil
				}, "restricted admission left the normal connection open")
				if a.hub.DaemonOnline(machine) {
					t.Fatal("restricted admission left the normal connection in the hub")
				}
				assertSilent(frames)
				heartbeat(conn)
				assertUpgrade(frames, target)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{TargetVersion: target, Event: "download-retry-wait"}))
				assertSilent(frames)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{TargetVersion: target, Event: "failed"}))
				assertClosed(frames)
				_, frames = dial(below, wire.CapAutoUpdate)
				assertClosed(frames)
				m, _ := a.registry.Get(machine)
				if len(m.UpdateWaitingFor) != 1 || m.UpdateWaitingFor[0].Cause != "update_failed" {
					t.Fatalf("failure was not retained: %+v", m.UpdateWaitingFor)
				}
			}
		})
	}
}

// C16-a：忙、闲、等回答三类同一次调度都收到 shutdown:true；preparing 报 started 后补收一帧；收到帧时记录已是 planned；截至点下发 force:true。
func TestUpgradeShutdownClosesAllSessionsAtOnce(t *testing.T) {
	a := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: "v9.9.9"}, zap.NewNop())
	a.upgradeShutdownForceDelay = 700 * time.Millisecond
	a.updateRunRepo = newMemoryMachineUpdateRunRepo()
	const machine, target = "m_shutdown", "v9.9.9"
	seedOwnedMachine(a, "userA", machine, "")
	a.registry.SetDaemonVersion(machine, "v0.1.0", "")
	a.registry.SetUpgradeBlockers(machine, nil)
	for _, id := range []string{"sIdle", "sBusy", "sWaiting"} {
		seedTUISession(t, a, machine, id, "claude-code")
	}
	for _, id := range []string{"sBusy", "sWaiting"} {
		if _, _, err := a.sessions.transitionPhase(id, phaseTurnStarted, "", "gen-"+id, nil); err != nil {
			t.Fatalf("%s turn: %v", id, err)
		}
	}
	a.sessions.SetBlocked("sWaiting", true, "request_user_input")
	old := time.Now().Add(-time.Hour)
	_, err := a.sessions.updateSession("sIdle", sessionUpdateAutoUpgradeResume, func(s *Session) bool {
		s.AutoUpgradeResume = &autoUpgradeResume{Result: upgradeResumePending, DecidedAt: old}
		return true
	})
	mcpCheck.NoError(t, err)
	preparing := "s_" + uuid.NewString()
	if _, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: preparing, MachineID: machine, Agent: "claude", StartedBy: "userA"}, false); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	conn := openDaemonWS(t, a, machine)
	hello, _ := wire.NewFrame(wire.TypeHello, wire.Hello{
		MachineID: machine, Hostname: "test", Version: "v0.1.0",
		Caps:            []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat},
		RunningSessions: []string{"sIdle", "sBusy", "sWaiting", preparing}, HasRunningSessions: true,
	})
	writeDaemonFrame(t, conn, hello)
	writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
	frames := startDaemonFrameLog(conn)
	planned := func(id string) *autoUpgradeResume {
		if s, ok := a.sessions.Get(id); ok {
			return s.AutoUpgradeResume
		}
		return nil
	}
	for _, id := range []string{"sIdle", "sBusy", "sWaiting"} {
		frame := frames.wait(t, func(f wire.Frame) bool {
			var cmd wire.SessionUpgradeDrain
			return f.Type == wire.TypeSessionUpgradeDrain && f.Decode(&cmd) == nil && cmd.SessionID == id
		}, 5*time.Second)
		var cmd wire.SessionUpgradeDrain
		if err := frame.Decode(&cmd); err != nil {
			t.Fatal(err)
		}
		if !cmd.Shutdown {
			t.Fatalf("%s: shutdown flag missing", id)
		}
		if record := planned(id); record == nil || record.Result != upgradeResumePlanned || record.ListKey != "m_shutdown:v9.9.9" || record.DecidedAt.Equal(old) || record.ListSize != 4 {
			t.Fatalf("%s: record not planned before the frame: %+v", id, record)
		}
	}
	started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: preparing, MachineID: machine, Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA"})
	writeDaemonFrame(t, conn, started)
	frame := frames.wait(t, func(f wire.Frame) bool {
		var cmd wire.SessionUpgradeDrain
		return f.Type == wire.TypeSessionUpgradeDrain && f.Decode(&cmd) == nil && cmd.SessionID == preparing
	}, 5*time.Second)
	var late wire.SessionUpgradeDrain
	if err := frame.Decode(&late); err != nil || !late.Shutdown {
		t.Fatalf("late-start shutdown frame = %+v err=%v", late, err)
	}
	// 到点之前重入一次决定点：名单不改写；随后截至点下发 Force。
	before := planned("sIdle")
	if before == nil {
		t.Fatal("missing shutdown record")
	}
	a.runUpgradeRound(machine, a.sessions.now())
	if after := planned("sIdle"); after == nil || !after.DecidedAt.Equal(before.DecidedAt) || after.Result != upgradeResumePlanned {
		t.Fatalf("决定点重入改写了名单: %+v -> %+v", before, after)
	}
	frame = frames.wait(t, func(f wire.Frame) bool {
		var up wire.DaemonUpgrade
		return f.Type == wire.TypeDaemonUpgrade && f.Decode(&up) == nil && up.Force && up.TargetVersion == target
	}, 5*time.Second)
	var force wire.DaemonUpgrade
	if err := frame.Decode(&force); err != nil || !force.Force || force.TargetVersion != target {
		t.Fatalf("force frame = %+v err=%v", force, err)
	}
	failed := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: target}, zap.NewNop())
	failed.upgradeShutdownForceDelay = time.Millisecond
	heartbeatRetry := make(chan func(), 4)
	failed.upgradeAfterFunc = func(d time.Duration, fn func()) *time.Timer {
		if d != 20*time.Second {
			return time.AfterFunc(d, fn)
		}
		select { // R14: the retry after a failed preparation is one heartbeat (20s) later
		case heartbeatRetry <- fn:
		default:
		}
		timer := time.AfterFunc(time.Hour, func() {})
		timer.Stop()
		return timer
	}
	dc := seedOwnedMachine(failed, "userA", "m-write-failure", "")
	failed.registry.SetDaemonVersion("m-write-failure", "v0.1.0", "")
	failed.registry.SetUpgradeBlockers("m-write-failure", nil)
	seedTUISession(t, failed, "m-write-failure", "sIdle", "codex")
	seedTUISession(t, failed, "m-write-failure", "sBusy", "codex")
	repo := failed.sessions.repo.(*memSessionRepo)
	repo.mu.Lock()
	missing := repo.sessions["sBusy"]
	delete(repo.sessions, "sBusy")
	repo.mu.Unlock()
	dispatchUpgradeAfterHello(failed, "m-write-failure", wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate}})
	for _, frame := range collectDaemonFrames(dc) {
		mcpCheck.True(t, frame.Type != wire.TypeSessionUpgradeDrain && frame.Type != wire.TypeDaemonUpgrade, "partial shutdown list dispatched", frame.Type)
	}
	mcpCheck.True(t, !failed.hasOpenUpgradeShutdown("m-write-failure"), "failed preparation left a planned row")
	mcpCheck.True(t, slices.ContainsFunc(failed.upgradeWaiting.updateWaitReasons("m-write-failure"), func(r wire.UpdateWaitReason) bool {
		return r.Scope == "auto" && r.Code == "state_unavailable"
	}), "missing state_unavailable")
	repo.mu.Lock()
	repo.sessions["sBusy"] = missing
	repo.mu.Unlock()
	select {
	case retry := <-heartbeatRetry:
		retry()
	case <-time.After(2 * time.Second):
		t.Fatal("R14: a failed preparation did not arm the heartbeat retry")
	}
	waitUpdateFrame(t, dc, wire.TypeDaemonUpgrade, "")
	mcpCheck.Len(t, failed.openUpgradeShutdownRecords("m-write-failure"), 2)
}

func TestAutomaticUpgradeBadgeFollowsDaemonReconnect(t *testing.T) {
	const machine, from, target = "m-upgrade", "v0.42.2", "v0.43.0-rc.4"
	for _, scenario := range []struct {
		name      string
		sessionID string
	}{
		{name: "idle"},
		{name: "shutdown list", sessionID: "s-upgrade"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			a := NewApp(&Config{DaemonAutoupdate: true, DaemonVersion: target}, zap.NewNop())
			a.updateRunRepo = newMemoryMachineUpdateRunRepo()
			t.Cleanup(func() { a.upgradeScheduler.cancelRetry(machine) })
			router := coreLifecycleRouter(a, Identity{Actor: "userA", Kind: credentialWeb})
			seedOwnedMachine(a, "userA", machine, "")
			var running []string
			if scenario.sessionID != "" {
				seedTUISession(t, a, machine, scenario.sessionID, "codex")
				running = []string{scenario.sessionID}
			}
			isUpgrade := func(f wire.Frame) bool { return f.Type == wire.TypeDaemonUpgrade }
			connect := func(version string, caps []string) (*websocket.Conn, *daemonFrameLog) {
				t.Helper()
				conn := openDaemonWS(t, a, machine)
				frames := startDaemonFrameLog(conn)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{
					MachineID: machine, Hostname: "upgrade-test", OS: "linux", Version: version,
					Caps: caps, HasRunningSessions: true, RunningSessions: running,
				}))
				// A Force replay from an open shutdown list is enqueued before hello.ack.
				frame := frames.wait(t, func(f wire.Frame) bool {
					return isUpgrade(f) || f.Type == wire.TypeHelloAck
				}, time.Second)
				if isUpgrade(frame) {
					var early wire.DaemonUpgrade
					_ = frame.Decode(&early)
					t.Errorf("reconnect replayed Force before hello.ack: reason=%q runId=%q expiresAt=%q", early.Reason, early.RunID, early.ExpiresAt)
					frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, time.Second)
				}
				return conn, frames
			}
			assertFleet := func(version, status, pending, unavailable string) {
				t.Helper()
				if m, ok := a.registry.Get(machine); !ok || m.UpgradeStatus != status || m.UpgradeDetail != "" {
					t.Errorf("relay upgrade status = %q, detail = %q; want %q and no detail", m.UpgradeStatus, m.UpgradeDetail, status)
				}
				response := lifecycleRequest(router, http.MethodGet, "/v1/fleet", nil)
				var fleet fleetSnapshot
				if err := json.Unmarshal(response.Body.Bytes(), &fleet); err != nil || response.Code != http.StatusOK || len(fleet.Machines) != 1 {
					t.Fatalf("fleet: HTTP %d, machines=%d, decode=%v", response.Code, len(fleet.Machines), err)
				}
				m := fleet.Machines[0]
				if m.ID != machine || !m.Online || m.DaemonVersion != version || m.UpgradeStatus != status || m.UpgradePendingTarget != pending || m.UpdateUnavailable != unavailable {
					t.Errorf("fleet machine=%q online=%t version=%q upgradeStatus=%q pending=%q unavailable=%q; want %q online at %q with status=%q pending=%q unavailable=%q",
						m.ID, m.Online, m.DaemonVersion, m.UpgradeStatus, m.UpgradePendingTarget, m.UpdateUnavailable, machine, version, status, pending, unavailable)
				}
				if (unavailable != "" && m.UpdateState != "unavailable") || (pending == "" && m.UpdateState != "") {
					t.Errorf("fleet updateState=%q with pending=%q unavailable=%q", m.UpdateState, pending, unavailable)
				}
			}

			// A direct replacement must not inherit the live connection's known, empty blockers.
			live, _ := connect(from, []string{wire.CapAutoUpdate, wire.CapUpgradeStateInHeartbeat})
			writeDaemonFrame(t, live, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true, UpgradeInProgress: true, UpgradeTarget: target}))
			waitDaemonUpgradeObservation(t, a, machine, "known empty blockers", func(m Machine) bool { return m.UpgradeBlockersKnown })
			caps := []string{wire.CapAutoUpdate, wire.CapUpgradeStateInHeartbeat, wire.CapSessionUpgradeShutdown}
			conn, frames := connect(from, caps)
			if m, _ := a.registry.Get(machine); m.UpgradeBlockersKnown {
				t.Fatal("replacement connection inherited the replaced connection's blockers")
			}
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
			if scenario.sessionID != "" {
				frame := frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeSessionUpgradeDrain }, time.Second)
				var shutdown wire.SessionUpgradeDrain
				if err := frame.Decode(&shutdown); err != nil || !shutdown.Shutdown || shutdown.SessionID != scenario.sessionID {
					t.Fatalf("shutdown frame = %+v err=%v", shutdown, err)
				}
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{
					SessionID: scenario.sessionID, RunID: shutdown.RunID, Code: wire.DSRErrorDaemonUpgrading,
				}))
				waitFor(t, func() bool {
					s, ok := a.sessions.Get(scenario.sessionID)
					return ok && !s.Running
				}, "upgrade shutdown did not settle")
				a.wakeUpgrade(machine)
				running = nil
			}
			var force wire.DaemonUpgrade
			if err := frames.wait(t, isUpgrade, time.Second).Decode(&force); err != nil || !force.Force || force.TargetVersion != target {
				t.Fatalf("Force frame = %+v, err=%v", force, err)
			}
			waitDaemonUpgradeObservation(t, a, machine, "upgrading", func(m Machine) bool { return m.UpgradeStatus == "upgrading" })
			assertFleet(from, "upgrading", target, "")

			conn, _ = connect(from, nil)
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
			waitDaemonUpgradeObservation(t, a, machine, "connector_too_old", func(m Machine) bool {
				return m.UpdateState == "unavailable" && m.UpdateUnavailable == "connector_too_old"
			})
			assertFleet(from, "", target, "connector_too_old")

			conn, _ = connect(target, caps)
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
			waitDaemonUpgradeObservation(t, a, machine, "current version", func(m Machine) bool {
				return m.UpdateState == "" && m.UpdateUnavailable == ""
			})
			assertFleet(target, "ok", "", "")
		})
	}
	t.Run("historical unknown run and current upgrade facts", func(t *testing.T) {
		ctx := t.Context()
		pg, closeDB := openTestMySQL(t, requireMySQLDSN(t))
		t.Cleanup(closeDB)
		machine := "m-live-" + uuid.NewString()
		runID := uuid.NewString()
		now := time.Now().UTC().Truncate(time.Second)
		var clock atomic.Int64
		setNow := func(at time.Time) { now = at; clock.Store(at.UnixNano()) }
		setNow(now)
		retire := func() {}
		build := func(inProgress bool) (*App, *wsConn) {
			retire() // a rebuilt relay replaces the previous one; its writer and retries stop
			a := NewAppWithDeps(&Config{DaemonAutoupdate: true, DaemonVersion: target}, zap.NewNop(), AppDeps{DB: pg})
			a.sessions.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
			t.Cleanup(func() { a.upgradeScheduler.cancelRetry(machine) })
			if err := a.upgradeWaiting.load(ctx); err != nil {
				t.Fatal(err)
			}
			writer, stop := context.WithCancel(ctx)
			go a.writeUpdateWaitReasons(writer) // the production writer persists wait reasons
			retire = func() { stop(); a.upgradeScheduler.cancelRetry(machine) }
			seedOwnedMachine(a, "userA", machine, "")
			a.registry.SetDaemonVersion(machine, from, "")
			a.registry.SetUpgradeBlockers(machine, nil)
			conn := fakeDaemonConn()
			conn.upgradeVersion, conn.upgradeBuildID = from, from
			conn.upgradeProgress.Store(&upgradeProgress{InProgress: inProgress, Target: target, RunID: runID})
			a.hub.addDaemon(machine, conn)
			a.upgradeScheduler.observeReconnect(machine, wire.Hello{
				Version: from, Caps: []string{wire.CapAutoUpdate}, UpgradeInProgress: inProgress, UpgradeRunID: runID,
			})
			return a, conn
		}
		a, conn := build(false)
		if err := a.saveMachineUpdateRun(ctx, machineUpdateRunRecord{RunID: runID, MachineID: machine, AccountID: "userA",
			Target: "v0.1.0", Mode: "now", StartedAt: now, DispatchedAt: now, Outcome: "dispatched"}); err != nil {
			t.Fatal(err)
		}
		if _, err := pg.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='unknown' WHERE run_id=?`, runID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pg.db.ExecContext(context.Background(), `DELETE FROM machine_upgrade_waiting WHERE machine_id=?`, machine)
			_, _ = pg.db.ExecContext(context.Background(), `DELETE FROM machine_update_runs WHERE machine_id=?`, machine)
		})
		evaluate := func(want int) {
			t.Helper()
			a.runUpgradeRound(machine, a.sessions.now())
			waitUpgradeExecutorIdle(t, a, machine) // a finished attempt wakes one more round
			var got int
			for _, frame := range collectDaemonFrames(conn) {
				var cmd wire.DaemonUpgrade
				if frame.Type == wire.TypeDaemonUpgrade && frame.Decode(&cmd) == nil && !cmd.Cancel && cmd.TargetVersion == target {
					if cmd.Reason != "" {
						t.Errorf("automatic upgrade reason = %q", cmd.Reason)
					}
					got++
				}
			}
			if got != want {
				t.Fatalf("upgrade frames=%d, want %d", got, want)
			}
		}
		assertWait := func(code, source string, count int, next time.Time) {
			t.Helper()
			view, _ := a.registry.Get(machine)
			a.populateMachineUpdateView(&view, now)
			var reasons []wire.UpdateWaitReason
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				var data []byte
				reasons = nil
				if pg.db.QueryRowContext(ctx, `SELECT wait_reasons FROM machine_upgrade_waiting WHERE machine_id=?`, machine).Scan(&data) == nil &&
					json.Unmarshal(data, &reasons) == nil && slices.Equal(reasons, view.UpdateWaitingFor) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("database wait reasons %+v never matched the machine view %+v", reasons, view.UpdateWaitingFor)
				}
			}
			if code == "backoff" && view.UpdateFailures != count {
				t.Errorf("machine failures=%d, want %d", view.UpdateFailures, count)
			}
			if code == "backoff" && count > 0 { // kite_list_machines reports the same update facts
				a.refreshMachineUpdateSnapshot(machine, now)
				listed, err := a.agentToolCall(ctx, agentCredential{Owner: "userA", Scopes: []string{"machines.read"}}, "kite_list_machines", json.RawMessage("{}"))
				result, _ := listed.(map[string]any)
				rows, _ := result["machines"].([]map[string]any)
				for _, key := range []string{"updateWaitingFor", "updateNotifiedTarget", "updateNotifiedAt", "updateFailures"} {
					if err != nil || len(rows) != 1 || rows[0][key] == nil {
						t.Fatalf("kite_list_machines lacks %s: %+v err=%v", key, rows, err)
					}
				}
			}
			for _, reason := range reasons {
				if reason.Scope == "auto" && reason.Code == code && reason.NextAtSource == source && reason.Count == count && reason.NextAt.Equal(next) {
					return
				}
			}
			if code != "" || len(reasons) > 0 {
				t.Fatalf("waiting reasons %+v, want %s count=%d next=%s", reasons, code, count, next)
			}
		}
		evaluate(1)
		evaluate(0)
		// D-UPD ruling 1 (I1): after Force the attempt waits for the install instead of sending again.
		assertWait("update_in_progress", "", 0, time.Time{})
		installing := &wire.Heartbeat{UpgradeInProgress: true, UpgradeRunID: runID, UpgradeTarget: target}
		conn.applyHeartbeatUpgradeProgress(installing)
		evaluate(0)
		assertWait("update_in_progress", "", 0, time.Time{})
		report := func(status wire.DaemonUpgradeStatus) { // the daemon read loop's entry
			t.Helper()
			data, err := json.Marshal(mustFrame(t, wire.TypeDaemonUpgradeStatus, status))
			if err != nil || !a.dispatchCurrentDaemonMessage(machine, conn, websocket.TextMessage, data) {
				t.Fatalf("upgrade report was not read: %v", err)
			}
			waitFor(t, func() bool { return upgradeReportsSettled(&conn.upgradeStatus) }, "upgrade report was not applied")
		}
		a, conn = build(true)
		conn.applyHeartbeatUpgradeProgress(installing)
		evaluate(0)
		assertWait("update_in_progress", "", 0, time.Time{})
		report(wire.DaemonUpgradeStatus{TargetVersion: "v0.0.1", Event: "replaced"})
		if state := conn.upgradeProgress.Load(); state == nil || !state.InProgress {
			t.Fatal("a replaced report changed another run's install state")
		}
		conn.applyHeartbeatUpgradeProgress(&wire.Heartbeat{})
		if state := conn.upgradeProgress.Load(); state == nil || state.InProgress {
			t.Fatal("heartbeat did not clear install state")
		}
		// A wedged report worker fills the queue with progress; the install's end still gets in.
		wedged := fakeDaemonConn()
		wedged.upgradeStatus.running = true // the worker is busy with pending[0]
		for range upgradeStatusQueueLimit {
			a.enqueueUpgradeStatus(machine, wedged, wire.DaemonUpgradeStatus{RunID: runID, TargetVersion: target, Event: wire.UpgradeEventDeltaFallback})
		}
		a.enqueueUpgradeStatus(machine, wedged, wire.DaemonUpgradeStatus{RunID: runID, TargetVersion: target, Event: "expired"})
		if queued := wedged.upgradeStatus.pending; len(queued) != upgradeStatusQueueLimit || queued[len(queued)-1].Event != "expired" || queued[0].Event != wire.UpgradeEventDeltaFallback {
			t.Fatalf("full report queue dropped the install end: %d reports, last %+v", len(queued), queued[len(queued)-1])
		}
		if _, err := pg.db.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET notified_target=?, notified_at=? WHERE machine_id=?`, target, now, machine); err != nil {
			t.Fatal(err)
		}
		a, conn = build(true)
		conn.applyHeartbeatUpgradeProgress(installing)
		evaluate(0)
		assertWait("update_in_progress", "", 0, time.Time{})
		conn.applyHeartbeatUpgradeProgress(&wire.Heartbeat{})
		setNow(now.Add(10 * time.Minute))
		evaluate(1)
		for i, delay := range []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
			setNow(now.Add(a.updatePolicy.InstallTimeout)) // the Force went unanswered
			a.checkUpgradeWaiting(ctx, now)
			at := now.Add(delay)
			setNow(at.Add(-time.Second))
			evaluate(0)
			assertWait("backoff", "relay", i+1, at)
			setNow(at)
			evaluate(1)
		}
		next := now.Add(3 * time.Hour)
		a.handleUpgradeStatus(machine, wire.DaemonUpgradeStatus{TargetVersion: target, Event: "download-retry-wait", Level: wire.UpgradeLevelWaiting, Detail: next.Format(time.RFC3339Nano)})
		setNow(next.Add(-time.Second))
		evaluate(0)
		assertWait("backoff", "daemon", 6, next)
		setNow(next)
		evaluate(1)
		assertWait("", "", 0, time.Time{})
		report(wire.DaemonUpgradeStatus{TargetVersion: target, Event: "no-write-permission", Level: wire.UpgradeLevelWarn})
		setNow(now.Add(10 * time.Minute))
		evaluate(0)
		assertWait("backoff", "relay", 7, next.Add(time.Hour))
		// The daemon version changed while the target stayed ahead.
		const changedDaemon = "v0.42.3"
		conn = fakeDaemonConn()
		conn.upgradeVersion, conn.upgradeBuildID = changedDaemon, changedDaemon
		a.hub.addDaemon(machine, conn)
		a.registry.SetDaemonVersion(machine, changedDaemon, "")
		a.upgradeScheduler.observeReconnect(machine, wire.Hello{Version: changedDaemon, Caps: []string{wire.CapAutoUpdate}})
		evaluate(1)
		view, _ := a.registry.Get(machine)
		a.populateMachineUpdateView(&view, now)
		if view.UpdateFailures != 0 {
			t.Fatalf("daemon version change left %d failures", view.UpdateFailures)
		}
		report(wire.DaemonUpgradeStatus{TargetVersion: target, Event: "no-write-permission", Level: wire.UpgradeLevelWarn})
		firstRetry := now.Add(10 * time.Minute)
		setNow(firstRetry.Add(-time.Second))
		evaluate(0)
		assertWait("backoff", "relay", 1, firstRetry)
		setNow(firstRetry)
		evaluate(1)
		assertWait("", "", 0, time.Time{})
		// A replaced connection's late heartbeat post-processing, holding a snapshot
		// that already shows the target, must not erase the new connection's waiting facts.
		stale := fakeDaemonConn()
		a.hub.addDaemon(machine, stale)
		a.registry.SetDaemonVersion(machine, target, "")
		conn = fakeDaemonConn()
		conn.upgradeVersion, conn.upgradeBuildID = changedDaemon, changedDaemon
		a.hub.addDaemon(machine, conn)
		evaluate(0)
		fresh := a.upgradeWaiting.updateWaitReasons(machine)
		if len(fresh) == 0 || a.refreshMachineUpdateSnapshot(machine, now, stale) || !slices.Equal(a.upgradeWaiting.updateWaitReasons(machine), fresh) {
			m, _ := a.registry.Get(machine)
			var phase string
			if attempt := a.currentUpgradeAttempt(machine); attempt != nil {
				phase = fmt.Sprintf("%s forced=%t owner=%s", attempt.Phase, !attempt.ForcedAt.IsZero(), attempt.Owner)
			}
			t.Fatalf("replaced connection changed the new connection's wait reasons %+v -> %+v (attempt %q, registry %s online=%t known=%t)",
				fresh, a.upgradeWaiting.updateWaitReasons(machine), phase, m.DaemonVersion, m.Online, m.UpgradeBlockersKnown)
		}
		// D-UPD 2.2: every "below target" reader follows the current connection, so the
		// view still shows the pending target and state next to update_in_progress.
		view, _ = a.registry.Get(machine)
		a.populateMachineUpdateView(&view, now)
		if pending := a.manualPendingTargetFor(&view); pending != "v0.43.0-rc.4" || view.UpdateState == "" ||
			!slices.ContainsFunc(view.UpdateWaitingFor, func(r wire.UpdateWaitReason) bool { return r.Code == "update_in_progress" }) {
			t.Fatalf("view disagrees with the forced attempt: pending=%q state=%q waitingFor=%+v", pending, view.UpdateState, view.UpdateWaitingFor)
		}
		// The replaced connection's late upgrade report is only logged: the new
		// connection's drain, badge and backoff stay as they were.
		a.upgradeScheduler.beginDrainAt(machine, target, now)
		before, _ := a.registry.Get(machine)
		failures := a.upgradeScheduler.updateFailureCount(machine, target)
		a.handleUpgradeStatus(machine, wire.DaemonUpgradeStatus{TargetVersion: target, Event: "no-write-permission", Level: wire.UpgradeLevelWarn}, stale)
		after, _ := a.registry.Get(machine)
		if !a.upgradeScheduler.isDraining(machine) || after.UpgradeStatus != before.UpgradeStatus || after.UpgradeDetail != before.UpgradeDetail ||
			a.upgradeScheduler.updateFailureCount(machine, target) != failures {
			t.Fatalf("replaced connection's report changed the new connection's state: draining=%t badge %q/%q -> %q/%q",
				a.upgradeScheduler.isDraining(machine), before.UpgradeStatus, before.UpgradeDetail, after.UpgradeStatus, after.UpgradeDetail)
		}
		a.upgradeScheduler.clearDrain(machine)
		var outcome string
		if err := pg.db.QueryRowContext(ctx, `SELECT outcome FROM machine_update_runs WHERE run_id=?`, runID).Scan(&outcome); err != nil || outcome != "unknown" {
			t.Fatalf("historical run outcome=%q err=%v", outcome, err)
		}
	})
}

// daemonFrameLog 在一个 goroutine 里读完 daemon 连接上的帧，供用例按条件取用。
type daemonFrameLog struct {
	mu     sync.Mutex
	frames []wire.Frame
	err    error
}

func startDaemonFrameLog(conn *websocket.Conn) *daemonFrameLog {
	log := &daemonFrameLog{}
	go func() {
		for {
			var f wire.Frame
			if err := conn.ReadJSON(&f); err != nil {
				log.mu.Lock()
				log.err = err
				log.mu.Unlock()
				return
			}
			log.mu.Lock()
			log.frames = append(log.frames, f)
			log.mu.Unlock()
		}
	}()
	return log
}

// wait 等一条命中的帧；命中后从日志里摘掉，同一条件不会取到同一条两次。
func (l *daemonFrameLog) wait(t *testing.T, match func(wire.Frame) bool, timeout time.Duration) wire.Frame {
	t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		l.mu.Lock()
		for i, f := range l.frames {
			if match(f) {
				l.frames = append(l.frames[:i], l.frames[i+1:]...)
				l.mu.Unlock()
				return f
			}
		}
		err := l.err
		l.mu.Unlock()
		if err != nil {
			t.Fatalf("daemon connection closed while waiting: %v", err)
		}
	}
	stacks := make([]byte, 1<<20)
	t.Fatalf("timed out waiting for daemon frame; goroutines:\n%s", stacks[:runtime.Stack(stacks, true)])
	return wire.Frame{}
}

// openDaemonWS 把一个假 daemon 接到 relay 上（真实 WS 入口），返回连接。
func openDaemonWS(t *testing.T, a *App, machine string) *websocket.Conn {
	t.Helper()
	url, token := daemonWSEndpoint(t, a, machine)
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": []string{"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func daemonWSEndpoint(t *testing.T, a *App, machine string) (url, token string) {
	t.Helper()
	issued, err := a.authn.(*memAuthn).IssueOwnedChecked(machine, "userA", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/v1/daemon/connect", a.handleDaemonConnect)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/daemon/connect", issued.Token
}

func TestUpgradeWaitsForBackgroundShellsAndComposing(t *testing.T) {
	for _, kind := range []string{"shells", "composing", "expired", "manual", "refill"} {
		t.Run(kind, func(t *testing.T) {
			a := newTestApp()
			a.cfg.DaemonAutoupdate = true
			a.cfg.DaemonVersion = "v9.9.9"
			dc := seedOwnedMachine(a, "userA", "m-hold", "")
			dc.sessionShellsCap = true
			a.registry.SetDaemonVersion("m-hold", "v0.1.0", "")
			a.registry.SetUpgradeBlockers("m-hold", nil)
			seedTUISession(t, a, "m-hold", "s-hold", "claude-code")
			hello := wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat}}
			if kind == "shells" || kind == "manual" {
				a.handleDaemonFrame("m-hold", mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: "s-hold", Shells: 1}))
			} else {
				router := gin.New()
				router.Use(func(c *gin.Context) {
					c.Set("identity", Identity{Actor: "userA", Kind: credentialWeb})
					c.Set("actor", "userA")
					c.Next()
				})
				router.PUT("/sessions/:id/draft", a.putSessionDraft)
				req := httptest.NewRequest(http.MethodPut, "/sessions/s-hold/draft", strings.NewReader(`{"text":"still typing","expectedRev":0}`))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
				if kind == "expired" {
					a.draftActivity.note("s-hold", false, time.Now())
					a.draftActivity.note("s-hold", true, time.Now().Add(-11*time.Minute))
				}
				if kind == "refill" {
					waitUpgradeExecutorIdle(t, a, "m-hold")
					a.draftActivity.note("s-hold", false, a.sessions.now())
					a.runReleaseGate(context.Background())
				}
			}
			if kind == "expired" {
				// An expired draft no longer holds the update, so the shutdown list starts at once.
				dispatchUpgradeAfterHello(a, "m-hold", hello)
				waitUpdateFrame(t, dc, wire.TypeSessionUpgradeDrain, "s-hold")
				mcpCheck.True(t, a.hasOpenUpgradeShutdown("m-hold"), "expired draft blocked the update")
				return
			}
			dispatchUpgradeAfterHello(a, "m-hold", hello)
			s, _ := a.sessions.Get("s-hold")
			if s.AutoUpgradeResume != nil {
				t.Fatal("active conversation was closed")
			}
			m, _ := a.registry.Get("m-hold")
			if act := a.machineActivity(context.Background(), m); act.working != 1 {
				t.Fatalf("hold absent from waiting count: %+v", act)
			}
			if kind == "manual" || kind == "composing" {
				router := coreLifecycleRouter(a, Identity{Actor: "userA", Kind: credentialWeb})
				result := lifecycleRequest(router, http.MethodPost, "/v1/machines/m-hold/upgrade", nil)
				if result.Code != http.StatusConflict || !strings.Contains(result.Body.String(), "preview_stale") ||
					a.hasOpenUpgradeShutdown("m-hold") {
					t.Fatalf("legacy upgrade during %s: %d %s", kind, result.Code, result.Body.String())
				}
				for _, frame := range collectDaemonFrames(dc) {
					if frame.Type == wire.TypeDaemonUpgrade {
						t.Fatal("legacy upgrade dispatched during active work")
					}
				}
			}
			if kind == "manual" || kind == "shells" {
				a.handleDaemonFrame("m-hold", mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: "s-hold", Shells: 0}))
			} else {
				d, err := a.deliveries.putDraft(context.Background(), "userA", "s-hold", sessionDraft{}, 1)
				if err != nil {
					t.Fatal(err)
				}
				a.noteDraftActivity("s-hold", d)
			}
			waitUpgradeExecutorIdle(t, a, "m-hold") // the release event wakes the update executor
			s, _ = a.sessions.Get("s-hold")
			if s.AutoUpgradeResume == nil {
				t.Fatal("release event did not start upgrade")
			}
		})
	}
}

const (
	windowMachine = "M1"
	windowOwner   = "user-" + stagedCoreUser
	windowTarget  = "v9.9.9"
	windowOld     = "v0.1.0"
)

func newUpdateWindowEnv(t *testing.T, after ...func(time.Duration, func()) *time.Timer) (*stagedCoreEnv, wire.Hello, func(time.Duration)) {
	t.Helper()
	a := newTestApp()
	if len(after) != 0 {
		a.upgradeAfterFunc = after[0]
	}
	a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion = true, windowTarget
	useTestWebAuthn(a, stubWebAuthn{})
	r := gin.New()
	a.RegisterRoutes(r)
	dc := seedOwnedMachine(a, windowOwner, windowMachine, "")
	dc.sessionShellsCap = true
	a.registry.SetDaemonVersion(windowMachine, windowOld, "")
	a.registry.SetUpgradeBlockers(windowMachine, nil)
	seedTUISession(t, a, windowMachine, "sSolo", "claude-code")
	seedTUISession(t, a, windowMachine, "sShells", "claude-code")
	start := time.Now()
	var offset atomic.Int64
	a.sessions.now = func() time.Time { return start.Add(time.Duration(offset.Load())) }
	a.staged.now = a.sessions.now
	hello := wire.Hello{Version: windowOld, Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat}}
	t.Cleanup(func() { a.upgradeScheduler.forget(windowMachine) })
	a.handleDaemonFrame(windowMachine, mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: "sShells", Shells: 1}))
	dispatchUpgradeAfterHello(a, windowMachine, hello)
	return &stagedCoreEnv{t: t, app: a, r: r, dc: dc, sid: "sSolo"}, hello, func(d time.Duration) { offset.Add(int64(d)) }
}

func stageForUpdate(t *testing.T, e *stagedCoreEnv, id string) wire.StagedList {
	t.Helper()
	code, out := e.call(http.MethodPost, "", map[string]any{"id": id, "text": "Please process " + id})
	var list wire.StagedList
	if code != http.StatusAccepted || string(out["result"]) != `"staged"` || json.Unmarshal(out["list"], &list) != nil || list.WaitFor != "update" {
		t.Fatalf("idle send %s must wait for update: HTTP %d %+v", id, code, out)
	}
	return list
}

func TestUpdateWindowHoldsIdleSendsUntilShellsFinish(t *testing.T) {
	e, hello, advance := newUpdateWindowEnv(t)
	a := e.app
	if window := a.upgradeScheduler.activeUpdateWindow(windowMachine); window.id != "" {
		t.Fatal("update window opened before the waiting threshold")
	}
	advance(a.updatePolicy.WindowAfter)
	dispatchUpgradeAfterHello(a, windowMachine, hello)
	window := a.upgradeScheduler.activeUpdateWindow(windowMachine)
	list := stageForUpdate(t, e, "ordinary")
	if window.id == "" || list.Busy || list.UpdateUntil != window.until.UnixMilli() {
		t.Fatalf("wrong idle window projection: window=%+v list=%+v", window, list)
	}
	e.noDelivery("ordinary")

	t.Run("send_now", func(t *testing.T) {
		withOverride := stageForUpdate(t, e, "send-now")
		code, _ := e.call(http.MethodPost, "/send-now/send", map[string]any{"rev": withOverride.Rev})
		got, err := a.deliveries.lookup(context.Background(), windowOwner, e.sid, "send-now")
		if code != http.StatusOK || err != nil || got.WhenBusy != "interject" {
			t.Fatalf("send now: HTTP %d delivery=%+v err=%v", code, got, err)
		}
	})
	t.Run("explicit_interject", func(t *testing.T) {
		s, _ := a.sessions.Get(e.sid)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// The in-memory delivery entry is synchronous. A cancelled receipt wait
		// leaves the daemon transaction available for inspection.
		_, err := a.sendSessionToolInput(ctx, windowOwner, s, sessionToolArgs{
			Text: "Please read this now", DeliveryID: "interject", WhenBusy: "interject", Submit: true,
		})
		got, lookupErr := a.deliveries.lookup(context.Background(), windowOwner, s.ID, "interject")
		if err != nil || lookupErr != nil || got.WhenBusy != "interject" {
			t.Fatalf("explicit interject: delivery=%+v send=%v lookup=%v", got, err, lookupErr)
		}
	})
	e.noDelivery("ordinary")
	a.handleDaemonFrame(windowMachine, mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: "sShells", Shells: 0}))
	waitUpgradeExecutorIdle(t, a, windowMachine)
	for _, sid := range []string{e.sid, "sShells"} {
		if rec := mustResumeRecord(t, a, sid); rec.Result != upgradeResumePlanned {
			t.Fatalf("%s must join the existing shutdown: %+v", sid, rec)
		}
	}
}

// dispatchUpgradeAfterHello is what a daemon hello does for updates: the scheduler
// records the hello and one update round runs (synchronously, for the test).
func dispatchUpgradeAfterHello(a *App, machineID string, hello wire.Hello) {
	a.upgradeScheduler.observeReconnect(machineID, hello)
	a.runUpgradeRound(machineID, a.sessions.now())
}

// upgradeShutdownForced reports whether the machine's shutdown list has sent Force.
func upgradeShutdownForced(a *App, machineID string) bool {
	s := a.upgradeScheduler
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.machines[machineID]
	return state != nil && !state.shutdownForcedAt.IsZero()
}

// waitUpgradeExecutorIdle waits until no update round is running for the machine, so a
// test can change shared fixtures (clock, blockers) without racing the executor.
func waitUpgradeExecutorIdle(t *testing.T, a *App, machineID string) {
	t.Helper()
	waitFor(t, func() bool {
		s := a.upgradeScheduler
		s.mu.Lock()
		defer s.mu.Unlock()
		state := s.machines[machineID]
		return state == nil || !state.wake.running
	}, "update executor did not go idle")
}

func waitUpdateFrame(t *testing.T, dc *wsConn, kind wire.Type, sid string) wire.Frame {
	t.Helper()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case msg := <-dc.send:
			var target struct {
				SessionID string `json:"sessionId"`
			}
			if msg.json.Type == kind && msg.json.Decode(&target) == nil && target.SessionID == sid {
				return msg.json
			}
		case <-deadline.C:
			t.Fatalf("%s did not receive %s", sid, kind)
			return wire.Frame{}
		}
	}
}

func TestUpgradeResumeSendsStagedInOrder(t *testing.T) {
	for _, carrier := range []string{"terminal", "ACP"} {
		t.Run(carrier, func(t *testing.T) {
			e, hello, advance := newUpdateWindowEnv(t)
			a := e.app
			agent, vendor, tui, transport := "claude", "claude-code", true, wire.SessionTransport("")
			if carrier == "ACP" {
				agent, vendor, tui, transport = "agy", "antigravity", false, wire.SessionTransportACP
				e.sid = "sWait"
				a.registry.ApplyReportedAgents(windowMachine, []AgentInfo{{
					Name: agent, Vendor: vendor, Installed: true, State: AgentIdle,
					Caps: &wire.AgentCaps{ACP: true, Resume: true}, Models: []string{"gemini-4-neon"},
				}}, MachineScope{})
				mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
					SessionID: e.sid, MachineID: windowMachine, Agent: agent, Vendor: vendor, Transport: transport,
					Workspace: "/work", StartedBy: windowOwner,
				})
			}
			advance(a.updatePolicy.WindowAfter)
			dispatchUpgradeAfterHello(a, windowMachine, hello)
			stageForUpdate(t, e, "first")
			stageForUpdate(t, e, "second")
			a.handleDaemonFrame(windowMachine, mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: "sShells", Shells: 0}))
			waitUpgradeExecutorIdle(t, a, windowMachine)
			for _, id := range a.sessions.RunningByMachine(windowMachine) {
				a.handleDaemonFrame(windowMachine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{
					SessionID: id, Code: wire.DSRErrorDaemonUpgrading, Resumable: true,
				}))
			}
			waitUpgradeExecutorIdle(t, a, windowMachine)
			if list := e.list(); list.Mode != wire.StagedModeEnded {
				t.Fatalf("shutdown list mode: %+v", list)
			}
			hello.Version, hello.HasRunningSessions = windowTarget, true
			hello.ResumableSessions = []string{e.sid}
			a.registry.SetDaemonVersion(windowMachine, windowTarget, "")
			if !a.reconcileDaemonSessions(windowMachine, hello, a.helloStartingFor(windowMachine, hello), false, 0) {
				t.Fatal("new version hello did not reconcile")
			}
			dispatchUpgradeAfterHello(a, windowMachine, hello)
			a.handleUpgradeStatus(windowMachine, wire.DaemonUpgradeStatus{Event: wire.UpgradeEventHealthy, TargetVersion: windowTarget})
			var resume wire.SessionResume
			frame := waitUpdateFrame(t, e.dc, wire.TypeSessionResume, e.sid)
			if err := frame.Decode(&resume); err != nil {
				t.Fatal(err)
			}
			a.handleDaemonFrame(windowMachine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
				SessionID: e.sid, RunID: resume.RunID, MachineID: windowMachine, Agent: agent, Vendor: vendor,
				Workspace: "/work", TUI: tui, Transport: transport, StartedBy: windowOwner, AwaitReady: true,
			}))
			if list := e.list(); list.Mode != wire.StagedModeAuto {
				t.Fatalf("upgrade resume must restore automatic queue: %+v", list)
			}
			e.noDelivery("first")
			if err := a.applySessionReady(windowMachine, wire.SessionReady{SessionID: e.sid, RunID: resume.RunID}); err != nil {
				t.Fatal(err)
			}
			if tui {
				var notice wire.TermDeliver
				frame := waitUpdateFrame(t, e.dc, wire.TypeTermDeliver, e.sid)
				if err := frame.Decode(&notice); err != nil || !strings.Contains(notice.Text, windowOld) {
					t.Fatalf("missing update notice: %+v err=%v", notice, err)
				}
				e.noDelivery("first")
				a.noteSessionDelivered(windowMachine, wire.TermDelivered{SessionID: e.sid, DeliveryID: notice.DeliveryID, Outcome: wire.DeliverReady})
				s, _ := a.sessions.Get(e.sid)
				if s.Phase != wire.PhaseTurnRunning {
					t.Fatalf("update notice did not open a turn: %s", s.Phase)
				}
				a.noteSessionDelivered(windowMachine, wire.TermDelivered{SessionID: e.sid, DeliveryID: notice.DeliveryID, Generation: s.PhaseGeneration, Outcome: wire.DeliverDelivered})
				if err := a.phaseTurnDone(wire.TurnDone{SessionID: e.sid, RunID: resume.RunID, Generation: s.PhaseGeneration, Code: "completed"}); err != nil {
					t.Fatal(err)
				}
			}
			first, err := a.deliveries.lookup(context.Background(), windowOwner, e.sid, "first")
			if err != nil || first.State == "failed" || !slices.Equal(e.ids(), []string{"second"}) {
				t.Fatalf("upgrade resume must send only the first queued message: %+v err=%v", first, err)
			}
			e.noDelivery("second")
		})
	}
}

func TestUpdateWindowExpiresReleasesAndCoolsDown(t *testing.T) {
	for _, reason := range []string{"expired", "skip"} {
		t.Run(reason, func(t *testing.T) {
			timers := make(chan func(), 16)
			var after []func(time.Duration, func()) *time.Timer
			if reason == "expired" {
				after = append(after, func(_ time.Duration, fn func()) *time.Timer {
					timers <- fn
					timer := time.AfterFunc(time.Hour, func() {})
					timer.Stop()
					return timer
				})
			}
			fire := func() {
				t.Helper()
				select {
				case fn := <-timers:
					fn()
				case <-time.After(2 * time.Second):
					t.Fatal("update callback was not armed")
				}
			}
			e, hello, advance := newUpdateWindowEnv(t, after...)
			a := e.app
			ctx := context.Background()
			// An update round reads the clock when it starts and arms its timers when
			// it ends. Advancing in between leaves a superseded callback queued ahead
			// of the live one, and fire would run that instead.
			waitUpgradeExecutorIdle(t, a, windowMachine)
			advance(30 * time.Minute)
			if reason == "expired" {
				fire()
				for until := time.Now().Add(2 * time.Second); a.upgradeScheduler.activeUpdateWindow(windowMachine).id == ""; time.Sleep(time.Millisecond) {
					mcpCheck.True(t, time.Now().Before(until), "opening callback did not open a window")
				}
			} else {
				dispatchUpgradeAfterHello(a, windowMachine, hello)
			}
			stageForUpdate(t, e, "release")
			if reason == "skip" {
				status, err := a.machineUpdateStatus(ctx, windowOwner, windowMachine, "")
				if err != nil {
					t.Fatal(err)
				}
				m := status.(map[string]any)
				if m["state"] != "busy" || m["windowUntil"] == nil || !slices.Equal(m["actions"].([]string), []string{"now", "when_idle", "skip"}) {
					t.Fatalf("window status: %+v", m)
				}
				skip := json.RawMessage(`{"machineId":"M1","mode":"skip"}`)
				p, err := a.workbenchMachineToolCall(ctx, windowOwner, "user", sessiontools.UpdateMachine, skip)
				card, _ := decodeJournalResult(p)["decisionId"].(string)
				if err != nil || card == "" {
					t.Fatalf("skip card: %+v err=%v", p, err)
				}
				if _, _, err := a.finishDecision(ctx, windowOwner, card, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
					t.Fatal(err)
				}
				if ap, _ := a.approvalOf(card); ap.Outcome == nil || ap.Outcome.Status != "applied" {
					t.Fatalf("skip outcome: %+v", ap.Outcome)
				}
				if again, err := a.workbenchMachineToolCall(ctx, windowOwner, "user", sessiontools.UpdateMachine, skip); err != nil || decodeJournalResult(again)["decisionId"] != card {
					t.Fatalf("repeated skip: %+v err=%v", again, err)
				}
			} else {
				advance(14 * time.Minute)
				a.noteDraftActivity("sShells", sessionDraft{Text: "draft", UpdatedAt: a.sessions.now()})
				waitUpgradeExecutorIdle(t, a, windowMachine)
				advance(time.Minute)
				fire()
				for until := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
					if a.upgradeScheduler.activeUpdateWindow(windowMachine).id == "" && len(e.list().Items) == 0 {
						break
					}
					mcpCheck.True(t, time.Now().Before(until), "window deadline did not release staged message")
				}
				mcpCheck.True(t, !a.hasOpenUpgradeShutdown(windowMachine), "composing conversation was interrupted at deadline")
				waitUpgradeExecutorIdle(t, a, windowMachine)
				advance(10 * time.Minute)
				fire()
				// C5: the message released at the deadline reaches the daemon exactly once,
				// including across the shutdown that follows. A resend keeps its delivery
				// ID and the daemon writes each ID once, so distinct IDs are counted; the
				// text in any other frame is a second route to the daemon.
				released, others, drained := map[string]bool{}, 0, false
				count := func(f wire.Frame) {
					if !bytes.Contains(f.Payload, []byte("Please process release")) {
						return
					}
					if f.Type != wire.TypeTermDeliver {
						others++
						return
					}
					var cmd wire.TermDeliver
					if err := f.Decode(&cmd); err != nil {
						t.Fatal(err)
					}
					released[cmd.DeliveryID] = true
				}
				for until := time.Now().Add(4 * time.Second); !drained && time.Now().Before(until); time.Sleep(time.Millisecond) {
					for _, f := range collectDaemonFrames(e.dc) {
						count(f)
						var cmd wire.SessionUpgradeDrain
						drained = drained || f.Type == wire.TypeSessionUpgradeDrain && f.Decode(&cmd) == nil && cmd.SessionID == "sShells"
					}
				}
				mcpCheck.True(t, drained, "sShells did not receive the shutdown frame")
				for _, f := range collectDaemonFrames(e.dc) {
					count(f)
				}
				mcpCheck.Equal(t, 1, len(released), "released message delivery IDs", released)
				mcpCheck.Equal(t, 0, others, "released message outside term.deliver")
				s, _ := a.sessions.Get("sShells")
				mcpCheck.True(t, s.AutoUpgradeResume != nil && s.AutoUpgradeResume.Shells == 1, "shutdown shells snapshot", s.AutoUpgradeResume)
				mcpCheck.Contains(t, upgradeResumeNoticeText(agenttext.ZH, *s.AutoUpgradeResume, upgradeOutcomeUpdated), "它们已随更新停止")
				return
			}
			got, err := a.deliveries.lookup(ctx, windowOwner, e.sid, "release")
			m, _ := a.registry.Get(windowMachine)
			if err != nil || got.State == "failed" || m.UpdateState != "busy" || len(e.list().Items) != 0 {
				t.Fatalf("closing window must release idle queue: delivery=%+v err=%v state=%s", got, err, m.UpdateState)
			}
			advance(120*time.Minute - time.Second)
			dispatchUpgradeAfterHello(a, windowMachine, hello)
			if w := a.upgradeScheduler.activeUpdateWindow(windowMachine); w.id != "" {
				t.Fatalf("opened during cooldown: %+v", w)
			}
			advance(time.Second)
			dispatchUpgradeAfterHello(a, windowMachine, hello)
			if w := a.upgradeScheduler.activeUpdateWindow(windowMachine); w.id == "" {
				t.Fatal("still blocked after cooldown without a new window")
			}
		})
	}
}
