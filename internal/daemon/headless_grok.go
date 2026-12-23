package daemon

import (
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// grokStream 读 `--output-format streaming-messages-json` 的事件流。
//
// 结果行的 result 把过程中的开场白和正文拼在一起，所以正文取最后一条 assistant 消息里
// 最后一个工具块之后的文字，取不到才用 result。
type grokStream struct {
	answer string
	result *grokResultLine
}

type grokResultLine struct {
	Subtype    string   `json:"subtype"`
	IsError    bool     `json:"is_error"`
	StopReason string   `json:"stop_reason"`
	Result     string   `json:"result"`
	Errors     []string `json:"errors"`
}

func (s *grokStream) onLine(line string) {
	var event struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(line), &event) != nil {
		return
	}
	switch event.Type {
	case "assistant":
		var text strings.Builder
		for _, block := range event.Message.Content {
			switch block.Type {
			case "text":
				text.WriteString(block.Text)
			case "thinking":
			default:
				text.Reset()
			}
		}
		s.answer = text.String()
	case "result":
		var result grokResultLine
		if json.Unmarshal([]byte(line), &result) == nil {
			s.result = &result
		}
	}
}

// outcome 回正文，或一个失败码。不成功的调用不交回任何正文。
func (s *grokStream) outcome(r cappedProcResult) (string, string) {
	if s.result == nil {
		// 最后一行没带换行时逐行回调收不到它，从收集到的输出里再读一遍。
		for _, line := range strings.Split(r.stdout, "\n") {
			s.onLine(line)
		}
	}
	ok := s.result != nil && s.result.Subtype == "success" && !s.result.IsError && s.result.StopReason == "end_turn"
	if r.exitCode != 0 || !ok {
		// 只认 CLI 自己的报错；正文和搜索结果里出现同样的字样不算。
		diagnostic := r.stderr
		if s.result != nil {
			diagnostic += "\n" + strings.Join(s.result.Errors, "\n")
		}
		if code := grokFailureCode(diagnostic); code != "" {
			return "", code
		}
		if r.exitCode != 0 {
			return "", wire.RemoteAgentErrorProcessFailed
		}
		return "", wire.RemoteAgentErrorResultMissing
	}
	answer := s.answer
	if strings.TrimSpace(answer) == "" {
		answer = s.result.Result
	}
	text, found := normalizeHeadlessStreamResult(strings.TrimSpace(answer))
	if !found {
		return "", wire.RemoteAgentErrorResultMissing
	}
	return text, ""
}

// grokFailureCode 按 Grok 自己的错误文字归类；认不出回空。
func grokFailureCode(diagnostic string) string {
	switch {
	case strings.Contains(diagnostic, "Not signed in"):
		return wire.RemoteAgentErrorLoginRequired
	case strings.Contains(diagnostic, "reached your free Grok Build usage limit"),
		strings.Contains(diagnostic, "hit the rate limit for your plan"):
		return wire.RemoteAgentErrorQuotaExhausted
	case strings.Contains(diagnostic, "error sending request"):
		return wire.RemoteAgentErrorUnreachable
	}
	return ""
}
