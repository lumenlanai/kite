package relay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"
)

// ── 归档正文的清洗────────────────────────────────────
//
// 用户 2026-08-24：
//
//	为了记忆的可读性，归档提供信息的时候应该是被清洗过的数据，不要包含 MCP 工具调用过程，
//	应该仅保留 agent 的文本和用户提供的文本，图片等等信息。
//
// 归档的 md 是**完整转录**：一次跨机 shell 的整段 stdout、一次文件读的全文、模型的
// thinking 段全在里面。它们对「这个人怎么说话、他把这个项目叫什么」毫无用处，
// 却占满上下文窗口，还把用户原话冲淡到检索不出来。
//
// 清洗只留三样：**用户说的话、agent 说的话、附件占位**。
// 去掉：tool_use 与入参、tool_result 全文、thinking、系统与模式行、空段。
//
// 🔴 从 jsonl **现场渲染**，不动存储格式——存量归档一并受益，不必回填。
// 渲染不出内容时由调用方回落既有 md 并**如实标注这一份没清洗过**（见 archiveBody）。

// cleanTranscriptStats 是清洗的实情，回给调用方以便它知道自己拿到的是什么。
type cleanTranscriptStats struct {
	UserMessages      int `json:"userMessages"`
	AssistantMessages int `json:"assistantMessages"`
	// DroppedToolCalls / DroppedResults 是被清掉的工具调用与结果条数：
	// 说得出清掉了多少，才不会被误读成「这次会话没干什么活」。
	DroppedToolCalls int `json:"droppedToolCalls"`
	DroppedResults   int `json:"droppedResults"`
	Attachments      int `json:"attachments"`
	// DroppedInjections 是被跳过的**第三方 CLI 注入**条数：
	// codex 会把项目协议全文、以及审批评估里被重复的整段 transcript 当成 user 消息塞进来。
	// 说得出跳了多少，才看得出「这次会话真的只说了这么点」还是「大半是机器塞的」。
	DroppedInjections int `json:"droppedInjections"`
}

// jsonlToCleanTranscript 把原生 jsonl 转录渲染成只含人话的转录。
// 一条内容都渲染不出来时返回 ok=false——那多半是这一家的 jsonl 不是这个形状，
// 调用方据此回落原 md 并如实标注，绝不能拿一份空文本冒充「这次会话没说什么」。
func jsonlToCleanTranscript(jsonl []byte) (out []byte, stats cleanTranscriptStats, ok bool) {
	var b bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(jsonl))
	sc.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024) // 单行可能很长（大 tool_result）
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev map[string]json.RawMessage
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		var speaker string
		switch rawString(ev["type"]) {
		case "user":
			speaker = "👤 用户"
		case "assistant":
			speaker = "🤖 助手"
		default:
			continue // ai-title / last-prompt / system / mode…：不是人说的话
		}
		text := cleanMessageText(ev["message"], &stats)
		if text == "" {
			continue // 整条只有工具调用：清完就没了，那它本来也不该出现在这里
		}
		// 🔴 存量归档里躺着 codex 注入的那几类（协议全文、被重复的 transcript），
		// 它们在建档那一刻还没被拦下来（才拦）。**读的时候跳过就行**——
		// 不必回洗对象存储里的字节：这条路是提炼读正文的唯一入口，
		// 在这里挡住，等于存量与新档一起干净。
		if speaker == "👤 用户" && isCodexSyntheticUser(text) {
			stats.DroppedInjections++
			continue
		}
		if rawString(ev["type"]) == "user" {
			stats.UserMessages++
		} else {
			stats.AssistantMessages++
		}
		b.WriteString("### " + speaker + "\n\n")
		b.WriteString(text)
		b.WriteString("\n\n")
	}
	if stats.UserMessages+stats.AssistantMessages == 0 {
		return nil, stats, false
	}
	return bytes.TrimSpace(b.Bytes()), stats, true
}

// cleanMessageText 取一条 message 里**人能读的那部分**。
func cleanMessageText(raw json.RawMessage, stats *cleanTranscriptStats) string {
	if len(raw) == 0 {
		return ""
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return ""
	}
	// content 可能就是一整个字符串。
	var asStr string
	if json.Unmarshal(msg.Content, &asStr) == nil {
		return strings.TrimSpace(asStr)
	}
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
		case "image":
			// 图片只留占位：base64 进不去上下文，也没有一个字对提炼有用。
			stats.Attachments++
			out.WriteString("[图片" + attachmentHint(blk["source"]) + "]\n\n")
		case "document":
			stats.Attachments++
			out.WriteString("[附件" + attachmentHint(blk["source"]) + "]\n\n")
		case "tool_use":
			stats.DroppedToolCalls++
		case "tool_result":
			stats.DroppedResults++
		}
	}
	return strings.TrimSpace(out.String())
}

// attachmentHint 从附件的 source 里取一点点能说清「这是什么」的元数据（媒体类型 / 文件名）。
// **不取字节**：base64 一个字符都不进清洗后的正文。
func attachmentHint(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var source struct {
		MediaType string `json:"media_type"`
		Name      string `json:"name"`
		URL       string `json:"url"`
	}
	if json.Unmarshal(raw, &source) != nil {
		return ""
	}
	for _, hint := range []string{source.Name, source.MediaType} {
		if hint = strings.TrimSpace(hint); hint != "" {
			return " " + hint
		}
	}
	return ""
}
