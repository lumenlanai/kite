package relay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 会话归档「厂商中立化」：pivot 到真 TUI 后，归档只认 claude 原生 jsonl schema
// （web `parseTranscript` + relay `jsonlToMarkdown` 都按它解析）。为让**所有 vendor** 都可归档、可回放，
// 在 relay 入档时把各家 transcript **归一化成 claude jsonl schema** 再落库——web/md 两条渲染路都无需改：
//   - claude：本就是 claude jsonl，原样。
//   - codex：原生 rollout jsonl（schema 不同），转成 claude schema（user/assistant/thinking/tool_use/tool_result）。
//   - 其余（opencode/qoder/copilot/trae/未知）：daemon 侧渲染的**终端明文快照**（termstream），包成一条 assistant 文本。
//
// 红线：归一化只做**结构转换**，不引入密钥——脱敏在归一化前后各一层（daemon redact.Bytes + relay 二次），
// 对归一化产物同样生效（见 postSessionArchive）。

// archiveVendorFormat 报告某 vendor 的归档源格式，决定归一化路径。
type archiveVendorFormat int

const (
	archiveFormatClaudeJSONL  archiveVendorFormat = iota // claude 原生 jsonl，无需转换
	archiveFormatCodexRollout                            // codex 原生 rollout jsonl
	archiveFormatTermstream                              // 终端明文快照（其余 vendor 兜底）
)

// archiveFormatOf 按 vendor 判归档源格式（vendor 已经 archiveVendorFallback 归一）。
func archiveFormatOf(vendor string) archiveVendorFormat {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "claude", "claude-code":
		return archiveFormatClaudeJSONL
	case "codex":
		return archiveFormatCodexRollout
	default:
		return archiveFormatTermstream
	}
}

// normalizeArchiveToClaudeJSONL 把某 vendor 的归档源字节归一化成 claude jsonl schema。
// claude 原样返回；codex 转 schema；其余按 termstream 明文包装。转换容错——坏行/未知块跳过、不丢整档。
func normalizeArchiveToClaudeJSONL(raw []byte, vendor string) []byte {
	switch archiveFormatOf(vendor) {
	case archiveFormatCodexRollout:
		return codexRolloutToClaudeJSONL(raw)
	case archiveFormatTermstream:
		return termstreamToClaudeJSONL(raw)
	default:
		return raw
	}
}

// claudeLine 是 claude jsonl schema 的一行（够 web parseTranscript / relay jsonlToMarkdown 解析）。
type claudeMsgBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Thinking string          `json:"thinking,omitempty"`
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Content  string          `json:"content,omitempty"`
}

func writeClaudeLine(b *bytes.Buffer, role string, blocks []claudeMsgBlock) {
	typ := "assistant"
	if role == "user" {
		typ = "user"
	}
	line := map[string]any{
		"type": typ,
		"message": map[string]any{
			"role":    role,
			"content": blocks,
		},
	}
	enc, err := json.Marshal(line)
	if err != nil {
		return
	}
	b.Write(enc)
	b.WriteByte('\n')
}

// codexRolloutToClaudeJSONL 把 codex 原生 rollout jsonl 转成 claude jsonl schema。
//
// codex rollout 行形态（实测 cli 0.14x）：
//   - {"type":"response_item","payload":{"type":"message","role":"user|assistant|developer","content":[{"type":"input_text|output_text|text","text":..}]}}
//   - {"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":..}]}}（summary 常空+encrypted_content 不可读→跳过）
//   - {"type":"response_item","payload":{"type":"function_call","name":..,"arguments":"<JSON串>"}}
//   - {"type":"response_item","payload":{"type":"function_call_output","output":..}}
//   - {"type":"response_item","payload":{"type":"custom_tool_call","name":..,"input":"<串>"}} / custom_tool_call_output
//
// 只取 response_item.*（规范 transcript 项）；event_msg.*（UI 事件、与 response_item 重复）一律跳过，避免重复。
// developer role（内部权限/环境指令）跳过。
func codexRolloutToClaudeJSONL(raw []byte) []byte {
	var out bytes.Buffer
	// 标题：首条 user 文本作 last-prompt（jsonlToMarkdown 据此派生标题）。
	firstUser := ""

	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Type != "response_item" {
			continue
		}
		var p struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Summary   json.RawMessage `json:"summary"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Input     string          `json:"input"`
			Output    json.RawMessage `json:"output"`
		}
		if json.Unmarshal(ev.Payload, &p) != nil {
			continue
		}
		switch p.Type {
		case "message":
			text := codexJoinTextBlocks(p.Content)
			if text == "" {
				continue
			}
			switch p.Role {
			case "user":
				// codex 在真实用户 prompt 前注入合成 user 消息（环境上下文 / 权限说明）——非真实用户轮次，
				// 归档跳过（否则标题/正文被 <environment_context> 等内部串污染）。
				if isCodexSyntheticUser(text) {
					continue
				}
				if firstUser == "" {
					firstUser = titleTextOf(text)
				}
				writeClaudeLine(&out, "user", []claudeMsgBlock{{Type: "text", Text: text}})
			case "assistant":
				writeClaudeLine(&out, "assistant", []claudeMsgBlock{{Type: "text", Text: text}})
			}
			// developer / 其它 role 跳过（内部指令）。
		case "reasoning":
			if t := codexJoinTextBlocks(p.Summary); t != "" {
				writeClaudeLine(&out, "assistant", []claudeMsgBlock{{Type: "thinking", Thinking: t}})
			}
		case "function_call", "custom_tool_call":
			name := p.Name
			if name == "" {
				name = p.Type
			}
			input := json.RawMessage(strings.TrimSpace(p.Arguments))
			if len(input) == 0 || !json.Valid(input) {
				// custom_tool_call 的 input 是裸串 / arguments 非法 JSON → 包成 {"raw": "<串>"}。
				rawStr := p.Arguments
				if rawStr == "" {
					rawStr = p.Input
				}
				wrapped, _ := json.Marshal(map[string]string{"raw": rawStr})
				input = wrapped
			}
			writeClaudeLine(&out, "assistant", []claudeMsgBlock{{Type: "tool_use", Name: name, Input: input}})
		case "function_call_output", "custom_tool_call_output":
			if t := codexToolOutput(p.Output); t != "" {
				writeClaudeLine(&out, "user", []claudeMsgBlock{{Type: "tool_result", Content: t}})
			}
		}
	}

	// 顶部补 last-prompt（标题派生），放最前不影响正文渲染（jsonlToMarkdown 按 type 分派、user/assistant 才进正文）。
	if firstUser != "" {
		var head bytes.Buffer
		lp, _ := json.Marshal(map[string]string{"type": "last-prompt", "lastPrompt": truncateOneLine(firstUser, 80)})
		head.Write(lp)
		head.WriteByte('\n')
		head.Write(out.Bytes())
		return head.Bytes()
	}
	return out.Bytes()
}

// codexImageTagRe 匹配开头连续的图片占位标签。
//
// codex 把用户发的图记成 `<image name=[Image #1] path="/abs/path.png"></image>`，
// **紧跟着才是用户真打的字**。取标题时若不剥，整列标题就是一串文件路径——
// 生产实测 57 条（2026-08-25），而且标签本身就长过 80 字的标题上限，
// 于是那 57 条标题里连一个字的正文都没有，全是被截断的路径。
var codexImageTagRe = regexp.MustCompile(`^(\s*<image\b[^>]*>(\s*</image>)?\s*)+`)

// titleTextOf 取一条 user 文本里**能当标题的那部分**：剥掉开头的图片占位标签。
//
// 🔴 剥完是空就回落原文：只发了图、一个字没打的那种，标题宁可是占位符也不能是空
// ——空标题在列表里会回落成会话号，那还不如让人看出「这条是发了张图」。
func titleTextOf(text string) string {
	stripped := strings.TrimSpace(codexImageTagRe.ReplaceAllString(text, ""))
	if stripped == "" {
		return text
	}
	return stripped
}

// isCodexSyntheticUser 报告某 user 文本是否为 codex 注入的合成上下文（非真实用户 prompt）。
//
// 🔴 判据是「这句话是不是人打出来的」，**不是「它长得像不像标签」**。
// 此前这里只认 `<...>` 开头的四种，于是另外两类注入原样进了标题与正文
// （用户 2026-08-24 实机反馈：「归档里存在大量噪音」）。
//
// 下面每一条都在本机真 rollout 上核实过（2026-08-24，cli 0.14x，扫了 1179 份、46689 条 user 消息）：
//
//	② `# AGENTS.md instructions for <绝对路径>\n\n<INSTRUCTIONS>…`
//	   —— 项目协作协议全文。不以 `<` 开头，旧闸拦不住；它成了会话标题（截图里那一屏
//	   整列的 `# AGENTS.md instructions for /home/…`），对「这个人怎么说话」毫无用处。
//	③ `The following is the Codex agent history…`
//	   —— 审批评估注入，把**整段 transcript 原样重复**塞进一条 user 消息。
//	   抽查 6 份 rollout：它占 user 字节的 13%–100%，最极端的一份 954 KB 全是它，
//	   而那一份里真人消息 0 条。
//
// 🔴 反过来，`A previous agent produced the plan below…` 这一类**不过滤**：
// 它是 codex 转交计划时加的一句包装，包着的正文是真实的用户意图，整条丢掉就是丢东西。
func isCodexSyntheticUser(text string) bool {
	t := strings.TrimSpace(text)
	for _, pfx := range []string{
		"<environment_context>", "<permissions instructions>", "<user_instructions>", "<permissions>",
	} {
		if strings.HasPrefix(t, pfx) {
			return true
		}
	}
	// 🔴 后两类**光看开头不够**：光凭前缀，一个人原样打出那句英文再接自己的话，
	// 整条就被当噪音丢了。所以判据是「开头 + 它必然带的那个内部标记」——
	// 两个标记都在真机上核过恒成立（36/36 与 42378/42378）。
	if strings.HasPrefix(t, "# AGENTS.md instructions for ") && strings.Contains(t, "<INSTRUCTIONS>") {
		return true
	}
	if strings.HasPrefix(t, "The following is the Codex agent history") &&
		strings.Contains(t, ">>> TRANSCRIPT") {
		return true
	}
	return false
}

// codexJoinTextBlocks 从 codex content/summary 的 block 数组里拼接所有文本（input_text/output_text/text/summary_text）。
func codexJoinTextBlocks(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var sb strings.Builder
	for _, blk := range blocks {
		if t := rawString(blk["text"]); t != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(t)
		}
	}
	return strings.TrimSpace(sb.String())
}

// codexToolOutput 提取 function_call_output.output——可能是纯串，或 {content:..} 对象。
func codexToolOutput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if s := rawString(raw); s != "" {
		return s
	}
	var obj struct {
		Content string `json:"content"`
		Output  string `json:"output"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Content != "" {
			return obj.Content
		}
		return obj.Output
	}
	return ""
}

// termstreamToClaudeJSONL 把 daemon 渲染的终端明文快照包成一条 assistant 文本行。
// 无结构化 turn/tool（这些 vendor 无本地结构化源），但完整呈现会话终端内容、可读可回放，满足「重要资产可归档」。
func termstreamToClaudeJSONL(raw []byte) []byte {
	text := strings.TrimRight(string(raw), "\n\r ")
	if text == "" {
		return nil
	}
	var out bytes.Buffer
	// 顶部 last-prompt 用首非空行作标题线索。
	if title := termstreamFirstLine(text); title != "" {
		lp, _ := json.Marshal(map[string]string{"type": "last-prompt", "lastPrompt": truncateOneLine(title, 80)})
		out.Write(lp)
		out.WriteByte('\n')
	}
	writeClaudeLine(&out, "assistant", []claudeMsgBlock{{Type: "text", Text: text}})
	return out.Bytes()
}

func termstreamFirstLine(text string) string {
	for _, ln := range strings.Split(text, "\n") {
		s := strings.TrimSpace(ln)
		if s == "" || strings.HasPrefix(s, wire.ArchiveNotePrefix) {
			continue // 跳过 daemon 归档说明标注行——说明入正文，但不当归档标题
		}
		return s
	}
	return ""
}
