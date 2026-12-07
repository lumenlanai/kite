package convproj

import (
	"fmt"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 续接后追读记录：codex 按送达编号（client_id）认领，不比正文。历史里同文的那条、用户在终端里
// 自己打的同文（codex 也给它一个编号）都不能抢走这条送达；带着这个编号的那条只认领一次。
func TestCodexResumeCatchUpPairsNewDeliveryOnce(t *testing.T) {
	rec := newRecorder()
	opts := rec.opts(VendorCodex)
	p := New(opts)
	p.SetSource("resumed-rollout")
	p.Replaying(true)
	const text = "Reply exactly X7_RESUME_DELIVERED. Do not use tools."
	opts.Pairing.Expect(Delivery{ID: "after-resume", Text: text, Path: "previous-rollout", Offset: 9000})
	user := func(id, clientID string, at int64) string {
		client := ""
		if clientID != "" {
			client = fmt.Sprintf(`"client_id":%q,`, clientID)
		}
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":%q,%s"content":[{"type":"text","text":%q}]}}}`, iso(at), id, client, text)
	}
	historical := user("same-text-in-history", "", liveT0)
	typed := user("typed-in-terminal", "6f1c2b0e-9d7a-4e55-8f3a-1b2c3d4e5f60", liveT0+500)
	current := user("new-native-input", "after-resume", liveT0+1001)
	p.FeedBatchNoDefer(batch(historical, typed), liveT0+1002)
	if len(rec.pairs) != 0 || opts.Pairing.Pending() != 1 {
		t.Fatalf("same text without this delivery id consumed it: pairs=%+v pending=%d", rec.pairs, opts.Pairing.Pending())
	}
	p.FeedBatchNoDefer(batch(current), liveT0+1002)
	if len(rec.pairs) != 1 || rec.pairs[0].DeliveryID != "after-resume" || rec.pairs[0].Kind != PairPaired {
		t.Fatalf("new delivery read during catch-up must confirm once: %+v", rec.pairs)
	}
	snap := p.Snapshot(wire.ConvSnapshotRequest{})
	matched := 0
	for _, item := range snap.Items {
		if item.DeliveryID == "after-resume" {
			matched++
		}
	}
	if matched != 1 {
		t.Fatalf("paired user items=%d", matched)
	}
	p.Reset("rebuild-again")
	p.Replaying(true)
	p.SetSource("resumed-rollout")
	p.FeedBatchNoDefer(batch(historical, typed, current), liveT0+1003)
	if len(rec.pairs) != 1 || len(rec.turns) != 0 {
		t.Fatalf("history repeated a live receipt/turn: pairs=%+v turns=%+v", rec.pairs, rec.turns)
	}
	oldStart := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"01a1cb06-old"}}`, iso(liveT0))
	p.FeedBatchNoDefer(batch(oldStart), liveT0)
	p.Replaying(false)
	newStart := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":"01a1cb06-new"}}`, iso(liveT0+2000))
	p.FeedBatchNoDefer(batch(newStart, newStart), liveT0+2000)
	snap = p.Snapshot(wire.ConvSnapshotRequest{})
	states := map[string]wire.ConvItem{}
	for _, item := range snap.Items {
		states[item.ID] = item
	}
	oldTurn, newTurn := states[p.id("turn:01a1cb06-old")], states[p.id("turn:01a1cb06-new")]
	if oldTurn.State != wire.ConvTurnEnded || newTurn.State != wire.ConvTurnRunning || newTurn.StartedAt != liveT0+2000 || len(rec.turns) != 2 || rec.turns[0].State != wire.ConvTurnEnded || rec.turns[1].State != wire.ConvTurnRunning {
		t.Fatalf("resume boundaries: states=%v turns=%+v", states, rec.turns)
	}
}
