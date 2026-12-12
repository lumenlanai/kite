package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestOutboxInFlightWindowRefillsOnAck(t *testing.T) {
	disk := eventOutboxDisk{Version: 1, MachineID: "m", NextSessionSeq: make(map[string]int64)}
	for i := range 40 {
		id := fmt.Sprintf("session-%02d", i)
		frame, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: id, Code: "ok"})
		if err != nil {
			t.Fatal(err)
		}
		frame.DeliveryID, frame.SessionSeq = "delivery-"+id, 1
		disk.NextSessionSeq[id] = 1
		disk.Entries = append(disk.Entries, eventOutboxEntry{SessionID: id, Frame: frame})
	}
	raw, err := json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "event-outbox.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	box, err := newEventOutbox(path, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { box.Retire(nil) })

	send := func(epoch uint64) []string {
		var ids []string
		for {
			frame, ok := box.nextEligible(epoch, true)
			if !ok {
				return ids
			}
			box.MarkSent(frame.DeliveryID, epoch)
			ids = append(ids, frame.DeliveryID)
		}
	}
	first := send(1)
	if len(first) != 16 {
		t.Fatalf("sent %d events before any ACK, want 16", len(first))
	}
	if err := box.Ack(first[0]); err != nil {
		t.Fatal(err)
	}
	if added := send(1); len(added) != 1 {
		t.Fatalf("sent %d additional events after one ACK, want 1", len(added))
	}
	if second := send(2); len(second) != 16 {
		t.Fatalf("sent %d events in the new epoch, want 16", len(second))
	}
}

func TestRestartReceiptLeavesOutboxWithoutRelayCapability(t *testing.T) {
	link := newDMTestLink(t)
	box := link.currentEventOutbox()
	frame, err := wire.NewFrame(wire.TypeDaemonRestartResult, wire.DaemonRestartResult{
		RequestID: "restart", StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Status: "accepted",
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := box.Enqueue(frame)
	if err != nil {
		t.Fatal(err)
	}
	link.eventEpoch.Store(1)
	box.MarkSent(stored.DeliveryID, 1)
	link.onDMHelloAck(wire.HelloAck{OK: true, Caps: []string{wire.CapDaemonEventAck}})
	eventually(t, "restart receipt retired after hello.ack without receipt capability", func() bool {
		return box.Len() == 0
	})
}
