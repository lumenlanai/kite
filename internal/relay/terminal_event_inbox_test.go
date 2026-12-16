package relay

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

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
		{usage, ""}, // The same connection can still admit a reliable frame after the rejections.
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

	memApp := NewApp(&Config{}, zap.NewNop())
	memConn := fakeDaemonConn()
	memConn.eventAckCap = true // 即便测试误置 conn，App durable 门仍应 fail closed。
	if memApp.acceptReliableTerminalFrame("M1", memConn, frame) {
		t.Fatal("memory inbox must never ACK")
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
	core, logs := observer.New(zap.WarnLevel)
	app := NewAppWithDeps(&Config{}, zap.New(core), AppDeps{TerminalInbox: newDurableMemTerminalInbox()})
	app.terminalInboxReady = true
	app.reliableIngressQueueSize = 4
	app.terminalInboxIngress = make(chan struct{}, 1)
	// Hold the only global slot until the socket reader is waiting for queue space.
	app.terminalInboxIngress <- struct{}{}
	oldPongWait := pongWait
	pongWait = 2 * time.Second
	t.Cleanup(func() {
		app.DisconnectMachineStreams(machine)
		for app.hub.DaemonOnline(machine) {
			time.Sleep(time.Millisecond)
		}
		pongWait = oldPongWait
	})
	conn := openDaemonWS(t, app, machine)
	writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{
		MachineID: machine, Hostname: machine, Caps: []string{wire.CapDaemonEventAck},
	}))
	frames := startDaemonFrameLog(conn)
	hello := frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 5*time.Second)
	var helloAck wire.HelloAck
	if err := hello.Decode(&helloAck); err != nil || !wire.HasCap(helloAck.Caps, wire.CapDaemonEventAck) {
		t.Fatalf("reliable ACK was not negotiated: %+v, %v", helloAck, err)
	}
	heartbeat := mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{})
	send := func(from, to int) {
		for i := from; i <= to; i++ {
			id := fmt.Sprintf("done-%02d", i)
			writeDaemonFrame(t, conn, reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: id, Code: "ok"}, id, 1))
		}
	}
	warnings := func() int { return logs.FilterMessage("relay: 可靠事件入站排队已满，暂停读取").Len() }
	writeDaemonFrame(t, conn, heartbeat)
	send(1, 6) // one waiting for a slot, four queued, one blocked on enqueue
	for deadline := time.Now().Add(pongWait); warnings() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if warnings() == 0 {
		t.Fatal("socket reader never hit the full reliable queue")
	}
	// A pause shorter than the ingress budget preserves the connection.
	time.Sleep(pongWait / 2)
	<-app.terminalInboxIngress

	receive := func(from, to int) {
		for i := from; i <= to; i++ {
			id := fmt.Sprintf("done-%02d", i)
			frames.wait(t, func(f wire.Frame) bool {
				var ack wire.DaemonEventAck
				return f.Type == wire.TypeDaemonEventAck && f.Decode(&ack) == nil && ack.DeliveryID == id && ack.IsAccepted()
			}, 5*time.Second)
		}
	}
	receive(1, 6)
	writeDaemonFrame(t, conn, heartbeat)
	send(7, 40)
	receive(7, 40)
	if warnings() != 1 || !app.hub.DaemonOnline(machine) {
		t.Fatalf("want one queue warning and an active daemon, warnings=%d online=%v", warnings(), app.hub.DaemonOnline(machine))
	}

	app.terminalInboxIngress <- struct{}{}
	defer func() { <-app.terminalInboxIngress }()
	send(41, 46)
	stalled := func() int {
		return logs.FilterMessage("relay: 可靠事件入站暂停过久，断开重连").Len()
	}
	for deadline := time.Now().Add(2 * pongWait); stalled() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if stalled() != 1 {
		t.Fatal("reliable ingress did not disconnect after the pause budget")
	}
}

func newDurableMemTerminalInbox() *durableMemTerminalInbox {
	return &durableMemTerminalInbox{newMemTerminalEventInbox()}
}

type durableMemTerminalInbox struct{ *memTerminalEventInbox }

func (*durableMemTerminalInbox) Durable() bool { return true }
