package relay

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

type usageObserverFixture struct {
	frameTestPlugin
	ext.TeamSessionObserver
	calls          int
	machine, owner string
	frame          wire.Frame
}

func (o *usageObserverFixture) OnTeamModelUsage(machine, owner string, frame wire.Frame) {
	o.calls++
	o.machine, o.owner, o.frame = machine, owner, frame
}

func TestReplacedDaemonConnectionCannotEmitBufferedLifecycleFrame(t *testing.T) {
	app := newTestApp()
	observer := &usageObserverFixture{TeamSessionObserver: app.teamSessionObserver()}
	app.plugins = append([]ext.RelayPlugin{observer}, app.plugins...)
	app.caps.TeamPolicy = true
	oldConn := seedOwnedMachine(app, "alice", "M1", "s1")
	newConn := fakeDaemonConn()
	oldConn.containerMode = true
	newConn.containerMode, newConn.daemonOwner = true, "alice"
	app.hub.addDaemon("M1", newConn)

	frame := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "s1", Code: "completed"})
	if _, err := app.hub.sendToDaemonCheckedGen("M1", frame, oldConn.admissionGen); err == nil {
		t.Fatal("superseded generation accepted an outgoing frame")
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	report := mustFrame(t, wire.TypeContainerModelUsage, wire.ContainerModelUsage{
		ContainerID: "dc_usage", Seq: 1, From: 1000, To: 2000,
		Counts: []wire.TeamUsageCount{{Kind: "chat", Scene: "interactive", ModelKey: "test-key", Requests: 2}},
	})
	usage, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if app.dispatchCurrentDaemonMessage("M1", oldConn, websocket.TextMessage, usage) || observer.calls != 0 {
		t.Fatalf("superseded container connection dispatched usage: observer calls=%d", observer.calls)
	}
	if !app.dispatchCurrentDaemonMessage("M1", newConn, websocket.TextMessage, usage) {
		t.Fatal("current container connection rejected the usage report")
	}
	if observer.calls != 1 || observer.machine != "M1" || observer.owner != "alice" || !reflect.DeepEqual(observer.frame, report) {
		t.Fatalf("forwarded usage: calls=%d machine=%q owner=%q frame=%+v", observer.calls, observer.machine, observer.owner, observer.frame)
	}
	if app.dispatchCurrentDaemonMessage("M1", oldConn, websocket.TextMessage, raw) {
		t.Fatal("被替换的旧 daemon 连接必须停止消费后续缓冲帧")
	}
	if got := frameTypeCount(app, "s1", wire.TypeTurnDone); got != 0 {
		t.Fatalf("旧连接缓冲 turn.done 不得写历史，got %d", got)
	}
	rows, err := testLocalNotificationCenter(t, app.notifyStore).List(context.Background(), "alice", notify.CategorySession, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("旧连接缓冲 turn.done 不得触发通知：%+v", rows)
	}

	if !app.dispatchCurrentDaemonMessage("M1", newConn, websocket.TextMessage, raw) {
		t.Fatal("当前 daemon 连接的合法帧不应被替换守门误拒")
	}
	if got := frameTypeCount(app, "s1", wire.TypeTurnDone); got != 1 {
		t.Fatalf("当前连接 turn.done 应正常入流，got %d", got)
	}

	inbox := &heldTerminalInbox{
		durableMemTerminalInbox: newDurableMemTerminalInbox(),
		started:                 make(chan struct{}),
		release:                 make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(inbox.release) })
	defer release()
	app.terminalInbox = inbox
	app.terminalInboxReady = true
	newConn.eventAckCap = true
	event := reliableFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: "s1", Code: "ok"}, "cross-connection", 1)
	accepted := make(chan bool, 1)
	go func() { accepted <- app.acceptReliableTerminalFrame("M1", newConn, event) }()
	select {
	case <-inbox.started:
	case <-time.After(time.Second):
		t.Fatal("old connection did not reach durable admission")
	}
	replacement := fakeDaemonConn()
	replacement.eventAckCap = true
	app.hub.addDaemon("M1", replacement)
	newConn.close()
	release()
	select {
	case ok := <-accepted:
		if !ok {
			t.Fatal("accepted event was lost after replacing its connection")
		}
	case <-time.After(time.Second):
		t.Fatal("durable admission did not finish")
	}
	frame, ok := nextRouted(replacement)
	var ack wire.DaemonEventAck
	if !ok || frame.Type != wire.TypeDaemonEventAck || frame.Decode(&ack) != nil || ack.DeliveryID != event.DeliveryID || !ack.IsAccepted() {
		t.Fatalf("replacement connection ACK = %+v (received %v)", ack, ok)
	}
}

type heldTerminalInbox struct {
	*durableMemTerminalInbox
	started chan struct{}
	release chan struct{}
}

func (inbox *heldTerminalInbox) Put(ctx context.Context, event TerminalInboxEvent) (terminalInboxPutResult, error) {
	close(inbox.started)
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-inbox.release:
		return inbox.durableMemTerminalInbox.Put(ctx, event)
	}
}
