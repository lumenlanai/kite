package convproj

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// LegacyArchiveItems 把归一化后的归档（relay 收档时一律转成 Claude JSONL schema）直接转成记录条目，
// 不经投影：用于没有投影的智能体（kimi / copilot / qoder / trae / codebuddy）、旧 daemon 交的归档，
// 以及 Claude 原生归档在投影降级时的兜底。
//
// 只认归一稿里的那几种块：user 文本、assistant 的 text / thinking / tool_use、tool_result 按
// tool_use_id 配对；没有原生编号的旧 Codex 动作仍保留，但不推断结果关联。
// 认不出的块跳过（旧归档形态杂）。textOnly 为真时整份只有一个
// text 条目（终端明文包装）。vendor 是 Codex 时 assistant 正文里的指令换成占位 + embeds（cwd 不传）。
func LegacyArchiveItems(sessionID, vendor string, jsonl []byte, textOnly bool) []wire.ConvItem {
	if textOnly {
		body := strings.TrimSpace(string(jsonl))
		if body == "" {
			return nil
		}
		// Stored terminal archives are normalized wrappers, not raw JSON to
		// display. Keep their body and exclude last-prompt/other metadata.
		var parts []string
		wrapped := true
		for _, line := range splitJSONLines(jsonl) {
			var r claudeRecord
			if json.Unmarshal(line, &r) != nil {
				wrapped = false
				break
			}
			if (r.Type == "assistant" || r.Type == "user") && r.Message != nil {
				parts = append(parts, blockText(r.Message.Content))
			}
		}
		if wrapped {
			body = strings.TrimSpace(strings.Join(parts, "\n"))
			if body == "" {
				return nil
			}
		}
		return []wire.ConvItem{{
			ID:   sessionID + ":legacy:0",
			Seq:  0,
			Kind: wire.ConvKindText,
			Text: body,
		}}
	}
	items := make([]wire.ConvItem, 0, 64)
	// 动作条目按 tool_use_id 找，结果回来时补上。
	actionAt := map[string]int{}
	lastShell := -1 // 还没等到输出的那条用户命令
	appendItem := func(it wire.ConvItem) {
		it.ID = sessionID + ":legacy:" + strconv.Itoa(len(items))
		it.Seq = int64(len(items))
		items = append(items, it)
	}
	for _, line := range splitJSONLines(jsonl) {
		var r claudeRecord
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		if r.IsSidechain {
			continue // DK3/C10-C12 §C.6 S3: child records never join the main body.
		}
		switch r.Type {
		case "user":
			if r.Message == nil {
				continue
			}
			blocks, _ := claudeBlocks(r.Message.Content)
			for _, b := range blocks {
				switch b.Type {
				case "tool_result":
					preview := blockText(b.Content)
					result := &wire.ConvActionResult{Preview: clipText(preview, 2000), Bytes: int64(len(preview)), IsError: b.IsError}
					if idx, ok := actionAt[b.ToolUseID]; b.ToolUseID != "" && ok && items[idx].Result == nil {
						state := wire.ConvActionDone
						if b.IsError {
							state = wire.ConvActionFailed
						}
						items[idx].State = state
						items[idx].Result = result
					} else {
						// No call ID, or a further result for an already populated
						// call: preserve it as standalone text, without association.
						appendItem(wire.ConvItem{Kind: wire.ConvKindText, Text: result.Preview, Result: result})
					}
				}
			}
			if s, reason := legacyUserText(&r, blocks); s != "" {
				appendItem(wire.ConvItem{Kind: wire.ConvKindUser, Text: s})
			} else if reason == "shell" {
				// 用户命令：命令与紧跟着的输出合成一条（与投影同一口径）；没有命令的孤儿输出自己成一条。
				var parts []string
				for _, b := range blocks {
					if b.Type == "text" && b.Text != nil {
						parts = append(parts, *b.Text)
					}
				}
				text := strings.Join(parts, "\n")
				if cmd, ok := parseClaudeBashInput(text); ok {
					appendItem(wire.ConvItem{Kind: wire.ConvKindUser, Text: "! " + cmd, Shell: &wire.ConvShell{Command: cmd, State: wire.ConvActionUnknown}})
					lastShell = len(items) - 1
				} else if stdout, stderr, ok := parseClaudeBashOutput(text); ok {
					if lastShell < 0 {
						appendItem(wire.ConvItem{Kind: wire.ConvKindUser, Text: "!", Shell: &wire.ConvShell{State: wire.ConvActionDone}})
						lastShell = len(items) - 1
					}
					sh := *items[lastShell].Shell
					sh.State = wire.ConvActionDone
					fillShellOutput(&sh, stdout, stderr, clipText)
					items[lastShell].Shell = &sh
					lastShell = -1
				}
			}
		case "assistant":
			if r.Message == nil {
				continue
			}
			blocks, _ := claudeBlocks(r.Message.Content)
			if r.Message.Model == "<synthetic>" {
				continue
			}
			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != nil {
						if s := strings.TrimSpace(*b.Text); s != "" {
							it := wire.ConvItem{Kind: wire.ConvKindText, Text: s}
							if vendor == VendorCodex {
								it.Text, it.Embeds = parseCodexDirectives(s, "")
							}
							appendItem(it)
						}
					}
				case "thinking":
					if b.Thinking != nil {
						appendItem(wire.ConvItem{Kind: wire.ConvKindThinking, Text: *b.Thinking, Hidden: *b.Thinking == ""})
					}
				case "tool_use":
					it := wire.ConvItem{
						Kind:       wire.ConvKindAction,
						State:      wire.ConvActionRunning,
						Tool:       b.Name,
						ActionKind: legacyActionKind(b.Name),
						Summary:    legacyActionSummary(b.Name, b.Input),
					}
					if b.ID != "" {
						actionAt[b.ID] = len(items)
					}
					appendItem(it)
				}
			}
		}
	}
	return items
}

// splitJSONLines 按行切，跳过空行。
func splitJSONLines(b []byte) [][]byte {
	lines := make([][]byte, 0, 256)
	start := 0
	for i := 0; i <= len(b); i++ {
		if i == len(b) || b[i] == '\n' {
			line := b[start:i]
			if len(strings.TrimSpace(string(line))) > 0 {
				lines = append(lines, line)
			}
			start = i + 1
		}
	}
	return lines
}

// blockText 取 tool_result 的正文：字符串，或 block 数组里的 text。
func blockText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, blk := range blocks {
			if blk.Type == "text" && blk.Text != nil {
				b.WriteString(*blk.Text)
			}
		}
		return b.String()
	}
	return ""
}

// legacyActionKind 按工具名归类（与投影同一套 ConvAction*）。
func legacyActionKind(name string) string {
	switch name {
	case "Bash", "BashOutput", "KillShell":
		return wire.ConvActionCommand
	case "Read":
		return wire.ConvActionRead
	case "Edit", "MultiEdit", "NotebookEdit", "Write":
		return wire.ConvActionEdit
	case "Grep", "Glob", "LS":
		return wire.ConvActionSearch
	case "WebFetch", "WebSearch":
		return wire.ConvActionWeb
	case "Task", "Agent":
		return wire.ConvActionAgent
	case "TodoWrite":
		return wire.ConvActionTodo
	}
	if strings.HasPrefix(name, "mcp__") {
		return wire.ConvActionMCP
	}
	return wire.ConvActionOther
}

// legacyActionSummary 从工具入参里取一句摘要（命令 / 路径 / 模式 / 网址）。
func legacyActionSummary(name string, input json.RawMessage) *wire.ConvActionSummary {
	if len(input) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return nil
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && v != "" {
				return v
			}
		}
		return ""
	}
	s := &wire.ConvActionSummary{}
	switch legacyActionKind(name) {
	case wire.ConvActionCommand:
		s.Command = str("command")
	case wire.ConvActionRead, wire.ConvActionEdit:
		s.Path = str("file_path", "path", "notebook_path")
	case wire.ConvActionSearch:
		s.Pattern = str("pattern", "query")
		s.Path = str("path")
	case wire.ConvActionWeb:
		s.URL = str("url", "query")
	case wire.ConvActionAgent:
		s.Desc = str("description", "prompt")
	default:
		s.Path = str("file_path", "path")
		if s.Path == "" {
			s.Desc = str("description", "command", "query")
		}
	}
	if *s == (wire.ConvActionSummary{}) {
		return nil
	}
	return s
}

// clipText 截断一段结果预览（按字节，退到字符边界）。
func clipText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	return truncateRunes(s, true)
}
