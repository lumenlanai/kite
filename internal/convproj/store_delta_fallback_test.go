package convproj

import (
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestStoreDeltaFallsBackToFull(t *testing.T) {
	for _, scenario := range []string{"epoch", "tombstone_floor", "budget", "future_rev"} {
		t.Run(scenario, func(t *testing.T) {
			p := New(Options{SessionID: "s-fallback", Vendor: VendorClaude})
			p.mu.Lock()
			p.st.put(wire.ConvItem{ID: p.id("first"), Kind: wire.ConvKindText, Text: "原始正文"})
			p.flushLocked()
			p.mu.Unlock()
			base := p.Snapshot(wire.ConvSnapshotRequest{})
			request := wire.ConvSnapshotRequest{Epoch: base.Epoch, SinceRev: base.Rev}
			switch scenario {
			case "epoch":
				request.Epoch = "different-epoch"
			case "future_rev":
				request.SinceRev = base.Rev + 1000
			case "tombstone_floor":
				p.mu.Lock()
				for i := 0; i < maxRetiredTombstones+1; i++ {
					id := p.id("retired-" + string(rune(0x4e00+i)))
					p.st.put(wire.ConvItem{ID: id, Kind: wire.ConvKindText, Text: "撤回"})
					p.flushLocked()
					p.st.retract(id)
					p.flushLocked()
				}
				p.mu.Unlock()
			case "budget":
				p.mu.Lock()
				for _, id := range []string{"second", "third"} {
					p.st.put(wire.ConvItem{ID: p.id(id), Kind: wire.ConvKindText, Text: strings.Repeat("中", SnapshotBudgetBytes/4)})
				}
				p.flushLocked()
				p.mu.Unlock()
			}
			snapshot := p.Snapshot(request)
			if snapshot.Delta || len(snapshot.Items) == 0 || snapshot.Items[0].Text == "" {
				t.Fatalf("must return full window: scenario=%s delta=%v items=%d", scenario, snapshot.Delta, len(snapshot.Items))
			}
		})
	}
}
