package daemon

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestACPTurnEndSendNow(t *testing.T) {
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
