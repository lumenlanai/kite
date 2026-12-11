package convproj

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestNavWeightGolden(t *testing.T) {
	cases := []struct {
		it   wire.ConvItem
		want int64
	}{
		{wire.ConvItem{Kind: wire.ConvKindUser, Text: "你好", Attachments: []wire.ConvAttachment{{Name: "a"}}}, 202},
		{wire.ConvItem{Kind: wire.ConvKindText, Text: "abcd"}, 44},
		{wire.ConvItem{Kind: wire.ConvKindWaiting, Prompt: strings.Repeat("x", 2001)}, 2200},
		{wire.ConvItem{Kind: wire.ConvKindThinking, Text: "ignored"}, 40},
		{wire.ConvItem{Kind: wire.ConvKindText, Text: strings.Repeat("字", 20001)}, 20040},
	}
	for _, c := range cases {
		if got := NavWeight(&c.it); got != c.want {
			t.Fatalf("kind=%s got=%d want=%d", c.it.Kind, got, c.want)
		}
	}
}
func TestNavIndexOffsetsProportional(t *testing.T) {
	u := func(seq int64) *wire.ConvItem {
		return &wire.ConvItem{ID: fmt.Sprint(seq), Seq: seq, Kind: wire.ConvKindUser, Source: wire.ConvSourceTerminal}
	}
	x := &wire.ConvItem{Kind: wire.ConvKindText, Text: strings.Repeat("x", 40)}
	a := BuildNavIndex([]*wire.ConvItem{u(1), x, u(2)}, 0)
	x.Text = strings.Repeat("x", 120)
	b := BuildNavIndex([]*wire.ConvItem{u(1), x, u(2)}, 0)
	if b.Entries[1].Off-a.Entries[1].Off != 80 {
		t.Fatalf("offsets: %v %v", a, b)
	}
}
func TestNavIndexUserOnly(t *testing.T) {
	items := []*wire.ConvItem{
		{ID: "terminal", Seq: 1, Kind: "user", Source: "terminal"},
		{ID: "session", Seq: 2, Kind: "user", Source: "terminal", Sender: &wire.ConvSender{Kind: "session"}},
		{ID: "system", Seq: 3, Kind: "user", Sender: &wire.ConvSender{Kind: "system"}},
		{ID: "user", Seq: 4, Kind: "user", Sender: &wire.ConvSender{Kind: "user"}},
		{ID: "unknown", Seq: 5, Kind: "user"},
	}
	got := BuildNavIndex(items, 0)
	if len(got.Entries) != 2 || got.Entries[0].ID != "terminal" || got.Entries[1].ID != "user" {
		t.Fatalf("entries: %+v", got.Entries)
	}
}
func TestNavHeadRules(t *testing.T) {
	h, c := NavHead("\r\n  \x01你好 \nignored")
	if h != "你好" || c {
		t.Fatalf("%q %v", h, c)
	}
	h, c = NavHead(strings.Repeat("字", 121))
	if len([]rune(h)) != 120 || !c {
		t.Fatalf("%q %v", h, c)
	}
	ix := BuildNavIndex([]*wire.ConvItem{{Kind: "user", Source: "terminal", Seq: 1, Attachments: []wire.ConvAttachment{{Name: "photo.png"}}}}, 0)
	if ix.Entries[0].Head != "" || ix.Entries[0].Att != "photo.png" {
		t.Fatal(ix)
	}
}
func TestNavIndexBudgetPaging(t *testing.T) {
	var items []*wire.ConvItem
	for i := 1; i <= 5000; i++ {
		items = append(items, &wire.ConvItem{ID: fmt.Sprint(i), Seq: int64(i), Kind: "user", Source: "terminal"})
	}
	first := BuildNavIndex(items, 0)
	if !first.More || len(first.Entries) != 4000 {
		t.Fatal(len(first.Entries), first.More)
	}
	second := BuildNavIndex(items, first.Entries[len(first.Entries)-1].Seq)
	if second.More || len(second.Entries) != 1000 || second.Entries[0].Seq != 4001 || second.Total != first.Total {
		t.Fatal(second.More, len(second.Entries))
	}
	// Hit the byte budget independently of the entry-count cap.
	items = nil
	for i := 1; i <= 600; i++ {
		items = append(items, &wire.ConvItem{ID: fmt.Sprintf("%04d%s", i, strings.Repeat("x", 1024)), Seq: int64(i), Kind: "user", Source: "terminal"})
	}
	first = BuildNavIndex(items, 0)
	if !first.More || len(first.Entries) == 0 || len(first.Entries) >= len(items) {
		t.Fatalf("byte budget did not paginate: %d more=%v", len(first.Entries), first.More)
	}
	second = BuildNavIndex(items, first.Entries[len(first.Entries)-1].Seq)
	if second.More || len(first.Entries)+len(second.Entries) != len(items) || second.Entries[0].Seq != first.Entries[len(first.Entries)-1].Seq+1 {
		t.Fatalf("byte-budget continuation lost or repeated entries: %d + %d", len(first.Entries), len(second.Entries))
	}

	p := New(Options{Vendor: VendorDSH})
	p.DSHUser("first", "原话", 1, "", wire.ConvSourceTerminal, nil, nil)
	p.DSHText("body", "正文", 2)
	p.DSHUser("last", "接着说", 3, "", wire.ConvSourceTerminal, nil, nil)
	checkIndex := func(stage string) {
		t.Helper()
		want := BuildNavIndex(p.st.order, 0)
		got := p.Snapshot(wire.ConvSnapshotRequest{IndexOnly: true}).Index
		if !reflect.DeepEqual(got, &want) {
			t.Fatalf("%s: index = %+v, want %+v", stage, got, want)
		}
	}
	checkIndex("put")
	p.DSHUser("first", strings.Repeat("改", NavHeadRunes+1), 1, "", wire.ConvSourceTerminal, nil, nil)
	checkIndex("replace")
	p.dshLocked(func() { p.retractItem(p.id("body")) })
	checkIndex("retract")
}
func TestWindowAround(t *testing.T) {
	var items []wire.ConvItem
	for i := 1; i <= 10; i++ {
		if i != 5 {
			items = append(items, wire.ConvItem{ID: fmt.Sprint(i), Seq: int64(i), Text: "x"})
		}
	}
	got, older, more := WindowItems(items, wire.ConvSnapshotRequest{AroundSeq: 5, Limit: 6})
	if len(got) != 6 || got[2].Seq != 4 || older != 2 || !more {
		t.Fatalf("%+v older=%d more=%v", got, older, more)
	}
	got, _, _ = WindowItems(items, wire.ConvSnapshotRequest{AroundSeq: 1, Limit: 3})
	if len(got) != 3 || got[0].Seq != 1 {
		t.Fatal(got)
	}
	got, _, _ = WindowItems(items, wire.ConvSnapshotRequest{AroundSeq: 99, Limit: 3})
	if len(got) != 3 || got[2].Seq != 10 {
		t.Fatal(got)
	}
	items[3].Text = strings.Repeat("x", SnapshotBudgetBytes+1)
	got, _, _ = WindowItems(items, wire.ConvSnapshotRequest{AroundSeq: 4, Limit: 6})
	if len(got) != 1 || got[0].Seq != 4 {
		t.Fatal(len(got))
	}
}
func TestSnapshotFeatures(t *testing.T) {
	p := New(Options{Vendor: VendorDSH})
	s := p.Snapshot(wire.ConvSnapshotRequest{IndexOnly: true})
	if len(s.Support.Features) != 1 || s.Index == nil {
		t.Fatal(s)
	}
	q := New(Options{Vendor: "unknown"})
	s = q.Snapshot(wire.ConvSnapshotRequest{Index: true})
	if len(s.Support.Features) != 0 || s.Index != nil {
		t.Fatal(s)
	}
}
func TestSnapshotAroundOmitsTurnLive(t *testing.T) {
	p := New(Options{Vendor: VendorDSH})
	p.turnID = "turn"
	p.turnOpen = true
	p.st.put(wire.ConvItem{ID: "turn", Kind: "turn"})
	for i := 0; i < 5; i++ {
		p.st.put(wire.ConvItem{ID: fmt.Sprint(i), Kind: "text"})
	}
	if snap := p.Snapshot(wire.ConvSnapshotRequest{}); snap.Turn == nil || snap.Live == nil {
		t.Fatal("latest missing turn or live")
	}
	if snap := p.Snapshot(wire.ConvSnapshotRequest{AroundSeq: 2, Limit: 2}); snap.Turn != nil || snap.Live != nil {
		t.Fatal("around has turn or live")
	}
	if snap := p.Snapshot(wire.ConvSnapshotRequest{AfterSeq: 1, Limit: 2}); snap.Turn != nil || snap.Live != nil {
		t.Fatal("partial after has turn or live")
	}
}

func TestWindowAfterAtEnd(t *testing.T) {
	items := []wire.ConvItem{{ID: "one", Seq: 1}, {ID: "three", Seq: 3}, {ID: "five", Seq: 5}}
	for _, tc := range []struct {
		name  string
		items []wire.ConvItem
		after int64
		want  []int64
		older int64
	}{
		{"empty", nil, 7, nil, 0},
		{"equal", items, 5, nil, 0},
		{"greater", items, 6, nil, 0},
		{"last-only", items, 4, []int64{5}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, older, more := WindowItems(tc.items, wire.ConvSnapshotRequest{AfterSeq: tc.after})
			if len(got) != len(tc.want) || older != tc.older || more {
				t.Fatalf("got=%+v older=%d more=%v", got, older, more)
			}
			for i, seq := range tc.want {
				if got[i].Seq != seq {
					t.Fatalf("got=%+v", got)
				}
			}
		})
	}
}
