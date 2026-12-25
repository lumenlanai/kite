package daemon

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func subtaskLines(data []byte) []convproj.Line {
	var lines []convproj.Line
	var offset int64
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		next := offset + int64(len(line))
		if len(bytes.TrimSpace(line)) > 0 {
			lines = append(lines, convproj.Line{Data: bytes.TrimSuffix(line, []byte("\n")), Off: offset, End: next})
		}
		offset = next
	}
	return lines
}
func TestClaudeSubtaskSidechainProgress(t *testing.T) {
	raw, err := os.ReadFile("../convproj/testdata/subtask/claude-completed.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := os.ReadFile("../convproj/testdata/subtask/provenance.json")
	if err != nil {
		t.Fatal(err)
	}
	var sources map[string]struct {
		TaskID    string `json:"taskId"`
		ToolUseID string `json:"toolUseId"`
	}
	if err = json.Unmarshal(metadata, &sources); err != nil {
		t.Fatal(err)
	}
	source := sources["completed"]
	lines := subtaskLines(raw)
	split := 0
	for i, line := range lines {
		var record struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line.Data, &record); err != nil {
			continue
		}
		if (record.Type == "user" || record.Type == "attachment") && bytes.Contains(line.Data, []byte("<task-notification>")) {
			split = i
			break
		}
	}
	if split == 0 {
		t.Fatal("no terminal notification")
	}
	projection := convproj.New(convproj.Options{SessionID: "s-child-progress", Vendor: convproj.VendorClaude})
	projection.FeedBatchNoDefer(lines[:split], time.Now().UnixMilli())
	before := projection.Snapshot(wire.ConvSnapshotRequest{Limit: 1000})
	root := t.TempDir()
	parent := filepath.Join(root, "main.jsonl")
	childDir := filepath.Join(root, "main", "subagents")
	if err = os.MkdirAll(childDir, 0700); err != nil {
		t.Fatal(err)
	}
	child, err := os.ReadFile("../convproj/testdata/subtask/claude-child-progress.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(childDir, "agent-"+source.TaskID+".jsonl"), child, 0600); err != nil {
		t.Fatal(err)
	}
	tail := &claudeTodoTailer{sess: &ptySession{convProj: projection}, nativeTail: nativeTail{path: parent}}
	tail.drainSubtasks(4)
	// Even if a sidechain line reaches the main reader, it cannot add child
	// messages or actions to the main conversation.
	projection.FeedBatchNoDefer(subtaskLines(child), time.Now().UnixMilli())
	after := projection.Snapshot(wire.ConvSnapshotRequest{Limit: 1000})
	if len(after.Items) != len(before.Items) {
		t.Fatalf("S3 child leaked into main stream: %d -> %d", len(before.Items), len(after.Items))
	}
	found := false
	for i := range after.Items {
		old, current := before.Items[i], after.Items[i]
		if current.ID == "s-child-progress:"+source.ToolUseID {
			found = true
			if current.Subtask == nil || current.Subtask.Steps != 4 || len(current.Subtask.Recent) != 3 {
				t.Fatalf("progress=%+v", current.Subtask)
			}
			// D9：派出回执先给模型（子任务的，不是主 turn 的 opus），读到子记录后补上深度。
			if old.Subtask.Model != "claude-sonnet-5-5" || old.Subtask.Effort != "" || current.Subtask.Model != "claude-sonnet-5-5" || current.Subtask.Effort != "high" {
				t.Fatalf("model=%+v -> %+v", old.Subtask, current.Subtask)
			}
		}
		old.Subtask, current.Subtask = nil, nil
		if !reflect.DeepEqual(old, current) {
			t.Fatalf("main stream changed at %d: %+v -> %+v", i, old, current)
		}
	}
	if !found {
		t.Fatal("parent agent action missing")
	}
	projection.FeedBatchNoDefer(lines[split:], time.Now().UnixMilli())
	tail.drainSubtasks(4)
	for _, item := range projection.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
		if item.ID == "s-child-progress:"+source.ToolUseID && (item.Subtask.State != wire.ConvSubtaskDone || len(item.Subtask.Recent) != 0) {
			t.Fatalf("terminal child retains recent steps: %+v", item.Subtask)
		}
	}
	if len(tail.childTails) != 0 {
		t.Fatal("terminal child tail still active")
	}
	// D9：已结束的子任务补读一次：深度补上，只读一次就收工。
	ended := convproj.New(convproj.Options{SessionID: "s-child-probe", Vendor: convproj.VendorClaude})
	ended.FeedBatchNoDefer(lines, time.Now().UnixMilli())
	probe := &claudeTodoTailer{sess: &ptySession{convProj: ended}, nativeTail: nativeTail{path: parent}}
	probe.drainSubtasks(4)
	for _, item := range ended.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
		if item.ID == "s-child-probe:"+source.ToolUseID && (item.Subtask.Effort != "high" || !probe.modelProbed[source.TaskID] || len(probe.modelProbes) != 0) {
			t.Fatalf("probe=%+v probed=%v", item.Subtask, probe.modelProbed)
		}
	}
	// 重新同步从头读主记录：子任务的读游标一起清掉，进度和模型照样回来。
	if err = os.WriteFile(parent, raw[:lines[split].Off], 0600); err != nil {
		t.Fatal(err)
	}
	link := &RelayLink{send: make(chan linkItem, 4), cfg: &Config{Archive: true}}
	link.onConvHelloAck([]string{"conv.store.v1"})
	stream := link.newConvStream("s-child-resync", convproj.VendorClaude, "", "", "")
	stream.proj = convproj.New(convproj.Options{SessionID: "s-child-resync", Vendor: convproj.VendorClaude})
	resync := &claudeTodoTailer{sess: &ptySession{convProj: stream.proj, convStream: stream, convVendor: convproj.VendorClaude}, nativeTail: nativeTail{path: parent}, state: newClaudeTodoState()}
	resync.drainAndEmit()
	stream.onState(wire.ConvStreamState{SessionID: "s-child-resync", State: "live", Gen: 1, Cursor: &wire.ConvCursor{Gen: 1, Files: []string{"other.jsonl"}}})
	resync.drainAndEmit()
	var again wire.ConvSubtask
	for _, item := range stream.proj.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
		if item.ID == "s-child-resync:"+source.ToolUseID {
			again = *item.Subtask
		}
	}
	if again.Steps != 4 || len(again.Recent) != 3 || again.Effort != "high" {
		t.Fatalf("progress lost after resync: %+v", again)
	}
}

// 子任务过程的现读：从 <主记录>/subagents 读子记录投成条目，按窗口与增量回；找不到记录 / 不是子任务动作回 not_found；
// 每个对话最多留 subtaskProcCacheMax 份投影。
func TestSubtaskProcessRequest(t *testing.T) {
	raw, err := os.ReadFile("../convproj/testdata/subtask/claude-completed.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	child, err := os.ReadFile("../convproj/testdata/subtask/claude-child-progress.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var sources map[string]struct {
		TaskID    string `json:"taskId"`
		ToolUseID string `json:"toolUseId"`
	}
	metadata, err := os.ReadFile("../convproj/testdata/subtask/provenance.json")
	if err != nil || json.Unmarshal(metadata, &sources) != nil {
		t.Fatal("provenance", err)
	}
	source := sources["completed"]
	projection := convproj.New(convproj.Options{SessionID: "s-proc", Vendor: convproj.VendorClaude})
	projection.FeedBatchNoDefer(subtaskLines(raw), time.Now().UnixMilli())
	root := t.TempDir()
	sess := &ptySession{sessionID: "s-proc", convProj: projection}
	sess.convSrcPath.Store(filepath.Join(root, "main.jsonl"))
	action := "s-proc:" + source.ToolUseID
	ask := func(cmd wire.ConvSubtaskRequest) wire.ConvSubtaskProcess {
		cmd.SessionID, cmd.ActionID = "s-proc", action
		return sess.subtaskProcess(cmd)
	}
	if got := ask(wire.ConvSubtaskRequest{}); got.OK || got.Reason != wire.ConvSubtaskProcessNotFound {
		t.Fatalf("no native record yet: %+v", got)
	}
	if err = os.MkdirAll(filepath.Join(root, "main", "subagents"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "main", "subagents", "agent-"+source.TaskID+".jsonl"), child, 0600); err != nil {
		t.Fatal(err)
	}
	full := ask(wire.ConvSubtaskRequest{})
	actions := 0
	for _, item := range full.Items {
		if item.Kind == wire.ConvKindAction {
			actions++
		}
	}
	if !full.OK || actions != 4 || full.HeadOmitted || full.Epoch == "" {
		t.Fatalf("full window: ok=%v actions=%d omitted=%v epoch=%q", full.OK, actions, full.HeadOmitted, full.Epoch)
	}
	if win := ask(wire.ConvSubtaskRequest{Limit: 2}); !win.OK || len(win.Items) != 2 || win.OlderSeq == 0 {
		t.Fatalf("limit window: %+v", win)
	}
	if delta := ask(wire.ConvSubtaskRequest{Epoch: full.Epoch, SinceRev: full.Rev}); !delta.OK || !delta.Delta || len(delta.Items) != 0 {
		t.Fatalf("nothing new since rev: %+v", delta)
	}
	// 前台子任务：主记录只有派出动作，回执做完才写；靠元数据里的 toolUseId 对上。
	raw, err = os.ReadFile("../convproj/testdata/subtask/claude-foreground.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	fg, lines := sources["foreground"], subtaskLines(raw)
	dir := filepath.Join(root, "fg", "subagents")
	write := func(name string, data []byte) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	meta := []byte(`{"agentType":"web-fetch","toolUseId":"` + fg.ToolUseID + `","requestShape":"foreground","finished":true}`)
	write("agent-"+fg.TaskID+".jsonl", child)
	write("agent-other.meta.json", []byte(`{"toolUseId":"toolu_nested"}`))
	write("agent-"+fg.TaskID+".meta.json", meta[:len(meta)/2])
	front := convproj.New(convproj.Options{SessionID: "s-proc", Vendor: convproj.VendorClaude})
	front.FeedBatchNoDefer(lines[:1], time.Now().UnixMilli())
	sess = &ptySession{sessionID: "s-proc", convProj: front}
	sess.convSrcPath.Store(filepath.Join(root, "fg.jsonl"))
	action = "s-proc:" + fg.ToolUseID
	if got := ask(wire.ConvSubtaskRequest{}); got.OK || len(front.ClaudeSubtaskAgents()) != 0 {
		t.Fatalf("partial or unmatched meta registered: %+v %v", got, front.ClaudeSubtaskAgents())
	}
	write("agent-"+fg.TaskID+".meta.json", meta)
	// 排在前面的文件卡住：本轮到此为止，下一轮也不越过它起新的读取。
	write("agent-0.meta.json", []byte(`{}`))
	hungFSPaths.Store(filepath.Join(dir, "agent-0.meta.json"), struct{}{})
	if got := ask(wire.ConvSubtaskRequest{}); got.OK {
		t.Fatalf("read past a hung meta: %+v", got)
	}
	hungFSPaths.Delete(filepath.Join(dir, "agent-0.meta.json"))
	if got := ask(wire.ConvSubtaskRequest{}); !got.OK {
		t.Fatalf("running foreground child not openable: %+v", got)
	}
	// 投影重建后定时读取也能重新登记；meta 的 finished 不改状态。
	front = convproj.New(convproj.Options{SessionID: "s-proc", Vendor: convproj.VendorClaude})
	front.FeedBatchNoDefer(lines[:1], time.Now().UnixMilli())
	sess.convProj = front
	tail := &claudeTodoTailer{sess: sess, nativeTail: nativeTail{path: filepath.Join(root, "fg.jsonl")}}
	tail.drainSubtasks(4)
	var running, done wire.ConvSubtask
	for _, item := range front.Snapshot(wire.ConvSnapshotRequest{Limit: 10}).Items {
		if item.ID == action {
			running = *item.Subtask
		}
	}
	if running.State != wire.ConvSubtaskRunning || running.Steps != 4 || len(running.Recent) != 3 {
		t.Fatalf("running foreground progress: %+v", running)
	}
	front.FeedBatchNoDefer(lines[1:], time.Now().UnixMilli())
	for _, item := range front.Snapshot(wire.ConvSnapshotRequest{Limit: 10}).Items {
		if item.ID == action {
			done = *item.Subtask
		}
	}
	if ids := front.ClaudeSubtaskAgents(); done.State != wire.ConvSubtaskDone || !reflect.DeepEqual(ids, []string{fg.TaskID}) {
		t.Fatalf("after receipt: %+v %v", done, ids)
	}
	cmd := wire.ConvSubtaskRequest{SessionID: "s-proc", ActionID: "s-proc:not-a-subtask"}
	if got := sess.subtaskProcess(cmd); got.OK || got.Reason != wire.ConvSubtaskProcessNotFound {
		t.Fatalf("unknown action: %+v", got)
	}
	for i := 0; i < 2*subtaskProcCacheMax; i++ {
		sess.subtaskChild(convproj.VendorClaude, filepath.Join(root, "other", string(rune('a'+i))), 0)
	}
	if n := len(sess.subtask.procs); n != subtaskProcCacheMax {
		t.Fatalf("cached projections=%d", n)
	}
}
