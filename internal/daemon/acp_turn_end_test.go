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
		"withdraw", "withdraw_late", "force_not_read", "force_read", "force_unanswered", "stop", "stop_read_first"} {
		t.Run("in_turn_"+name, func(t *testing.T) {
			r := newSteerRig(t)
			a := r.open()
			r.send("B", "G1", "interject", true)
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
				eventually(t, "force result "+want, func() bool {
					for _, f := range r.out.ofType(wire.TypeTermInputResult) {
						var res wire.TermInputResult
						if f.Decode(&res) == nil && res.RequestID == "force" && res.Result+"/"+res.Reason == want {
							return true
						}
					}
					return false
				})
			}
			stop := func() { r.dispatch(wire.TypeSessionStop, wire.SessionStop{SessionID: r.s.id}) }
			// sentOnce: B was not read, so it goes out as the next turn, exactly once.
			sentOnce := func() {
				t.Helper()
				next := r.prompt("B")
				r.quiet()
				r.finish(next, "end_turn")
				r.receipt("B", "delivered")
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
			case "end_timeout":
				r.finish(a, "end_turn")
				r.receipt("A", "delivered")
				r.send("D", "", "queue", false)
				r.receipt("D", "waiting/waiting_turn")
				last("not_confirmed/uncertain") // after the bounded wait
				r.receipt("D", "ready")
				r.send("D", "G2", "queue", false)
				r.finish(r.prompt("D"), "end_turn")
				r.receipt("D", "delivered")
				r.answer(b, "read")
				r.receipt("B", "delivered")
				r.quiet()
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
