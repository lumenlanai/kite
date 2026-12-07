//go:build !windows

package daemon

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestCodexSendNowAfterTurnEndStartsOnce(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	r.busyTurn(t, "turn-gone")
	r.srv.handle("turn/steer", func(q *codexReplayReq) { q.reply("turn/steer.error", nil) })
	r.srv.answerTurnStart("turn-after")
	cmd := wire.TermDeliver{DeliveryID: "now-late", Text: "late now", Source: "web", Generation: "g-now-late", Join: true, NativeQueue: true}
	for range 2 {
		if got := r.deliver(cmd); got.Outcome != wire.DeliverDelivered {
			t.Fatalf("turn mismatch must directly start once and confirm clientId: %+v", got)
		}
	}
	if len(r.srv.callsOf("turn/steer")) != 1 || len(r.srv.callsOf("turn/start")) != 1 || len(r.srv.callsOf("thread/queue/add")) != 0 {
		t.Fatal("expected exactly one steer and one start, with no native queue")
	}
}
