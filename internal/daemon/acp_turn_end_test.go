package daemon

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestACPTurnEndSendNow(t *testing.T) {
	// The peer declares the steer capability: B is held and offered to the running turn.
	for _, name := range []string{"read", "not_read", "end_first_read", "end_first_not_read", "end_timeout",
		"withdraw", "withdraw_late", "force_not_read", "force_read", "force_unanswered", "stop", "stop_read_first",
		"end_timeout_next_turn", "head_withdrawn", "head_expired", "force_error"} {
		t.Run("in_turn_"+name, func(t *testing.T) {
			r := newSteerRig(t)
			a := r.open()
			cmd := wire.TermDeliver{SessionID: r.s.id, DeliveryID: "B", Generation: "G1", Join: true, WhenBusy: "interject", Text: "请处理消息 B", Source: "mcp"}
			if name == "head_expired" {
				deadline := int64(1000)
				cmd.DeadlineInMs = &deadline
			}
			r.dispatch(wire.TypeTermDeliver, cmd)
			r.receipt("B", "written/native_queued")
			b := r.next("_kite/steer")
			var offered struct{ Prompt []struct{ Text string } }
			if json.Unmarshal(b.Params, &offered) != nil || len(offered.Prompt) == 0 || offered.Prompt[0].Text != "请处理消息 B" {
				t.Fatalf("steer params: %s", b.Params)
			}
			last := func(want string) {
				t.Helper()
				r.receipt("B", want)
				got := r.receipts("B")
				if len(got) != 2 || got[1].Generation != "G1" {
					t.Fatalf("B receipts: %+v", got)
				}
			}
			force := func() {
				r.dispatch(wire.TypeTermInput, wire.TermInput{SessionID: r.s.id, RequestID: "force", Intent: wire.TermInputIntentForceQueued})
			}
			forced := func(want string) {
				t.Helper()
				var got []string
				eventually(t, "force result "+want, func() bool {
					got = got[:0]
					for _, f := range r.out.ofType(wire.TypeTermInputResult) {
						var res wire.TermInputResult
						if f.Decode(&res) == nil && res.RequestID == "force" {
							got = append(got, res.Result+"/"+res.Reason)
						}
					}
					return len(got) != 0
				})
				if !slices.Equal(got, []string{want}) {
					t.Fatalf("force results: %v", got)
				}
			}
			stop := func() { r.dispatch(wire.TypeSessionStop, wire.SessionStop{SessionID: r.s.id}) }
			// sentOnce: B was not read, so it goes out as the next turn, exactly once.
			sentOnce := func() {
				t.Helper()
				next := r.prompt("B")
				r.quiet()
				if got := r.receipts("B"); len(got) != 1 || got[0].Outcome != "written" || got[0].Reason != "native_queued" {
					t.Fatalf("B before its own turn: %+v", got)
				}
				r.finish(next, "end_turn")
				last("delivered")
			}
			cancelRequest := func() {
				t.Helper()
				f := r.next("$/cancel_request")
				var params struct{ RequestID json.RawMessage }
				if json.Unmarshal(f.Params, &params) != nil || string(params.RequestID) != string(b.ID) {
					t.Fatalf("cancel request: %s, steer id %s", f.Params, b.ID)
				}
			}
			switch name {
			case "read":
				r.answer(b, "read")
				last("delivered")
				if got := r.users(); !slices.Equal(got, []string{"请处理消息 A", "请处理消息 B"}) {
					t.Fatalf("users: %v", got)
				}
				r.finish(a, "end_turn")
				r.quiet()
			case "not_read":
				r.answer(b, "not_read")
				r.quiet()
				r.send("C", "G1", "interject", true)
				r.receipt("C", "written/native_queued")
				r.quiet() // neither B again nor C ahead of it
				r.finish(a, "end_turn")
				sentOnce()
				c := r.prompt("C")
				r.finish(c, "end_turn")
				r.receipt("C", "delivered")
			case "end_first_read", "end_first_not_read":
				r.finish(a, "end_turn")
				r.receipt("A", "delivered")
				r.quiet()
				if got := r.out.turnStates(); !slices.Equal(got, []string{"running"}) {
					t.Fatalf("turn closed before the steer answer: %v", got)
				}
				if _, idle := r.s.holdIdleForUpgrade(nil, nil); idle {
					t.Fatal("a steering session is not idle")
				}
				if name == "end_first_read" {
					r.answer(b, "read")
					last("delivered")
					eventually(t, "turn closed", func() bool { return len(r.out.turnStates()) == 2 })
					r.quiet()
				} else {
					r.answer(b, "not_read")
					sentOnce()
				}
			case "end_timeout", "end_timeout_next_turn":
				r.finish(a, "end_turn")
				r.receipt("A", "delivered")
				r.send("D", "", "queue", false)
				r.receipt("D", "waiting/waiting_turn")
				last("not_confirmed/uncertain") // after the bounded wait
				r.receipt("D", "ready")
				r.send("D", "G2", "queue", false)
				d := r.prompt("D")
				if name == "end_timeout" {
					r.finish(d, "end_turn")
					r.receipt("D", "delivered")
				}
				r.answer(b, "read") // the late answer corrects the uncertain receipt
				r.receipt("B", "delivered")
				if name == "end_timeout_next_turn" {
					r.finish(d, "end_turn")
					r.receipt("D", "delivered")
				}
				r.quiet()
				eventually(t, "both turns closed", func() bool { return len(r.out.turnStates()) == 4 })
				r.s.mu.Lock()
				_, history, _, incomplete := r.s.rec.replayHistory()
				r.s.mu.Unlock()
				if incomplete || !slices.ContainsFunc(history, func(f dshHistoryFact) bool { return f.DeliveryID == "D" }) {
					t.Fatalf("late read broke the history: incomplete=%v %+v", incomplete, history)
				}
			case "withdraw", "withdraw_late":
				r.dispatch(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: r.s.id, DeliveryID: "B"})
				cancelRequest()
				if got := r.receipts("B"); len(got) != 1 {
					t.Fatalf("receipt before the answer: %+v", got)
				}
				if name == "withdraw" {
					r.answer(b, "not_read")
					last("failed/canceled")
				} else {
					r.answer(b, "read")
					last("delivered")
				}
				r.finish(a, "end_turn")
				r.quiet()
			case "force_not_read":
				force()
				cancelRequest()
				r.quiet() // no session/cancel before the answer
				r.answer(b, "not_read")
				r.next("session/cancel")
				forced("written/")
				r.finish(a, "cancelled")
				sentOnce()
			case "force_read":
				force()
				cancelRequest()
				r.answer(b, "read")
				forced("failed/nothing_queued")
				last("delivered")
				r.quiet()
				r.finish(a, "end_turn")
			case "force_unanswered":
				force()
				cancelRequest()
				r.next("session/cancel")
				forced("written/")
				r.answer(b, "not_read")
				r.finish(a, "cancelled")
				sentOnce()
			case "head_withdrawn", "head_expired":
				r.send("C", "G1", "interject", true)
				r.receipt("C", "written/native_queued")
				r.answer(b, "not_read")
				r.quiet()
				if name == "head_withdrawn" {
					r.dispatch(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: r.s.id, DeliveryID: "B"})
					last("failed/canceled")
				} else {
					last("failed/timeout")
				}
				r.answer(r.next("_kite/steer"), "read") // C is offered in the same turn
				r.receipt("C", "delivered")
				r.finish(a, "end_turn")
				r.quiet()
			case "force_error":
				force()
				cancelRequest()
				r.fail(b, -32000, "boom")
				forced("failed/nothing_queued")
				last("not_confirmed/uncertain")
				r.quiet() // the turn is not cancelled
				r.finish(a, "end_turn")
			case "stop", "stop_read_first":
				if name == "stop_read_first" {
					r.answer(b, "read")
					last("delivered")
				}
				stop()
				r.next("session/cancel")
				if name == "stop" {
					r.answer(b, "not_read")
				}
				r.finish(a, "cancelled")
				if name == "stop" {
					last("failed/returned_to_staged")
				} else {
					eventually(t, "turn closed", func() bool { return len(r.out.turnStates()) == 2 })
					last("delivered")
				}
				r.quiet()
			}
		})
	}
	for _, name := range []string{"natural", "force", "force_after_natural_finish", "stop", "withdraw"} {
		t.Run(name, func(t *testing.T) {
			r := newSendNowRig(t, "deepseek-harness", "0.0.1", dshHooks{})
			a := r.open()
			r.send("B", "", "interject", false)
			r.receipt("B", "ready")
			r.send("B", "G1", "interject", true)
			r.receipt("B", "written/native_queued")
			r.quiet()
			force := func() {
				r.dispatch(wire.TypeTermInput, wire.TermInput{SessionID: r.s.id, RequestID: "force", Intent: wire.TermInputIntentForceQueued})
			}
			switch name {
			case "force":
				force()
				r.next("session/cancel")
				r.quiet()
				r.finish(a, "cancelled")
			case "stop":
				r.dispatch(wire.TypeSessionStop, wire.SessionStop{SessionID: r.s.id})
				r.next("session/cancel")
				r.finish(a, "cancelled")
				r.receipt("B", "failed/returned_to_staged")
				r.quiet()
				return
			case "withdraw":
				r.dispatch(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: r.s.id, DeliveryID: "B"})
				r.receipt("B", "failed/canceled")
				r.finish(a, "end_turn")
				r.quiet()
				return
			default:
				r.finish(a, "end_turn")
			}
			b := r.prompt("B")
			if name == "force_after_natural_finish" {
				force()
				eventually(t, "force rejected when queue emptied", func() bool {
					for _, f := range r.out.ofType(wire.TypeTermInputResult) {
						var res wire.TermInputResult
						if f.Decode(&res) == nil && res.RequestID == "force" && res.Reason == "force_not_stopped" {
							return true
						}
					}
					return false
				})
				r.quiet()
			}
			r.finish(b, "end_turn")
			r.receipt("B", "delivered")
			got := r.receipts("B")
			if len(got) != 3 || got[1].Generation != "G1" || got[2].Generation != "G1" {
				t.Fatalf("borrowed generation receipts: %+v", got)
			}
		})
	}
}
