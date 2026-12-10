package daemon

import (
	"slices"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestDSHHistoryJoinUsers(t *testing.T) {
	opts := dshOptions{SessionID: "history-joined", RecordsDir: t.TempDir()}
	s := newACPSession(opts)
	for _, fact := range []dshHistoryFact{
		{Kind: "user_msg", TurnID: "turn-1", ProjectionID: "a", Text: "第一条", At: 1},
		{Kind: "turn_open", TurnID: "turn-1", At: 1},
		{Kind: "text_delta", TurnID: "turn-1", Text: "正在处理", At: 2},
		{Kind: "user_join", TurnID: "turn-1", ProjectionID: "b", Text: "并入的消息", At: 3},
		{Kind: "user_attachments", TurnID: "turn-1", ProjectionID: "b", Attachments: []wire.ConvAttachment{{Name: "second.txt"}}},
		{Kind: "user_attachments", TurnID: "turn-1", Attachments: []wire.ConvAttachment{{Name: "first.txt"}}},
		{Kind: "turn_close", TurnID: "turn-1", TurnState: "done", At: 4},
	} {
		s.recordHistoryLocked(fact)
	}
	restored := newACPSession(opts)
	_, history, _, incomplete := restored.rec.replayHistory()
	if incomplete || len(history) != 7 {
		t.Fatalf("replayed %d facts, incomplete=%t", len(history), incomplete)
	}
	restored.restoreProjectionHistory(history)
	snap := restored.snapshotDSH(wire.ConvSnapshotRequest{})
	var order, atts []string
	for _, item := range snap.Items {
		if item.Kind == "user" || item.Kind == "text" {
			order = append(order, item.Text)
		}
		for _, att := range item.Attachments {
			atts = append(atts, item.ID+":"+att.Name)
		}
	}
	if !slices.Equal(order, []string{"第一条", "正在处理", "并入的消息"}) || !slices.Equal(atts, []string{"history-joined:a:first.txt", "history-joined:b:second.txt"}) {
		t.Fatalf("wrong projection: order=%v attachments=%v", order, atts)
	}
}
