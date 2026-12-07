package relay

import (
	"github.com/lumenlanai/kite/wire"
)

// 提问卡的作答只在「已经无法作答」时给出原因；不再按时间或回合结束判过期。
// 卡只在原生作答被记录确认、转发的消息确认送达、对方会话结束、或用户之后自己又发了消息时结案。

const (
	// reasonTextUnsupported：这一题不收文字答复（这一承载不收文字作答）。
	reasonTextUnsupported = "text_unsupported"
)

// questionTakesText：这道题收文字作答——题面允许自己填写，或者根本没有选项（没有选项的题只能写字回答，
// 不论 daemon 是否标了 free：旧版 daemon 给 Codex 异步提问的无选项题标的是 free=false）。
func questionTakesText(q wire.Question) bool {
	return q.Free || len(q.Options) == 0
}

// hnTextAnswerCode：对着卡检查文字作答。这一题不收文字时回一个说清楚的码，而不是泛泛的 text_rejected。
func hnTextAnswerCode(q wire.TermQuestions, answers []wire.ConvAnswerPick) error {
	for i, ans := range answers {
		if ans.Text == "" || i >= len(q.Questions) || questionTakesText(q.Questions[i]) {
			continue
		}
		return hintedError{code: reasonTextUnsupported, hint: "这一题不收文字答复（这一承载不收文字作答）：用 picks 选一个选项；想回到输入框跟智能体聊，传 discuss=true。"}
	}
	return nil
}
