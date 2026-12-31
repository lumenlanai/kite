package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 设计 A：ActiveSessions 判活跃（字节窗口 / shell 硬阻断 / await-input） ────────────────

// fakeAwaitSession 自报停在 await-input 态（原生 permission / 菜单提示），字节静默但在等用户。
type fakeAwaitSession struct {
	fakeSession
	awaiting bool
}

func (s *fakeAwaitSession) awaitingInput() bool { return s.awaiting }

var _ awaitInputProbe = (*fakeAwaitSession)(nil)

type fakeEndedSession struct {
	fakeSession
	ended bool
}

func (s *fakeEndedSession) runtimeEnded() bool { return s.ended }

var _ runtimeEndedProbe = (*fakeEndedSession)(nil)

//go:noinline
func waitOnDiagTestMutex(mu *sync.Mutex, started chan<- struct{}, sentinel string) {
	close(started)
	mu.Lock()
	runtime.KeepAlive(sentinel)
	mu.Unlock()
}

func TestStallWatchdogDumpsSanitizedStacksOnce(t *testing.T) {
	const sentinel = "diagnostic-fixture-stack-marker"
	var mu sync.Mutex
	mu.Lock()
	locked := make(chan struct{})
	go waitOnDiagTestMutex(&mu, locked, sentinel)
	<-locked
	defer mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, waiters := daemonStacks(64 << 10)
		var found bool
		for _, waiter := range waiters {
			found = found || strings.Contains(waiter.At, "waitOnDiagTestMutex")
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mutex waiter missing from stack summary")
		}
		time.Sleep(10 * time.Millisecond)
	}

	now := time.Now()
	l := &RelayLink{cfg: &Config{Heartbeat: 20 * time.Second}, log: zap.NewNop()}
	state := &linkDiagState{since: now.Add(-time.Minute)}
	l.diagLink.Store(state)
	var log bytes.Buffer
	w := &stallWatchdog{link: l, now: func() time.Time { return now }, out: &log}
	w.tick()
	if log.Len() > 64<<10 {
		t.Fatal("watchdog exceeded its output limit")
	}
	var stacks strings.Builder
	for _, line := range bytes.Split(bytes.TrimSpace(log.Bytes()), []byte{'\n'}) {
		if len(line) > 4000 {
			t.Fatal("watchdog log line exceeded its limit")
		}
		var part stallLine
		if err := json.Unmarshal(line, &part); err != nil {
			t.Fatal(err)
		}
		stacks.WriteString(part.Stacks)
	}
	first := stacks.String()
	if !strings.Contains(first, "goroutine") || !strings.Contains(first, "waitOnDiagTestMutex") {
		t.Fatal("watchdog did not include the sanitized call stack")
	}
	if strings.Contains(first, "(0x") || strings.Contains(first, sentinel) {
		t.Fatal("watchdog included a stack argument")
	}
	l.diagLink.Store(nil)
	w.tick()
	l.diagLink.Store(state)
	now = now.Add(time.Minute)
	log.Reset()
	w.tick()
	if !strings.Contains(log.String(), `"trigger":"heartbeat"`) || strings.Contains(log.String(), `"stacks"`) {
		t.Fatal("a second episode within ten minutes did not produce only a summary")
	}
	home := t.TempDir()
	t.Setenv("KITE_DAEMON_STALL_WATCHDOG", "0")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startStallWatchdog(ctx, l, l.log)
	startDiagTrigger(ctx, l)
	d := activeDaemonDiag.Load()
	if d == nil {
		t.Fatal("diagnostic service not started")
	}
	inWrite, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	writeDiag := func(path string, file daemonDiagFile) error {
		close(inWrite)
		<-resume
		return writeDaemonDiag(path, file)
	}
	d.writeOverride.Store(&writeDiag)
	if err := os.MkdirAll(d.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.dir, "request"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("trigger file did not generate diagnostics with watchdog disabled")
	}

	mcp := newMCPServer(l, l.log)
	call := func() (rpcResponse, []byte) {
		t.Helper()
		raw, ok := mcp.handleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kite_diagnose_daemon","arguments":{}}}`))
		if !ok {
			t.Fatal("diagnostic tool did not reply")
		}
		var reply rpcResponse
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		result, ok := reply.Result.(map[string]any)
		if !ok || result["isError"] == true {
			t.Fatalf("diagnostic tool error: %s", raw)
		}
		return reply, raw
	}
	var path string
	for i := 0; i < 2; i++ {
		reply, raw := call()
		summary, ok := reply.Result.(map[string]any)["structuredContent"].(map[string]any)
		if !ok || summary["accepted"] != true {
			t.Fatalf("expected accepted diagnostic: %s", raw)
		}
		got, _ := summary["path"].(string)
		if got == "" || i > 0 && got != path {
			t.Fatal("concurrent diagnosis did not reuse the same path")
		}
		path = got
	}
	release()
	deadline = time.Now().Add(2 * time.Second)
	for d.current.Load().result.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("diagnostic generation did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > 1<<20 || runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Fatalf("diagnostic size or permissions out of bounds: %d %v", fi.Size(), fi.Mode())
	}
	files, err := filepath.Glob(filepath.Join(d.dir, "daemon-diag-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("created %d diagnostics: %v", len(files), err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved daemonDiagFile
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Outbox.Available || saved.Conv.Available || saved.Growth.Available {
		t.Fatal("a signal without a registration was reported as available")
	}
	if bytes.Contains(raw, []byte(sentinel)) || strings.Contains(saved.Stacks, "(0x") {
		t.Fatal("diagnostic file exposed stack arguments")
	}
	found := false
	for _, waiter := range saved.Waiters {
		found = found || strings.Contains(waiter.At, "waitOnDiagTestMutex")
	}
	if !found {
		t.Fatal("diagnostic file omitted the mutex waiter")
	}
	_, reply := call()
	if !bytes.Contains(reply, []byte(`"memory"`)) || bytes.Contains(reply, []byte(`"stacks"`)) {
		t.Fatal("MCP did not return the numeric summary without stacks")
	}
}

func TestHeartbeatAndPingFlowWhileSupervisorAndOutboxBusy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	connected := make(chan *websocket.Conn, 2)
	handshake := make(chan string, 1)
	var heartbeats, pings, conns atomic.Int64
	started, outputs := make(chan wire.Frame, 1), make(chan wire.Frame, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		defaultPing := ws.PingHandler()
		ws.SetPingHandler(func(data string) error {
			pings.Add(1)
			return defaultPing(data)
		})
		var hello wire.Frame
		if err := ws.ReadJSON(&hello); err != nil {
			t.Error(err)
			return
		}
		if conns.Add(1) == 2 {
			// Reconnect while a commit is stuck: before hello.ack the new link must already
			// answer pings and send heartbeats.
			ponged, beats := false, 0
			ws.SetPongHandler(func(string) error { ponged = true; return nil })
			_ = ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			_ = ws.SetReadDeadline(time.Now().Add(time.Second))
			for !ponged || beats < 2 {
				var frame wire.Frame
				if err := ws.ReadJSON(&frame); err != nil {
					handshake <- fmt.Sprintf("handshake stalled: pong=%v heartbeats=%d: %v", ponged, beats, err)
					return
				}
				if frame.Type == wire.TypeHeartbeat {
					beats++
				}
			}
			_ = ws.SetReadDeadline(time.Time{})
			handshake <- ""
		}
		ack, _ := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, Caps: []string{wire.CapDaemonEventAck, wire.CapDaemonRestartReceipts}})
		if err := ws.WriteJSON(ack); err != nil {
			t.Error(err)
			return
		}
		connected <- ws
		for {
			var frame wire.Frame
			if err := ws.ReadJSON(&frame); err != nil {
				return
			}
			switch frame.Type {
			case wire.TypeHeartbeat:
				heartbeats.Add(1)
			case wire.TypeSessionStarted:
				started <- frame
			case wire.TypeTermOutput:
				outputs <- frame
			}
		}
	}))
	defer server.Close()
	link := NewRelayLink(ctx, &Config{MachineID: "liveness-fixture", RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"), Workspace: dir, Heartbeat: 50 * time.Millisecond}, zap.NewNop())
	box := link.currentEventOutbox()
	if box == nil {
		t.Fatal("outbox failed to open")
	}
	persisting, allowDisk := make(chan struct{}), make(chan struct{})
	var firstWrite sync.Once
	box.persist = func(state eventOutboxDisk) error {
		firstWrite.Do(func() { close(persisting); <-allowDisk })
		return box.persistAtomic(state)
	}
	releaseDisk := sync.OnceFunc(func() { close(allowDisk) })
	defer releaseDisk()
	linkDone := make(chan error, 1)
	go func() { linkDone <- link.ConnectOnce(ctx) }()
	defer func() {
		cancel()
		releaseDisk()
		select {
		case <-linkDone:
		case <-time.After(3 * time.Second):
			t.Error("link did not stop")
		}
	}()
	var first *websocket.Conn
	select {
	case first = <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("connection did not send hello")
	}
	link.sup.mu.Lock()
	unlockSupervisor := sync.OnceFunc(link.sup.mu.Unlock)
	defer unlockSupervisor()
	reserved, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: "fixture-start", RunID: "fixture-run"})
	// Only an accepted start may announce the session as registered.
	registered := make(chan string, 4)
	link.sup.mcpIdentities = newMCPIdentityRegistry()
	link.sup.mcpIdentities.onRegistered = func(sessionID string) { registered <- sessionID }
	reservation := make(chan error, 1)
	go func() { reservation <- link.reserveAndAwaitSessionStartedWithTimeout(ctx, reserved, 2*time.Second) }()
	select {
	case <-persisting:
	case <-time.After(3 * time.Second):
		t.Fatal("reservation did not enter persistence")
	}
	initialHeartbeat, initialPing := heartbeats.Load(), pings.Load()
	for deadline := time.Now().Add(time.Second); heartbeats.Load()-initialHeartbeat < 3 || pings.Load()-initialPing < 3; {
		if time.Now().After(deadline) {
			t.Fatalf("slow reservation blocked heartbeat: %d heartbeats, %d pings", heartbeats.Load()-initialHeartbeat, pings.Load()-initialPing)
		}
		time.Sleep(5 * time.Millisecond)
	}
	unlockSupervisor()
	// A restart transition stuck behind the same slow commit holds restartMu; the reconnect
	// hello below must not wait for it.
	restartCmd, _ := wire.NewFrame(wire.TypeDaemonRestart, wire.DaemonRestart{RequestID: "fixture-restart", Mode: "cancel", SessionIDs: []string{}})
	if err := first.WriteJSON(restartCmd); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); link.restartMu.TryLock(); {
		link.restartMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("restart command did not reach its durable commit")
		}
		time.Sleep(5 * time.Millisecond) // poll-ok: wait until the restart handler holds its lock
	}
	_ = first.Close()
	select {
	case <-linkDone:
	case <-time.After(3 * time.Second):
		t.Fatal("first connection did not end")
	}
	go func() { linkDone <- link.ConnectOnce(ctx) }()
	select {
	case failure := <-handshake:
		if failure != "" {
			t.Fatal(failure)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconnect did not send hello during the slow commit")
	}
	second := <-connected
	select {
	case <-started:
		t.Fatal("reservation escaped before durability")
	default:
	}
	releaseDisk()
	unlockSupervisor()
	var frame wire.Frame
	select {
	case frame = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("durable start was not published")
	}
	// A successor ordinary frame of the same session must not overtake the start ACK.
	output, _ := wire.NewFrame(wire.TypeTermOutput, map[string]string{"sessionId": "fixture-start", "data": "after-start"})
	if link.enqueueOrdinaryJSON(output) != 1 {
		t.Fatal("ordinary frame was not queued")
	}
	select {
	case <-outputs:
		t.Fatal("ordinary frame was sent before the session.started ACK")
	case <-time.After(300 * time.Millisecond):
	}
	accepted := true
	ack, _ := wire.NewFrame(wire.TypeDaemonEventAck, wire.DaemonEventAck{DeliveryID: frame.DeliveryID, Accepted: &accepted})
	if err := second.WriteJSON(ack); err != nil {
		t.Fatal(err)
	}
	if err := <-reservation; err != nil {
		t.Fatalf("start barrier after ACK: %v", err)
	}
	if len(registered) != 1 || <-registered != "fixture-start" {
		t.Fatal("accepted start was not announced as registered")
	}
	select {
	case <-outputs:
	case <-time.After(3 * time.Second):
		t.Fatal("held ordinary frame was not sent after the ACK")
	}
	// A rejected start drops the frames held for it instead of sending them.
	rejectedStart, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: "fixture-rejected", RunID: "fixture-run"})
	go func() {
		reservation <- link.reserveAndAwaitSessionStartedWithTimeout(ctx, rejectedStart, 2*time.Second)
	}()
	rejected := <-started
	rejectedOutput, _ := wire.NewFrame(wire.TypeTermOutput, map[string]string{"sessionId": "fixture-rejected", "data": "held"})
	if link.enqueueOrdinaryJSON(rejectedOutput) != 1 {
		t.Fatal("ordinary frame was not queued")
	}
	time.Sleep(200 * time.Millisecond) // poll-ok: let the write pump take the frame into its hold
	refused := false
	nack, _ := wire.NewFrame(wire.TypeDaemonEventAck, wire.DaemonEventAck{DeliveryID: rejected.DeliveryID, Accepted: &refused})
	if err := second.WriteJSON(nack); err != nil {
		t.Fatal(err)
	}
	if err := <-reservation; err == nil {
		t.Fatal("rejected start reported success")
	}
	if len(registered) != 0 {
		t.Fatal("rejected start was announced as registered")
	}
	select {
	case <-outputs:
		t.Fatal("frame held for a rejected start was sent")
	case <-time.After(300 * time.Millisecond):
	}
	before, _ := os.Stat(box.path)
	if err := box.MarkStartCommitted(frame.DeliveryID); err != nil {
		t.Fatal(err)
	}
	// The commit is on disk, not only in the memory snapshot: the journal was rewritten.
	raw, err := os.ReadFile(box.path)
	after, _ := os.Stat(box.path)
	if err != nil || !bytes.Contains(raw, []byte(`"startCommitted":true`)) || before == nil || after == nil || !after.ModTime().After(before.ModTime()) {
		t.Fatalf("committed start not written to the journal: %v", err)
	}
	snapshot := box.diskSnapshot()
	starts, restartReceipt := 0, false
	for _, entry := range snapshot.Entries {
		if entry.SessionID == "fixture-start" && entry.StartCommitted {
			starts++
		}
		restartReceipt = restartReceipt || entry.Frame.Type == wire.TypeDaemonRestartResult
	}
	if starts != 1 || !restartReceipt {
		t.Fatalf("committed start or restart receipt missing from outbox: %+v", snapshot.Entries)
	}
	// Overflowing the hold reconnects; no frame overtakes the unconfirmed start.
	overflowStart, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: "fixture-overflow", RunID: "fixture-run"})
	go func() { _ = link.reserveAndAwaitSessionStartedWithTimeout(ctx, overflowStart, 2*time.Second) }()
	<-started
	overflowOutput, _ := wire.NewFrame(wire.TypeTermOutput, map[string]string{"sessionId": "fixture-overflow", "data": "held"})
	for queued := 0; queued <= linkSendBuffer; {
		switch link.enqueueOrdinaryJSON(overflowOutput) {
		case 1:
			queued++
		case 0:
			t.Fatalf("link dropped after %d held frames", queued)
		default:
			time.Sleep(time.Millisecond) // poll-ok: the write pump is draining the send queue
		}
	}
	select {
	case err := <-linkDone:
		linkDone <- err
	case <-outputs:
		t.Fatal("overflowing held frame overtook the start ACK")
	case <-time.After(3 * time.Second):
		t.Fatal("held-frame overflow did not reconnect")
	}
	box.Retire(nil)
	if _, err := box.Enqueue(reserved); err == nil {
		t.Fatal("retired outbox accepted a write")
	}
}
