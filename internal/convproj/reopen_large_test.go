package convproj

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestLargeClaudeReopenSample(t *testing.T) {
	f, err := os.Open("testdata/claude/reopen-large.jsonl.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	p := New(Options{SessionID: "s-reopen-large", Vendor: VendorClaude})
	feeder := NewLineFeeder(p, 0)
	var first wire.ConvSnapshot
	var full, delta wire.ConvSnapshot
	count := 0
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		feeder.Write(line)
		if first.Epoch == "" && len(p.st.order) >= 2000 {
			first = p.Snapshot(wire.ConvSnapshotRequest{})
			count = len(p.st.order)
		} else if first.Epoch != "" && len(p.st.order) == count+3 {
			delta = p.Snapshot(wire.ConvSnapshotRequest{Epoch: first.Epoch, SinceRev: first.Rev})
			full = p.Snapshot(wire.ConvSnapshotRequest{})
			if delta.Delta && len(delta.Items) >= 3 && full.LastSeq == first.LastSeq+3 {
				break
			}
		}
	}
	if count < 2000 {
		t.Fatalf("real source only projected %d items", len(p.st.order))
	}
	if !delta.Delta || len(delta.Items) < 3 || full.LastSeq != first.LastSeq+3 {
		t.Fatalf("missing three new native items: delta=%v changed=%d firstSeq=%d lastSeq=%d", delta.Delta, len(delta.Items), first.LastSeq, full.LastSeq)
	}
	before, _ := json.Marshal(first)
	after, _ := json.Marshal(delta)
	if len(after)*10 > len(before) {
		t.Fatalf("reopen delta %d exceeds 10%% of first snapshot %d", len(after), len(before))
	}
	t.Logf("realItems=%d firstBytes=%d reopenBytes=%d", count, len(before), len(after))
	// The browser probe consumes real wire frames, not a synthetic conversation.
	if dir := os.Getenv("KITE_GEN_WEB_FIXTURES"); dir != "" {
		data, err := json.Marshal(map[string]any{"source": "claude/reopen-large.jsonl.gz", "realItems": count, "first": first, "delta": delta, "full": full})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(dir+"/reopen-large.json", data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
