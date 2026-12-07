package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestCodexResumeCatchUpDeliveryConfirmedOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	receipts := make(chan wire.TermDelivered, 8)
	sup := NewProcSupervisor(ctx, &Config{}, func(frame wire.Frame) {
		if frame.Type == wire.TypeTermDelivered {
			var receipt wire.TermDelivered
			if frame.Decode(&receipt) == nil {
				receipts <- receipt
			}
		}
	}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	recorder := &promptWriteRecorder{}
	ps := newPTYSession(sup, "resume-catch-up", ttySpecFor("codex"), "", recorder, 100, 30)
	t.Cleanup(func() { closeFixtureEmulator(ps) })
	ps.convVendor = convproj.VendorCodex
	ps.convPairing = convproj.NewPairing()
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorCodex, Pairing: ps.convPairing,
		PairSink: func(event convproj.PairEvent) { ps.pairNote(event.DeliveryID, event.Kind) }})
	ps.pairer = convPairer{s: ps}
	ps.convSource("previous-rollout")
	cmd := wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "after-resume-once", Text: "Reply exactly X7_RESUME_DELIVERED. Do not use tools."}
	if _, err := recorder.Write([]byte(cmd.Text)); err != nil {
		t.Fatal(err)
	} // the persisted written entry below represents this first write
	ledger := deliveryLedger{Entries: []deliveryEntry{{ID: cmd.DeliveryID, Text: cmd.Text, Hash: deliveryHashOf(cmd), Stage: deliveryStageWritten, Outcome: wire.DeliverWritten, AcceptedAt: time.Now()}}}
	if err := saveDeliveryLedger(sup.deliveryDir(ps.sessionID), ledger); err != nil {
		t.Fatal(err)
	}
	ps.pairExpect(cmd, attachmentSpec{}, 0, nil)
	sup.watchDeliveryPair(ps, cmd, "", wire.DeliverWritten, "")
	ps.convProj.Reset("resumed-epoch")
	ps.convProj.Replaying(true)
	ps.convSource("actual-resumed-rollout")
	at := time.Now().Add(time.Millisecond)
	raw, _ := json.Marshal(map[string]any{"timestamp": at.UTC().Format(time.RFC3339Nano), "type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "UserMessage", "id": "resumed-native-user", "client_id": cmd.DeliveryID, "content": []any{map[string]any{"type": "text", "text": cmd.Text}}}}})
	line := convproj.Line{Data: raw, End: int64(len(raw) + 1)}
	started := time.Now()
	ps.convProj.FeedBatchNoDefer([]convproj.Line{line}, at.UnixMilli())
	select {
	case receipt := <-receipts:
		if receipt.DeliveryID != cmd.DeliveryID || receipt.Outcome != wire.DeliverDelivered || time.Since(started) > 30*time.Second {
			t.Fatalf("new delivery was not confirmed within thirty seconds: %+v", receipt)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("catch-up swallowed new delivery pairing; no delivered receipt within thirty seconds")
	}
	got, err := loadDeliveryLedger(sup.deliveryDir(ps.sessionID))
	if err != nil || len(got.Entries) != 1 || got.Entries[0].ID != cmd.DeliveryID || got.Entries[0].Outcome != wire.DeliverDelivered {
		t.Fatalf("delivery ledger did not settle the original row once: %+v error=%v", got, err)
	}
	ps.convProj.FeedBatchNoDefer([]convproj.Line{line}, at.UnixMilli())
	select {
	case receipt := <-receipts:
		t.Fatalf("re-read native input duplicated its delivery receipt: %+v", receipt)
	default:
	}
	// A receipt emitted while the relay link was down is lost; reconnect replays the settled result.
	if got.SessionID != ps.sessionID {
		t.Fatalf("delivery ledger did not record its session: %q", got.SessionID)
	}
	sup.sessions[ps.sessionID] = ps
	link := &RelayLink{ctx: ctx, sup: sup, log: zap.NewNop(), send: make(chan wire.Frame, 16)}
	queue := &termDeliveryQueue{}
	queue.enqueue(link, cmd)
	select {
	case f := <-link.send:
		var result wire.TermDelivered
		if f.Decode(&result) != nil || result.Outcome != wire.DeliverDelivered {
			t.Fatalf("same ID did not replay receipt: %+v", f)
		}
	case <-time.After(time.Second):
		t.Fatal("duplicate ID receipt absent")
	}
	recorder.mu.Lock()
	writes := len(recorder.writes)
	recorder.mu.Unlock()
	if writes != 1 {
		t.Fatalf("same ID wrote terminal %d times", writes)
	}

	stale := deliveryLedger{Entries: []deliveryEntry{{ID: "settled-long-ago", Stage: deliveryStageResponded, Outcome: wire.DeliverDelivered, TerminalAt: time.Now().Add(-2 * time.Hour)}}}
	legacy := deliveryLedger{Entries: []deliveryEntry{{ID: "legacy-ledger", Stage: deliveryStageResponded, Outcome: wire.DeliverDelivered, TerminalAt: time.Now()}}}
	if saveDeliveryLedger(sup.deliveryDir("stale-session"), stale) != nil || saveDeliveryLedger(filepath.Join(filepath.Dir(sup.state.path), "session-deliveries", "legacy"), legacy) != nil {
		t.Fatal("seed ledgers")
	}
	sup.replayDeliveryOutcomes()
	select {
	case receipt := <-receipts:
		if receipt.SessionID != ps.sessionID || receipt.DeliveryID != cmd.DeliveryID || receipt.Outcome != wire.DeliverDelivered {
			t.Fatalf("reconnect replayed the wrong result: %+v", receipt)
		}
	default:
		t.Fatal("reconnect did not replay the settled delivery result")
	}
	select {
	case receipt := <-receipts:
		t.Fatalf("only results settled within an hour in ledgers that know their session are replayed: %+v", receipt)
	default:
	}
}
