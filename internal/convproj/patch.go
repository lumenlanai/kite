package convproj

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/pmezard/go-difflib/difflib"

	"github.com/lumenlanai/kite/wire"
)

// 「这一次编辑」的差异原文（CHAT-D 设计 I48）：只从智能体自己记下的「已经落下的改动」取，
// 不估、不拼。口径来自 scripts/edit_patch.py：
//   - Claude Code：工具结果 toolUseResult 里的 structuredPatch（Edit / MultiEdit / Write 覆盖已有文件），
//     或 type=create 的全文（Write 新建）。工具报错、结果不是对象、两样都没有：没有差异。
//   - Codex：item_completed 里 item.type=FileChange 的 changes——update 带 unified_diff，add 带全文。
//   - 增删行数从同一份差异里数出来，与差异框里看到的必然一致。

// editChange 是一处改动：Change 上墙（Diffable 为真时 Patch 可取），Patch 留在 daemon 里。
type editChange struct {
	Change wire.ConvChange
	Patch  string
}

// countHunkLines 只数块体里的行（文件头不在这里）：正文本身以「++」「--」开头的行也照样算。
func countHunkLines(lines []string) (added, removed int) {
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "+"):
			added++
		case strings.HasPrefix(ln, "-"):
			removed++
		}
	}
	return
}

func createPatch(path, content string) editChange {
	body := strings.Split(content, "\n")
	if n := len(body); n > 0 && body[n-1] == "" {
		body = body[:n-1]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- /dev/null\n+++ %s\n@@ -0,0 +1,%d @@", path, len(body))
	for _, x := range body {
		b.WriteString("\n+")
		b.WriteString(x)
	}
	added, removed := len(body), 0
	return editChange{
		Change: wire.ConvChange{Path: path, Op: wire.ConvChangeCreate, Added: &added, Removed: &removed, Diffable: true},
		Patch:  b.String(),
	}
}

// DSHEditChange derives an edit from already filtered ACP content.
func DSHEditChange(path string, oldText *string, newText string, budget int64) (wire.ConvChange, string, bool) {
	if !filepath.IsAbs(path) || len(path) > 1024 || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return wire.ConvChange{}, "", false
	}
	change := wire.ConvChange{Path: path, Op: wire.ConvChangeModify}
	if oldText == nil {
		change.Op = wire.ConvChangeCreate
	} else if *oldText == newText {
		return wire.ConvChange{}, "", false
	}
	tooLarge := func(text string) bool {
		return len(text) > 8<<20 || strings.Count(strings.TrimSuffix(text, "\n"), "\n") >= 100_000
	}
	if tooLarge(newText) || oldText != nil && tooLarge(*oldText) {
		return change, "", true
	}
	var patch string
	if oldText == nil {
		edit := createPatch(path, newText)
		change, patch = edit.Change, edit.Patch
	} else {
		var err error
		patch, err = dshUnifiedPatch(path, *oldText, newText)
		if err != nil || patch == "" {
			return change, "", true
		}
		added, removed := countHunkLines(strings.Split(patch, "\n")[2:])
		change.Added, change.Removed = &added, &removed
	}
	change.Diffable = len(patch) <= 64<<10 && int64(len(patch)) <= budget
	if !change.Diffable {
		patch = ""
	}
	return change, patch, true
}

var dshHunkHeader = regexp.MustCompile(`(?m)^@@ -(\d+)(,\d+)? \+(\d+)(,\d+)? @@$`)

func dshUnifiedPatch(path, oldText, newText string) (string, error) {
	lines := func(text string) []string {
		if text == "" {
			return nil
		}
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		for i := range lines {
			lines[i] += "\n"
		}
		return lines
	}
	oldLines, newLines := lines(oldText), lines(newText)
	prefix := 0
	for prefix < min(len(oldLines), len(newLines)) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < min(len(oldLines), len(newLines))-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}
	const contextLines = 3
	start, trimTail := max(0, prefix-contextLines), max(0, suffix-contextLines)
	patch, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A: oldLines[start : len(oldLines)-trimTail], B: newLines[start : len(newLines)-trimTail],
		FromFile: path, ToFile: path, Context: contextLines,
	})
	if start != 0 {
		patch = dshHunkHeader.ReplaceAllStringFunc(patch, func(header string) string {
			parts := dshHunkHeader.FindStringSubmatch(header)
			oldStart, _ := strconv.Atoi(parts[1])
			newStart, _ := strconv.Atoi(parts[3])
			return fmt.Sprintf("@@ -%d%s +%d%s @@", oldStart+start, parts[2], newStart+start, parts[4])
		})
	}
	return patch, err
}

type claudeHunk struct {
	OldStart int      `json:"oldStart"`
	OldLines int      `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines int      `json:"newLines"`
	Lines    []string `json:"lines"`
}

// claudePatch 从工具结果取这一次编辑。ok=false 表示连增删行数都没有依据。
func claudePatch(path string, toolUseResult json.RawMessage, isError bool) (editChange, bool) {
	if isError || len(toolUseResult) == 0 || toolUseResult[0] != '{' {
		return editChange{}, false
	}
	var tr struct {
		FilePath        string       `json:"filePath"`
		Type            string       `json:"type"`
		Content         *string      `json:"content"`
		StructuredPatch []claudeHunk `json:"structuredPatch"`
	}
	if json.Unmarshal(toolUseResult, &tr) != nil {
		return editChange{}, false
	}
	if tr.FilePath != "" {
		path = tr.FilePath
	}
	if len(tr.StructuredPatch) > 0 {
		var b strings.Builder
		var body []string
		fmt.Fprintf(&b, "--- %s\n+++ %s", path, path)
		for _, h := range tr.StructuredPatch {
			fmt.Fprintf(&b, "\n@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
			for _, ln := range h.Lines {
				b.WriteString("\n")
				b.WriteString(ln)
			}
			body = append(body, h.Lines...)
		}
		add, rem := countHunkLines(body)
		return editChange{
			Change: wire.ConvChange{Path: path, Op: wire.ConvChangeModify, Added: &add, Removed: &rem, Diffable: true},
			Patch:  b.String(),
		}, true
	}
	if tr.Type == "create" && tr.Content != nil {
		return createPatch(path, *tr.Content), true
	}
	return editChange{}, false
}

// claudeBashChanges 从 Bash 结果取已写入记录的文件改动。
func claudeBashChanges(toolUseResult json.RawMessage) []editChange {
	var result struct {
		BashEditDiff struct {
			Files []struct {
				FilePath string       `json:"filePath"`
				Hunks    []claudeHunk `json:"hunks"`
				Created  bool         `json:"created"`
				Deleted  bool         `json:"deleted"`
			} `json:"files"`
		} `json:"bashEditDiff"`
	}
	if json.Unmarshal(toolUseResult, &result) != nil || len(result.BashEditDiff.Files) == 0 {
		return nil
	}
	changes := make([]editChange, 0, len(result.BashEditDiff.Files))
	for _, file := range result.BashEditDiff.Files {
		change := wire.ConvChange{Path: file.FilePath, Op: wire.ConvChangeModify}
		oldPath, newPath := file.FilePath, file.FilePath
		switch {
		case file.Created:
			change.Op = wire.ConvChangeCreate
			oldPath = "/dev/null"
		case file.Deleted:
			change.Op = wire.ConvChangeDelete
			newPath = "/dev/null"
		default:
			changes = append(changes, editChange{Change: change})
			continue
		}

		var patch strings.Builder
		fmt.Fprintf(&patch, "--- %s\n+++ %s", oldPath, newPath)
		added, removed := 0, 0
		for _, hunk := range file.Hunks {
			fmt.Fprintf(&patch, "\n@@ -%d,%d +%d,%d @@", hunk.OldStart, hunk.OldLines, hunk.NewStart, hunk.NewLines)
			for _, line := range hunk.Lines {
				patch.WriteByte('\n')
				patch.WriteString(line)
			}
			add, remove := countHunkLines(hunk.Lines)
			added += add
			removed += remove
		}
		change.Added, change.Removed, change.Diffable = &added, &removed, true
		changes = append(changes, editChange{Change: change, Patch: patch.String()})
	}
	return changes
}

// codexFile 是 FileChange 里的一个文件。
type codexFile struct {
	Path        string
	Type        string
	UnifiedDiff *string
	Content     *string
	MovePath    string
}

// parseCodexChanges 按 JSON 里的出现顺序取出 changes（对象的键序就是补丁里的文件序）。
func parseCodexChanges(raw json.RawMessage) []codexFile {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var out []codexFile
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return out
		}
		path, _ := tok.(string)
		var c struct {
			Type        string  `json:"type"`
			UnifiedDiff *string `json:"unified_diff"`
			Content     *string `json:"content"`
			MovePath    *string `json:"move_path"`
		}
		if err := dec.Decode(&c); err != nil {
			return out
		}
		fc := codexFile{Path: path, Type: c.Type, UnifiedDiff: c.UnifiedDiff, Content: c.Content}
		if c.MovePath != nil {
			fc.MovePath = *c.MovePath
		}
		out = append(out, fc)
	}
	return out
}

// codexPatches 一条 FileChange 里可能有几个文件：逐个给出改动。没核实过的形态（delete / move）
// 只记改动方式、不给差异，增删行数字段缺省且 Diffable=false。
func codexPatches(changes []codexFile) []editChange {
	out := make([]editChange, 0, len(changes))
	for _, c := range changes {
		switch {
		case c.Type == "update" && c.UnifiedDiff != nil && c.MovePath == "":
			body := strings.Split(strings.TrimRight(*c.UnifiedDiff, "\n"), "\n")
			add, rem := countHunkLines(body)
			out = append(out, editChange{
				Change: wire.ConvChange{Path: c.Path, Op: wire.ConvChangeModify, Added: &add, Removed: &rem, Diffable: true},
				Patch:  "--- " + c.Path + "\n+++ " + c.Path + "\n" + strings.Join(body, "\n"),
			})
		case c.Type == "add" && c.Content != nil:
			out = append(out, createPatch(c.Path, *c.Content))
		case c.Type == "delete":
			out = append(out, editChange{Change: wire.ConvChange{Path: c.Path, Op: wire.ConvChangeDelete}})
		default:
			out = append(out, editChange{Change: wire.ConvChange{Path: c.Path, Op: wire.ConvChangeModify}})
		}
	}
	return out
}
