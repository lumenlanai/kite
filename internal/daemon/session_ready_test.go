package daemon

import (
	"path/filepath"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestSessionReadySurvivesOutboxRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	box, err := newEventOutbox(path, "m-ready")
	if err != nil {
		t.Fatal(err)
	}
	frame, err := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: "s-ready", RunID: "run-ready", RequestID: "request-ready"})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := box.Enqueue(frame)
	if err != nil {
		t.Fatal(err)
	}
	if stored.DeliveryID == "" || stored.SessionSeq != 1 {
		t.Fatalf("no durable identity: %+v", stored)
	}
	again, err := newEventOutbox(path, "m-ready")
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := again.nextEligible(1, true)
	if !ok || replay.DeliveryID != stored.DeliveryID || replay.Type != wire.TypeSessionReady {
		t.Fatalf("ready lost at restart: %+v %v", replay, ok)
	}
	var ready wire.SessionReady
	if err := replay.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	if ready.RunID != "run-ready" || ready.RequestID != "request-ready" {
		t.Fatalf("startup identity changed: %+v", ready)
	}
	if err := again.Ack(replay.DeliveryID); err != nil {
		t.Fatal(err)
	}
	if again.Len() != 0 {
		t.Fatal("ready not removed after applied ACK")
	}
}
