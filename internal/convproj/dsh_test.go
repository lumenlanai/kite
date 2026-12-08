package convproj

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func newDSHProj(t *testing.T) (*Projection, *[]string) {
	t.Helper()
	var turns []string
	p := New(Options{SessionID: "s1", Vendor: VendorDSH, Version: "test", Epoch: "e1", Pairing: NewPairing(),
		Now:      func() int64 { return 1000 },
		TurnSink: func(tn wire.ConvTurn) { turns = append(turns, tn.State) }})
	return p, &turns
}

func TestDSHProjectionThoughtTextLimit(t *testing.T) {
	p, _ := newDSHProj(t)
	p.DSHTurnOpen("limit", 1)
	p.DSHThought("thought", strings.Repeat("a", maxItemText+100), 2)
	it, ok := findKind(dshItems(p), wire.ConvKindThinking)
	if !ok || it.Text != strings.Repeat("a", maxItemText)+"…" {
		t.Fatalf("thought length = %d, limit = %d", len(it.Text), maxItemText)
	}
}

func dshItems(p *Projection) map[string]wire.ConvItem {
	out := map[string]wire.ConvItem{}
	snap := p.Snapshot(wire.ConvSnapshotRequest{})
	for _, it := range snap.Items {
		out[it.ID] = it
	}
	return out
}

func findKind(items map[string]wire.ConvItem, kind string) (wire.ConvItem, bool) {
	for _, it := range items {
		if it.Kind == kind {
			return it, true
		}
	}
	return wire.ConvItem{}, false
}

func TestDSHProjectionThoughtOrderAndEmpty(t *testing.T) {
	p, _ := newDSHProj(t)
	p.DSHTurnOpen("k", 1000)
	p.DSHThought("empty", "", 1001)
	p.DSHThought("thought:1", "first", 1002)
	p.DSHThought("thought:1", "first part", 1003)
	p.DSHAction("tool:1", "Read", wire.ConvActionRead, "Read", wire.ConvActionDone, "", 1004)
	p.DSHThought("thought:2", "second", 1005)
	p.DSHText("text:1", "answer", 1006)
	var got []string
	for _, it := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
		switch it.Kind {
		case wire.ConvKindThinking, wire.ConvKindText:
			got = append(got, it.Kind+":"+it.Text)
		case wire.ConvKindAction:
			got = append(got, it.Kind+":"+it.Tool)
		}
	}
	want := []string{wire.ConvKindThinking + ":first part", wire.ConvKindAction + ":Read", wire.ConvKindThinking + ":second", wire.ConvKindText + ":answer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// 一轮的开合：user / 正文 / 工具进同一轮，收尾带 EndReason。
func TestDSHProjectionTurnLifecycle(t *testing.T) {
	p, turns := newDSHProj(t)
	if !p.DSHTurnOpen("k1", 1000) {
		t.Fatal("没有开着的一轮时应能开")
	}
	if p.DSHTurnOpen("k2", 1001) {
		t.Fatal("已经有一轮开着，再开应返回 false")
	}
	p.DSHUser("user:d1", "你好", 1000, "d1", wire.ConvSourceKite, nil, nil)
	p.DSHText("text:1", "半", 1001)
	p.DSHText("text:1", "半句话", 1002) // 同编号只更新
	p.DSHAction("tool:1", "t1", wire.ConvActionCommand, "ls", wire.ConvActionRunning, "", 1003)
	p.DSHAction("tool:1", "t1", wire.ConvActionCommand, "ls", wire.ConvActionDone, "", 1004)
	p.DSHTurnClose("k1", wire.ConvTurnDone, "max_tokens", 1005)

	items := dshItems(p)
	text, ok := findKind(items, wire.ConvKindText)
	if !ok || text.Text != "半句话" {
		t.Fatalf("同编号的正文应被更新为全文：%+v", text)
	}
	act, ok := findKind(items, wire.ConvKindAction)
	if !ok || act.State != wire.ConvActionDone || act.StartedAt != 1003 || act.EndedAt != 1004 {
		t.Fatalf("工具条目的开始/结束时间或状态不对：%+v", act)
	}
	user, ok := findKind(items, wire.ConvKindUser)
	if !ok || user.DeliveryID != "d1" || user.Source != wire.ConvSourceKite {
		t.Fatalf("用户条目没带送达编号和来源：%+v", user)
	}
	turn, ok := findKind(items, wire.ConvKindTurn)
	if !ok || turn.EndReason != "max_tokens" {
		t.Fatalf("这一轮的收尾原因应是 max_tokens：%+v", turn)
	}
	if got := *turns; len(got) != 2 || got[0] != wire.ConvTurnRunning || got[1] != wire.ConvTurnDone {
		t.Fatalf("conv.turn 序列 %v，应为 running → done", got)
	}
}

// 工具行放的是用户能读的名字：ACP 的 title；不带 title 的更新保留已有名字、不清空；第一次就没有 title
// 时按种类归一个名字。调用编号只作标识，不进显示。
func TestDSHProjectionActionKeepsToolName(t *testing.T) {
	p, _ := newDSHProj(t)
	p.DSHTurnOpen("k1", 1000)
	p.DSHAction("tool:1", "Read file", wire.ConvActionRead, "Read file", wire.ConvActionRunning, "", 1001)
	p.DSHAction("tool:1", "", wire.ConvActionRead, "", wire.ConvActionDone, "", 1002)
	p.DSHAction("tool:2", "", wire.ConvActionSearch, "", wire.ConvActionRunning, "", 1003)
	p.DSHAction("tool:2", "", wire.ConvActionSearch, "", wire.ConvActionDone, "", 1004)

	items := dshItems(p)
	for _, want := range []struct{ id, name string }{{"s1:tool:1", "Read file"}, {"s1:tool:2", "Search"}} {
		it, ok := items[want.id]
		if !ok || it.Kind != wire.ConvKindAction {
			t.Fatalf("缺工具条目 %s：%+v", want.id, it)
		}
		if it.Tool != want.name {
			t.Fatalf("%s 的工具名应是 %q，实际 %q", want.id, want.name, it.Tool)
		}
		if it.Tool == it.ID {
			t.Fatalf("%s 的工具名不应是条目编号：%q", want.id, it.Tool)
		}
	}
	path := filepath.Join(t.TempDir(), "notes.md")
	old := "before\n"
	change, patch, ok := DSHEditChange(path, &old, "after\n", 64<<10)
	if !ok || !change.Diffable {
		t.Fatal("fixture edit unavailable")
	}
	result := &wire.ConvActionResult{Preview: "masked output", Bytes: 13}
	p.DSHActionOutcome("tool:1", result, []wire.ConvChange{change}, []string{patch})
	p.DSHAction("tool:1", "", wire.ConvActionRead, "", wire.ConvActionDone, "", 1005)
	if item := dshItems(p)["s1:tool:1"]; !reflect.DeepEqual(item.Result, result) || !reflect.DeepEqual(item.Changes, []wire.ConvChange{change}) {
		t.Fatalf("terminal update dropped existing outcome: %+v", item)
	}
	prefix, suffix := strings.Repeat("a\n", 9999), strings.Repeat("z\n", 10000)
	largeOld, largeNew := prefix+"old\n"+suffix, prefix+"new\n"+suffix
	excessLines := strings.Repeat("a\n", 100001)
	for _, tc := range []struct {
		name, path, newText, op, hunk string
		oldText                       *string
		budget                        int64
		ok, diffable                  bool
		added, removed                int // -1 means the count is absent
	}{
		{"relative", "notes.md", "new\n", "", "", &old, 64 << 10, false, false, -1, -1},
		{"equal", path, old, "", "", &old, 64 << 10, false, false, -1, -1},
		{"create", path, "one\ntwo\n", wire.ConvChangeCreate, "@@ -0,0 +1,2 @@", nil, 64 << 10, true, true, 2, 0},
		{"trailing newline", path, "after\n", wire.ConvChangeModify, "", &old, 64 << 10, true, true, 1, 1},
		{"large input, small edit", path, largeNew, wire.ConvChangeModify, "@@ -9997,7 +9997,7 @@", &largeOld, 64 << 10, true, true, 1, 1},
		{"large patch", path, strings.Repeat("x", 64<<10), wire.ConvChangeModify, "", &old, 256 << 10, true, false, 1, 1},
		{"too many lines", path, excessLines, wire.ConvChangeModify, "", &old, 256 << 10, true, false, -1, -1},
		{"short budget", path, "after\n", wire.ConvChangeModify, "", &old, 1, true, false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change, patch, ok := DSHEditChange(tc.path, tc.oldText, tc.newText, tc.budget)
			count := func(n *int) int {
				if n == nil {
					return -1
				}
				return *n
			}
			if ok != tc.ok || change.Op != tc.op || change.Diffable != tc.diffable || (patch != "") != tc.diffable ||
				!strings.Contains(patch, tc.hunk) || count(change.Added) != tc.added || count(change.Removed) != tc.removed {
				t.Fatalf("change=%+v added=%d removed=%d ok=%t patch=%q", change, count(change.Added), count(change.Removed), ok, patch)
			}
		})
	}
}

// 对象退出：开着的一轮记为 ended。
func TestDSHProjectionProcessExitEndsTurn(t *testing.T) {
	p, turns := newDSHProj(t)
	p.DSHTurnOpen("k1", 1000)
	p.DSHProcessExited(1010)
	if got := *turns; len(got) != 2 || got[1] != wire.ConvTurnEnded {
		t.Fatalf("进程退出应以 ended 收尾：%v", got)
	}
}

// 非阻塞提问卡（Queued）：没有开着的一轮也能放出来，轮结束不撤，对象退出标为已结束；
// 普通批准卡随轮结束撤回。
func TestDSHProjectionQueuedWaitSurvivesTurns(t *testing.T) {
	p, _ := newDSHProj(t)
	if !p.OpenWaiting(WaitingSpec{Kind: wire.ConvWaitChoice, MenuID: "ask1", Prompt: "选哪个", Queued: true,
		Options: []wire.ConvOption{{Index: 0, Label: "甲"}, {Index: 1, Label: "乙"}}}) {
		t.Fatal("非阻塞提问卡不依附于某一轮，没有开着的轮也应能放出来")
	}
	p.DSHTurnOpen("k1", 1000)
	p.OpenWaiting(WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: "perm1", Prompt: "允许吗"})
	p.DSHTurnClose("k1", wire.ConvTurnDone, "", 1005)

	items := dshItems(p)
	ask := items["s1:wait:ask1"]
	if ask.Kind != wire.ConvKindWaiting || ask.State != wire.ConvWaitOpen || !ask.WaitQueued {
		t.Fatalf("提问卡应跨轮保持打开且标记非阻塞：%+v", ask)
	}
	if perm := items["s1:wait:perm1"]; perm.State == wire.ConvWaitOpen {
		t.Fatalf("普通批准卡应随轮结束收起：%+v", perm)
	}
	p.DSHProcessExited(1010)
	if ask := dshItems(p)["s1:wait:ask1"]; ask.State != wire.ConvWaitEnded {
		t.Fatalf("对象退出后提问卡应标为已结束：%+v", ask)
	}
}
