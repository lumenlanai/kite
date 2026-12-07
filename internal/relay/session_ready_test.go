package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestMessageBeforeReadyHeldAsWaitingStart(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "ready"
		if failed {
			name = "startup_failed"
		}
		t.Run(name, func(t *testing.T) {
			a := newTestApp()
			dc := seedOwnedMachine(a, "userA", "m-start", "")
			dc.initialDeliveryCap = true
			dc.termDeliverJoinCap = true
			sid := "s_00000000-0000-4000-8000-0000000000b3"
			start := wire.SessionStart{RequestedSessionID: sid, RequestID: "r-start", MachineID: "m-start", Agent: "codex", Workspace: "~/work", StartedBy: "userA", Transport: wire.SessionTransportPTY}
			if _, _, _, err := a.preparePhaseStart("m-start", mustFrame(t, wire.TypeSessionStart, start)); err != nil {
				t.Fatal(err)
			}
			web := fakeWebConn("userA", false)
			a.handleWebCommandCtx("userA", "", "", web, mustFrame(t, wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: sid, RequestID: "startup-snapshot"}))
			denied := false
			for _, f := range collectDaemonFrames(web) {
				var d wire.ConvSnapshotDenied
				if f.Type == wire.TypeConvSnapshotDenied && f.Decode(&d) == nil && d.Reason == wire.ConvSnapshotDeniedSessionStarting {
					denied = true
				}
			}
			if !denied || len(collectDaemonFrames(dc)) != 0 {
				t.Fatal("starting snapshot was forwarded or not explicitly denied")
			}
			if _, _, code := a.navToolSnapshot(context.Background(), "userA", wire.ConvSnapshotRequest{SessionID: sid}); code != wire.ConvSnapshotDeniedSessionStarting {
				t.Fatalf("MCP startup reason=%s", code)
			}
			ctx := context.Background()
			var rejected []error
			// This is the same message admission path used by web and MCP, before any started fact.
			for i, id := range []string{"first", "second"} {
				d, err := a.queueSessionDelivery(ctx, "userA", sid, id, "message "+id, "web", nil, deliveryOpts{WhenBusy: "interject", AcceptedAt: time.Now().Add(time.Duration(i) * time.Millisecond)})
				if err != nil {
					rejected = append(rejected, err)
					continue
				}
				if d.DeliveryID == "" {
					t.Fatal("accepted message missing delivery id")
				}
			}
			rows, err := a.deliveries.list(ctx, "userA", sid, false)
			if err != nil || len(rows) != 2 {
				t.Fatalf("delivery row count=%d err=%v rejected=%v", len(rows), err, rejected)
			}
			if len(rejected) != 0 {
				t.Fatalf("messages rejected despite durable rows: %v", rejected)
			}
			for _, d := range rows {
				if d.Outcome != wire.DeliverWaiting || d.Reason != wire.WaitStart {
					t.Fatalf("not held waiting_start: %+v", d)
				}
			}
			if frames := collectDaemonFrames(dc); len(frames) != 0 {
				t.Fatalf("sent before ready: %+v", frames)
			}
			if failed {
				a.handleDaemonFrame("m-start", mustFrame(t, wire.TypeSessionError, wire.SessionError{RequestID: start.RequestID, SessionID: sid, Code: "agent_spawn_failed"}))
				rows, err = a.deliveries.list(ctx, "userA", sid, false)
				if err != nil || len(rows) != 2 {
					t.Fatalf("failed row count: %+v %v", rows, err)
				}
				for _, d := range rows {
					if d.State != "failed" || d.Reason != "agent_spawn_failed" {
						t.Fatalf("lost startup failure: %+v", d)
					}
				}
				return
			}
			// Registration is not ready: the process has not been installed in daemon's input map.
			if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m-start", Agent: "codex", Vendor: "codex", StartedBy: "userA", TUI: true, AwaitReady: true}); err != nil {
				t.Fatal(err)
			}
			if s, _ := a.sessions.Get(sid); s.Phase != wire.PhasePreparing {
				t.Fatalf("registration guessed readiness: %+v", s)
			}
			if err := a.applySessionReady("m-start", wire.SessionReady{SessionID: sid, RequestID: start.RequestID}); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"first", "second"} {
				rows, err = a.deliveries.list(ctx, "userA", sid, true)
				if err != nil || len(rows) == 0 {
					t.Fatalf("pending rows: %+v %v", rows, err)
				}
				var current sessionDelivery
				for _, d := range rows {
					if d.DeliveryID == want {
						current = d
					}
				}
				a.sendSessionDelivery(ctx, current)
				frames := collectDaemonFrames(dc)
				var seen bool
				for _, f := range frames {
					if f.Type != wire.TypeTermDeliver {
						continue
					}
					var d wire.TermDeliver
					if err := f.Decode(&d); err != nil {
						t.Fatal(err)
					}
					if d.DeliveryID != daemonDeliveryID(current) {
						t.Fatalf("out of order want %s got %+v", want, d)
					}
					if d.Generation == "" {
						a.noteSessionDelivered("m-start", wire.TermDelivered{SessionID: sid, DeliveryID: d.DeliveryID, Outcome: wire.DeliverReady})
					}
					seen = true
				}
				if !seen {
					t.Fatalf("%s not released after ready", want)
				}
				current, err = a.deliveries.lookup(ctx, "userA", sid, want)
				if err != nil {
					t.Fatal(err)
				}
				if current.Generation == "" {
					t.Fatalf("%s not committed: %+v", want, current)
				}
				a.noteSessionDelivered("m-start", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(current), Generation: current.Generation, Outcome: wire.DeliverDelivered})
				current, err = a.deliveries.lookup(ctx, "userA", sid, want)
				if err != nil || current.Outcome != wire.DeliverDelivered {
					t.Fatalf("%s not delivered: %+v %v", want, current, err)
				}
				collectDaemonFrames(dc)
			}
		})
	}
}

func TestMCPSendBeforeStartedIsWaitingStart(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m-start", "")
	dc.initialDeliveryCap = true
	seedTUISession(t, a, "m-start", "s-parent", "codex")
	sid := "s_00000000-0000-4000-8000-0000000000c3"
	a.sessions.NoteDispatch(sid, sessionDispatch{BySession: "s-parent", Goal: "startup-message"})
	start := wire.SessionStart{RequestedSessionID: sid, RequestID: "request-prestart", MachineID: "m-start", Agent: "codex", Workspace: "~/work", StartedBy: "userA", Transport: wire.SessionTransportPTY}
	if _, _, _, err := a.preparePhaseStart("m-start", mustFrame(t, wire.TypeSessionStart, start)); err != nil {
		t.Fatal(err)
	}
	session, _ := a.sessions.Get(sid)
	if session.TUI || session.Phase != wire.PhasePreparing {
		t.Fatalf("fixture skipped the before-registration interval: %+v", session)
	}
	for _, id := range []string{"first", "second"} {
		raw, _ := json.Marshal(map[string]any{"sessionId": sid, "deliveryId": id, "idempotencyKey": "before-start-" + id, "text": "before ready " + id})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := a.agentToolCall(ctx, localSessionAgent("userA", "s-parent"), sessiontools.Send, raw)
		cancel()
		if err != nil {
			t.Fatalf("public send rejected during startup: %v", err)
		}
	}
	rows, err := a.deliveries.list(context.Background(), "userA", sid, false)
	if err != nil || len(rows) != 2 {
		t.Fatalf("before-ready row count=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.Outcome != wire.DeliverWaiting || row.Reason != wire.WaitStart {
			t.Fatalf("before-ready row lost: %+v", row)
		}
	}
}

// 新会话先预留、daemon 后登记：网页在窗口里订阅对话时，那一帧观众态会被 daemon 丢掉，relay 却已记成「通告过」。
// 会话就绪（daemon 已登记）那一刻必须按真实情况再发一次。
func TestReadyResendsConversationViewer(t *testing.T) {
	const sid = "s_00000000-0000-4000-8000-0000000000d1"
	setup := func(t *testing.T, watching bool) (*App, *wsConn) {
		a := newTestApp()
		dc := seedOwnedMachine(a, "userA", "m-view", "")
		if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m-view", Agent: "codex", Vendor: "codex", StartedBy: "userA", TUI: true, AwaitReady: true}); err != nil {
			t.Fatal(err)
		}
		if watching {
			web := fakeWebConn("userA", false)
			a.hub.addWeb(web)
			a.handleConvWatch(web, mustFrame(t, wire.TypeConvWatch, wire.ConvWatch{SessionIDs: []string{sid}}))
			a.viewers.flushSyncAll()
		}
		return a, dc
	}
	flags := func(dc *wsConn) (out []bool) {
		for _, f := range collectDaemonFrames(dc) {
			var v wire.SessionViewers
			if f.Type == wire.TypeSessionViewers && f.Decode(&v) == nil && v.SessionID == sid {
				out = append(out, v.HasConversationViewer)
			}
		}
		return out
	}
	ready := func(t *testing.T, a *App) {
		t.Helper()
		if err := a.applySessionReady("m-view", wire.SessionReady{SessionID: sid, RequestID: "r-view"}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(t *testing.T, step string, got []bool, v bool) {
		t.Helper()
		if len(got) != 1 || got[0] != v {
			t.Fatalf("%s: 观众态帧=%v，期望恰好一帧 %v", step, got, v)
		}
	}
	t.Run("watching", func(t *testing.T) {
		a, dc := setup(t, true)
		want(t, "窗口里的那一帧（daemon 此时还没登记会话）", flags(dc), true)
		ready(t, a)
		want(t, "就绪后补发", flags(dc), true)
		ready(t, a) // 续接后再次就绪：同样补发
		want(t, "续接后就绪", flags(dc), true)
		a.viewers.refreshAllViewerStates("m-view") // daemon 重连
		want(t, "重连补发", flags(dc), true)
	})
	t.Run("nobody_watching", func(t *testing.T) {
		a, dc := setup(t, false)
		ready(t, a)
		want(t, "没人在看时不凭空说有人在看", flags(dc), false)
	})
}
