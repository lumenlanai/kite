package relay

import (
	"context"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

// 防：电脑断线后马上重连，新连接恰好在旧连接清理的「判断已无连接」与「标离线」之间登记进来，
// 结果连接活着、网页上这台电脑却一直显示离线，刷新也不恢复（2026-11-03 生产实撞，只能重启 daemon）。
// 走真实的登记入口 publishDaemonAdmissionLocked（与 ws_daemon 接入同一段代码、同一把锁）。
func TestReconnectDuringOfflineCleanupStaysOnline(t *testing.T) {
	a := newTestApp()
	old := seedOwnedMachine(a, "userA", "m1", "")
	if m, _ := a.registry.Get("m1"); !m.Online {
		t.Fatal("前置：机器应在线")
	}

	fresh := fakeDaemonConn()
	admitted := make(chan struct{})
	a.afterDaemonOfflineCheck = func() {
		a.afterDaemonOfflineCheck = nil
		go func() {
			gate := a.hub.daemonIngressLock("m1")
			gate.Lock()
			a.identityMu.Lock()
			a.publishDaemonAdmissionLocked("m1", fresh, "host-m1", "~/work", nil, MachineScope{})
			a.identityMu.Unlock()
			gate.Unlock()
			close(admitted)
		}()
		// 给新连接足够的时间插进来：清理与登记若不互斥，它会在这里完成登记。
		select {
		case <-admitted:
		case <-time.After(300 * time.Millisecond):
		}
	}
	a.cleanupDaemonDisconnect("m1", old)
	select {
	case <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("新连接一直没能登记")
	}

	if !a.hub.DaemonOnline("m1") {
		t.Fatal("新连接不在 hub 里")
	}
	if m, _ := a.registry.Get("m1"); !m.Online {
		t.Fatal("新连接已经登记，机器却被标成离线")
	}
}

func TestReconnectHelloOnlyJudgesEarlierLifecycles(t *testing.T) {
	const machine, sid = "m-reconnect", "s_00000000-0000-4000-8000-0000000000c1"
	const version, owner = "v0.36.3", "userA"
	const skipped = "kite_relay_reconcile_after_hello_skipped_total"
	const deferred = "kite_relay_reconcile_deferred_total"
	for _, name := range []string{"start_in_window", "start_in_window_flap", "resume_in_window", "earlier_dispatch_still_judged"} {
		t.Run(name, func(t *testing.T) {
			a := newTestApp()
			old := seedOwnedMachine(a, owner, machine, "")
			a.hub.removeDaemon(machine, old)
			old.close()
			a.registry.SetDaemonVersion(machine, version, "")
			hello := wire.Hello{MachineID: machine, Version: version, Workspace: "~/work",
				Agents: []wire.AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, RunIDEcho: true}},
				Caps:   []string{wire.CapInitialDelivery}, HasRunningSessions: true}
			window := make(chan func(), 1)
			a.afterDaemonAdmissionPublished = func(string) {
				select {
				case dispatch := <-window:
					dispatch()
				default:
				}
			}
			wait := func(what string, ready func() bool) {
				t.Helper()
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				timeout := time.NewTimer(5 * time.Second)
				defer timeout.Stop()
				for !ready() {
					select {
					case <-tick.C:
					case <-timeout.C:
						t.Fatalf("timed out waiting for %s", what)
					}
				}
			}
			connect := func() (*websocket.Conn, *daemonFrameLog) {
				t.Helper()
				conn := openDaemonWS(t, a, machine)
				pong := make(chan struct{}, 1)
				conn.SetPongHandler(func(string) error { pong <- struct{}{}; return nil })
				frames := startDaemonFrameLog(conn)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, hello))
				// The server reads this ping only after hello reconciliation has returned.
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
					t.Fatal(err)
				}
				select {
				case <-pong:
				case <-time.After(5 * time.Second):
					t.Fatal("hello did not reach the daemon read loop")
				}
				return conn, frames
			}
			start := mustFrame(t, wire.TypeSessionStart, wire.SessionStart{
				RequestedSessionID: sid, RequestID: "reconnect-start", Agent: "claude", Workspace: "~/work",
				StartedBy: owner, Transport: wire.SessionTransportPTY,
			})
			route := make(chan sessionRoute, 1)
			resume := make(chan string, 1)
			counter := func(metric string) float64 {
				t.Helper()
				families, err := Metrics().reg.Gather()
				if err != nil {
					t.Fatal(err)
				}
				for _, family := range families {
					if family.GetName() == metric {
						return family.GetMetric()[0].GetCounter().GetValue()
					}
				}
				t.Fatalf("metric %s not registered", metric)
				return 0
			}
			beforeSkipped, beforeDeferred := counter(skipped), counter(deferred)
			if name == "start_in_window_flap" || name == "earlier_dispatch_still_judged" {
				first, _ := connect()
				if name == "earlier_dispatch_still_judged" {
					if result := a.routeSessionStart(machine, start); !result.Routed {
						t.Fatalf("dispatch on first connection: %+v", result)
					}
					if a.sessions.HelloMayJudge(sid, a.hub.daemonGen) {
						t.Fatal("first dispatch did not record the connection generation")
					}
				}
				if err := first.Close(); err != nil {
					t.Fatal(err)
				}
				wait("disconnect cleanup", func() bool { return !a.registry.OfflineSinceOf(machine).IsZero() })
				if name == "earlier_dispatch_still_judged" {
					a.registry.mu.Lock()
					a.registry.machines[machine].OfflineSince = time.Now().Add(-2 * ghostFlapWindow)
					a.registry.mu.Unlock()
				}
			}
			switch name {
			case "resume_in_window":
				seedTUISession(t, a, machine, sid, "claude-code")
				if _, _, err := a.sessions.DoneDurable(sid, "clean", true); err != nil {
					t.Fatal(err)
				}
				hello.EndedSessions = []string{sid}
				window <- func() { resume <- a.reopenSessionAs(context.Background(), owner, sid, "", "") }
			case "start_in_window", "start_in_window_flap":
				window <- func() { route <- a.routeSessionStart(machine, start) }
			}
			conn, frames := connect()
			session, exists := a.sessions.Get(sid)
			if !exists {
				t.Fatal("dispatched session missing")
			}
			started := func(runID string) {
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
					SessionID: sid, MachineID: machine, Agent: "claude", Vendor: "claude-code", RunID: runID,
					RequestID: "reconnect-start", StartedBy: owner, TUI: true, Workspace: "~/work", Transport: wire.SessionTransportPTY,
				}))
			}
			if name == "earlier_dispatch_still_judged" {
				if session.EndedAt == nil || session.Code != reconcileAbsentCode || counter(skipped) != beforeSkipped {
					t.Fatalf("previous generation was not judged: %+v", session)
				}
				killForSession := func(f wire.Frame) bool {
					var kill wire.SessionKill
					return f.Type == wire.TypeSessionKill && f.Decode(&kill) == nil && kill.SessionID == sid
				}
				started("stale-" + session.RunID)
				started(session.RunID)
				frames.wait(t, killForSession, 5*time.Second)
				time.Sleep(200 * time.Millisecond)
				frames.mu.Lock()
				for _, f := range frames.frames {
					if killForSession(f) {
						t.Error("late started emitted more than one kill")
					}
				}
				frames.mu.Unlock()
				if ended, _ := a.sessions.Get(sid); ended.EndedAt == nil || ended.Code != reconcileAbsentCode {
					t.Fatalf("late started changed ended session: %+v", ended)
				}
				return
			}
			if session.EndedAt != nil || session.SuspendedAt != nil || session.Phase != wire.PhasePreparing {
				t.Fatalf("hello judged a lifecycle dispatched after it: %+v", session)
			}
			if name == "resume_in_window" {
				if code := <-resume; code != "" {
					t.Fatalf("resume failed: %s", code)
				}
				frames.wait(t, func(f wire.Frame) bool {
					var event wire.SessionResume
					return f.Type == wire.TypeSessionResume && f.Decode(&event) == nil && event.SessionID == sid
				}, 5*time.Second)
				frames.mu.Lock()
				defer frames.mu.Unlock()
				for _, f := range frames.frames {
					if f.Type == wire.TypeSessionResume {
						t.Fatal("hello dispatched an extra session.resume")
					}
				}
				return
			}
			if result := <-route; !result.Routed || session.PhaseLegacy || session.RunID == "" {
				t.Fatalf("non-legacy start not dispatched: %+v, %+v", result, session)
			}
			if counter(skipped)-beforeSkipped != 1 || counter(deferred) != beforeDeferred {
				t.Fatal("expected one skipped lifecycle and no deferred absence")
			}
			started(session.RunID)
			wait("session ready", func() bool {
				current, _ := a.sessions.Get(sid)
				return current.Phase == wire.PhaseReady
			})
		})
	}
}

// addDaemon / removeDaemon 是产品代码取门版本的测试辅助，语义与基线一致。
func (h *Hub) addDaemon(machineID string, c *wsConn) (prev *wsConn) {
	gate := h.daemonIngressLock(machineID)
	gate.Lock()
	defer gate.Unlock()
	return h.addDaemonHeld(machineID, c)
}

func (h *Hub) removeDaemon(machineID string, c *wsConn) {
	gate := h.daemonIngressLock(machineID)
	gate.Lock()
	defer gate.Unlock()
	h.removeDaemonHeld(machineID, c)
}
