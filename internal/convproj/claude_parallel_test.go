package convproj

import (
	"fmt"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 并行工具调用：两个 tool_use 先后落盘，结果的 parentUuid 各指自己那条 tool_use。
// 第二个结果（父 = 第一条 tool_use，不是链尾）不能被当作回退分叉，否则兄弟条目被整条撤掉。
func TestClaudeParallelResultsKeepBothActions(t *testing.T) {
	p, sim, _ := newLiveProj(t, VendorClaude)
	openClaudeTurn(t, p, liveT0)
	p.FeedBatch(batch(
		cToolUse("a1", "u1", liveT0+10, "toolu_A", "Bash", `{"command":"echo a"}`),
		cToolUse("a2", "a1", liveT0+20, "toolu_B", "Bash", `{"command":"echo b"}`),
		cToolResult("rA", "a1", liveT0+30, "toolu_A", "a"), // 父是 a1，链尾是 a2
		cToolResult("rB", "a2", liveT0+40, "toolu_B", "b"), // 父是 a2，链尾已是 rA
	), liveT0+50)
	for _, id := range []string{"s1:toolu_A", "s1:toolu_B"} {
		if got, ok := sim.formal[id]; !ok || got.State != wire.ConvActionDone {
			t.Fatalf("%s 应在正式层且已完成：%+v ok=%v", id, got, ok)
		}
	}
}

// 真回退：新的用户提示接在链中间，旁支（含其中的动作）照旧撤回。
func TestClaudeRewindStillTruncates(t *testing.T) {
	p, sim, _ := newLiveProj(t, VendorClaude)
	openClaudeTurn(t, p, liveT0)
	p.FeedBatch(batch(
		cToolUse("a1", "u1", liveT0+10, "toolu_A", "Bash", `{"command":"echo a"}`),
		cToolResult("rA", "a1", liveT0+20, "toolu_A", "a"),
		cUser("u2", "u1", liveT0+30, "改道"),
	), liveT0+40)
	if _, ok := sim.formal["s1:toolu_A"]; ok {
		t.Fatal("回退到 u1 之后，旁支里的动作应被撤回")
	}
}

func TestClaudeRewindAfterStopClosesOnce(t *testing.T) {
	p, sim, _ := newLiveProj(t, VendorClaude)
	var turns []wire.ConvTurn
	var shapes []wire.ConvShape
	p.opt.TurnSink = func(turn wire.ConvTurn) { turns = append(turns, turn) }
	p.opt.ShapeSink = func(shape wire.ConvShape) { shapes = append(shapes, shape) }
	openClaudeTurn(t, p, liveT0)
	duration := func(id, parent string, at int64) string {
		return fmt.Sprintf(`{"type":"system","subtype":"turn_duration","uuid":%q,"parentUuid":%q,"timestamp":%q,"durationMs":10}`, id, parent, iso(at))
	}
	p.FeedBatch(batch(duration("base-done", "u1", liveT0+10)), liveT0+10)
	p.FeedBatch(batch(cUser("rewound", "base-done", liveT0+20, "stop before replying")), liveT0+20)
	id, _ := p.CurrentTurn()
	turns = nil
	if p.InterruptAtPrompt("different-turn", liveT0+30) {
		t.Fatal("停止确认不能收束另一轮")
	}
	if !p.InterruptAtPrompt(id, liveT0+30) || p.InterruptAtPrompt(id, liveT0+40) {
		t.Fatal("同一轮只能收束一次")
	}
	if len(turns) != 1 || turns[0].State != wire.ConvTurnInterrupted || turns[0].TurnKey != "rewound" {
		t.Fatalf("回卷应上报一次 interrupted：%+v", turns)
	}
	p.FeedBatch(batch(cToolUse("late", "rewound", liveT0+40, "toolu_late", "Bash", "{}")), liveT0+40)
	if got := sim.formal["s1:toolu_late"]; got.State != wire.ConvActionRunning || got.Turn != id {
		t.Fatalf("迟到动作应挂在刚收束的轮次上：%+v", got)
	}
	p.FeedBatch(batch(cUser("marker", "late", liveT0+50, "[Request interrupted by user]")), liveT0+50)
	if got := sim.formal["s1:toolu_late"]; got.State != wire.ConvActionInterrupted || len(turns) != 1 {
		t.Fatalf("迟到的中断标记只收尾动作：action=%+v turns=%+v", got, turns)
	}
	p.FeedBatch(batch(duration("late-duration", "marker", liveT0+60)), liveT0+60)
	if _, state := p.CurrentTurn(); state != wire.ConvTurnInterrupted || len(turns) != 1 ||
		len(shapes) != 1 || shapes[0].Fatal || shapes[0].RecordType != "turn_duration" || shapes[0].Field != "after_stop_settle" {
		t.Fatalf("迟到的时长只报一条形态诊断：state=%s shapes=%+v turns=%+v", state, shapes, turns)
	}
	p.FeedBatch(batch(cUser("retry", "base-done", liveT0+70, "submit again")), liveT0+70)
	if _, ok := sim.formal[id]; ok {
		t.Fatalf("同父的新输入应撤回旧轮 %s", id)
	}
	if _, ok := sim.formal["s1:rewound"]; ok {
		t.Fatal("同父的新输入应撤回被卷掉的气泡")
	}
	if next, state := p.CurrentTurn(); next == id || state != wire.ConvTurnRunning ||
		len(turns) != 2 || turns[1].TurnID != next || turns[1].State != wire.ConvTurnRunning {
		t.Fatalf("重提应开新轮：id=%s state=%s turns=%+v", next, state, turns)
	}
}
