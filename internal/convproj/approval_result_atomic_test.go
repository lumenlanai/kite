package convproj

import (
	"fmt"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

type approvalResultView struct {
	t        *testing.T
	channel  string
	p        *Projection
	web      *webSim
	first    int
	formal   string
	lateLogs []string
}

func newApprovalResultView(t *testing.T, channel string, lateFormal bool) *approvalResultView {
	t.Helper()
	h := &approvalResultView{t: t, channel: channel, web: newWebSim(t)}
	h.p = New(Options{SessionID: "s1", Vendor: VendorClaude, Epoch: "approval-e", Pairing: NewPairing(), Sink: h.web.apply,
		LateApprovalResultSink: func(menuID string) { h.lateLogs = append(h.lateLogs, menuID) }})
	openClaudeTurn(t, h.p, liveT0)
	h.formal = cToolUse("a1", "u1", liveT0+1, "tool1", "Bash", `{"command":"rm -rf before/*"}`)
	if lateFormal {
		h.p.ObserveTool(ToolSignal{Event: ToolPre, ToolUseID: "tool1", ToolName: "Bash", Input: ToolInput{Command: "rm -rf before/*"}, ObservedAt: liveT0 + 1})
	} else {
		h.p.FeedBatchNoDefer(batch(h.formal), liveT0+2)
	}
	if !h.p.OpenWaiting(WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: "approval", ActionID: h.p.id("tool1"), Detail: "rm -rf before/*"}) {
		t.Fatal("approval fixture did not open")
	}
	h.first = len(h.web.deltas)
	return h
}

func (h *approvalResultView) card() wire.ConvItem {
	h.t.Helper()
	if h.channel == "frames" {
		if item, ok := h.web.formal[h.p.id("wait:approval")]; ok {
			return item
		}
	} else {
		for _, item := range h.p.Snapshot(wire.ConvSnapshotRequest{}).Items {
			if item.MenuID == "approval" {
				return item
			}
		}
	}
	h.t.Fatal("approval missing from public " + h.channel)
	return wire.ConvItem{}
}

func (h *approvalResultView) pending(stage string) {
	h.t.Helper()
	if got := h.card(); got.State != wire.ConvWaitOpen || got.Answer != "" {
		h.t.Fatalf("%s exposed an unfinished approval at %s: %+v", h.channel, stage, got)
	}
	if h.channel == "frames" {
		for _, delta := range h.web.deltas[h.first:] {
			if delta.Item != nil && delta.Item.MenuID == "approval" && delta.Item.State != wire.ConvWaitOpen {
				h.t.Fatalf("public frame exposed an unfinished approval at %s: %+v", stage, delta.Item)
			}
		}
	}
}

func (h *approvalResultView) final(state, answer string) {
	h.t.Helper()
	if got := h.card(); got.State != state || got.Answer != answer {
		h.t.Fatalf("%s approval final state: %+v; want %s/%s", h.channel, got, state, answer)
	}
	if h.channel == "frames" {
		closed := 0
		for _, delta := range h.web.deltas[h.first:] {
			if delta.Item != nil && delta.Item.MenuID == "approval" && delta.Item.State != wire.ConvWaitOpen {
				closed++
				if delta.Item.State != state || delta.Item.Answer != answer {
					h.t.Fatalf("public frame carried a false approval outcome: %+v", delta.Item)
				}
			}
		}
		if closed != 1 {
			h.t.Fatalf("final approval frames=%d; want one", closed)
		}
	}
}

// Run each public view separately: rollback evidence must actually reach both
// the snapshot assertion and the frame assertion, even when both are broken.
func TestApprovalWaitsForNativeResult(t *testing.T) {
	for _, channel := range []string{"snapshot", "frames"} {
		t.Run(channel, func(t *testing.T) {
			for _, name := range []string{"menu_grace", "post_failure", "post_success", "late_formal_record"} {
				t.Run(name, func(t *testing.T) {
					h := newApprovalResultView(t, channel, name == "late_formal_record")
					h.p.MenuGone("approval")
					h.pending("menu gone")
					if name == "post_failure" || name == "post_success" {
						event := ToolPostFail
						if name == "post_success" {
							event = ToolPost
						}
						h.p.ObserveTool(ToolSignal{Event: event, ToolUseID: "tool1", ToolName: "Bash", Input: ToolInput{Command: "rm -rf before/*"}, ObservedAt: liveT0 + 3000})
						h.pending("post hook without result")
					}
					h.p.ExpireWaitGrace("approval")
					h.pending("grace expired without result")
					if name == "late_formal_record" {
						h.p.FeedBatchNoDefer(batch(h.formal), liveT0+4000)
						h.pending("late formal action")
					}
					result, want := "The user doesn't want to proceed with this tool use.", wire.ConvAnswerDenied
					if name == "post_success" {
						result, want = "command completed", ""
					} // Existing final approval protocol.
					h.p.FeedBatchNoDefer(batch(cToolResult("r1", "a1", liveT0+4001, "tool1", result)), liveT0+4002)
					h.final(wire.ConvWaitAnswered, want)
				})
			}
		})
	}
}

func TestApprovalWithoutResultEndsAndIgnoresLateResult(t *testing.T) {
	for _, channel := range []string{"snapshot", "frames"} {
		t.Run(channel, func(t *testing.T) {
			h := newApprovalResultView(t, channel, false)
			h.p.ObserveTool(ToolSignal{Event: ToolPostFail, ToolUseID: "tool1", ToolName: "Bash", Input: ToolInput{Command: "rm -rf before/*"}, ObservedAt: liveT0 + 1000})
			h.pending("failure hook without result")
			h.p.MenuGone("approval")
			h.pending("menu gone")
			h.p.ExpireWaitGrace("approval")
			h.pending("grace expired while turn is still running")
			end := fmt.Sprintf(`{"type":"system","subtype":"turn_duration","uuid":"end1","parentUuid":"a1","timestamp":%q,"durationMs":5000}`, iso(liveT0+5000))
			h.p.FeedBatchNoDefer(batch(end), liveT0+5001)
			h.final(wire.ConvWaitEnded, "")
			h.p.FeedBatchNoDefer(batch(cToolResult("late-result", "end1", liveT0+6000, "tool1", "The user doesn't want to proceed with this tool use.")), liveT0+6001)
			h.final(wire.ConvWaitEnded, "")
			if len(h.lateLogs) != 1 || h.lateLogs[0] != "approval" {
				t.Fatalf("late ended approval must only be logged once: %+v", h.lateLogs)
			}
		})
	}
	// 「去终端处理」的提示卡不认别的动作、一轮结束即撤；同名两条并排时，后记下的那条不认领工具卡。
	h := newApprovalResultView(t, "snapshot", false)
	h.p.OpenWaiting(WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: "x" + ManualWaitSuffix})
	h.p.OpenWaiting(WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: "named", Tool: "mcp__demo__x"})
	h.p.ObserveTool(ToolSignal{Event: ToolPre, ToolUseID: "t2", ToolName: "mcp__demo__x", ObservedAt: liveT0 + 2})
	h.p.FeedBatchNoDefer(batch(cToolUse("a2", "a1", liveT0+3, "t3", "mcp__demo__x", `{}`)), liveT0+3)
	cards := func() map[string]wire.ConvItem {
		found := map[string]wire.ConvItem{}
		for _, item := range h.p.Snapshot(wire.ConvSnapshotRequest{}).Items {
			if item.Kind == wire.ConvKindWaiting {
				found[item.MenuID] = item
			}
		}
		return found
	}
	if got := cards(); len(got) != 3 || got["x"+ManualWaitSuffix].ActionID != "" || got["named"].ActionID != "" {
		t.Fatalf("a card claimed an action it cannot tell apart: %+v", got)
	}
	end := fmt.Sprintf(`{"type":"system","subtype":"turn_duration","uuid":"end2","parentUuid":"a2","timestamp":%q,"durationMs":5000}`, iso(liveT0+5000))
	h.p.FeedBatchNoDefer(batch(end), liveT0+5001)
	if _, left := cards()["x"+ManualWaitSuffix]; left {
		t.Fatalf("terminal notice outlived its turn: %+v", cards())
	}
}
