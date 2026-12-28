package convproj

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// LegacyFacts accounts for source facts, not the unlike archive/record Messages
// totals. Counts.Messages counts only user and text entries.
type LegacyFacts struct {
	UserText      int            `json:"userText"`
	AssistantText int            `json:"assistantText"`
	Actions       int            `json:"actions"`
	Results       int            `json:"results"`
	Thinking      int            `json:"thinking"`
	Other         int            `json:"other"`
	Rows          int            `json:"rows"`
	Ignored       map[string]int `json:"ignored"`
}

func (f LegacyFacts) BodyCounts() [6]int {
	return [6]int{f.UserText, f.AssistantText, f.Actions, f.Results, f.Thinking, f.Other}
}

// Metadata does not count as a message or a block. System
// lifecycle markers can produce native turn/note structure, never body facts.
var legacyMetadataTypes = map[string]bool{
	"bridge-session": true, "mode": true, "permission-mode": true, "atis-latch": true,
	"attachment": true, "file-history-snapshot": true, "last-prompt": true, "ai-title": true,
	"file-history-delta": true, "pr-link": true, "system": true, "cost-state": true,
	"queue-operation": true, "session-owner": true, "api-request-shape": true,
	"api-request-blob": true, "api-request": true, "tools-used": true,
	"data-flow-records": true, "api-request-route": true, "call-started": true, "derived-from": true,
	"frame-link": true, "agent-name": true, "artifact-comment-monitor": true, "artifact-autoreact-ledger": true,
}

func legacyUserText(r *claudeRecord, blocks []claudeBlock) (string, string) {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != nil {
			parts = append(parts, *b.Text)
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if text == "" {
		return "", ""
	}
	switch {
	case r.IsMeta:
		return "", "meta-user"
	case r.IsCompactSummary:
		return "", "compact-summary"
	case r.QueueTranscriptOnly:
		return "", "transcript-only"
	case r.Origin != nil && r.Origin.Kind != "" && r.Origin.Kind != "human":
		return "", "system-origin"
	case strings.HasPrefix(text, "[Request interrupted by user"):
		return "", "interrupted"
	case isClaudeLocalCommand(text):
		return "", "local-command"
	case claudeIsBashInput(text) || claudeIsBashOutput(text):
		return "", "shell" // 用户命令：归档回看里命令与输出合成一条命令条目，由调用方单独处理
	case strings.HasPrefix(text, "<task-notification>"):
		return "", "task-notification"
	}
	return text, ""
}

// legacyBashKind 认用户命令的两条记录：命令 "input"、输出 "output"，都不是回 ""。
func legacyBashKind(blocks []claudeBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != nil {
			parts = append(parts, *b.Text)
		}
	}
	text := strings.Join(parts, "\n")
	switch {
	case claudeIsBashInput(text):
		return "input"
	case claudeIsBashOutput(text):
		return "output"
	}
	return ""
}

func LegacySourceFacts(raw []byte) (LegacyFacts, error) {
	f := LegacyFacts{Ignored: map[string]int{}}
	openShell := false // 有一条命令还没等到它的输出
	for _, line := range splitJSONLines(raw) {
		var r claudeRecord
		if json.Unmarshal(line, &r) != nil {
			return f, fmt.Errorf("invalid legacy JSONL")
		}
		f.Rows++
		if r.Type != "user" && r.Type != "assistant" {
			if legacyMetadataTypes[r.Type] {
				f.Ignored["record:"+r.Type]++
			} else {
				f.Other++
			}
			continue
		}
		if r.IsSidechain {
			f.Ignored["sidechain"]++
			continue
		}
		if r.Message == nil {
			return f, fmt.Errorf("legacy message missing")
		}
		blocks, ok := claudeBlocks(r.Message.Content)
		if !ok {
			return f, fmt.Errorf("invalid legacy blocks")
		}
		if r.Type == "assistant" && r.Message.Model == "<synthetic>" {
			f.Ignored["synthetic-assistant"]++
			continue
		}
		for _, b := range blocks {
			switch {
			case b.Type == "text":
				if r.Type == "assistant" {
					if b.Text != nil && strings.TrimSpace(*b.Text) != "" {
						f.AssistantText++
					} else {
						f.Ignored["empty-text"]++
					}
				}
			case r.Type == "assistant" && b.Type == "tool_use":
				f.Actions++
			case r.Type == "assistant" && b.Type == "thinking":
				f.Thinking++
			case r.Type == "user" && b.Type == "tool_result":
				f.Results++
			case b.Type == "image":
				f.Ignored["image-bytes"]++
			default:
				f.Other++
			}
		}
		if r.Type == "user" {
			text, reason := legacyUserText(&r, blocks)
			if reason == "shell" {
				// 命令与输出在回看里合成一条用户条目：命令那条记 1 条，紧跟着的输出并进去；没有命令的孤儿输出自己记 1 条。
				if legacyBashKind(blocks) == "input" {
					f.UserText++
					openShell = true
				} else if openShell {
					f.Ignored["shell-output"]++
					openShell = false
				} else {
					f.UserText++
				}
			} else if text != "" {
				f.UserText++
			} else if reason != "" {
				f.Ignored[reason]++
			} else if len(blocks) == 0 {
				f.Ignored["empty-text"]++
			}
		}
	}
	return f, nil
}

func LegacyRecordFacts(items []wire.ConvItem) LegacyFacts {
	var f LegacyFacts
	for _, it := range items {
		switch it.Kind {
		case wire.ConvKindUser:
			if strings.TrimSpace(it.Text) != "" {
				f.UserText++
			}
		case wire.ConvKindText:
			if it.Result != nil {
				f.Results++ // Standalone old result: no native call ID to associate.
			} else {
				f.AssistantText++
			}
		case wire.ConvKindAction:
			f.Actions++
			if it.Result != nil {
				f.Results++
			}
		case wire.ConvKindThinking:
			f.Thinking++
		case wire.ConvKindTurn, wire.ConvKindNote:
			// Derived lifecycle information, independent of the source body.
		default:
			f.Other++
		}
	}
	return f
}

func LegacyArchiveCovers(raw []byte, items []wire.ConvItem) bool {
	f, err := LegacySourceFacts(raw)
	return err == nil && f.Rows > 0 && f.Other == 0 && f.BodyCounts() == LegacyRecordFacts(items).BodyCounts()
}
