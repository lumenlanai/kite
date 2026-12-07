package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestCodexSubtaskChildTail(t *testing.T) {
	t.Run("bound", func(t *testing.T) { testCodexSubtaskChildTail(t, false) })
	t.Run("child_before_spawn_receipt", func(t *testing.T) { testCodexSubtaskChildTail(t, true) })
}
func testCodexSubtaskChildTail(t *testing.T, lateBinding bool) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	day := filepath.Join(root, "sessions", "2026", "11", "05")
	if err := os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	parent, err := os.ReadFile("../convproj/testdata/subtask/codex-parent.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := convproj.ParseCodexMeta(bytes.Split(parent, []byte("\n"))[0])
	if !ok {
		t.Fatal("parent identity missing")
	}
	path := filepath.Join(day, "rollout-2026-11-05T00-00-00-"+meta.ThreadID+".jsonl")
	if err = os.WriteFile(path, parent, 0600); err != nil {
		t.Fatal(err)
	}
	native, ok := readCodexRolloutMeta(path)
	if !ok {
		t.Fatal("bounded metadata cannot read native sample")
	}
	p := convproj.New(convproj.Options{SessionID: "s-a4-tail", Vendor: convproj.VendorCodex})
	prefix := parent
	if lateBinding {
		if i := bytes.Index(parent, []byte(`"type":"function_call_output"`)); i >= 0 {
			prefix = parent[:bytes.LastIndex(parent[:i], []byte("\n"))+1]
		} else {
			t.Fatal("sample has no spawn receipt")
		}
	}
	p.FeedBatchNoDefer(subtaskLines(prefix), time.Now().UnixMilli())
	for _, name := range []string{"completed", "interrupted"} {
		child, err := os.ReadFile("../../internal/convproj/testdata/subtask/codex-child-" + name + ".jsonl")
		if err != nil {
			t.Fatal(err)
		}
		childMeta, ok := convproj.ParseCodexMeta(bytes.Split(child, []byte("\n"))[0])
		if !ok {
			t.Fatal("child identity missing")
		}
		childPath := filepath.Join(day, "rollout-2026-11-05T00-00-01-"+childMeta.ThreadID+".jsonl")
		if err = os.WriteFile(childPath, child, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sess := &ptySession{sessionID: "s-a4-tail", convProj: p}
	tail := &codexPanelTailer{sess: sess, nativeTail: nativeTail{path: path}, root: path, workspace: native.Cwd}
	if lateBinding {
		tail.drainSubtasks(4)
		for _, child := range tail.childTails {
			if child.offset != 0 {
				t.Fatal("unbound child start consumed before spawn receipt")
			}
		}
		p.FeedBatchNoDefer(subtaskLines(parent), time.Now().UnixMilli())
	}
	before := p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000})
	tail.drainSubtasks(0)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Rev != before.Rev {
		t.Fatal("zero budget consumed child data")
	}
	for i := 0; i < 4; i++ {
		tail.drainSubtasks(4)
	}
	after := p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000})
	if len(after.Items) != len(before.Items) {
		t.Fatal("child content entered parent conversation")
	}
	var done, stopped int
	for i, item := range after.Items {
		if item.ID != before.Items[i].ID {
			t.Fatal("parent sequence changed")
		}
		if item.Subtask != nil && item.Subtask.State == wire.ConvSubtaskDone {
			done++
			if item.Subtask.Rounds != 2 {
				t.Fatalf("inherited parent rounds counted: %+v", item.Subtask)
			}
		}
		if item.Subtask != nil && item.Subtask.State == wire.ConvSubtaskStopped {
			stopped++
			if item.Subtask.Rounds != 0 {
				t.Fatalf("inherited parent stop counted: %+v", item.Subtask)
			}
		}
	}
	if done != 1 || stopped != 1 {
		t.Fatalf("native children not followed: done=%d stopped=%d", done, stopped)
	}
	// 每个读到了原生记录的子线程，都能按派出它的那条动作取到自己的过程。
	for _, item := range after.Items {
		if item.Subtask == nil || item.Subtask.State != wire.ConvSubtaskDone && item.Subtask.State != wire.ConvSubtaskStopped {
			continue
		}
		if got := sess.subtaskProcess(wire.ConvSubtaskRequest{SessionID: "s-a4-tail", ActionID: item.ID}); !got.OK || got.Epoch == "" {
			t.Fatalf("child process of %s: %+v", item.ID, got)
		}
	}
}
