package convproj

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── 网页视角的模拟器：逐帧应用变化帧，每一帧之后都校验 I2（同一编号不同时在两层）与 rev 连续 ──────────

type webSim struct {
	t      *testing.T
	formal map[string]wire.ConvItem
	live   map[string]wire.ConvItem
	rev    int64
	deltas []wire.ConvDelta
}

func newWebSim(t *testing.T) *webSim {
	return &webSim{t: t, formal: map[string]wire.ConvItem{}, live: map[string]wire.ConvItem{}}
}

func (w *webSim) apply(d wire.ConvDelta) {
	w.t.Helper()
	if w.rev != 0 && d.Rev != w.rev+1 {
		w.t.Fatalf("rev 不连续：%d → %d", w.rev, d.Rev)
	}
	w.rev = d.Rev
	w.deltas = append(w.deltas, d)
	switch d.Op {
	case wire.ConvOpUpsert:
		w.formal[d.Item.ID] = *d.Item
	case wire.ConvOpRetract:
		delete(w.formal, d.ID)
	case wire.ConvOpLive:
		if d.Item != nil || d.Live == nil {
			w.t.Fatalf("op=live 必须只带 live：%+v", d)
		}
	}
	if d.Live != nil {
		w.live = map[string]wire.ConvItem{}
		for _, a := range d.Live.Actions {
			if !a.Provisional {
				w.t.Fatalf("进行中层里出现非 provisional 条目 %s", a.ID)
			}
			w.live[a.ID] = a
		}
	}
	for id := range w.live {
		if _, both := w.formal[id]; both {
			w.t.Fatalf("rev %d：编号 %s 同时在正式层与进行中层（I2）", d.Rev, id)
		}
	}
}

func newLiveProj(t *testing.T, vendor string) (*Projection, *webSim, *clock) {
	t.Helper()
	sim := newWebSim(t)
	clk := &clock{ms: liveT0}
	p := New(Options{SessionID: "s1", Vendor: vendor, Version: "test", Epoch: "e1",
		Sink: sim.apply, Pairing: NewPairing(), Now: clk.now})
	return p, sim, clk
}

func TestIdleCompactingShownAndClearedByBoundaryOrScreen(t *testing.T) {
	p, sim, _ := newLiveProj(t, VendorClaude)
	p.ObserveCompacting("hook", liveT0)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Compacting == nil || len(sim.deltas) == 0 || sim.deltas[len(sim.deltas)-1].Op != wire.ConvOpCompacting || sim.deltas[len(sim.deltas)-1].Compacting == nil {
		t.Fatal("空闲钩子应显示并广播压缩中")
	}
	boundary := fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":"boundary","timestamp":%q}`, iso(liveT0+200))
	p.FeedBatchNoDefer(batch(boundary), liveT0+200)
	last := sim.deltas[len(sim.deltas)-1]
	if p.Snapshot(wire.ConvSnapshotRequest{}).Compacting != nil || last.Op != wire.ConvOpCompacting || last.Compacting != nil {
		t.Fatalf("原生结束应撤除压缩中：%+v", last)
	}
	encoded, err := json.Marshal(last)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, present := fields["compacting"]; present {
		t.Fatalf("撤除帧不应带 compacting 字段：%s", encoded)
	}
	p.ObserveCompacting("hook", liveT0+300)
	p.FeedBatchNoDefer(batch(cUser("new-turn", "", liveT0+1300, "hello")), liveT0+1300)
	snap := p.Snapshot(wire.ConvSnapshotRequest{})
	if snap.Compacting != nil || snap.Turn == nil || snap.Turn.Compacting == nil {
		t.Fatalf("开轮应转移压缩状态：%+v", snap)
	}
	// J3: an assistant tool call ends the compaction inherited from idle.
	p.FeedBatchNoDefer(batch(cToolUse("activity", "new-turn", liveT0+1400, "tool-1", "mcp__lumenlan__call_tool", `{}`)), liveT0+1400)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Turn.Compacting != nil {
		t.Fatal("开轮继承的压缩应在新产出后撤除")
	}

	// J1: a PreCompact hook during a tool call is background preparation.
	prior := len(sim.deltas)
	p.ObserveCompacting("hook", liveT0+1500)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Turn.Compacting != nil {
		t.Fatal("工具执行中收到的 PreCompact 不应显示压缩")
	}
	for _, delta := range sim.deltas[prior:] {
		if delta.Op == wire.ConvOpCompacting || delta.Item != nil && delta.Item.Compacting != nil {
			t.Fatalf("后台预算不应广播压缩：%+v", delta)
		}
	}

	// J2: a summary is not progress. A result can arrive for a tool call
	// that precedes the retained part of the transcript.
	p, _, _ = newLiveProj(t, VendorClaude)
	p.FeedBatchNoDefer(batch(cUser("user", "", liveT0, "hello")), liveT0)
	p.ObserveCompacting("hook", liveT0+100)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Turn.Compacting == nil {
		t.Fatal("没有工具在执行时，应显示钩子开始的压缩")
	}
	summary := fmt.Sprintf(`{"type":"user","uuid":"summary","parentUuid":"user","timestamp":%q,"isCompactSummary":true,"message":{"role":"user","content":"summary"}}`, iso(liveT0+200))
	p.FeedBatchNoDefer(batch(summary), liveT0+200)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Turn.Compacting == nil {
		t.Fatal("压缩摘要不算新产出")
	}
	p.FeedBatchNoDefer(batch(cToolResult("activity", "summary", liveT0+300, "prior-tool", "ok")), liveT0+300)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Turn.Compacting != nil {
		t.Fatal("新的工具结果应撤除压缩")
	}
	p.ObserveCompacting("hook", liveT0+400)
	boundary = fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":"boundary-2","timestamp":%q}`, iso(liveT0+500))
	p.FeedBatchNoDefer(batch(boundary), liveT0+500)
	if p.Snapshot(wire.ConvSnapshotRequest{}).Turn.Compacting != nil {
		t.Fatal("轮内原生压缩边界应撤除压缩")
	}

	p, _, _ = newLiveProj(t, VendorClaude)
	start := time.UnixMilli(liveT0)
	p.ObserveCompactingScreen(CompactScreenCompacting, true, start)
	p.ObserveCompactingScreen(CompactScreenUnknown, false, start.Add(time.Second))
	p.ObserveCompactingScreen(CompactScreenUnknown, false, start.Add(11*time.Second))
	if p.Snapshot(wire.ConvSnapshotRequest{}).Compacting == nil {
		t.Fatal("输入框不可读时不能撤除")
	}
	p.ObserveCompactingScreen(CompactScreenUnknown, true, start.Add(11*time.Second))
	if p.Snapshot(wire.ConvSnapshotRequest{}).Compacting != nil {
		t.Fatal("消失满 10 秒且输入框可读时应撤除")
	}
}

type clock struct{ ms int64 }

func (c *clock) now() int64 { return c.ms }

const liveT0 = int64(1_792_000_000_000)

func iso(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

// ── Claude 记录行 ────────────────────────────────────────────────────────────

func cUser(uuid, parent string, at int64, text string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%s,"timestamp":%q,"message":{"role":"user","content":%q}}`, uuid, parentJSON(parent), iso(at), text)
}

func cToolUse(uuid, parent string, at int64, id, name, input string) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%s,"timestamp":%q,"message":{"id":"m-%s","model":"claude-x","content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]}}`,
		uuid, parentJSON(parent), iso(at), uuid, id, name, input)
}

func cToolResult(uuid, parent string, at int64, id, text string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%s,"timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}}`,
		uuid, parentJSON(parent), iso(at), id, text)
}

func parentJSON(p string) string {
	if p == "" {
		return "null"
	}
	return fmt.Sprintf("%q", p)
}

func batch(lines ...string) []Line {
	var out []Line
	off := int64(0)
	for _, l := range lines {
		b := []byte(l)
		out = append(out, Line{Data: b, Off: off, End: off + int64(len(b)) + 1})
		off += int64(len(b)) + 1
	}
	return out
}

func openClaudeTurn(t *testing.T, p *Projection, at int64) {
	t.Helper()
	if n := p.FeedBatch(batch(cUser("u1", "", at, "go")), at); n != 1 {
		t.Fatalf("开轮的行没吃掉：%d", n)
	}
}

// ── Claude ────────────────────────────────────────────────────────────────────
