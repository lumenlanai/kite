package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/internal/daemon"
	"github.com/lumenlanai/kite/wire"
)

// 真机用例整批找回（定）：自 清理前的 terminal_event_inbox_test.go 按声明抽回。

func TestMysqlTerminalInboxRoundTripAndConcurrentDedupe(t *testing.T) {
	dsn := mysqlDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pg, err := OpenMySQL(ctx, dsn, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	// Cleanup callbacks run after the test function returns. Keep the store
	// open until both halves of the replay identity have been removed.
	t.Cleanup(func() { pg.Close() })
	reset := func(ctx context.Context) {
		t.Helper()
		for _, table := range []string{"terminal_event_inbox", "terminal_event_tombstones", "terminal_inbox_watermarks"} {
			if _, err := pg.db.ExecContext(ctx, "TRUNCATE TABLE "+table); err != nil {
				t.Fatal(err)
			}
		}
	}
	reset(ctx)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		reset(cleanup)
	})
	repo := NewMysqlTerminalEventInbox(pg)
	now := time.Now().UTC().Truncate(time.Microsecond)
	frame := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "s1", Code: "ok"}, "d1", 1)
	event, err := newTerminalInboxEvent("M1", frame, now)
	if err != nil {
		t.Fatal(err)
	}
	const writers = 8
	results := make(chan terminalInboxPutResult, writers)
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, putErr := repo.Put(ctx, event)
			results <- result
			errs <- putErr
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	accepted, duplicate := 0, 0
	for putErr := range errs {
		if putErr != nil {
			t.Errorf("concurrent Put: %v", putErr)
		}
	}
	for result := range results {
		switch result {
		case terminalInboxAccepted:
			accepted++
		case terminalInboxDuplicate:
			duplicate++
		default:
			t.Errorf("unexpected concurrent result %v", result)
		}
	}
	if accepted != 1 || duplicate != writers-1 {
		t.Fatalf("accepted=%d duplicate=%d", accepted, duplicate)
	}
	seqConflictFrame := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "s1"}, "other", 1)
	seqConflict, _ := newTerminalInboxEvent("M1", seqConflictFrame, now)
	if got, err := repo.Put(ctx, seqConflict); err != nil || got != terminalInboxConflict {
		t.Fatalf("mysql sessionSeq conflict got=%v err=%v", got, err)
	}
	claimed, err := repo.ClaimReady(ctx, "worker-a", now.Add(time.Second), time.Second)
	if err != nil || claimed == nil || claimed.DeliveryID != "d1" {
		t.Fatalf("claim got=%+v err=%v", claimed, err)
	}
	if got, err := repo.ClaimReady(ctx, "worker-b", now.Add(1500*time.Millisecond), time.Second); err != nil || got != nil {
		t.Fatalf("unexpired lease should not be stolen: got=%+v err=%v", got, err)
	}
	recovered, err := repo.ClaimReady(ctx, "worker-b", now.Add(3*time.Second), time.Second)
	if err != nil || recovered == nil || recovered.DeliveryID != "d1" || recovered.Attempts != 2 {
		t.Fatalf("expired lease recovery got=%+v err=%v", recovered, err)
	}
	if err := repo.MarkApplied(ctx, "M1", "d1", "worker-b", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	var frameLength int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM terminal_event_inbox
		WHERE machine_id='M1' AND delivery_id='d1'`).Scan(&frameLength); err != nil || frameLength != 0 {
		t.Fatalf("applied MySQL inbox rows=%d err=%v", frameLength, err)
	}
	if got, err := repo.Put(ctx, event); err != nil || got != terminalInboxDuplicate {
		t.Fatalf("scrubbed MySQL ACK-loss replay=%v err=%v", got, err)
	}
	if pending, err := repo.PendingCount(ctx); err != nil || pending != 0 {
		t.Fatalf("pending=%d err=%v", pending, err)
	}
	// F-AGY3 R2：MySQL 与内存实现同一语义。seq1 未结掉时 started 等前驱；barrier 行过了
	// available_at 才归后台 worker。
	runtime := reliableFrame(t, wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: "s2",
		Options: wire.RuntimeOptions{Source: wire.RuntimeSourceSendNow, At: now}}, "s2-runtime", 1)
	started := reliableFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: "s2", MachineID: "M1"}, "s2-started", 2)
	for _, f := range []wire.Frame{runtime, started} {
		e, err := newTerminalInboxEvent("M1", f, now)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := repo.Put(ctx, e); err != nil || got != terminalInboxAccepted {
			t.Fatalf("put %s got=%v err=%v", f.DeliveryID, got, err)
		}
	}
	if claim, err := repo.ClaimDelivery(ctx, "M1", "s2-started", "barrier", now, time.Second); err != nil || claim.Claimed ||
		claim.Wait != terminalInboxWaitPredecessor || claim.BlockerSeq != 1 || claim.BlockerType != wire.TypeSessionRuntimeOptions {
		t.Fatalf("started behind pending seq1: claim=%+v err=%v", claim, err)
	}
	head, err := repo.ClaimReady(ctx, "worker-c", now, time.Second)
	if err != nil || head == nil || head.DeliveryID != "s2-runtime" {
		t.Fatalf("seq1 claim got=%+v err=%v", head, err)
	}
	if err := repo.MarkApplied(ctx, "M1", "s2-runtime", "worker-c", now); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.ClaimReady(ctx, "worker-c", now.Add(time.Second), time.Second); err != nil || got != nil {
		t.Fatalf("barrier claimed before available_at: got=%+v err=%v", got, err)
	}
	barrier, err := repo.ClaimReady(ctx, "worker-c", now.Add(terminalInboxBarrierBusyBudget+time.Second), time.Second)
	if err != nil || barrier == nil || barrier.DeliveryID != "s2-started" {
		t.Fatalf("barrier not claimed after available_at: got=%+v err=%v", barrier, err)
	}
	if err := repo.MarkApplied(ctx, "M1", "s2-started", "worker-c", now); err != nil {
		t.Fatal(err)
	}
	// A rejected started stays rejected after a later event raises the watermark past it.
	deadStarted := reliableFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: "s3", MachineID: "M1"}, "s3-started", 1)
	afterDead := reliableFrame(t, wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: "s3",
		Options: wire.RuntimeOptions{Source: wire.RuntimeSourceSendNow, At: now}}, "s3-runtime", 2)
	for i, f := range []wire.Frame{deadStarted, afterDead} {
		e, err := newTerminalInboxEvent("M1", f, now)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := repo.Put(ctx, e); err != nil || got != terminalInboxAccepted {
			t.Fatalf("put %s got=%v err=%v", f.DeliveryID, got, err)
		}
		if i > 0 {
			continue
		}
		if claim, err := repo.ClaimDelivery(ctx, "M1", "s3-started", "barrier", now, time.Second); err != nil || !claim.Claimed {
			t.Fatalf("claim s3-started: claim=%+v err=%v", claim, err)
		}
		if err := repo.MarkDead(ctx, "M1", "s3-started", "barrier", acknowledgedTerminalAdmissionDeadPrefix+"run_not_current", now); err != nil {
			t.Fatal(err)
		}
	}
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{TerminalInbox: repo})
	app.terminalInboxReady = true
	conn := openDaemonWS(t, app, "M1")
	writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{
		MachineID: "M1", Caps: []string{wire.CapDaemonEventAck, wire.CapSessionUsageAck},
	}))
	frames := startDaemonFrameLog(conn)
	frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 5*time.Second)
	usage := reliableFrame(t, wire.TypeSessionUsage, wire.SessionUsage{SessionID: "s1"}, "usage", 2)
	conflictingUsage := reliableFrame(t, wire.TypeSessionUsage, wire.SessionUsage{SessionID: "s1", ContextUsed: 1}, "usage", 2)
	for _, tc := range []struct {
		frame  wire.Frame
		reason string
	}{
		{usage, ""},
		{conflictingUsage, "delivery_conflict"},
		{reliableFrame(t, wire.TypeSessionUsage, wire.SessionUsage{}, "invalid-usage", 3), "delivery_conflict"},
		{reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{}, "invalid-done", 3), "delivery_conflict"},
		{deadStarted, "run_not_current"}, // replayed below the watermark: still the recorded rejection
		{usage, ""},                      // The same connection can still admit a reliable frame after the rejections.
	} {
		t.Logf("waiting for %s ACK for %s with reason %q", tc.frame.Type, tc.frame.DeliveryID, tc.reason)
		writeDaemonFrame(t, conn, tc.frame)
		var ack wire.DaemonEventAck
		frames.wait(t, func(f wire.Frame) bool {
			return f.Type == wire.TypeDaemonEventAck && f.Decode(&ack) == nil && ack.DeliveryID == tc.frame.DeliveryID
		}, 5*time.Second)
		if ack.Accepted == nil || ack.IsAccepted() != (tc.reason == "") || ack.Reason != tc.reason {
			t.Fatalf("%s ACK = %+v, want accepted=%v reason=%q", tc.frame.DeliveryID, ack, tc.reason == "", tc.reason)
		}
	}
}

func reliableFrame(t *testing.T, typ wire.Type, payload any, delivery string, sessionSeq int64) wire.Frame {
	t.Helper()
	frame := mustFrame(t, typ, payload)
	frame.DeliveryID = delivery
	frame.SessionSeq = sessionSeq
	return frame
}

func TestReliableACKRequiresNegotiatedDurableInbox(t *testing.T) {
	frame := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "s1"}, "d1", 1)
	if terminalEventAckNegotiated([]string{wire.CapDaemonEventAck}, newMemTerminalEventInbox()) {
		t.Fatal("no-DSN mem inbox must not negotiate ACK cap")
	}
	if terminalEventAckNegotiated(nil, newDurableMemTerminalInbox()) {
		t.Fatal("daemon without hello cap must not negotiate ACK")
	}
	if !terminalEventAckNegotiated([]string{wire.CapDaemonEventAck}, newDurableMemTerminalInbox()) {
		t.Fatal("both durable relay and daemon cap should negotiate ACK")
	}

	memCore, memLogs := observer.New(zap.WarnLevel)
	memApp := NewApp(&Config{}, zap.New(memCore))
	memConn := fakeDaemonConn()
	memConn.eventAckCap = true // 即便测试误置 conn，App durable 门仍应 fail closed。
	if memApp.acceptReliableTerminalFrame("M1", memConn, frame) {
		t.Fatal("memory inbox must never ACK")
	}
	if memLogs.FilterField(zap.String("closeReason", daemonCloseAckNotNegotiated)).Len() != 1 { // C-F1.4 ②
		t.Fatalf("closing without negotiated ACK must log closeReason: %+v", memLogs.All())
	}
	if _, ok := nextRouted(memConn); ok {
		t.Fatal("memory inbox must not enqueue daemon.event.ack")
	}

	durable := newDurableMemTerminalInbox()
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{TerminalInbox: durable})
	_ = seedOwnedMachine(app, "owner", "M1", "s1")
	app.terminalInboxReady = true
	conn := fakeDaemonConn()
	if app.acceptReliableTerminalFrame("M1", conn, frame) {
		t.Fatal("daemon hello did not negotiate cap; must not ACK")
	}

	conn = fakeDaemonConn()
	conn.eventAckCap = true
	app.hub.addDaemon("M1", conn)
	if !app.acceptReliableTerminalFrame("M1", conn, frame) {
		t.Fatal("negotiated durable inbox should ACK accepted event")
	}
	ack, ok := nextRouted(conn)
	if !ok || ack.Type != wire.TypeDaemonEventAck {
		t.Fatalf("expected daemon.event.ack, got %+v ok=%v", ack, ok)
	}
	var payload wire.DaemonEventAck
	if err := ack.Decode(&payload); err != nil || payload.DeliveryID != "d1" ||
		payload.Accepted == nil || !payload.IsAccepted() {
		t.Fatalf("bad ack payload: %+v err=%v", payload, err)
	}
	// 同摘要重投必须再次 ACK，不新增 pending。
	if !app.acceptReliableTerminalFrame("M1", conn, frame) {
		t.Fatal("duplicate delivery should re-ACK")
	}
	if duplicate, ok := nextRouted(conn); !ok || duplicate.Type != wire.TypeDaemonEventAck {
		t.Fatalf("duplicate delivery should enqueue ACK: %+v", duplicate)
	}
	conflict := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "s1", Code: "different"}, "d1", 1)
	if !app.acceptReliableTerminalFrame("M1", conn, conflict) {
		t.Fatal("conflicting delivery closed its connection")
	}
	conflictAck, ok := nextRouted(conn)
	payload = wire.DaemonEventAck{}
	if !ok || conflictAck.Type != wire.TypeDaemonEventAck || conflictAck.Decode(&payload) != nil ||
		payload.DeliveryID != "d1" || payload.IsAccepted() || payload.Reason != "delivery_conflict" {
		t.Fatalf("conflict ACK = %+v (received %v)", payload, ok)
	}
	if count, _ := durable.PendingCount(context.Background()); count != 1 {
		t.Fatalf("duplicate must not add inbox row, pending=%d", count)
	}
	if got := app.drainTerminalEventInbox(context.Background(), 1); got != 1 {
		t.Fatalf("accepted event should apply before deletion, got %d", got)
	}
	if count, _ := durable.PendingCount(context.Background()); count != 0 {
		t.Fatalf("applied event should not remain pending, got %d", count)
	}
	// ACK 丢失后用户可能删除会话（session row/history 级联消失）；durable inbox 已接管的
	// 同摘要 delivery 仍须重 ACK，不能因 session 不再存在把整台 daemon 变成 poison loop。
	if !app.sessions.Delete("s1") {
		t.Fatal("test session should exist before deletion")
	}
	if !app.acceptReliableTerminalFrame("M1", conn, frame) {
		t.Fatal("accepted delivery must re-ACK after session deletion")
	}
	deletedAck, ok := nextRouted(conn)
	if !ok || deletedAck.Type != wire.TypeDaemonEventAck {
		t.Fatalf("deleted-session duplicate should enqueue ACK: %+v ok=%v", deletedAck, ok)
	}
	unknownConn := fakeDaemonConn()
	unknownConn.eventAckCap = true
	app.hub.addDaemon("M1", unknownConn)
	unknown := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "missing"}, "d-missing", 2)
	if !app.acceptReliableTerminalFrame("M1", unknownConn, unknown) {
		t.Fatal("unknown same-machine session must be durably accepted and ACKed")
	}
	if ack, ok := nextRouted(unknownConn); !ok || ack.Type != wire.TypeDaemonEventAck {
		t.Fatalf("unknown session should receive ACK after durable Put: %+v ok=%v", ack, ok)
	}
	if count, _ := durable.PendingCount(context.Background()); count != 1 {
		t.Fatalf("unknown session should stay pending for recovery, pending=%d", count)
	}

	// 未知 session 的 apply 失败只挡它自己；同机另一会话必须继续收尾。
	_ = seedOwnedMachine(app, "owner", "M1", "s2")
	valid := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "s2", Code: "done"}, "d-s2", 1)
	validConn := fakeDaemonConn()
	validConn.eventAckCap = true
	app.hub.addDaemon("M1", validConn)
	if !app.acceptReliableTerminalFrame("M1", validConn, valid) {
		t.Fatal("valid sibling session should be accepted")
	}
	if got := app.drainTerminalEventInbox(context.Background(), 10); got < 2 {
		t.Fatalf("drain should attempt unknown then continue sibling, got %d", got)
	}
	if sess, ok := app.sessions.Get("s2"); !ok || sess.Running {
		t.Fatalf("unknown session must not HOL-block sibling: %+v ok=%v", sess, ok)
	}
	if count, _ := durable.PendingCount(context.Background()); count != 1 {
		t.Fatalf("only unknown session should remain pending, got %d", count)
	}
}

func TestReliableIngressQueueFullKeepsConnection(t *testing.T) {
	const machine = "queue-backpressure"
	const eventCount = 6 // one waiting for a worker slot, four queued, one blocking the relay reader
	const daemonReadTimeout = 2 * time.Second
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	core, logs := observer.New(zap.WarnLevel)
	inbox := newDurableMemTerminalInbox()
	app := NewAppWithDeps(&Config{}, zap.New(core), AppDeps{TerminalInbox: inbox})
	app.terminalInboxReady = true
	app.reliableIngressQueueSize = 4
	app.terminalInboxIngress = make(chan struct{}, 1)
	app.terminalInboxIngress <- struct{}{}
	oldPongWait, oldPingPeriod := pongWait, pingPeriod
	pongWait, pingPeriod = 4*time.Second, daemonReadTimeout/3 // production ratio: ping every third of the daemon read deadline
	t.Cleanup(func() {
		app.DisconnectMachineStreams(machine)
		waitFor(t, func() bool { return !app.hub.DaemonOnline(machine) }, "relay did not clean up the daemon socket")
		pongWait, pingPeriod = oldPongWait, oldPingPeriod
	})

	// Give each seeded terminal event a distinct identity to verify replay.
	watermarks := make(map[string]int, eventCount)
	entries := make([]map[string]any, 0, eventCount)
	for i := range eventCount {
		id := fmt.Sprintf("done-%02d", i)
		frame := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: id, Code: "ok"}, id, 1)
		entries = append(entries, map[string]any{"sessionId": id, "frame": frame})
		watermarks[id] = 1
	}
	journal := filepath.Join(dir, "event-outbox.json")
	data, _ := json.Marshal(map[string]any{"version": 1, "machineId": machine, "nextSessionSeq": watermarks, "entries": entries})
	if err := os.WriteFile(journal, data, 0600); err != nil {
		t.Fatal(err)
	}

	url, token := daemonWSEndpoint(t, app, machine)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	link := daemon.NewRelayLink(ctx, &daemon.Config{
		MachineID: machine, RelayURL: url, Token: token, Workspace: dir, Heartbeat: 250 * time.Millisecond, LinkReadTimeout: daemonReadTimeout,
	}, zap.NewNop())
	connect := func() <-chan struct{} {
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			_ = link.ConnectOnce(ctx)
		}()
		t.Cleanup(func() { cancel(); <-closed })
		return closed
	}
	disconnected := connect()
	waitFor(t, func() bool {
		return logs.FilterMessage("relay: 可靠事件入站排队已满，暂停读取").Len() == 1
	}, "outbox did not pause the relay reader")
	first, ok := app.hub.DaemonConn(machine)
	if !ok {
		t.Fatal("relay lost the daemon as soon as its reliable ingress filled")
	}

	// Outlast the daemon's read deadline while only relay pings can renew it.
	select {
	case <-time.After(daemonReadTimeout + 250*time.Millisecond):
	case <-disconnected:
		t.Fatal("daemon disconnected before the relay ingress budget elapsed")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !app.hub.isCurrentDaemon(machine, first) {
		t.Fatal("relay replaced or dropped the daemon during backpressure")
	}
	select {
	case <-disconnected:
	case <-time.After(pongWait):
		t.Fatal("daemon did not observe the relay closing the stalled connection")
	}
	stalls := logs.FilterMessage("relay: 可靠事件入站暂停过久，断开重连").All()
	if len(stalls) != 1 || stalls[0].ContextMap()["code"] != "ingress_stalled" {
		t.Fatalf("expected one ingress_stalled disconnect, got %+v", stalls)
	}
	if counts, err := inbox.Counts(ctx); err != nil || counts.Total != 0 {
		t.Fatalf("relay persisted events even though the ingress slot was unavailable: %+v, %v", counts, err)
	}

	<-app.terminalInboxIngress
	connect()
	waitFor(t, func() bool {
		for id := range watermarks {
			event, err := inbox.LookupDelivery(ctx, machine, id)
			if err != nil || event == nil || event.SessionID != id || event.SessionSeq != 1 {
				return false
			}
		}
		var disk struct{ Entries []json.RawMessage }
		raw, err := os.ReadFile(journal)
		return err == nil && json.Unmarshal(raw, &disk) == nil && len(disk.Entries) == 0
	}, "reconnect did not replay and acknowledge every original delivery")
	if replacement, ok := app.hub.DaemonConn(machine); !ok || replacement == first {
		t.Fatal("replay did not use a new relay connection")
	}
}

// 按旧版 daemon ACP 起会话的真实帧顺序（seq1 runtime_options source=send_now_capability，
// seq2 session.started），会话先经 prepareSession 登记。
func TestSessionStartedBarrierWaitsForEarlierEvents(t *testing.T) {
	const sid = "s_11111111-1111-4111-8111-1111111111f3"
	counted := func(t *testing.T, c interface{ Write(*dto.Metric) error }) float64 {
		t.Helper()
		var m dto.Metric
		if err := c.Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}
	setup := func(t *testing.T) (*App, *wsConn, *observer.ObservedLogs, wire.Frame) {
		t.Helper()
		core, logs := observer.New(zap.WarnLevel)
		app := NewAppWithDeps(&Config{}, zap.New(core), AppDeps{TerminalInbox: newDurableMemTerminalInbox()})
		app.updateRunRepo = newMemoryMachineUpdateRunRepo()
		conn := seedOwnedMachine(app, "alice", "M1", "")
		conn.eventAckCap = true
		app.terminalInboxReady = true
		prepared, _, err := app.sessions.prepareSession(wire.SessionStart{RequestedSessionID: sid, MachineID: "M1",
			Agent: "claude", Workspace: "~/work", StartedBy: "alice"}, false)
		if err != nil {
			t.Fatal(err)
		}
		runtime := reliableFrame(t, wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: sid,
			Options: wire.RuntimeOptions{Source: wire.RuntimeSourceSendNow, At: time.Now()}}, "d-runtime", 1)
		if !app.acceptReliableTerminalFrame("M1", conn, runtime) {
			t.Fatal("seq1 runtime_options was not admitted")
		}
		if ack, ok := routedEventAck(conn, "d-runtime"); !ok || !ack.IsAccepted() {
			t.Fatalf("seq1 ACK = %+v ok=%v", ack, ok)
		}
		started := reliableFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, MachineID: "M1",
			Agent: "claude", Vendor: "claude-code", Workspace: "~/work", StartedBy: "alice", RunID: prepared.RunID}, "d-started", 2)
		return app, conn, logs, started
	}
	acceptAsync := func(app *App, conn *wsConn, started wire.Frame) <-chan bool {
		done := make(chan bool, 1)
		go func() { done <- app.acceptReliableTerminalFrame("M1", conn, started) }()
		return done
	}
	expectStartedACK := func(t *testing.T, conn *wsConn, done <-chan bool) {
		t.Helper()
		select {
		case ok := <-done:
			if !ok {
				t.Fatal("session.started closed the daemon connection")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("session.started barrier never returned")
		}
		if ack, ok := routedEventAck(conn, "d-started"); !ok || !ack.IsAccepted() {
			t.Fatalf("session.started ACK on the same connection = %+v ok=%v", ack, ok)
		}
		select {
		case <-conn.closed:
			t.Fatal("daemon connection closed")
		default:
		}
	}
	t.Run("pending_predecessor", func(t *testing.T) {
		app, conn, logs, started := setup(t)
		predecessorWaits := counted(t, Metrics().terminalInboxBarrierWaits.WithLabelValues(terminalInboxWaitPredecessor))
		done := acceptAsync(app, conn, started)
		time.Sleep(300 * time.Millisecond)
		if n := app.drainTerminalEventInbox(t.Context(), 1); n != 1 {
			t.Fatalf("drained %d, want seq1", n)
		}
		expectStartedACK(t, conn, done)
		waits := logs.FilterField(zap.String("waitReason", terminalInboxWaitPredecessor)).
			FilterField(zap.Int64("blockerSeq", 1)).FilterField(zap.String("blockerType", string(wire.TypeSessionRuntimeOptions)))
		if waits.Len() == 0 { // C-F1.4 ①
			t.Fatalf("predecessor wait was not logged: %+v", logs.All())
		}
		if counted(t, Metrics().terminalInboxBarrierWaits.WithLabelValues(terminalInboxWaitPredecessor)) <= predecessorWaits {
			t.Fatal("predecessor wait was not counted")
		}
	})
	t.Run("leased_predecessor", func(t *testing.T) {
		app, conn, _, started := setup(t)
		held, err := app.terminalInbox.ClaimReady(t.Context(), "holder", time.Now(), time.Minute)
		if err != nil || held == nil || held.DeliveryID != "d-runtime" {
			t.Fatalf("lease seq1 got=%+v err=%v", held, err)
		}
		done := acceptAsync(app, conn, started)
		time.Sleep(300 * time.Millisecond)
		if err := app.terminalInbox.MarkApplied(t.Context(), "M1", "d-runtime", "holder", time.Now()); err != nil {
			t.Fatal(err)
		}
		expectStartedACK(t, conn, done)
	})
	t.Run("handoff_to_worker", func(t *testing.T) {
		budget := terminalInboxBarrierBusyBudget
		terminalInboxBarrierBusyBudget = 200 * time.Millisecond
		t.Cleanup(func() { terminalInboxBarrierBusyBudget = budget })
		app, conn, _, started := setup(t)
		handoffs := counted(t, Metrics().terminalInboxBarrierHandoffs.WithLabelValues("budget"))
		if !app.acceptReliableTerminalFrame("M1", conn, started) {
			t.Fatal("exhausted barrier budget closed the daemon connection")
		}
		if counted(t, Metrics().terminalInboxBarrierHandoffs.WithLabelValues("budget")) <= handoffs {
			t.Fatal("budget handoff was not counted")
		}
		if ack, ok := routedEventAck(conn, "d-started"); ok {
			t.Fatalf("started confirmed while seq1 was pending: %+v", ack)
		}
		if err := app.terminalInbox.ReleaseBarrier(t.Context(), "M1", "d-started", "not-owner", "x", time.Now()); err != errTerminalInboxLeaseLost {
			t.Fatalf("ReleaseBarrier by a non-holder = %v", err)
		}
		var ack wire.DaemonEventAck
		waitFor(t, func() bool {
			app.drainTerminalEventInbox(t.Context(), 1)
			var ok bool
			ack, ok = routedEventAck(conn, "d-started")
			return ok
		}, "worker did not settle the handed-off barrier")
		if !ack.IsAccepted() {
			t.Fatalf("worker ACK = %+v", ack)
		}
		if row, err := app.terminalInbox.LookupDelivery(t.Context(), "M1", "d-started"); err != nil || row == nil || row.Status != terminalInboxApplied {
			t.Fatalf("started row = %+v err=%v", row, err)
		}
	})
	t.Run("permanent_apply_nacks", func(t *testing.T) {
		app, conn, _, started := setup(t)
		if n := app.drainTerminalEventInbox(t.Context(), 1); n != 1 {
			t.Fatalf("drained %d, want seq1", n)
		}
		// A permanent admission error marks the started row dead and answers NACK at once.
		app.cfg.ReleaseMaintenance = true
		if !app.acceptReliableTerminalFrame("M1", conn, started) {
			t.Fatal("permanent apply error closed the daemon connection")
		}
		if ack, ok := routedEventAck(conn, "d-started"); !ok || ack.IsAccepted() || ack.Reason == "" {
			t.Fatalf("permanent apply ACK = %+v ok=%v", ack, ok)
		}
		event, err := newTerminalInboxEvent("M1", started, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if row, err := terminalInboxLookupEvent(t.Context(), app.terminalInbox, event); err != nil || row == nil || row.Status != terminalInboxDead {
			t.Fatalf("permanent apply left the started row %+v err=%v", row, err)
		}
	})
	t.Run("dead_replay_nacks", func(t *testing.T) {
		app, conn, _, started := setup(t)
		// 旧版 relay 落 dead 时不带确认前缀。
		dead, err := newTerminalInboxEvent("M1", started, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		dead.Status, dead.LastError = terminalInboxDead, "session.started would overwrite another machine"
		if got, err := app.terminalInbox.Put(t.Context(), dead); err != nil || got != terminalInboxAccepted {
			t.Fatalf("seed dead row got=%v err=%v", got, err)
		}
		if !app.acceptReliableTerminalFrame("M1", conn, started) {
			t.Fatal("replayed dead started closed the daemon connection")
		}
		if ack, ok := routedEventAck(conn, "d-started"); !ok || ack.IsAccepted() || ack.Reason == "" {
			t.Fatalf("dead started replay ACK = %+v ok=%v", ack, ok)
		}
	})
}

// routedEventAck 从假连接已入队的下行帧里找指定投递的确认，其余帧丢弃。
func routedEventAck(conn *wsConn, delivery string) (wire.DaemonEventAck, bool) {
	for {
		frame, ok := nextRouted(conn)
		if !ok {
			return wire.DaemonEventAck{}, false
		}
		var ack wire.DaemonEventAck
		if frame.Type == wire.TypeDaemonEventAck && frame.Decode(&ack) == nil && ack.DeliveryID == delivery {
			return ack, true
		}
	}
}

func newDurableMemTerminalInbox() *durableMemTerminalInbox {
	return &durableMemTerminalInbox{newMemTerminalEventInbox()}
}

type durableMemTerminalInbox struct{ *memTerminalEventInbox }

func (*durableMemTerminalInbox) Durable() bool { return true }
