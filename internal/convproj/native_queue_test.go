package convproj

import (
	"fmt"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func cQueueOp(op, content string, at int64) string {
	if content == "" {
		return fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q,"sessionId":"s1"}`, op, iso(at))
	}
	return fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q,"sessionId":"s1","content":%q}`, op, iso(at), content)
}

// 形态取自 Claude Code 2.1.318 真机记录：空闲时也是 enqueue 紧跟 dequeue；忙时排两句、按 ↑ 每句记一行 popAll。
func TestNativeQueuedFollowsClaudeQueueOperations(t *testing.T) {
	p, _, _ := newLiveProj(t, VendorClaude)
	p.FeedBatch(batch(
		cQueueOp("enqueue", "第一句", liveT0),
		cQueueOp("dequeue", "", liveT0+2),
	), liveT0+10)
	if n := p.NativeQueued(); n != 0 {
		t.Fatalf("空闲时交出去的话不算排着：%d", n)
	}
	p.FeedBatch(batch(
		cQueueOp("enqueue", "第二句", liveT0+20),
		cQueueOp("enqueue", "第三句", liveT0+30),
	), liveT0+40)
	if n := p.NativeQueued(); n != 2 {
		t.Fatalf("忙时排了两句：%d", n)
	}
	p.FeedBatch(batch(
		cQueueOp("popAll", "第二句", liveT0+50),
		cQueueOp("popAll", "第三句", liveT0+50),
		cQueueOp("remove", "多出来的一行", liveT0+60),
	), liveT0+70)
	if n := p.NativeQueued(); n != 0 {
		t.Fatalf("按 ↑ 撤回后不再排着，且不会减成负数：%d", n)
	}
	p.FeedBatchNoDefer(batch(cUser("turn", "", liveT0+80, "start"), cQueueOp("enqueue", "queued", liveT0+90)), liveT0+100)
	snap := p.Snapshot(wire.ConvSnapshotRequest{})
	if snap.Live == nil || snap.Live.Queue == nil || snap.Live.Queue.Count != 1 {
		t.Fatalf("原生排队应随进行中层上报：%+v", snap.Live)
	}
	p.ProcessExited(liveT0 + 110)
	snap = p.Snapshot(wire.ConvSnapshotRequest{})
	if snap.Live != nil && snap.Live.Queue != nil {
		t.Fatalf("一轮结束时原生排队状态应清除：%+v", snap.Live.Queue)
	}
	t.Run("post tool context preserves each message", func(t *testing.T) {
		p, _, _ := newLiveProj(t, VendorClaude)
		const uploadPath = " /work/.kite-uploads/demo.txt"
		const recorded = `{"type":"attachment","uuid":"23af4b69-7a78-40a2-b67e-a1f186512d3b","parentUuid":"17d7cb41-108f-4ac9-bef2-dd78a69ec15f","isSidechain":false,"timestamp":"2026-12-03T11:20:33.847Z","attachment":{"type":"hook_additional_context","content":["[kite-interject:hook-message-0]\nfixture message hook-message-0\n[kite-interject:hook-message-1]\nfixture message hook-message-1\n[kite-interject:hook-message-2]\nfixture message hook-message-2` + uploadPath + `"],"hookName":"PostToolUse:Read","toolUseID":"toolu_one","hookEvent":"PostToolUse"}}`
		senders := map[string]wire.ConvSender{
			"hook-message-0": {Kind: wire.ConvSenderSession},
			"hook-message-1": {Kind: wire.ConvSenderSystem, Class: wire.ConvClassNotice},
			"hook-message-2": {Kind: wire.ConvSenderUser},
		}
		for id, sender := range senders {
			body := "fixture message " + id
			if id == "hook-message-2" {
				body += uploadPath
			}
			p.opt.Pairing.ExpectInterject(Delivery{ID: id, Text: body, Sender: sender})
		}
		if n := p.opt.Pairing.Pending(); n != 0 {
			t.Fatalf("interjections entered ordinary pairing: %d", n)
		}
		p.FeedBatchNoDefer(batch(recorded, recorded, cUser("fallback", "", liveT0+120, "Ordinary fallback")), liveT0+150)
		messages := map[string]string{}
		fallback := 0
		for _, item := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
			if item.Kind == wire.ConvKindUser {
				if item.DeliveryID != "" {
					if _, duplicate := messages[item.DeliveryID]; duplicate {
						t.Fatalf("duplicate delivery %s", item.DeliveryID)
					}
					if want, ok := senders[item.DeliveryID]; !ok || item.Sender == nil || *item.Sender != want || len(item.Attachments) != 0 {
						t.Fatalf("unexpected sender or attachments for %s: sender=%+v, attachments=%+v", item.DeliveryID, item.Sender, item.Attachments)
					}
					messages[item.DeliveryID] = item.Text
				} else if item.Text == "Ordinary fallback" {
					fallback++
				}
			}
		}
		if len(messages) != 3 || fallback != 1 {
			t.Fatalf("unexpected hook and fallback messages: %v, %d", messages, fallback)
		}
		for i := range 3 {
			id := fmt.Sprintf("hook-message-%d", i)
			want := "fixture message " + id
			if i == 2 {
				want += uploadPath
			}
			if messages[id] != want {
				t.Fatalf("delivery %s changed its text: %q", id, messages[id])
			}
		}
	})
}
