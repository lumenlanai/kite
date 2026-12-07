package convproj

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// Codex 异步提问（request_user_input_async）的作答，在原生记录里是一条用户消息：
//
//	<send_user_message_question_reply>[{"answer":"Green","question":"Which color?","questionItemId":"[\"request_user_input_async\",\"<call_id>\",0]"}]</send_user_message_question_reply>
//
// Codex 0.166 原生面板作答就写这一形态（2026-11-04 真机 rollout）。回合结束后面板消失，云鸢代发同一形态的消息，
// Codex 收到的与面板作答一致，卡片也经同一条记录结案。解析、代发与显示都只认这里的定义。
const (
	CodexQuestionReplyOpen  = "<send_user_message_question_reply>"
	CodexQuestionReplyClose = "</send_user_message_question_reply>"
)

// CodexQuestionReplyItem 是一题的作答。QuestionItemID 在内存里恒为字符串形态（CodexQuestionItemID 的产出）；
// 编码也只出字符串形态。读入时字符串与数组 ["request_user_input_async","<call_id>",<题序>] 两种写法都认，
// 数组按紧凑 JSON 折成同一个字符串——所有解析点（对话投影、作答配对、daemon 读 rollout）共用这一处定义。
type CodexQuestionReplyItem struct {
	Answer         string `json:"answer"`
	Question       string `json:"question"`
	QuestionItemID string `json:"questionItemId"`
}

// UnmarshalJSON 让 questionItemId 同时接受字符串与数组两种形态。
func (it *CodexQuestionReplyItem) UnmarshalJSON(b []byte) error {
	var raw struct {
		Answer         string          `json:"answer"`
		Question       string          `json:"question"`
		QuestionItemID json.RawMessage `json:"questionItemId"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	id := ""
	switch trimmed := bytes.TrimSpace(raw.QuestionItemID); {
	case len(trimmed) == 0 || string(trimmed) == "null":
	case trimmed[0] == '"':
		if err := json.Unmarshal(trimmed, &id); err != nil {
			return err
		}
	case trimmed[0] == '[':
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err != nil {
			return err
		}
		id = compact.String()
	default:
		return errors.New("questionItemId: want string or array")
	}
	*it = CodexQuestionReplyItem{Answer: raw.Answer, Question: raw.Question, QuestionItemID: id}
	return nil
}

// CodexQuestionItemID 是异步提问第 idx 题的 questionItemId：["request_user_input_async","<call_id>",<题序>]。
func CodexQuestionItemID(callID string, idx int) string {
	raw, _ := json.Marshal([]any{codexAskAsyncTool, callID, idx})
	return string(raw)
}

// CodexQuestionReply 拼出一条作答消息（单行：Codex 的输入框遇到空行会丢整条）。
func CodexQuestionReply(items []CodexQuestionReplyItem) string {
	raw, _ := json.Marshal(items)
	return CodexQuestionReplyOpen + string(raw) + CodexQuestionReplyClose
}

// CodexQuestionReplyBody 认出一条作答消息并取出中间的 JSON；不是这一形态时 ok=false。
func CodexQuestionReplyBody(text string) (string, bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, CodexQuestionReplyOpen) || !strings.HasSuffix(t, CodexQuestionReplyClose) {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(t, CodexQuestionReplyOpen), CodexQuestionReplyClose), true
}

// questionReplyText 把作答消息显示成「题目 → 答案」，一题一行（题目为空时只出答案）。
// 对话里不该露出这层标记——作答的事实另有提问卡上的「已答」呈现；
// 不是作答形态的原文照旧；是作答标记但里面读不出题目与答案时，去掉首尾标记按纯文本显示。
func questionReplyText(s string) string {
	body, ok := CodexQuestionReplyBody(s)
	if !ok {
		return s
	}
	var items []CodexQuestionReplyItem
	if json.Unmarshal([]byte(body), &items) != nil || len(items) == 0 {
		return strings.TrimSpace(body)
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		q, a := strings.TrimSpace(it.Question), strings.TrimSpace(it.Answer)
		if q == "" {
			lines = append(lines, a)
			continue
		}
		lines = append(lines, q+" → "+a)
	}
	return strings.Join(lines, "\n")
}
