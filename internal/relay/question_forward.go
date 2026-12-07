package relay

import (
	"context"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 提问卡的转消息：原生作答已经不在时，relay 把答案拼成一条普通消息送进对话。
// 原生作答不在时，这是唯一的转消息路径：daemon 只如实回 native_gone / native_changed，不自己拼消息、不自己写终端。
// 例外：codex 的异步提问在这一轮还在跑时，daemon 经官方接口把作答标记直接并进当前这一轮
// （turn/steer，codex_proto_requests.go），网页作答不经这里；只有这一轮已结束、并不进去时才回 native_gone，
// 由这里转成一条消息排进对话。

// composeQuestionReply 按承载拼出转发的正文：
//   - Codex 异步提问：用原生作答标记（单行 JSON），Codex 能把它对回原题；
//   - 其余：给人读的正文（题面 + 所选项 / 填写），与 DSH 既有形态一致。
func composeQuestionReply(s Session, q wire.TermQuestions, waitID string, answers []wire.ConvAnswerPick) (string, string, error) {
	if wire.VendorOf(s.Vendor) == "codex" && strings.HasPrefix(waitID, "q:") {
		callID := strings.TrimPrefix(waitID, "q:")
		if answersAreCodes(q.Questions, answers) && callID != "" {
			items := make([]convproj.CodexQuestionReplyItem, 0, len(answers))
			for i, ans := range answers {
				if i >= len(q.Questions) {
					break
				}
				label := answerLabel(q.Questions[i], ans)
				items = append(items, convproj.CodexQuestionReplyItem{
					Answer:         label,
					Question:       q.Questions[i].Text,
					QuestionItemID: convproj.CodexQuestionItemID(callID, i),
				})
			}
			return convproj.CodexQuestionReply(items), labelShown(q.Questions, answers), nil
		}
	}
	qs := make([]wire.ConvQuestion, 0, len(q.Questions))
	for _, question := range q.Questions {
		conv := wire.ConvQuestion{Text: question.Text, Multi: question.MultiSelect, Free: question.Free}
		for _, o := range question.Options {
			conv.Options = append(conv.Options, wire.ConvQuestionOption{Label: o.Label})
		}
		qs = append(qs, conv)
	}
	return composeQuestionAnswers(qs, answers)
}

// answersAreCodes：这组答案都能写成 Codex 的原生作答标记——有选项的题答的是选项，
// 没有选项的题答的是原文（标记里的 answer 本来就是一段文字，原生面板对无选项题交的也是原文）。
func answersAreCodes(qs []wire.Question, answers []wire.ConvAnswerPick) bool {
	for i, ans := range answers {
		if i >= len(qs) {
			return false
		}
		if len(qs[i].Options) == 0 {
			if strings.TrimSpace(ans.Text) == "" || len(ans.Picks) > 0 {
				return false
			}
			continue
		}
		if ans.Text != "" {
			return false
		}
		for _, p := range ans.Picks {
			if p < 0 || p >= len(qs[i].Options) {
				return false
			}
		}
	}
	return true
}

func answerLabel(q wire.Question, ans wire.ConvAnswerPick) string {
	if ans.Text != "" {
		return ans.Text
	}
	var labels []string
	for _, p := range ans.Picks {
		if p >= 0 && p < len(q.Options) {
			labels = append(labels, q.Options[p].Label)
		}
	}
	return strings.Join(labels, ", ")
}

func labelShown(qs []wire.Question, answers []wire.ConvAnswerPick) string {
	var shown []string
	for i, ans := range answers {
		if i >= len(qs) {
			break
		}
		shown = append(shown, answerLabel(qs[i], ans))
	}
	return strings.Join(shown, "\n\n")
}

// forwardQuestionAnswer 把一次作答作为消息送出（网页与 MCP 共用）。编号 reply:<waitId>:<n> 与 DSH 一致：
// 上一次失败 / 没确认时带 replaces 再发一次，n 加一；一次 INSERT 抢占，别的入口抢先了返回 answer_taken。
func (a *App) forwardQuestionAnswer(ctx context.Context, actor string, s Session, q wire.TermQuestions, waitID string, answers []wire.ConvAnswerPick, replaces string, via string) (*wire.ConvReply, error) {
	if s.EndedAt != nil {
		return nil, errors.New(wire.ConvReasonSessionEnded)
	}
	if item, ok := a.persistedQuestionItem(s.ID, waitID); ok && item.State != wire.ConvWaitOpen {
		return nil, errors.New(wire.ConvReasonAnswerTaken)
	}
	if len(answers) == 0 && replaces == "" {
		return nil, errors.New(wire.ConvReasonAnswersInvalid)
	}
	var text, shown string
	if len(answers) > 0 || replaces == "" {
		var err error
		text, shown, err = composeQuestionReply(s, q, waitID, answers)
		if err != nil {
			return nil, err
		}
	}
	attempts, err := a.deliveries.replyAttempts(ctx, s.ID, waitID)
	if err != nil {
		return nil, err
	}
	n := 1
	if cur := deriveConvReply(attempts); cur != nil {
		if (cur.State != wire.ConvReplyFailed && cur.State != wire.ConvReplyNotConfirmed) || replaces != cur.DeliveryID {
			return nil, errors.New(wire.ConvReasonAnswerTaken)
		}
		n = cur.Attempt + 1
		if len(answers) == 0 {
			if cur.Reason == "canceled" || cur.Reason == "cancelled" {
				return nil, errors.New(wire.ConvReasonAnswerTaken)
			}
			for _, old := range attempts {
				if old.DeliveryID == replaces && old.Owner == actor && old.Source == wire.DeliverSourceAskReply {
					text, shown = old.Text, old.AnswerShown
					break
				}
			}
			if text == "" {
				return nil, errors.New(wire.ConvReasonAnswerTaken)
			}
		}
	} else if replaces != "" {
		return nil, errors.New(wire.ConvReasonAnswerTaken)
	}
	id, err := wire.ReplyDeliveryID(waitID, n)
	if err != nil {
		return nil, errors.New("invalid_input")
	}
	whenBusy := "interject"
	if isACPSession(s) {
		whenBusy = "queue"
	}
	d, err := a.queueSessionDelivery(ctx, actor, s.ID, id, text, wire.DeliverSourceAskReply, nil, deliveryOpts{WhenBusy: whenBusy, Replaces: replaces, Exclusive: true, AnswerShown: shown}, "ask="+waitID+" via="+via)
	if errors.Is(err, errAnswerTaken) || errors.Is(err, errDeliveryConflict) || errors.Is(err, errDeliveryAlreadyResent) {
		return nil, errors.New(wire.ConvReasonAnswerTaken)
	}
	if err != nil {
		return nil, err
	}
	a.pushQuestionReply(d)
	fresh, err := a.deliveries.replyAttempts(ctx, s.ID, waitID)
	if err != nil {
		return nil, err
	}
	return deriveConvReply(fresh), nil
}

// pushQuestionReply 在一次答复的送达状态变了之后，把这张卡的新样子推给正在看的页面。
// DSH 的卡沿用既有持久投影；其余承载用最近见到的投影位置做一次内存里的 upsert。
func (a *App) pushQuestionReply(d sessionDelivery) { a.persistQuestionDelivery(d) }
