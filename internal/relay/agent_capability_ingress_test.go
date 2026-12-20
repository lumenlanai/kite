package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

func dispatchDaemonFixtureFrame(t *testing.T, a *App, machine string, conn *wsConn, frame wire.Frame) bool {
	t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return a.dispatchCurrentDaemonMessage(machine, conn, websocket.TextMessage, raw)
}

type storedLegacyCapability struct {
	MachineRepo
	row MachineRecord
}

func (r storedLegacyCapability) LoadMachines() ([]MachineRecord, error) {
	return []MachineRecord{r.row}, nil
}
func (storedLegacyCapability) SaveMachine(MachineRecord) error { return nil }

func TestConversationPageCapabilityIngress(t *testing.T) {
	const machine, page = "m-conversation-page", "conv.page.v1"
	app := newTestApp()
	legacyFeatures := append(make([]string, 0, 2), "conv.nav.v1")
	agents := []wire.AgentInfo{
		{Name: "claude", Installed: true, Conversation: &wire.ConvSupport{Features: legacyFeatures}},
		{Name: "codex", Installed: true, Conversation: &wire.ConvSupport{Features: []string{page}}},
		{Name: "qwen-code", Installed: true, Conversation: &wire.ConvSupport{}},
		{Name: "opencode", Installed: true},
	}
	app.registry = NewRegistryWithRepo(storedLegacyCapability{row: MachineRecord{
		ID: machine, Agents: []AgentInfo{{Name: "claude", Installed: true, Conversation: &wire.ConvSupport{}}},
	}}, app.log)
	if err := app.registry.Hydrate(); err != nil {
		t.Fatal(err)
	}
	assertPage := func(t *testing.T, point string, online bool, agent string, want bool) {
		t.Helper()
		m, ok := app.registry.Get(machine)
		index := slices.IndexFunc(m.ReportedAgents, func(info AgentInfo) bool { return info.Name == agent })
		if !ok || m.Online != online || index < 0 {
			t.Fatalf("machine or agent unavailable: machine=%+v, agent=%s", m, agent)
		}
		conversation := m.ReportedAgents[index].Conversation
		if got := conversation != nil && slices.Contains(conversation.Features, page); got != want {
			t.Errorf("%s: %s capability = %v, want %v", point, agent, got, want)
		}
	}
	assertPage(t, "hydrated offline", false, "claude", false)
	old := openCapabilityDaemon(t, app, machine, agents)
	assertPage(t, "legacy hello", true, "claude", true)
	assertPage(t, "unverified vendor", true, "qwen-code", false)
	assertPage(t, "missing conversation", true, "opencode", false)
	update := mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: agents})
	mcpCheck.True(t, dispatchDaemonFixtureFrame(t, app, machine, old, update))
	assertPage(t, "legacy re-probe", true, "claude", true)
	newConn := openCapabilityDaemon(t, app, machine, agents, wire.CapConvPageV1)
	assertPage(t, "new hello omits feature", true, "claude", false)
	assertPage(t, "new hello reports feature", true, "codex", true)
	mcpCheck.False(t, dispatchDaemonFixtureFrame(t, app, machine, old, update))
	assertPage(t, "retired connection", true, "claude", false)
	mcpCheck.True(t, dispatchDaemonFixtureFrame(t, app, machine, newConn, update))
	assertPage(t, "new re-probe", true, "claude", false)
	newConn.close()
	waitFor(t, func() bool {
		m, ok := app.registry.Get(machine)
		return ok && !m.Online
	}, "current connection becomes offline")
	openCapabilityDaemon(t, app, machine, agents)
	assertPage(t, "legacy reconnect", true, "claude", true)
	if converted := agentInfosFromWire(agents, true); !slices.Contains(converted[0].Conversation.Features, page) || legacyFeatures[:2][1] != "" {
		t.Fatal("legacy projection must clone the features before appending")
	}
}

// slowWaitsRepo makes the first wait-table read of one session take delay,
// standing in for that session's slow database I/O.
type slowWaitsRepo struct {
	SessionRepo
	slow    string
	delay   time.Duration
	calls   atomic.Int32
	entered chan struct{}
}

func (r *slowWaitsRepo) LoadSessionWaits(sid string) ([]sessionWait, error) {
	if sid == r.slow && r.calls.Add(1) == 1 {
		close(r.entered)
		time.Sleep(r.delay)
	}
	return r.SessionRepo.LoadSessionWaits(sid)
}

// C6: one session's slow relay handling must not delay another session's
// snapshot reply on the same machine, and its own frames keep their order.
func TestConvFramesForOneSessionDoNotBlockOtherSessions(t *testing.T) {
	// A and B hash to different stripes of the 64-way question input lock and
	// the session write lock (both FNV-1a): a stripe collision would make B wait
	// for A through that lock and hide the shared lock this test pins down.
	const actor, machine, slowSID, fastSID = "u-conv-ingress", "m-conv-ingress", "s-ingress-a", "s-ingress-b"
	app := newTestApp()
	dc := seedOwnedMachine(app, actor, machine, slowSID)
	// The first resync request for session A fails to send; the lane keeps the gap and asks again.
	var resyncs atomic.Int32
	resent := make(chan struct{}, 1)
	prepare := app.hub.prepareDaemonFrame
	app.hub.prepareDaemonFrame = func(m string, f wire.Frame) (wire.Frame, error) {
		var r wire.ConvSnapshotRequest
		if f.Type == wire.TypeConvSnapshotRequest && f.Decode(&r) == nil && r.SessionID == slowSID && r.RequestID == "" {
			if resyncs.Add(1) == 1 {
				return f, errors.New("send failed")
			}
			select {
			case resent <- struct{}{}:
			default:
			}
		}
		if prepare != nil {
			return prepare(m, f)
		}
		return f, nil
	}
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: fastSID, MachineID: machine, Agent: "claude", Vendor: "claude-code", Workspace: "~/work",
	})
	if app.questionInputLock(slowSID) == app.questionInputLock(fastSID) || app.sessions.sessionWriteLock(slowSID) == app.sessions.sessionWriteLock(fastSID) {
		t.Fatal("fixture session IDs share a lock stripe")
	}
	repo := &slowWaitsRepo{SessionRepo: app.sessions.repo, slow: slowSID, delay: 2 * time.Second, entered: make(chan struct{})}
	app.sessions.repo = repo
	web := fakeWebConn(actor, false)
	web.setConvWatch([]string{slowSID})
	app.hub.addWeb(web)
	t.Cleanup(func() { app.hub.removeWeb(web) })

	encode := func(f wire.Frame) []byte {
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	var slowFrames [][]byte
	for i := 1; i <= 3; i++ {
		item := wire.ConvItem{ID: fmt.Sprintf("a-%d", i), Seq: int64(i), Kind: wire.ConvKindText}
		slowFrames = append(slowFrames, encode(mustFrame(t, wire.TypeConvEvent, wire.ConvDelta{SessionID: slowSID, Epoch: "e-a", Rev: int64(i), Op: "upsert", Item: &item})))
	}
	// The read loop is a single goroutine: frames arrive one after another.
	go func() {
		for _, raw := range slowFrames {
			app.dispatchCurrentDaemonMessage(machine, dc, websocket.TextMessage, raw)
		}
	}()
	select {
	case <-repo.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow session frame never reached the wait table")
	}
	// While the lane is busy, every part of a multi-part waits snapshot stays queued: a later part must not replace an earlier one.
	for part := 1; part <= 2; part++ {
		app.dispatchCurrentDaemonMessage(machine, dc, websocket.TextMessage, encode(mustFrame(t, wire.TypeSessionWaits, wire.SessionWaits{
			SessionID: slowSID, Epoch: "w-a", Rev: 1, SnapshotID: "snap-a", Part: part, Parts: 2, Items: []wire.ConvItem{}})))
	}
	app.convIngress.mu.Lock()
	queuedParts := 0
	if lane := app.convIngress.lanes[slowSID]; lane != nil {
		for i := 0; i < lane.count; i++ {
			if lane.frames[(lane.head+i)%convIngressCapacity].Type == wire.TypeSessionWaits {
				queuedParts++
			}
		}
	}
	app.convIngress.mu.Unlock()
	if queuedParts != 2 {
		t.Fatalf("busy lane kept %d of 2 snapshot parts", queuedParts)
	}

	daemonRequest := func(session string) (sent wire.ConvSnapshotRequest) {
		select {
		case msg := <-dc.send:
			if msg.json.Type != wire.TypeConvSnapshotRequest || msg.json.Decode(&sent) != nil || sent.SessionID != session {
				t.Fatalf("missing daemon request: %+v", msg.json)
			}
		case <-time.After(time.Second):
			t.Fatal("missing daemon request")
		}
		return sent
	}
	waiter := newMCPConvWaiter(actor)
	request := wire.ConvSnapshotRequest{SessionID: fastSID, RequestID: "fast", Limit: 60}
	app.requestConversationSnapshot(t.Context(), machine, waiter, request)
	sent := daemonRequest(fastSID)
	reply := encode(mustFrame(t, wire.TypeConvSnapshot, wire.ConvSnapshot{
		SessionID: fastSID, RequestID: sent.RequestID, Epoch: "e-b", Rev: 1,
		Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{{ID: "b-1", Seq: 1, Kind: wire.ConvKindText}},
	}))
	start := time.Now()
	go app.dispatchCurrentDaemonMessage(machine, dc, websocket.TextMessage, reply)
	select {
	case frame := <-waiter.ch:
		var snapshot wire.ConvSnapshot
		if frame.Type != wire.TypeConvSnapshot || frame.Decode(&snapshot) != nil || snapshot.RequestID != request.RequestID {
			t.Fatalf("unexpected snapshot reply: %+v", frame)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatalf("session B snapshot blocked behind session A for more than 300ms")
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("session B snapshot took %v", elapsed)
	}
	// A reply queued in time behind session A's busy lane but dequeued after its
	// request expired still answers the waiter with an explicit busy denial.
	lateWaiter := newMCPConvWaiter(actor)
	lateRequest := wire.ConvSnapshotRequest{SessionID: slowSID, RequestID: "late", Limit: 60}
	app.requestConversationSnapshot(t.Context(), machine, lateWaiter, lateRequest)
	lateSent := daemonRequest(slowSID)
	app.dispatchCurrentDaemonMessage(machine, dc, websocket.TextMessage, encode(mustFrame(t, wire.TypeConvSnapshot, wire.ConvSnapshot{
		SessionID: slowSID, RequestID: lateSent.RequestID, Epoch: "e-a", Rev: 3, Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{},
	})))
	app.convRequests.mu.Lock()
	if flight := app.convRequests.pending[convFlightKey(lateRequest)]; flight != nil {
		flight.deadline = time.Now().Add(-time.Second)
	}
	app.convRequests.mu.Unlock()
	select {
	case frame := <-lateWaiter.ch:
		var denied wire.ConvSnapshotDenied
		if frame.Type != wire.TypeConvSnapshotDenied || frame.Decode(&denied) != nil || denied.Reason != wire.ConvSnapshotDeniedBusy {
			t.Fatalf("expired queued snapshot reply: %+v", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expired queued snapshot reply left its waiter without an answer")
	}
	select {
	case <-resent:
	case <-time.After(5 * time.Second):
		t.Fatalf("a resync request that failed to send was not sent again (%d attempts)", resyncs.Load())
	}

	var got []string
	deadline := time.After(5 * time.Second)
	for len(got) < 3 {
		select {
		case msg := <-web.send:
			if msg.json.Type != wire.TypeConvEvent {
				continue
			}
			var delta wire.ConvDelta
			if msg.json.Decode(&delta) != nil || delta.SessionID != slowSID || delta.Item == nil {
				t.Fatalf("unexpected conversation event: %+v", msg.json)
			}
			got = append(got, delta.Item.ID)
		case <-deadline:
			t.Fatalf("session A broadcasts = %v, want 3 frames", got)
		}
	}
	mcpCheck.Equal(t, []string{"a-1", "a-2", "a-3"}, got)
}

type ingressSessionWrites struct {
	SessionRepo
	writes chan bool
}

func (r ingressSessionWrites) SaveSession(s Session) error {
	err := r.SessionRepo.SaveSession(s)
	r.writes <- s.Blocked
	return err
}

func ingressTestSocket(t *testing.T, a *App, machine string, reliable bool) (*websocket.Conn, *wsConn, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	accepted := make(chan *wsConn, 1)
	left := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conn := newWSConn(ws, a.log)
		conn.termDeliverCap = true
		conn.prepareRead()
		if reliable {
			conn.eventAckCap = true
			conn.reliableQ = make(chan reliableIngressItem, 1)
			conn.reliableQ <- reliableIngressItem{}
		}
		a.hub.addDaemon(machine, conn)
		accepted <- conn
		a.daemonReadLoop(machine, conn)
		a.cleanupDaemonDisconnect(machine, conn)
		close(left)
	}))
	t.Cleanup(server.Close)
	socket, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	mcpCheck.NoError(t, err)
	conn := <-accepted
	pong := make(chan struct{}, 1)
	socket.SetPongHandler(func(string) error { pong <- struct{}{}; return nil })
	startDaemonFrameLog(socket)
	t.Cleanup(func() {
		conn.close()
		_ = socket.Close()
		srvTestWait(t, left, 3*time.Second, "daemon socket handler did not finish")
	})
	return socket, conn, pong, left
}

func ingressExpectFrame(t *testing.T, web *wsConn, kind wire.Type, failure string) {
	t.Helper()
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case out := <-web.send:
			if out.json.Type == kind {
				return
			}
		case <-timer.C:
			t.Fatal(failure)
		}
	}
}

func TestDaemonSlowFrameDoesNotBlockReplies(t *testing.T) {
	const machine, sid = "M1", "s-ingress"
	install := mustFrame(t, wire.TypeAgentInstallResult, wire.AgentInstallResult{Agent: "claude-code"})
	file := mustFrame(t, wire.TypeFileTreeResponse, wire.FileTreeResponse{ReqID: "fast", Root: "/work"})
	t.Run("audit", func(t *testing.T) {
		a := newTestApp()
		dc, _ := runningTurn(t, a, sid, "claude-code")
		delivery, frames := sendAndReady(t, a, dc, sid, "d1", "interject")
		mcpCheck.Len(t, frames, 1)
		writes := make(chan bool, 32)
		a.sessions.repo = ingressSessionWrites{SessionRepo: a.sessions.repo, writes: writes}
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		offline := make(chan bool, 1)
		a.afterDaemonOfflineCheck = func() {
			m, _ := a.registry.Get(machine)
			offline <- slices.Contains(m.FsAuthPending, "/final")
		}
		a.audit = ingressAuditFixture{AuditSink: a.audit, log: func(entry AuditEntry) {
			if entry.Kind == AuditAgentsInstall {
				close(entered)
				<-resume
			}
		}}
		web := fakeWebConn("alice", false)
		a.hub.addWeb(web)
		socket, conn, pong, left := ingressTestSocket(t, a, machine, false)
		a.handleWebCommandCtx("alice", "", "", web, mustFrame(t, "conv.snapshot.request", wire.ConvSnapshotRequest{SessionID: sid, RequestID: "reply"}))
		req := decodeConvTestRequest(t, nextConvTestFrame(t, conn, "conv.snapshot.request"))
		writeDaemonFrame(t, socket, install)
		srvTestWait(t, entered, time.Second, "daemon install audit did not block")
		last, _ := a.registry.Get(machine)
		writeDaemonFrame(t, socket, mustFrame(t, "test.unhandled", struct{}{}))
		mcpCheck.NoError(t, socket.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)))
		srvTestWait(t, pong, 300*time.Millisecond, "daemon read loop stopped while main ingress was blocked")
		current, _ := a.registry.Get(machine)
		if !current.LastSeen.After(last.LastSeen) {
			t.Fatal("registry.Touch stalled behind the main ingress frame")
		}

		writeDaemonFrame(t, socket, mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{
			SessionID: sid, DeliveryID: daemonDeliveryID(delivery), Outcome: wire.DeliverFailed, Generation: frames[0].Generation, Reason: "paste_failed",
		}))
		writeDaemonFrame(t, socket, file)
		writeDaemonFrame(t, socket, mustFrame(t, wire.TypeConvSnapshot, wire.ConvSnapshot{SessionID: sid, RequestID: req.RequestID}))
		ingressExpectFrame(t, web, wire.TypeFileTreeResponse, "file tree reply waited for the main ingress frame")
		ingressExpectFrame(t, web, wire.TypeConvSnapshot, "requested conversation snapshot waited for the main ingress frame")
		checkReceipt := func() bool {
			row, _ := a.deliveries.lookup(t.Context(), "alice", sid, delivery.DeliveryID)
			return row.Outcome == wire.DeliverFailed
		}
		<-time.After(100 * time.Millisecond)
		if checkReceipt() {
			t.Fatal("term.delivered bypassed the main ingress frame")
		}

		for _, blocked := range []bool{true, false} {
			writeDaemonFrame(t, socket, mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: sid, Blocked: blocked, Tool: "Bash"}))
		}
		writeDaemonFrame(t, socket, mustFrame(t, wire.TypeFsAuthUpdated, wire.FsAuthUpdated{Pending: []string{"/final"}}))
		mcpCheck.NoError(t, socket.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)))
		srvTestWait(t, pong, 300*time.Millisecond, "read loop did not accept the last main ingress frame")
		conn.close()
		release()
		srvTestWait(t, left, time.Second, "daemon did not drain main ingress before disconnect")
		if !<-offline {
			t.Fatal("last main ingress frame was missing at disconnect cleanup")
		}
		if session, _ := a.sessions.Get(sid); session.Blocked || len(writes) < 2 || !<-writes || <-writes {
			t.Fatal("main ingress did not persist blocked then unblocked in order")
		}
		srvTestEventually(t, checkReceipt, 300*time.Millisecond, "term.delivered did not take effect after releasing main ingress")
	})

	t.Run("broadcast", func(t *testing.T) {
		a := newTestApp()
		seedOwnedMachine(a, "alice", machine, "")
		web := fakeWebConn("alice", false)
		a.hub.addWeb(web)
		web.fleetSendMu.Lock()
		defer web.fleetSendMu.Unlock()
		audited := make(chan struct{})
		a.audit = ingressAuditFixture{AuditSink: a.audit, log: func(entry AuditEntry) {
			if entry.Kind == AuditAgentsInstall {
				close(audited)
			}
		}}
		socket, _, _, _ := ingressTestSocket(t, a, machine, false)
		writeDaemonFrame(t, socket, mustFrame(t, wire.TypeFsAuthUpdated, wire.FsAuthUpdated{Pending: []string{"/fixture"}}))
		writeDaemonFrame(t, socket, install)
		srvTestWait(t, audited, 300*time.Millisecond, "main ingress waited for the fleet broadcast flush")
		writeDaemonFrame(t, socket, file)
		ingressExpectFrame(t, web, wire.TypeFileTreeResponse, "file tree reply waited for the fleet broadcast")
	})

	t.Run("reliable queue", func(t *testing.T) {
		a := newTestApp()
		seedOwnedMachine(a, "alice", machine, "")
		web := fakeWebConn("alice", false)
		a.hub.addWeb(web)
		socket, _, _, _ := ingressTestSocket(t, a, machine, true)
		reliable := mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: sid, Blocked: true})
		reliable.DeliveryID, reliable.SessionSeq = "reliable", 1
		writeDaemonFrame(t, socket, reliable)
		writeDaemonFrame(t, socket, file)
		ingressExpectFrame(t, web, wire.TypeFileTreeResponse, "file tree reply waited for the full reliable queue")
	})

	t.Run("reconnect", func(t *testing.T) {
		a := newTestApp()
		const owner, M1, M2 = "userA", "M1", "M2"
		seedOwnedMachine(a, owner, M1, "")
		seedOwnedMachine(a, owner, M2, "")
		entered, resume := make(chan struct{}), make(chan struct{})
		releaseAudit := sync.OnceFunc(func() { close(resume) })
		defer releaseAudit()
		var blockOnce sync.Once
		a.audit = ingressAuditFixture{AuditSink: a.audit, log: func(entry AuditEntry) {
			if entry.Kind == AuditAgentsInstall {
				blockOnce.Do(func() {
					close(entered)
					<-resume
				})
			}
		}}
		helloFrame := func(machine, host string) wire.Frame {
			return mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Hostname: host, Version: "v0.51.0"})
		}
		conn1 := openDaemonWS(t, a, M1)
		frames1 := startDaemonFrameLog(conn1)
		writeDaemonFrame(t, conn1, helloFrame(M1, "host-M1-first"))
		frames1.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 3*time.Second)
		writeDaemonFrame(t, conn1, install)
		srvTestWait(t, entered, 3*time.Second, "daemon install audit did not block")
		c1, ok := a.hub.DaemonConn(M1)
		if !ok || c1 == nil {
			t.Fatal("M1 has no registered connection")
		}

		oldWait, oldHook := daemonAdmissionGateWait, admissionGateWaitHook
		daemonAdmissionGateWait = 2 * time.Second
		waitingM1 := make(chan struct{})
		var waitOnce sync.Once
		admissionGateWaitHook = func(machine string) {
			if machine == M1 {
				waitOnce.Do(func() { close(waitingM1) })
			}
		}
		t.Cleanup(func() {
			daemonAdmissionGateWait, admissionGateWaitHook = oldWait, oldHook
		})
		conn2 := openDaemonWS(t, a, M1)
		conn2Ack, conn2Closed := make(chan struct{}, 1), make(chan struct{}, 1)
		go func() {
			for {
				var f wire.Frame
				if err := conn2.ReadJSON(&f); err != nil {
					select {
					case conn2Closed <- struct{}{}:
					default:
					}
					return
				}
				if f.Type == wire.TypeHelloAck {
					select {
					case conn2Ack <- struct{}{}:
					default:
					}
				}
			}
		}()
		writeDaemonFrame(t, conn2, helloFrame(M1, "host-M1-second"))
		srvTestWait(t, waitingM1, 3*time.Second, "M1 second connection did not wait for the gate")

		connM2 := openDaemonWS(t, a, M2)
		framesM2 := startDaemonFrameLog(connM2)
		writeDaemonFrame(t, connM2, helloFrame(M2, "host-M2-first"))
		framesM2.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 3*time.Second)
		select {
		case <-conn2Ack:
			t.Fatal("M1 second connection received hello.ack while waiting for the gate")
		case <-conn2Closed:
			t.Fatal("M1 second connection was closed before M2 was admitted")
		default:
		}
		select {
		case <-conn2Closed:
		case <-time.After(4 * time.Second):
			t.Fatal("rejected M1 connection was not closed")
		}
		select {
		case <-conn2Ack:
			t.Fatal("rejected M1 connection received hello.ack")
		default:
		}
		if cur, ok := a.hub.DaemonConn(M1); !ok || cur != c1 {
			t.Fatal("rejected M1 connection replaced the current connection")
		}
		if m, ok := a.registry.Get(M1); !ok || !m.Online {
			t.Fatal("M1 went offline after rejecting its second connection")
		}

		p := a.agentKeyPeerFor(M1, owner, c1, wire.Hello{})
		peerFrame := wire.Frame{Type: "test.reconnect.peer", Payload: json.RawMessage(`{"ok":true}`)}
		sentCh := make(chan bool, 1)
		go func() {
			var sent bool
			a.Identity().WithIdentityLock(func() { sent = p.Send(peerFrame) })
			sentCh <- sent
		}()
		select {
		case sent := <-sentCh:
			if !sent {
				t.Fatal("AgentKeyPeer.Send returned false while the gate was held")
			}
		case <-time.After(300 * time.Millisecond):
			t.Fatal("AgentKeyPeer.Send waited for the machine gate while identityMu was held")
		}
		frames1.wait(t, func(f wire.Frame) bool { return f.Type == peerFrame.Type }, 2*time.Second)

		releaseAudit()
		conn3 := openDaemonWS(t, a, M1)
		frames3 := startDaemonFrameLog(conn3)
		writeDaemonFrame(t, conn3, helloFrame(M1, "host-M1-third"))
		frames3.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 4*time.Second)
		srvTestEventually(t, func() bool {
			current, ok := a.hub.DaemonConn(M1)
			if !ok || current == c1 {
				return false
			}
			m, ok := a.registry.Get(M1)
			return ok && m.Hostname == "host-M1-third"
		}, 2*time.Second, "third M1 connection did not replace the first")
	})
}
