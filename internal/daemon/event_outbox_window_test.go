package daemon

import (
	"encoding/json"
	"errors"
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
	for i := range 1654 {
		disk.NextSessionSeq[fmt.Sprintf("retired-%d", i)] = 2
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
	if err := box.negotiateEpoch(true); err != nil {
		t.Fatal(err)
	}
	for _, entry := range disk.Entries {
		if err := box.Ack(entry.Frame.DeliveryID); err != nil {
			t.Fatal(err)
		}
	}
	if len(box.disk.NextSessionSeq) != 0 || box.disk.Epoch == "" {
		t.Fatal("legacy outbox did not rotate after draining")
	}
	enqueue := func(typ wire.Type, data any) wire.Frame {
		t.Helper()
		frame, err := wire.NewFrame(typ, data)
		if err != nil {
			t.Fatal(err)
		}
		frame, err = box.Enqueue(frame)
		if err != nil {
			t.Fatal(err)
		}
		return frame
	}
	ack := func(frame wire.Frame) {
		t.Helper()
		if err := box.Ack(frame.DeliveryID); err != nil {
			t.Fatal(err)
		}
	}
	for _, resumable := range []bool{false, true} {
		epoch := box.disk.Epoch
		done := enqueue(wire.TypeSessionDone, wire.SessionDone{SessionID: "reopened", Resumable: resumable})
		turn := enqueue(wire.TypeTurnDone, wire.TurnDone{SessionID: "other", Generation: "g"})
		ack(done)
		ack(done)
		if box.disk.Epoch != epoch || box.disk.NextSessionSeq["reopened"] != 1 ||
			box.disk.Entries[0].Frame.SessionSeq != turn.SessionSeq || !box.Has(turn.DeliveryID) {
			t.Fatal("terminal ACK changed the identity of a queued frame")
		}
		persist := box.persist
		box.persist = func(eventOutboxDisk) error { return errors.New("fixture write failure") }
		if err := box.Ack(turn.DeliveryID); err == nil || box.disk.Epoch != epoch || !box.Has(turn.DeliveryID) {
			t.Fatal("failed ACK consumed an entry or changed the epoch")
		}
		box.persist = persist
		ack(turn)
		if box.disk.Epoch == epoch || len(box.disk.NextSessionSeq) != 0 {
			t.Fatal("ordinary terminal watermark survived an online drain")
		}
	}
	turn := enqueue(wire.TypeTurnDone, wire.TurnDone{SessionID: "active", Generation: "active-g"})
	ack(turn)
	if box.disk.NextSessionSeq["active"] != turn.SessionSeq {
		t.Fatal("a turn ACK consumed the session watermark")
	}
	started := time.Now().UTC().Format(time.RFC3339Nano)
	for _, status := range []string{"accepted", "draining", "exiting"} {
		f := enqueue(wire.TypeDaemonRestartResult, wire.DaemonRestartResult{RequestID: "restart", StartedAt: started, Status: status})
		ack(f)
		if want := status != "exiting"; (len(box.disk.NextSessionSeq) == 2) != want {
			t.Fatalf("%s: restart watermark state %v", status, box.disk.NextSessionSeq)
		}
	}
	epoch := box.disk.Epoch
	summary := enqueue(wire.TypeSessionUsageSummary, wire.SessionUsageReport{SessionID: "finished", Final: true, At: time.Now().Add(-usageLedgerRetention)})
	if retired, err := box.expireUsageSummaries(time.Now()); err != nil || len(retired) != 1 ||
		retired[0].DeliveryID != summary.DeliveryID || box.disk.Epoch == epoch || len(box.disk.NextSessionSeq) != 0 {
		t.Fatalf("retiring a final summary did not reclaim watermarks: %v, %v", retired, err)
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

	// The same withdrawal commit ends uncertain after rename (directory sync fails, the target
	// reads back the previous journal): the object fail-stops. Once the disk is healthy again the
	// queue must resume by itself.
	receipt, _ := box.Enqueue(frame)
	done, _ := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: "after-fatal", Code: "ok"})
	queued, err := box.Enqueue(done)
	if err != nil || receipt.DeliveryID == "" {
		t.Fatal(err)
	}
	previous, err := os.ReadFile(link.eventOutboxPath)
	if err != nil {
		t.Fatal(err)
	}
	box.syncDirectory = func(string) error {
		_ = os.WriteFile(link.eventOutboxPath, previous, 0o600)
		return errors.New("fixture directory sync failure")
	}
	link.eventEpoch.Store(2)
	link.onDMHelloAck(wire.HelloAck{OK: true, Caps: []string{wire.CapDaemonEventAck}})
	eventually(t, "uncertain commit fail-stops the journal object", func() bool { return box.FatalError() != nil })
	stop := make(chan struct{})
	defer close(stop)
	go link.maintainOutboxConnection(stop)
	eventually(t, "queued event resumes from the reopened journal", func() bool {
		current := link.currentEventOutbox()
		if current == nil || current == box {
			return false
		}
		next, ok := current.nextEligible(2, false, true)
		// The reopened journal is renegotiated for this connection: the receipt the relay
		// cannot consume is retired again instead of waiting for the next hello.
		return ok && next.DeliveryID == queued.DeliveryID && !current.Has(receipt.DeliveryID)
	})
}
