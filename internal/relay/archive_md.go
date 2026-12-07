package relay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lumenlanai/kite/ext"
)

// archiveMeta 是会话归档的轻量元信息（落 .meta.json + 部分入索引表）。
type archiveMeta = ext.ArchiveMeta

// jsonlToMarkdown 把 claude 原生 jsonl transcript 渲染成人读 md（供文档应用 / 知识库消费）。
//
// 容错优先：claude transcript 行 schema 多样（user/assistant/system/mode/ai-title/...），未知行跳过、
// 坏 JSON 跳过，绝不因个别行报错丢整档。提取：
//   - user.message.content（string 或 block 数组）→ 「### 👤 用户」段；
//   - assistant.message.content 的 thinking/text/tool_use block → 「### 🤖 助手」段（思考折叠、工具调用列名+入参）；
//   - tool_result（多在 user 行 block）→ 「工具结果」折叠段。
//
// 同时回吐 archiveMeta（标题 / 计数），供 .meta.json 与索引表。
func jsonlToMarkdown(jsonl []byte, sessionID string, redacted bool, rawBytes int) (md []byte, meta archiveMeta) {
	meta = archiveMeta{SessionID: sessionID, Redacted: redacted, RawBytes: rawBytes}
	var b bytes.Buffer
	b.WriteString("# 会话归档 · " + sessionID + "\n\n")

	sc := bufio.NewScanner(bytes.NewReader(jsonl))
	sc.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024) // 单行可能很长（大 tool_result）
	var body bytes.Buffer
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		meta.Lines++
		var ev map[string]json.RawMessage
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		typ := rawString(ev["type"])
		switch typ {
		case "ai-title":
			if t := rawString(ev["aiTitle"]); t != "" {
				meta.Title = t
			}
		case "last-prompt":
			if meta.Title == "" {
				meta.Title = truncateOneLine(rawString(ev["lastPrompt"]), 80)
			}
		case "user":
			if txt := renderMessage(ev["message"], &meta, true); txt != "" {
				body.WriteString("### 👤 用户\n\n")
				body.WriteString(txt)
				body.WriteString("\n\n")
				meta.Messages++
			}
		case "assistant":
			if txt := renderMessage(ev["message"], &meta, false); txt != "" {
				body.WriteString("### 🤖 助手\n\n")
				body.WriteString(txt)
				body.WriteString("\n\n")
				meta.Messages++
			}
		}
	}

	if meta.Title != "" {
		b.WriteString("**标题**：" + meta.Title + "\n\n")
	}
	b.WriteString(fmt.Sprintf("**消息**：%d · **工具调用**：%d · **行数**：%d", meta.Messages, meta.ToolCalls, meta.Lines))
	if redacted {
		b.WriteString(" · _已脱敏_")
	}
	b.WriteString("\n\n---\n\n")
	b.Write(body.Bytes())
	return b.Bytes(), meta
}

// renderMessage 渲染一条 message（user/assistant）的 content（string 或 block 数组）成 md 片段。
// isUser 仅影响 tool_result 的归属呈现。累加 meta.ToolCalls。
func renderMessage(raw json.RawMessage, meta *archiveMeta, isUser bool) string {
	if len(raw) == 0 {
		return ""
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return ""
	}
	// content 可能是纯字符串。
	var asStr string
	if json.Unmarshal(msg.Content, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
	// 否则是 block 数组。
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return ""
	}
	var out strings.Builder
	for _, blk := range blocks {
		switch rawString(blk["type"]) {
		case "text":
			if t := strings.TrimSpace(rawString(blk["text"])); t != "" {
				out.WriteString(t + "\n\n")
			}
		case "thinking":
			if t := strings.TrimSpace(rawString(blk["thinking"])); t != "" {
				out.WriteString("<details><summary>💭 思考</summary>\n\n" + t + "\n\n</details>\n\n")
			}
		case "tool_use":
			meta.ToolCalls++
			name := rawString(blk["name"])
			input := compactJSON(blk["input"])
			// 不截断：人读档保留完整工具入参（jsonl 原档 64MB 总闸已兜底整体大小，[需求 15 / AC-29]）。
			out.WriteString("**🔧 " + name + "**\n\n```json\n" + input + "\n```\n\n")
		case "tool_result":
			content := renderToolResult(blk["content"])
			if content != "" {
				// 不截断：工具结果完整收进折叠块，长度不碍观感（折叠默认收起），[需求 15 / AC-29]。
				out.WriteString("<details><summary>📄 工具结果</summary>\n\n```\n" + content + "\n```\n\n</details>\n\n")
			}
		}
	}
	return strings.TrimSpace(out.String())
}

// renderToolResult 提取 tool_result 的 content（可能是 string，或 block 数组里的 text）。
func renderToolResult(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) == nil {
		var sb strings.Builder
		for _, blk := range blocks {
			if t := rawString(blk["text"]); t != "" {
				sb.WriteString(t)
			}
		}
		return sb.String()
	}
	return ""
}

// rawString 把一个 json.RawMessage 当字符串解（非字符串返回空）。
func rawString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// compactJSON 把 RawMessage 压成单行紧凑串（tool_use input 展示用）。
func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return string(raw)
	}
	return buf.String()
}

func truncateOneLine(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
