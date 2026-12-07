package convproj

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

type subtaskProvenance struct {
	ToolUseID string `json:"toolUseId"`
	TaskID    string `json:"taskId"`
}

func subtaskSample(t *testing.T, state string) ([]byte, subtaskProvenance) {
	t.Helper()
	raw, err := os.ReadFile("testdata/subtask/provenance.json")
	if err != nil {
		t.Fatal(err)
	}
	var sources map[string]subtaskProvenance
	if err = json.Unmarshal(raw, &sources); err != nil {
		t.Fatal(err)
	}
	source, ok := sources[state]
	if !ok {
		t.Fatal("missing real source")
	}
	return readSample(t, "subtask/claude-"+state+".jsonl"), source
}
func subtaskItem(t *testing.T, p *Projection, id string) wire.ConvItem {
	t.Helper()
	for _, item := range p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems}).Items {
		if item.ID == p.id(id) {
			if item.Subtask == nil {
				t.Fatalf("agent action lacks subtask: %+v", item)
			}
			return item
		}
	}
	t.Fatalf("missing agent action %s", id)
	return wire.ConvItem{}
}
func subtaskBeforeNotification(t *testing.T, state string) (*Projection, *LineFeeder, []byte, subtaskProvenance) {
	t.Helper()
	raw, source := subtaskSample(t, state)
	p := New(Options{SessionID: "s-subtask", Vendor: VendorClaude})
	feeder := NewLineFeeder(p, 0)
	var rest []byte
	lines := bytes.SplitAfter(raw, []byte("\n"))
	for i, line := range lines {
		var record struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(line, &record) // 末尾的空行解不出来，照常往下喂
		if (record.Type == "user" || record.Type == "attachment") && bytes.Contains(line, []byte("<task-notification>")) {
			rest = bytes.Join(lines[i:], nil)
			break
		}
		feeder.Write(line)
	}
	if len(rest) == 0 {
		t.Fatal("real sample lacks terminal notification")
	}
	return p, feeder, rest, source
}

func TestClaudeSubtaskLifecycle(t *testing.T) {
	for _, state := range []string{"completed", "killed", "stopped"} {
		t.Run(state, func(t *testing.T) {
			p, feeder, rest, source := subtaskBeforeNotification(t, state)
			launch := subtaskItem(t, p, source.ToolUseID)
			if launch.State != wire.ConvActionDone || launch.Subtask.State != wire.ConvSubtaskRunning || !launch.Subtask.Background {
				t.Fatalf("S1 launch=%+v", launch)
			}
			feeder.Write(rest)
			done := subtaskItem(t, p, source.ToolUseID).Subtask
			want, failure := wire.ConvSubtaskStopped, wire.ConvSubtaskFailSessionEnded
			if state == "completed" {
				want, failure = wire.ConvSubtaskDone, ""
			}
			if state == "killed" {
				failure = wire.ConvSubtaskFailKilled
			}
			if done.State != want || done.Failure != failure || done.EndedAt <= done.StartedAt || len(done.Recent) != 0 {
				t.Fatalf("terminal=%+v", done)
			}
			if state == "completed" && (done.Tokens != 137202 || done.Steps != 24 || done.TokenBasis != wire.ConvTokenBasisClaude || done.Result == "") {
				t.Fatalf("lost reported result/usage: %+v", done)
			}
		})
	}
	// 后台 MCP 任务（call_tool 转后台及其完成通知，通知没有 tool-use-id）不是子任务：不新建，也不结束在跑的那一个。
	p, feeder, _, source := subtaskBeforeNotification(t, "completed")
	withSubtask := func() (n int) {
		for _, item := range p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems}).Items {
			if item.Subtask != nil {
				n++
			}
		}
		return n
	}
	before, count := p.Subtasks(), withSubtask()
	feeder.Write(readSample(t, "subtask/claude-mcp-background.jsonl"))
	if got := p.Subtasks(); got != before || withSubtask() != count || before.Running != 1 || subtaskItem(t, p, source.ToolUseID).Subtask.State != wire.ConvSubtaskRunning {
		t.Fatalf("后台 MCP 任务动了子任务：before=%+v after=%+v", before, p.Subtasks())
	}
}

func TestClaudeSubtaskUnknownStatus(t *testing.T) {
	p, feeder, rest, source := subtaskBeforeNotification(t, "completed")
	feeder.Write(bytes.ReplaceAll(rest, []byte("<status>completed</status>"), []byte("<status>future-status</status>")))
	if got := subtaskItem(t, p, source.ToolUseID).Subtask.State; got != wire.ConvSubtaskStopped {
		t.Fatalf("unknown state=%q", got)
	}
	if p.unknownCounts["subtask.status:future-status"] != 1 {
		t.Fatalf("unknown counts=%v", p.unknownCounts)
	}
}

func TestClaudeSubtaskNotificationByAgentID(t *testing.T) {
	raw, source := subtaskSample(t, "stopped")
	p := New(Options{SessionID: "s-agent-id", Vendor: VendorClaude})
	NewLineFeeder(p, 0).Write(raw)
	child := subtaskItem(t, p, source.ToolUseID).Subtask
	if child.State != wire.ConvSubtaskStopped || child.Failure != wire.ConvSubtaskFailSessionEnded || child.EndedAt <= child.StartedAt {
		t.Fatalf("notification without tool-use-id did not close original child: %+v", child)
	}
}

func TestProcessExitedStopsSubtasks(t *testing.T) {
	p, _, _, source := subtaskBeforeNotification(t, "completed")
	before := subtaskItem(t, p, source.ToolUseID).Subtask
	p.ProcessExited(before.StartedAt + 10000)
	child := subtaskItem(t, p, source.ToolUseID).Subtask
	if child.State != wire.ConvSubtaskStopped || child.Failure != wire.ConvSubtaskFailSessionEnded || child.EndedAt != before.StartedAt+10000 {
		t.Fatalf("S4=%+v", child)
	}
}

func TestRecordKeepsSubtask(t *testing.T) {
	p, feeder, rest, source := subtaskBeforeNotification(t, "completed")
	feeder.Write(rest)
	before := subtaskItem(t, p, source.ToolUseID).Subtask
	rec := p.Record(RecordOptions{MachineID: "m1", EndedAt: before.EndedAt + 1000})
	found := false
	for _, item := range rec.Items {
		if item.ID == p.id(source.ToolUseID) {
			if !reflect.DeepEqual(item.Subtask, before) {
				t.Fatalf("record dropped/changed child: %+v", item.Subtask)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("record dropped agent action")
	}
	p, _, _, source = subtaskBeforeNotification(t, "completed")
	running := *subtaskItem(t, p, source.ToolUseID).Subtask
	rec = p.Record(RecordOptions{MachineID: "m1", EndedAt: running.StartedAt + 5000})
	for _, item := range rec.Items {
		if item.ID == p.id(source.ToolUseID) {
			child := item.Subtask
			if child == nil || child.State != wire.ConvSubtaskStopped || child.Failure != wire.ConvSubtaskFailSessionEnded || child.EndedAt != running.StartedAt+5000 || child.Title != running.Title || child.Role != running.Role || len(child.Recent) != 0 {
				t.Fatalf("record did not retain and stop running child: %+v", child)
			}
			return
		}
	}
	t.Fatal("record dropped running agent action")
}

func TestClaudeSubtaskFailedAndForeground(t *testing.T) {
	for _, state := range []string{"foreground", "failed"} {
		t.Run(state, func(t *testing.T) {
			raw, source := subtaskSample(t, state)
			p := New(Options{SessionID: "s-a5", Vendor: VendorClaude})
			NewLineFeeder(p, 0).Write(raw)
			item := subtaskItem(t, p, source.ToolUseID)
			child := item.Subtask
			if child.EndedAt <= child.StartedAt || len(child.Recent) != 0 {
				t.Fatalf("terminal=%+v", child)
			}
			// D9：模型来自派出回执（失败的那条是故意写错的名字，原样保留），没有深度。
			if want := map[string]string{"foreground": "claude-haiku-5-5", "failed": "claude-xkg-intentionally-unavailable"}[state]; child.Model != want || child.Effort != "" {
				t.Fatalf("model=%q effort=%q", child.Model, child.Effort)
			}
			if state == "foreground" {
				if child.State != wire.ConvSubtaskDone || child.Background || !bytes.Contains([]byte(child.Result), []byte("FRONT_OK")) || child.Tokens != 38886 || child.Steps != 1 || child.TokenBasis != wire.ConvTokenBasisClaude {
					t.Fatalf("foreground=%+v", child)
				}
			} else if child.State != wire.ConvSubtaskFailed || !child.Background || item.State != wire.ConvActionDone {
				t.Fatalf("background failure=%+v", item)
			}
		})
	}
}

func TestClaudeSubtaskHandback(t *testing.T) {
	raw, source := subtaskSample(t, "handback")
	p := New(Options{SessionID: "s-handback", Vendor: VendorClaude})
	feeder := NewLineFeeder(p, 0)
	handbackSeen := false
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		var record claudeRecord
		_ = json.Unmarshal(line, &record) // 末尾的空行解不出来，照常往下喂
		before := len(p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items)
		feeder.Write(line)
		if record.Origin != nil && record.Origin.Handback {
			child := subtaskItem(t, p, source.ToolUseID).Subtask
			if child.Result != "CLI_CHILD_DONE" || child.State != wire.ConvSubtaskRunning {
				t.Fatalf("handback=%+v", child)
			}
			if len(p.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items) != before {
				t.Fatal("child peer message entered main stream")
			}
			handbackSeen = true
		}
	}
	child := subtaskItem(t, p, source.ToolUseID).Subtask
	if !handbackSeen || child.State != wire.ConvSubtaskDone || child.Result != "CLI_CHILD_DONE" || child.Tokens != 47295 || child.Steps != 3 || child.TokenBasis != wire.ConvTokenBasisClaude {
		t.Fatalf("notification replaced real report or lost usage: %+v", child)
	}
}

// 子任务自己的过程：同一份子记录，主对话的投影不收（sidechain），子任务投影（Child）收成动作；
// 派出它的那条动作能回答自己的原生记录编号，不是带子任务的动作就答不出。
func TestClaudeSubtaskChildProcess(t *testing.T) {
	child := readSample(t, "subtask/claude-child-progress.jsonl")
	itemsOf := func(opt Options) []wire.ConvItem {
		opt.SessionID, opt.Vendor = "s-child", VendorClaude
		p := New(opt)
		NewLineFeeder(p, 0).Write(child)
		return p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems}).Items
	}
	if main := itemsOf(Options{}); len(main) != 0 {
		t.Fatalf("sidechain leaked into main projection: %+v", main)
	}
	var actions int
	for _, it := range itemsOf(Options{Child: true}) {
		if it.Kind == wire.ConvKindAction {
			actions++
		}
	}
	if actions != 4 {
		t.Fatalf("child projection actions=%d", actions)
	}
	p, _, _, source := subtaskBeforeNotification(t, "completed")
	id := subtaskItem(t, p, source.ToolUseID).ID
	if vendor, key, ok := p.SubtaskSource(id); !ok || vendor != VendorClaude || key != source.TaskID || !p.SubtaskActionExists(id) {
		t.Fatalf("source=%q %q %v", vendor, key, ok)
	}
	if _, _, ok := p.SubtaskSource("s-subtask:nope"); ok || p.SubtaskActionExists("s-subtask:nope") {
		t.Fatal("unknown action answered")
	}
}
