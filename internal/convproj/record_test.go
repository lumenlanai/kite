package convproj

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

// 定格时开着的轮 / 动作都收成终态，没有 provisional，Counts 与条目一致。
func TestProjectionRecordClosesOpenItems(t *testing.T) {
	p := New(Options{SessionID: "s-record", Vendor: VendorClaude})
	p.mu.Lock()
	p.beginTurn("t1", 1000)
	p.st.put(wire.ConvItem{ID: p.id("u1"), Kind: wire.ConvKindUser, Text: "帮我看看发布脚本"})
	p.st.put(wire.ConvItem{ID: p.id("a1"), Kind: wire.ConvKindAction, ActionKind: wire.ConvActionRead, Tool: "Read", State: wire.ConvActionRunning})
	p.flushLocked()
	p.mu.Unlock()

	rec := p.Record(RecordOptions{MachineID: "m1", Vendor: VendorClaude, EndedAt: 2000, StartedAt: 1000})
	if rec.Schema != wire.ConvRecordSchema || rec.Version != wire.ConvRecordVersion {
		t.Fatalf("schema/version = %q/%d", rec.Schema, rec.Version)
	}
	if rec.SessionID != "s-record" || rec.Source != wire.ConvRecordSourceNative {
		t.Fatalf("session/source = %q/%q", rec.SessionID, rec.Source)
	}
	var sawTurn bool
	for _, it := range rec.Items {
		if it.Provisional {
			t.Fatalf("记录里不应有 provisional 条目：%+v", it)
		}
		if it.Kind == wire.ConvKindTurn {
			sawTurn = true
			if it.State == wire.ConvTurnRunning {
				t.Fatalf("开着的一轮应被收成终态，实际 %q", it.State)
			}
		}
	}
	if !sawTurn {
		t.Fatal("记录里少了轮条目")
	}
	if rec.Counts.Messages != 1 || rec.Counts.Actions != 1 {
		t.Fatalf("counts = %+v，期望 1 条消息 1 个动作", rec.Counts)
	}
	if rec.LastSeq < 2 {
		t.Fatalf("lastSeq = %d", rec.LastSeq)
	}
}

// 增量按「自某个 rev 以来变过的条目」取：旧条目原地更新也能取到。
func TestStoreDeltaSinceRev(t *testing.T) {
	p := New(Options{SessionID: "s-delta", Vendor: VendorClaude})
	p.mu.Lock()
	p.st.put(wire.ConvItem{ID: p.id("a"), Kind: wire.ConvKindAction, State: wire.ConvActionRunning})
	p.st.put(wire.ConvItem{ID: p.id("b"), Kind: wire.ConvKindText, Text: "撤回这条"})
	p.flushLocked()
	p.mu.Unlock()
	base := p.Snapshot(wire.ConvSnapshotRequest{})
	p.mu.Lock()
	item := *p.st.get(p.id("a"))
	item.State = wire.ConvActionDone
	item.Result = &wire.ConvActionResult{Preview: "迟到的动作结果"}
	p.st.put(item)
	p.st.retract(p.id("b"))
	p.st.put(wire.ConvItem{ID: p.id("c"), Kind: wire.ConvKindText, Text: "新增一"})
	p.st.put(wire.ConvItem{ID: p.id("d"), Kind: wire.ConvKindText, Text: "新增二"})
	p.flushLocked()
	p.mu.Unlock()
	delta := p.Snapshot(wire.ConvSnapshotRequest{Epoch: base.Epoch, SinceRev: base.Rev})
	if !delta.Delta || len(delta.Items) != 3 || len(delta.Retracted) != 1 || delta.Retracted[0] != p.id("b") {
		t.Fatalf("delta must contain old action update, two new rows and one retraction: %+v", delta)
	}
	if delta.Items[0].ID != p.id("a") || delta.Items[0].State != wire.ConvActionDone || delta.Items[0].Result == nil || delta.Items[0].Result.Preview != "迟到的动作结果" {
		t.Fatalf("late update lost: %+v", delta.Items[0])
	}
	for i, id := range []string{"a", "c", "d"} {
		if delta.Items[i].ID != p.id(id) {
			t.Fatalf("delta order=%+v", delta.Items)
		}
	}
	full := p.Snapshot(wire.ConvSnapshotRequest{Epoch: "other", SinceRev: base.Rev})
	if full.Delta || len(full.Items) != 3 {
		t.Fatalf("foreign epoch=%+v", full)
	}
}

// 旧归档宽容解析：用户 / 助手 / 动作 + 结果配对；终端明文整份一条。
func TestLegacyArchiveItems(t *testing.T) {
	jsonl := []byte(`{"type":"user","message":{"role":"user","content":"跑一下发布脚本"}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"我来跑"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"./scripts/release-prod.sh"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}}
`)
	items := LegacyArchiveItems("s-legacy", VendorClaude, jsonl, false)
	if len(items) != 3 {
		t.Fatalf("条目数 = %d，期望 3（用户 / 助手 / 动作）", len(items))
	}
	if items[0].Kind != wire.ConvKindUser || items[1].Kind != wire.ConvKindText {
		t.Fatalf("前两条应是 user/text：%q/%q", items[0].Kind, items[1].Kind)
	}
	action := items[2]
	if action.Kind != wire.ConvKindAction || action.ActionKind != wire.ConvActionCommand {
		t.Fatalf("第三条应是命令动作：%+v", action)
	}
	if action.Result == nil || action.State != wire.ConvActionDone {
		t.Fatalf("工具结果没配上：%+v", action)
	}
	if action.Summary == nil || action.Summary.Command != "./scripts/release-prod.sh" {
		t.Fatalf("摘要没取到命令：%+v", action.Summary)
	}
	if one := LegacyArchiveItems("s-text", VendorClaude, []byte("终端里的文字"), true); len(one) != 1 || one[0].Kind != wire.ConvKindText {
		t.Fatalf("终端明文应整份一条：%+v", one)
	}
}

// 检索正文只收用户 / 智能体 / 提问正文，并按上限保留头尾。
func TestRecordTextHeadTail(t *testing.T) {
	t.Run("multibyte", func(t *testing.T) {
		for _, unit := range []string{"中文结尾", "中a文🙂"} {
			rec := wire.ConvRecord{Items: []wire.ConvItem{{Kind: wire.ConvKindText, Text: strings.Repeat(unit, recordTextMaxBytes)}}}
			text := RecordText(rec)
			if !utf8.ValidString(text) {
				t.Fatal("截断后的正文含不完整 UTF-8 字符")
			}
			if len(text) > recordTextMaxBytes+64 || !strings.Contains(text, "\n…\n") {
				t.Fatalf("没有按上限保留头尾：%d", len(text))
			}
		}
	})
	// 明显超过上限（2.5 倍）：只超几十字节的话，「不截断」也能落进 max+64 的容忍带里，测不出来。
	head := make([]byte, 0, 64)
	for len(head) < recordTextMaxBytes*5/2 {
		head = append(head, 'a')
	}
	rec := wire.ConvRecord{Items: []wire.ConvItem{
		{Kind: wire.ConvKindUser, Text: "开头这一句"},
		{Kind: wire.ConvKindText, Text: "工具结果不进正文", Result: &wire.ConvActionResult{Preview: "工具结果不进正文"}},
		{Kind: wire.ConvKindThinking, Text: "思考不进正文"},
		{Kind: wire.ConvKindText, Text: string(head)},
		{Kind: wire.ConvKindText, Text: "结尾这一句"},
	}}
	text := RecordText(rec)
	if len(text) > recordTextMaxBytes+64 {
		t.Fatalf("检索正文没截断：%d", len(text))
	}
	if !strings.Contains(text, "开头这一句") || !strings.Contains(text, "结尾这一句") {
		t.Fatal("截断后头尾都要保留")
	}
	if strings.Contains(text, "思考不进正文") {
		t.Fatal("思考不该进检索正文")
	}
	if strings.Contains(text, "工具结果不进正文") {
		t.Fatal("没有关联编号的工具结果也不该进检索正文")
	}
}

// 记录视图的取窗与进行中的 store.window 逐字段一致（最新 / beforeSeq / limit / afterSeq 四种）。
func TestWindowItemsMatchesStoreWindow(t *testing.T) {
	p := New(Options{SessionID: "s-win", Vendor: VendorClaude})
	p.mu.Lock()
	for i := 0; i < 6; i++ {
		p.st.put(wire.ConvItem{ID: p.id("i" + strconv.Itoa(i)), Kind: wire.ConvKindText, Text: string(rune('a' + i))})
	}
	p.flushLocked()
	if len(p.st.order) != 6 {
		t.Fatalf("准备阶段条目数 = %d，期望 6", len(p.st.order))
	}
	all := make([]wire.ConvItem, 0, len(p.st.order))
	for _, it := range p.st.order {
		all = append(all, *it)
	}
	p.mu.Unlock()

	for _, req := range []wire.ConvSnapshotRequest{
		{},
		{BeforeSeq: 4},
		{BeforeSeq: 5, Limit: 2},
		{AfterSeq: 2, Limit: 2},
		{Limit: 3},
	} {
		want := p.Snapshot(req)
		got, older, more := WindowItems(all, req)
		if len(got) != len(want.Items) {
			t.Fatalf("req %+v：条目数 %d != %d", req, len(got), len(want.Items))
		}
		for i := range got {
			if got[i].ID != want.Items[i].ID || got[i].Seq != want.Items[i].Seq {
				t.Fatalf("req %+v：第 %d 条 %q/%d != %q/%d", req, i, got[i].ID, got[i].Seq, want.Items[i].ID, want.Items[i].Seq)
			}
		}
		if older != want.OlderSeq || more != want.More {
			t.Fatalf("req %+v：older/more %d/%v != %d/%v", req, older, more, want.OlderSeq, want.More)
		}
	}
}
