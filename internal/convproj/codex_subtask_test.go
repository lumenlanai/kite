package convproj

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func feedCodexChildSample(t *testing.T, p *Projection, name string) {
	t.Helper()
	raw := readSample(t, "subtask/codex-"+name+".jsonl")
	lines := bytes.Split(raw, []byte("\n"))
	meta, ok := ParseCodexMeta(lines[0])
	if !ok {
		t.Fatal("missing native metadata")
	}
	for _, line := range lines[1:] {
		p.CodexChildLine(meta, Line{Data: line})
	}
	// A replay uses native ordinals, never counting another round or step.
	before := p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems})
	for _, line := range lines[1:] {
		p.CodexChildLine(meta, Line{Data: line})
	}
	after := p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems})
	a, _ := json.Marshal(before.Items)
	b, _ := json.Marshal(after.Items)
	if !bytes.Equal(a, b) {
		t.Fatal("child replay duplicated progress")
	}
}
func TestCodexSubtaskFourStates(t *testing.T) {
	p := New(Options{SessionID: "s-a4", Vendor: VendorCodex})
	raw := readSample(t, "subtask/codex-parent.jsonl")
	NewLineFeeder(p, 0).Write(raw)
	// The parent stream alone creates all three original spawn rows. Native
	// followup calls do not create another row for the existing child path.
	before := p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems})
	agents := 0
	for _, item := range before.Items {
		if item.Subtask != nil {
			agents++
			if item.Subtask.Title == "xkg completed" && item.Subtask.State != wire.ConvSubtaskRunning {
				t.Fatalf("launch=%+v", item.Subtask)
			}
		}
	}
	if agents != 3 {
		t.Fatalf("spawn rows=%d", agents)
	}
	feedCodexChildSample(t, p, "child-completed")
	feedCodexChildSample(t, p, "child-interrupted")
	snap := p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems})
	got := map[string]*wire.ConvSubtask{}
	for _, item := range snap.Items {
		if item.Subtask != nil {
			got[item.Subtask.Title] = item.Subtask
		}
	}
	if len(got) != 3 {
		t.Fatalf("followup created extra rows: %+v", got)
	}
	done := got["xkg completed"]
	if done == nil || done.State != wire.ConvSubtaskDone || done.Rounds != 2 || done.Steps < 2 || done.Result != "A4_SECOND" || done.Tokens <= 0 || done.TokenBasis != wire.ConvTokenBasisCodexCumulative || len(done.Recent) != 0 {
		t.Fatalf("completed=%+v", done)
	}
	failed := got["xkg limit probe"]
	if failed == nil || failed.State != wire.ConvSubtaskFailed || failed.Failure != wire.ConvSubtaskFailThreadLimit || failed.Model != "" || failed.Effort != "" {
		t.Fatalf("limit=%+v", failed)
	}
	stopped := got["xkg interrupted"]
	if stopped == nil || stopped.State != wire.ConvSubtaskStopped || stopped.Failure != wire.ConvSubtaskFailInterrupted || stopped.Rounds != 0 || len(stopped.Recent) != 0 {
		t.Fatalf("interrupted=%+v", stopped)
	}
	// D9：模型与深度取子线程起点之后的 turn_context，继承来的父线程历史不算。
	q := New(Options{SessionID: "s-model", Vendor: VendorCodex})
	NewLineFeeder(q, 0).Write(readSample(t, "subtask/codex-model-parent.jsonl"))
	feedCodexChildSample(t, q, "model-child")
	var modelChild *wire.ConvSubtask
	for _, item := range q.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems}).Items {
		if item.Subtask != nil {
			modelChild = item.Subtask
		}
	}
	if modelChild == nil || modelChild.State != wire.ConvSubtaskDone || modelChild.Model != "gpt-6.1-sol" || modelChild.Effort != "low" {
		t.Fatalf("model child=%+v", modelChild)
	}
	// A different parent may use the same child path. It cannot update our row.
	child := bytes.Split(readSample(t, "subtask/codex-child-completed.jsonl"), []byte("\n"))
	meta, _ := ParseCodexMeta(child[0])
	meta.ParentThreadID = "other-native-parent"
	rev := snap.Rev
	for _, line := range child[1:] {
		p.CodexChildLine(meta, Line{Data: line})
	}
	if p.Snapshot(wire.ConvSnapshotRequest{}).Rev != rev {
		t.Fatal("foreign parent changed projection")
	}
}
