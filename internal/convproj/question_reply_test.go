package convproj

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestQuestionReplyTextShowsQuestionAndAnswer(t *testing.T) {
	raw := CodexQuestionReply([]CodexQuestionReplyItem{
		{Answer: "Green", Question: "Which color?", QuestionItemID: CodexQuestionItemID("call_1", 0)},
		{Answer: "M", Question: "Which size?", QuestionItemID: CodexQuestionItemID("call_1", 1)},
	})
	if got := displayUserText(raw); got != "Which color? → Green\nWhich size? → M" {
		t.Fatalf("对话里不应露出作答标记：%q", got)
	}
	if got := displayUserText("普通的一句话"); got != "普通的一句话" {
		t.Fatalf("普通消息不应被改写：%q", got)
	}
	if body, ok := CodexQuestionReplyBody("  " + raw + "\n"); !ok || body == "" {
		t.Fatal("首尾空白不影响认出作答消息")
	}
}

// 作答原文按生产真实形态：第一条是云鸢 relay 代发的单行（questionItemId 是字符串），第二条是 Codex 0.166 原生
// rollout 里的样本（前后带换行），第三条是 questionItemId 写成数组的形态。三条都要经投影入口显示成「题目 → 答案」，
// 且把对应的提问卡结案。
func TestQuestionReplyIsShownAsQuestionAndAnswerInConversation(t *testing.T) {
	const q = "是否允许重启 mac 上的云鸢后台，以继续清理这个卡住的对话？这会短暂中断当前对话。"
	cases := map[string]string{
		"relay_string_form": `<send_user_message_question_reply>[{"answer":"允许重启并继续清理","question":"` + q + `","questionItemId":"[\"request_user_input_async\",\"call_a\",0]"}]</send_user_message_question_reply>`,
		"native_rollout":    "<send_user_message_question_reply>\n" + `[{"answer":"允许重启并继续清理","question":"` + q + `","questionItemId":"[\"request_user_input_async\",\"call_a\",0]"}]` + "\n</send_user_message_question_reply>",
		"array_form":        `<send_user_message_question_reply>[{"answer":"允许重启并继续清理","question":"` + q + `","questionItemId":["request_user_input_async","call_a",0]}]</send_user_message_question_reply>`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			p := New(Options{SessionID: "s-reply", Vendor: VendorCodex, Version: "0.166.0", Epoch: "e-reply", Now: func() int64 { return 2000 }})
			var off int64
			ordinal := 0
			feed := func(kind string, payload any) {
				ordinal++
				line, _ := json.Marshal(map[string]any{"type": kind, "ordinal": ordinal, "timestamp": time.UnixMilli(int64(1000 + ordinal)).UTC().Format(time.RFC3339Nano), "payload": payload})
				end := off + int64(len(line)) + 1
				p.FeedBatchNoDefer([]Line{{Data: line, Off: off, End: end}}, 2000)
				off = end
			}
			feed("event_msg", map[string]any{"type": "task_started", "turn_id": "turn-a"})
			args, _ := json.Marshal(map[string]any{"questions": []any{map[string]any{"title": q, "options": []string{"允许重启并继续清理", "先不重启"}}}})
			feed("response_item", map[string]any{"type": "function_call", "name": "request_user_input_async", "call_id": "call_a", "arguments": string(args)})
			// 同一条作答在 rollout 里有两份记录：response_item（给提问卡结案）与 event_msg 的用户消息（给对话显示）。
			feed("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": raw}}})
			feed("event_msg", map[string]any{"type": "item_completed", "item": map[string]any{"type": "UserMessage", "id": "um-a", "content": []any{map[string]any{"type": "text", "text": raw}}}})
			feed("event_msg", map[string]any{"type": "task_complete", "turn_id": "turn-a"})

			var shown []string
			for _, it := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
				if it.Kind == wire.ConvKindUser {
					shown = append(shown, it.Text)
				}
			}
			if len(shown) != 1 || shown[0] != q+" → 允许重启并继续清理" {
				t.Fatalf("对话里应显示「题目 → 答案」：%q", shown)
			}
			for _, leak := range []string{"send_user_message_question_reply", "questionItemId", "request_user_input_async"} {
				if strings.Contains(shown[0], leak) {
					t.Fatalf("显示文字露出了内部标记 %q：%q", leak, shown[0])
				}
			}
			if card, ok := p.QuestionItem("q:call_a"); !ok || card.State != wire.ConvWaitAnswered {
				t.Fatalf("作答没有让提问卡结案：%+v", card)
			}
		})
	}
	// 标记在、里面读不出题目与答案时：去掉首尾标记按纯文本显示，不露标签。
	if got := displayUserText(CodexQuestionReplyOpen + "好的，就这样" + CodexQuestionReplyClose); got != "好的，就这样" {
		t.Fatalf("读不出的作答应按纯文本显示：%q", got)
	}
}
