package daemon

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 提问的题面（钩子负载）──────────────────────────────────────────────────────
//
// 提问卡的题目和选项只来自结构化数据：PreToolUse(AskUserQuestion) 钩子的 tool_input.questions 与会话记录里
// 同一条 tool_use。钩子进程把题面经本机 socket 交给 daemon（只在内存里，不落事件文件），daemon 据此在记录
// 还没落盘时就能开出作答卡；记录到了以记录为准、按 tool_use_id 对齐。

// 钩子进程里的截断上限（超了整段不带，只留 tool_use_id，卡先以「正在读取」形态开出来，等记录补全）。
const (
	convAskMaxBytes     = 64 << 10
	convAskMaxQuestions = 8
	convAskMaxOptions   = 16
	convAskMaxHeader    = 64
	convAskMaxText      = 2000
	convAskMaxLabel     = 200
	convAskMaxHint      = 500
	convAskMaxIDBytes   = 128
)

// convAsk 是一次提问的题面。Questions 为空 = 只有编号（负载过大或形态不认识）。
type convAsk struct {
	ToolUseID string              `json:"toolUseId,omitempty"`
	Questions []wire.ConvQuestion `json:"questions,omitempty"`
}

// convBoundID 收住一个 vendor 给的 id：不含控制字符、长度有界，否则当没有。
func convBoundID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > convAskMaxIDBytes || !utf8.ValidString(id) {
		return ""
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return id
}

func clipRunes(s string, limit int) (string, bool) {
	if utf8.RuneCountInString(s) <= limit {
		return s, true
	}
	return string([]rune(s)[:limit]), false
}

// newConvAsk 把钩子的 tool_input.questions 收成有界的题面。任何一项超过上限就整段不带题面。
// preview 不参与逐项上限，截断在 convproj。
func newConvAsk(toolUseID string, questions json.RawMessage) *convAsk {
	id := convBoundID(toolUseID)
	if id == "" {
		return nil
	}
	ask := &convAsk{ToolUseID: id}
	if len(questions) == 0 || len(questions) > convAskMaxBytes {
		return ask
	}
	body, err := json.Marshal(map[string]json.RawMessage{"questions": questions})
	if err != nil {
		return ask
	}
	qs, ok := convproj.ClaudeAskQuestions(body)
	if !ok || len(qs) > convAskMaxQuestions {
		return ask
	}
	for i := range qs {
		q := &qs[i]
		var fit bool
		if len(q.Options) > convAskMaxOptions {
			return ask
		}
		if q.Header, fit = clipRunes(q.Header, convAskMaxHeader); !fit {
			return ask
		}
		if q.Text, fit = clipRunes(q.Text, convAskMaxText); !fit {
			return ask
		}
		for j := range q.Options {
			if q.Options[j].Label, fit = clipRunes(q.Options[j].Label, convAskMaxLabel); !fit {
				return ask
			}
			if q.Options[j].Hint, fit = clipRunes(q.Options[j].Hint, convAskMaxHint); !fit {
				return ask
			}
		}
	}
	ask.Questions = qs
	return ask
}
