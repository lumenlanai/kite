package relay

import (
	"context"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/wire"
)

func TestTurnEndForceAndRequeue(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"turn_end", "join", "withdraw"} {
		t.Run(mode, func(t *testing.T) {
			a, dc, s, gen := newSendNowRelay(t, map[string]string{"turn_end": "turn_end", "join": "join", "withdraw": "turn_end"}[mode])
			pending, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
				ID: "ordinary", Text: "下一轮排队消息", At: a.staged.nowMs(), Owner: "alice", Source: "web"}}, nil)
			if err != nil || !pending.OK {
				t.Fatalf("stage: %+v %v", pending, err)
			}
			d, _ := sendAndReady(t, a, dc, s.ID, "B", "interject")
			if mode == "join" {
				if _, err := a.sendQueueForceInput(ctx, "alice", s); err == nil || err.Error() != "nothing_queued" {
					t.Fatalf("force in join: %v", err)
				}
				a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: "written"})
				a.failInterruptedJoins(s.ID)
				got, err := a.deliveries.lookup(ctx, "alice", s.ID, "B")
				if err != nil || got.Outcome != "written" || got.State != "done" {
					t.Fatalf("relay rewrote an ACP join: %+v, %v", got, err)
				}
				return
			}
			a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: "written", Reason: "native_queued"})
			termDelivers(dc)
			if mode == "withdraw" {
				// A steered message answers the withdrawal later: only its own generation with "canceled" requeues it.
				answered := make(chan error, 1)
				go func() {
					_, err := a.withdrawSessionDelivery(t.Context(), "alice", s.ID, "B")
					answered <- err
				}()
				select {
				case message := <-dc.send:
					if message.json.Type != wire.TypeTermDeliveryCancel {
						t.Fatalf("cancel frame: %+v", message.json)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("withdraw produced no frame")
				}
				receipt := wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Outcome: "failed", Reason: "canceled"}
				a.noteSessionDelivered("M1", receipt)
				if list, err := a.staged.snapshot(ctx, s.ID); err != nil || len(list.Items) != 1 {
					t.Fatalf("receipt without generation requeued: %+v %v", list, err)
				}
				receipt.Generation = gen
				a.noteSessionDelivered("M1", receipt)
				after, _ := a.deliveries.lookup(ctx, "alice", s.ID, "B")
				list, err := a.staged.snapshot(ctx, s.ID)
				if err != nil || after.State != "failed" || after.Reason != "withdrawn" || len(list.Items) != 2 || list.Items[0].Text != "插一句" {
					t.Fatalf("late withdrawal: receipt=%+v list=%+v err=%v", after, list, err)
				}
				if err := <-answered; err != nil {
					t.Fatal(err)
				}
				return
			}
			forced := make(chan error, 1)
			go func() {
				_, err := a.sendQueueForceInput(t.Context(), "alice", s)
				forced <- err
			}()
			select {
			case message := <-dc.send:
				var input wire.TermInput
				if message.json.Type != wire.TypeTermInput || message.json.Decode(&input) != nil || input.Intent != "force_queued" || input.SessionID != s.ID || input.RequestID == "" {
					t.Fatalf("force frame: %+v", message.json)
				}
				a.noteWebTermInputResult("M1", wire.TermInputResult{SessionID: s.ID, RequestID: input.RequestID, Result: "written"})
			case err := <-forced:
				t.Fatalf("force finished without a frame: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("force produced no frame")
			}
			select {
			case err := <-forced:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("force did not accept the daemon receipt")
			}
			a.failInterruptedJoins(s.ID)
			before, _ := a.deliveries.lookup(ctx, "alice", s.ID, "B")
			if before.Outcome != "written" || before.Reason != "native_queued" {
				t.Fatalf("relay rewrote the ACP result: %+v", before)
			}
			a.stagedOnTurnDone(wire.TurnDone{SessionID: s.ID, Generation: gen, Code: "cancelled"})
			list, err := a.staged.snapshot(ctx, s.ID)
			if err != nil || list.Mode != "auto" || len(list.Items) != 1 || list.Items[0].ID != "ordinary" {
				t.Fatalf("forced turn should yield staged queue: %+v %v", list, err)
			}
			a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: "failed", Reason: "returned_to_staged"})
			after, _ := a.deliveries.lookup(ctx, "alice", s.ID, "B")
			list, err = a.staged.snapshot(ctx, s.ID)
			if err != nil || after.State != "failed" || after.Reason != "withdrawn" || len(list.Items) != 2 || list.Items[0].Text != "插一句" || list.Items[1].ID != "ordinary" {
				t.Fatalf("wrong requeue: receipt=%+v list=%+v err=%v", after, list, err)
			}
		})
	}
}
