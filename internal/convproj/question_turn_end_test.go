package convproj

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// The records use Codex 0.166's response_item + native question reply protocol,
// as in the recorded async-question-events.jsonl fixture. No terminal keys are mocked.
func TestAnsweredQuestionsCloseCardsAfterTurnEnd(t *testing.T) {
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprintf("answered_%v", answered), func(t *testing.T) {
			p := New(Options{SessionID: "s-three", Vendor: VendorCodex, Version: "0.166.0", Epoch: "e-three", Now: func() int64 { return 2000 }})
			var off int64
			ordinal := 0
			feed := func(kind string, payload any) {
				ordinal++
				raw, _ := json.Marshal(map[string]any{"type": kind, "ordinal": ordinal, "timestamp": time.UnixMilli(int64(1000 + ordinal)).UTC().Format(time.RFC3339Nano), "payload": payload})
				end := off + int64(len(raw)) + 1
				p.FeedBatchNoDefer([]Line{{Data: raw, Off: off, End: end}}, 2000)
				off = end
			}
			feed("event_msg", map[string]any{"type": "task_started", "turn_id": "turn-3"})
			questions := []any{}
			replies := []CodexQuestionReplyItem{}
			for i := 0; i < 3; i++ {
				q := fmt.Sprintf("Question %d?", i)
				questions = append(questions, map[string]any{"title": q, "options": []string{"Yes", "No"}})
				replies = append(replies, CodexQuestionReplyItem{Answer: "Yes", Question: q, QuestionItemID: CodexQuestionItemID("call_three", i)})
			}
			args, _ := json.Marshal(map[string]any{"questions": questions})
			feed("response_item", map[string]any{"type": "function_call", "name": "request_user_input_async", "call_id": "call_three", "arguments": string(args)})
			if answered {
				for _, r := range replies {
					feed("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": CodexQuestionReply([]CodexQuestionReplyItem{r})}}})
				}
			}
			feed("event_msg", map[string]any{"type": "task_complete", "turn_id": "turn-3"})
			card, ok := p.QuestionItem("q:call_three")
			if !ok || len(card.Questions) != 3 {
				t.Fatalf("multi-question card missing: %+v", card)
			}
			if answered {
				if card.State != wire.ConvWaitAnswered {
					t.Fatalf("answered native card stayed pending: %+v", card)
				}
				if pending, open := p.OpenQuestionItem(); open {
					t.Fatalf("answered card remained pending: %+v", pending)
				}
				for _, q := range card.Questions {
					if q.Answer == nil || len(q.Answer.Picks) != 1 || q.Answer.Picks[0] != 0 {
						t.Fatalf("native answer lost: %+v", q)
					}
				}
			} else if card.State != wire.ConvWaitOpen || card.AnswerBy != wire.ConvAnswerByMessage {
				t.Fatalf("unanswered post-turn card must support message answer: %+v", card)
			}
		})
	}
}
