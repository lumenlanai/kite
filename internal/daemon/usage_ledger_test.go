package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func newDMTestLink(t *testing.T) *RelayLink {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "event-outbox.json")
	box, err := newEventOutbox(path, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { box.Retire(nil) })
	return &RelayLink{cfg: &Config{MachineID: "m"}, log: zap.NewNop(), ctx: context.Background(), eventOutbox: box, eventOutboxPath: path, eventWake: make(chan struct{}, 1), send: make(chan wire.Frame, 128), dmUsage: newUsageLedger(filepath.Join(dir, "usage-ledger.json"), "m", time.Now().UTC())}
}

func TestUsageDeltaCarriesStatuslineCumulativeUSD(t *testing.T) {
	link := newDMTestLink(t)
	link.dmUsage.summaryCap.Store(true)
	data, err := os.ReadFile("../wire/testdata/usage_delta_statusline.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var previous wire.SessionUsageReport
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var fixture wire.Frame
		var expected wire.SessionUsageReport
		if json.Unmarshal(line, &fixture) != nil || fixture.Decode(&expected) != nil || expected.EstimatedUSD == nil {
			t.Fatalf("invalid usage fixture: %s", line)
		}
		frame, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{
			SessionID: expected.SessionID, NativeSessionID: expected.NativeSessionID,
			EventID: "cost", Kind: "cost", Source: "claude.statusline", Model: "claude-sonnet-5-5",
			Effort: "high", EstimatedUSD: expected.EstimatedUSD, At: expected.LastAt,
		})
		if err != nil || !link.emitCritical(frame) {
			t.Fatalf("emit cost: %v", err)
		}
		link.flushDMUsage(expected.At)
		select {
		case got := <-link.send:
			var report wire.SessionUsageReport
			if got.Decode(&report) != nil || got.Type != fixture.Type || report.NativeSessionID != expected.NativeSessionID ||
				report.Source != expected.Source || report.Mode != expected.Mode || report.EstimatedUSD == nil ||
				*report.EstimatedUSD != *expected.EstimatedUSD || report.LedgerEpoch == "" ||
				report.Revision <= previous.Revision || report.PrevRevision != previous.Revision {
				t.Fatalf("usage frame = %+v, want %+v", report, expected)
			}
			previous = report
		default:
			t.Fatal("usage frame was not queued")
		}
	}
}
