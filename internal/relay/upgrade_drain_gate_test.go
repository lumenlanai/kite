package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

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
	preparing := "s_" + uuid.NewString()
	if _, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: preparing, MachineID: machine, Agent: "claude", StartedBy: "userA"}, false); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	conn := openDaemonWS(t, a, machine)
	hello, _ := wire.NewFrame(wire.TypeHello, wire.Hello{
		MachineID: machine, Hostname: "test", Version: "v0.1.0",
		Caps:            []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown},
		RunningSessions: []string{"sIdle", "sBusy", "sWaiting", preparing}, HasRunningSessions: true,
	})
	writeDaemonFrame(t, conn, hello)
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
		if record := planned(id); record == nil || record.Result != upgradeResumePlanned || record.ListKey != upgradeShutdownListKey(machine, target) {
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
	a.maybeDispatchDeferredUpgrade(machine)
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
					t.Error("reconnect replayed Force before hello.ack")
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

			caps := []string{wire.CapAutoUpdate}
			conn, frames := connect(from, caps)
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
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
	t.Fatal("timed out waiting for daemon frame")
	return wire.Frame{}
}

// openDaemonWS 把一个假 daemon 接到 relay 上（真实 WS 入口），返回连接。
func openDaemonWS(t *testing.T, a *App, machine string) *websocket.Conn {
	t.Helper()
	token, err := a.authn.(*memAuthn).IssueOwnedChecked(machine, "userA", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/v1/daemon/connect", a.handleDaemonConnect)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/daemon/connect", http.Header{"Authorization": []string{"Bearer " + token.Token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestUpgradeWaitsForBackgroundShellsAndComposing(t *testing.T) {
	for _, kind := range []string{"shells", "composing", "expired", "manual", "refill"} {
		t.Run(kind, func(t *testing.T) {
			a := newTestApp()
			a.cfg.DaemonAutoupdate = true
			a.cfg.DaemonVersion = "v9.9.9"
			dc := seedOwnedMachine(a, "userA", "m-hold", "")
			dc.sessionShellsCap = true
			a.registry.SetUpgradeBlockers("m-hold", nil)
			seedTUISession(t, a, "m-hold", "s-hold", "claude-code")
			hello := wire.Hello{Version: "v0.1.0", Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown}}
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
					a.draftActivity = draftActivity{}
					a.runReleaseGate(context.Background())
				}
			}
			a.maybeDispatchUpgrade("m-hold", hello)
			s, _ := a.sessions.Get("s-hold")
			if kind == "expired" {
				if s.AutoUpgradeResume == nil {
					t.Fatal("expired draft blocked upgrade")
				}
				return
			}
			if s.AutoUpgradeResume != nil {
				t.Fatal("active conversation was closed")
			}
			m, _ := a.registry.Get("m-hold")
			if act := a.machineActivity(context.Background(), m); act.working != 1 {
				t.Fatalf("hold absent from waiting count: %+v", act)
			}
			if kind == "manual" {
				if r := a.startMachineUpgrade("userA", "m-hold", true, auditOrigin{}, nil); r.Code != 0 {
					t.Fatalf("manual hold: %+v", r)
				}
			} else if kind == "shells" {
				a.handleDaemonFrame("m-hold", mustFrame(t, wire.TypeSessionShells, wire.SessionShells{SessionID: "s-hold", Shells: 0}))
			} else {
				d, err := a.deliveries.putDraft(context.Background(), "userA", "s-hold", sessionDraft{}, 1)
				if err != nil {
					t.Fatal(err)
				}
				a.noteDraftActivity("s-hold", d)
			}
			s, _ = a.sessions.Get("s-hold")
			if s.AutoUpgradeResume == nil {
				t.Fatal("release event did not start upgrade")
			}
		})
	}
}
