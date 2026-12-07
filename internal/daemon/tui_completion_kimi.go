package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	kimiJournalReadChunk = 1 << 20
	kimiJournalMaxSize   = 256 << 20
	kimiTurnIDMaxBytes   = 256
	kimiReasonMaxBytes   = 64
)

type kimiWireRecord struct {
	Type  string `json:"type"`
	Event struct {
		Type         string `json:"type"`
		UUID         string `json:"uuid"`
		TurnID       string `json:"turnId"`
		FinishReason string `json:"finishReason"`
		Part         struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"part"`
	} `json:"event"`
}

// kimiCompletionRecords 从 Kimi Code 官方 agent wire journal 提取「本 turn 最终 step」。当前 CLI 的
// deriveStepStopReason 里 agent loop 只在 finishReason=tool_use（旧版原文 tool_calls）时继续下一步，
// paused 是 provider 续跑信号，二者都只是 loop 中点；filtered 也被官方 Stop hook 排除。终态真实值是
// end_turn（干净收尾）/max_tokens 等，按 turnId 稳定去重。完成摘要取同 turnId 最后一条
// content.part(type=text)（think 是思考链，绝不收）；journal 按写入顺序扫，text part 先于其 step.end。
func kimiCompletionRecords(data []byte) []tuiCompletionRecord {
	var out []tuiCompletionRecord
	lastText := make(map[string]string)
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if !bytes.Contains(line, []byte(`"context.append_loop_event"`)) {
			continue
		}
		isStepEnd := bytes.Contains(line, []byte(`"step.end"`))
		if !isStepEnd && !bytes.Contains(line, []byte(`"content.part"`)) {
			continue
		}
		var record kimiWireRecord
		if json.Unmarshal(line, &record) != nil || record.Type != "context.append_loop_event" {
			continue
		}
		turnID := strings.TrimSpace(record.Event.TurnID)
		if turnID == "" || len(turnID) > kimiTurnIDMaxBytes || hasControlRunes(turnID) {
			continue
		}
		switch record.Event.Type {
		case "content.part":
			if record.Event.Part.Type == "text" {
				if text := tuiSummaryText(record.Event.Part.Text, tuiSummaryMaxRunes); text != "" {
					lastText[turnID] = text
				}
			}
		case "step.end":
			reason := strings.TrimSpace(record.Event.FinishReason)
			if reason == "" || len(reason) > kimiReasonMaxBytes || hasControlRunes(reason) || kimiMidLoopFinishReason(reason) {
				continue
			}
			out = append(out, tuiCompletionRecord{
				Outcome: "completed", EventID: "kimi:" + turnID, StableID: true, Code: reason, Source: "kimi-wire",
				Message: lastText[turnID],
			})
		}
	}
	return out
}

// kimiMidLoopFinishReason 报告该 step.end 只是 agent loop 中点（turn 未结束，不该通知完成）。
// tool_calls 是旧版 journal 原文；当前版本统一落成 tool_use。
func kimiMidLoopFinishReason(reason string) bool {
	switch reason {
	case "tool_use", "tool_calls", "paused", "filtered":
		return true
	default:
		return false
	}
}

// kimiSessionRegularFile 逐级 Lstat 会话内相对路径，拒绝任何 symlink 或越界路径。随后打开文件的调用方
// 还会用 SameFile 复核最终 inode，夹住逐级检查与 Open 之间的替换窗口。
func kimiSessionRegularFile(sessionDir, path string) (os.FileInfo, bool) {
	base, err := filepath.Abs(filepath.Clean(sessionDir))
	if err != nil {
		return nil, false
	}
	candidate, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, false
	}
	rel, err := filepath.Rel(base, candidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, false
	}
	baseInfo, err := os.Lstat(base)
	if err != nil || !baseInfo.IsDir() || baseInfo.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	current := base
	var info os.FileInfo
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
		current = filepath.Join(current, part)
		info, err = os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, false
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, false
		}
	}
	if info == nil || !info.Mode().IsRegular() || info.Size() > kimiJournalMaxSize {
		return nil, false
	}
	return info, true
}

// kimiWireJournalPath 只接受会话目录内官方 main-agent journal（及旧版 root journal），逐级拒绝 symlink。
func kimiWireJournalPath(sessionDir string) string {
	if sessionDir == "" {
		return ""
	}
	for _, path := range []string{
		filepath.Join(sessionDir, "agents", "main", "wire.jsonl"),
		filepath.Join(sessionDir, "wire.jsonl"),
	} {
		if _, ok := kimiSessionRegularFile(sessionDir, path); ok {
			return path
		}
	}
	return ""
}

// readKimiJournalIncrement 增量读完整 JSONL 行；半行留到下一轮，单轮/半行均有界。文件异常截断时从
// 当前文件尾重新跟随，不重放历史 completion。
func readKimiJournalIncrement(sessionDir, path string, offset int64, partial []byte) (records []tuiCompletionRecord, next int64, rest []byte) {
	info, ok := kimiSessionRegularFile(sessionDir, path)
	if !ok {
		return nil, offset, partial
	}
	if info.Size() < offset {
		return nil, info.Size(), nil
	}
	remaining := info.Size() - offset
	if remaining <= 0 {
		return nil, offset, partial
	}
	if remaining > kimiJournalReadChunk {
		remaining = kimiJournalReadChunk
	}
	f, err := os.Open(path) //nolint:gosec // path 逐级验证归属且打开后再比对 inode
	if err != nil {
		return nil, offset, partial
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, offset, partial // Lstat→Open 之间被替换也 fail-closed，不跟随换入的 symlink/别的文件。
	}
	buf := make([]byte, int(remaining))
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, offset, partial
	}
	buf = append(append([]byte(nil), partial...), buf[:n]...)
	if len(buf) > 2*kimiJournalReadChunk {
		return nil, offset + int64(n), nil
	}
	lastNL := bytes.LastIndexByte(buf, '\n')
	if lastNL < 0 {
		return nil, offset + int64(n), buf
	}
	return kimiCompletionRecords(buf[:lastNL+1]), offset + int64(n), append([]byte(nil), buf[lastNL+1:]...)
}
