package relay

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
)

const (
	opsResultMaxBytes      = 16 << 10 // what the record of a call keeps
	opsAgentResultMaxBytes = 64 << 10 // what the caller gets from the run itself
)

// opsRelayed reports that the result that came with err answers the caller.
func opsRelayed(err error) bool {
	var problem addonProblem
	return errors.As(err, &problem) && problem.Relay
}

// opsResultCut reports that a result is marked as holding only part of the text.
func opsResultCut(result json.RawMessage) bool {
	var marked struct {
		Meta map[string]any `json:"_meta"`
	}
	return json.Unmarshal(result, &marked) == nil && marked.Meta["kite/truncated"] == true
}

// boundOpsResult keeps a result within limit bytes: the note on where it came
// from, as much of the text as fits, and a note that there is more. Of _meta
// only our own mark stays. It works on a result whose credentials are already
// hidden, so a cut cannot expose one.
func boundOpsResult(result json.RawMessage, en bool, limit int) json.RawMessage {
	if len(result) <= limit {
		return result
	}
	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	_ = json.Unmarshal(result, &envelope)
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	source, texts := "", []string{}
	for i, block := range envelope.Content {
		switch {
		case block.Type != "text":
		case i == 0 && utf8.RuneCountInString(block.Text) <= 4096:
			source = block.Text
		default:
			texts = append(texts, block.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" {
		text = string(envelope.Structured)
	}
	note := agenttext.T(locale, "mcp.result.partial", agenttext.P{"bytes": strconv.Itoa(len(result))})
	build := func(source, part string) json.RawMessage {
		content := make([]map[string]any, 0, 3)
		for _, block := range []string{source, part, note} {
			if block != "" {
				content = append(content, map[string]any{"type": "text", "text": block})
			}
		}
		body := map[string]any{
			"content":           content,
			"structuredContent": map[string]any{"truncated": true, "originalBytes": len(result)},
			"_meta":             map[string]any{"kite/truncated": true},
		}
		if envelope.IsError {
			body["isError"] = true
		}
		bounded, err := json.Marshal(body)
		if err != nil {
			return json.RawMessage(`{"content":[],"isError":true}`)
		}
		return bounded
	}
	// Escaping makes the encoded size differ from the text's, so it is measured.
	fit := func(text string, size func(string) int) string {
		kept := sort.Search(min(len(text), limit), func(i int) bool { return size(opsTextPrefix(text, i+1)) > limit })
		return opsTextPrefix(text, kept)
	}
	if len(build(source, "")) > limit {
		return build(fit(source, func(head string) int { return len(build(head, "")) }), "")
	}
	return build(source, fit(text, func(part string) int { return len(build(source, part)) }))
}

// opsTextPrefix is at most n bytes of text, ending on a whole character.
func opsTextPrefix(text string, n int) string {
	if n >= len(text) {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}
