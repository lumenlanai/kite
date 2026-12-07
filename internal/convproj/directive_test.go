package convproj

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func ph(n int) string { return embedPlaceholder(n) }

func mustOne(t *testing.T, in, cwd string) (string, wire.ConvEmbed) {
	t.Helper()
	text, embeds := parseCodexDirectives(in, cwd)
	if len(embeds) != 1 {
		t.Fatalf("embeds = %#v; want 1", embeds)
	}
	return text, embeds[0]
}

func assertUnchanged(t *testing.T, in string) {
	t.Helper()
	text, embeds := parseCodexDirectives(in, "/ws")
	if text != in || embeds != nil {
		t.Fatalf("parse(%q) = %q, %#v; want unchanged", in, text, embeds)
	}
}

func TestCodexDirective_OutputBlock(t *testing.T) {
	text, e := mustOne(t, "已生成汇报：\n\n:codex-file-citation{path=\"/ws/out/季度汇报.pptx\" purpose=\"output\"}\n", "/ws")
	if text != "已生成汇报：\n\n"+ph(0)+"\n" {
		t.Fatalf("text = %q", text)
	}
	want := wire.ConvEmbed{Kind: "file", Layout: "block", Path: "/ws/out/季度汇报.pptx", Name: "季度汇报.pptx", Format: "slides", Purpose: "output", Directive: "codex-file-citation"}
	if !reflect.DeepEqual(e, want) {
		t.Fatalf("embed = %#v\nwant %#v", e, want)
	}
}

func TestCodexDirective_SourceInline(t *testing.T) {
	text, e := mustOne(t, `增长假设见 :codex-file-citation{path="/ws/model.xlsx" purpose="source"} 这一格。`, "/ws")
	if text != "增长假设见 "+ph(0)+" 这一格。" {
		t.Fatalf("text = %q", text)
	}
	if e.Layout != "inline" || e.Purpose != "source" || e.Kind != "file" || e.Format != "sheet" || e.Name != "model.xlsx" {
		t.Fatalf("embed = %#v", e)
	}
}

func TestCodexDirective_ChinesePath(t *testing.T) {
	_, e := mustOne(t, `:codex-file-citation{path="/工作/报告/年度总结.docx" purpose="output"}`, "")
	if e.Name != "年度总结.docx" || e.Format != "word" || e.Path != "/工作/报告/年度总结.docx" {
		t.Fatalf("embed = %#v", e)
	}
}

func TestCodexDirective_SpaceInQuotedPath(t *testing.T) {
	_, e := mustOne(t, `:codex-file-citation{path="/a/b c/报告 v2.docx" purpose="output"}`, "")
	if e.Path != "/a/b c/报告 v2.docx" || e.Name != "报告 v2.docx" {
		t.Fatalf("embed = %#v", e)
	}
}

func TestCodexDirective_Escapes(t *testing.T) {
	_, e := mustOne(t, `见 :codex-file-citation{path="/a/\"q\".md"}`, "")
	if e.Path != `/a/"q".md` {
		t.Fatalf("path = %q", e.Path)
	}
	_, e = mustOne(t, `见 :codex-file-citation{path="/a/b\\c.md"}`, "")
	if e.Path != `/a/b\c.md` {
		t.Fatalf("path = %q", e.Path)
	}
}

func TestCodexDirective_MultiOnOneLine(t *testing.T) {
	text, embeds := parseCodexDirectives(`:codex-file-citation{path="/ws/a.docx" purpose="output"} :codex-file-citation{path="/ws/b.xlsx" purpose="output"}`, "/ws")
	if text != ph(0)+" "+ph(1) {
		t.Fatalf("text = %q", text)
	}
	if len(embeds) != 2 || embeds[0].Layout != "block" || embeds[1].Layout != "block" || embeds[0].Name != "a.docx" || embeds[1].Name != "b.xlsx" {
		t.Fatalf("embeds = %#v", embeds)
	}
}

func TestCodexDirective_FencedAndInlineCode(t *testing.T) {
	assertUnchanged(t, "```\n:codex-file-citation{path=\"/a.md\"}\n```\n~~~\n:codex-file-citation{path=\"/b.md\"}\n~~~\n行内 `:codex-file-citation{path=\"/c.md\"}` 不算\n\n    :codex-file-citation{path=\"/d.md\"}\n")
	// 围栏之后的同一种写法照常解析：围栏状态正确关闭。
	text, embeds := parseCodexDirectives("```go\nx := 1\n```\n:codex-file-citation{path=\"/e.md\"}", "")
	if len(embeds) != 1 || text != "```go\nx := 1\n```\n"+ph(0) {
		t.Fatalf("after fence: %q %#v", text, embeds)
	}
}

func TestCodexDirective_ThreeColons(t *testing.T) {
	assertUnchanged(t, `:::codex-file-citation{path="/a.md"}`)
}

func TestCodexDirective_Malformed(t *testing.T) {
	for _, in := range []string{
		`见 :codex-file-citation{path="/a.md"`,
		`见 :codex-file-citation{path="/a.md}`,
		`见 :codex-file-citation {path="/a.md"}`,
		`见 :codex-file-citation{path="/a.md" ???}`,
		"见 :codex-file-citation{path=\"/a.md\"\n}",
	} {
		assertUnchanged(t, in)
	}
}

func TestCodexDirective_NotCodexName(t *testing.T) {
	for _, in := range []string{`:emoji{a=1}`, `http://x:1{y}`, `C:\a{b}`, `看 :note{path="/a.md"}`} {
		assertUnchanged(t, in)
	}
}

func TestCodexDirective_Locators(t *testing.T) {
	_, e := mustOne(t, `见 :codex-file-citation{path="/ws/m.xlsx" purpose="source" sheet="Revenue Model" range="C27"}`, "")
	if e.Locator == nil || *e.Locator != (wire.ConvEmbedLocator{Sheet: "Revenue Model", Range: "C27"}) {
		t.Fatalf("locator = %#v", e.Locator)
	}
	_, e = mustOne(t, `见 :codex-file-citation{path="/ws/a.docx" purpose="source" page_number=4}`, "")
	if e.Locator == nil || e.Locator.Page != 4 {
		t.Fatalf("locator = %#v", e.Locator)
	}
	_, e = mustOne(t, `见 :codex-file-citation{path="/ws/a.docx" purpose="source" page_number=abc}`, "")
	if e.Locator != nil {
		t.Fatalf("locator = %#v; want nil", e.Locator)
	}
}

func TestCodexDirective_URLAndLive(t *testing.T) {
	_, e := mustOne(t, `见 :codex-file-citation{path="https://docs.example.com/spreadsheets/d/x" purpose="source"}`, "")
	if e.Kind != "link" || e.Name != "docs.example.com" || e.Format != "web" || e.Path != "https://docs.example.com/spreadsheets/d/x" {
		t.Fatalf("link = %#v", e)
	}
	_, e = mustOne(t, `见 :codex-file-citation[季度汇报]{path="doc-123" mode="live" artifact_kind="presentation" page_id="p1"}`, "/ws")
	if e.Kind != "live" || e.Path != "" || e.Name != "季度汇报" || e.Format != "slides" || e.Label != "季度汇报" {
		t.Fatalf("live = %#v", e)
	}
}

func TestCodexDirective_RelativeWithCwd(t *testing.T) {
	_, e := mustOne(t, `:codex-file-citation{path="out/a.md" purpose="output"}`, "/ws")
	if e.Kind != "file" || e.Path != "/ws/out/a.md" || e.Format != "markdown" {
		t.Fatalf("relative = %#v", e)
	}
	_, e = mustOne(t, `:codex-file-citation{path="out/a.md" purpose="output"}`, "")
	if e.Kind != "live" || e.Path != "" || e.Format != "file" {
		t.Fatalf("relative without cwd = %#v", e)
	}
}

func TestCodexDirective_InlineVis(t *testing.T) {
	text, e := mustOne(t, "看图：\n::codex-inline-vis{file=\"/ws/vis/chart.html\"}", "")
	want := wire.ConvEmbed{Kind: "file", Layout: "block", Path: "/ws/vis/chart.html", Name: "chart.html", Format: "web", Purpose: "visualization", Directive: "codex-inline-vis"}
	if text != "看图：\n"+ph(0) || !reflect.DeepEqual(e, want) {
		t.Fatalf("text = %q embed = %#v", text, e)
	}
	// 块级夹在句子里：占位前后补换行，独占一行。
	text, _ = mustOne(t, `见 ::codex-inline-vis{file="/ws/v.html"} 这张`, "")
	if text != "见 \n"+ph(0)+"\n 这张" {
		t.Fatalf("mixed block = %q", text)
	}
}

func TestCodexDirective_Followup(t *testing.T) {
	_, e := mustOne(t, `:codex-followup[再跑一遍测试]{prompt="把测试再跑一遍"}`, "")
	if e.Kind != "followup" || e.Label != "再跑一遍测试" || e.Prompt != "把测试再跑一遍" {
		t.Fatalf("followup = %#v", e)
	}
	_, e = mustOne(t, `:codex-followup{prompt="`+strings.Repeat("长", 50)+`"}`, "")
	if e.Label != strings.Repeat("长", 40) {
		t.Fatalf("label from prompt = %q", e.Label)
	}
	_, e = mustOne(t, `:codex-followup[看看]{}`, "")
	if e.Kind != "other" || e.Label != "看看" || e.Prompt != "" {
		t.Fatalf("followup without prompt = %#v", e)
	}
}

func TestCodexDirective_UnknownKeepsContent(t *testing.T) {
	_, e := mustOne(t, `::git-create-pr[修复登录]{}`, "")
	if e.Kind != "other" || e.Label != "修复登录" || e.Layout != "block" || e.Directive != "git-create-pr" {
		t.Fatalf("git = %#v", e)
	}
	_, e = mustOne(t, `::code-comment{title="t" body="b" priority=""}`, "")
	if e.Kind != "other" || !reflect.DeepEqual(e.Values, []string{"t", "b"}) {
		t.Fatalf("code-comment = %#v", e)
	}
	_, e = mustOne(t, `见 :codex-future-thing{a="`+strings.Repeat("字", 300)+`"}`, "")
	if e.Kind != "other" || len(e.Values) != 1 || e.Values[0] != strings.Repeat("字", maxEmbedValue) {
		t.Fatalf("unknown codex = %#v", e)
	}
	_, e = mustOne(t, `见 :codex-file-citation[只有标签]{purpose="output"}`, "")
	if e.Kind != "other" || e.Label != "只有标签" || !reflect.DeepEqual(e.Values, []string{"output"}) {
		t.Fatalf("citation without path = %#v", e)
	}
}

func TestCodexDirective_StripsPrivateUse(t *testing.T) {
	text, embeds := parseCodexDirectives("\uE2000\uE201 冒充 :codex-file-citation{path=\"/a.md\"}", "")
	if text != "0 冒充 "+ph(0) || len(embeds) != 1 {
		t.Fatalf("text = %q embeds = %#v", text, embeds)
	}
	text, embeds = parseCodexDirectives("a\uE2000\uE201b", "")
	if text != "a0b" || embeds != nil {
		t.Fatalf("plain = %q %#v", text, embeds)
	}
}

func TestCodexDirective_CutPrunes(t *testing.T) {
	a := wire.ConvEmbed{Kind: "file", Name: "a"}
	b := wire.ConvEmbed{Kind: "file", Name: "b"}
	c := wire.ConvEmbed{Kind: "file", Name: "c"}
	text, kept := pruneEmbeds("x"+ph(2)+" y "+ph(0)+" z"+ph(9), []wire.ConvEmbed{a, b, c})
	if text != "x"+ph(0)+" y "+ph(1)+" z" || !reflect.DeepEqual(kept, []wire.ConvEmbed{c, a}) {
		t.Fatalf("renumber = %q %#v", text, kept)
	}
	// 走投影：正文超 200 KB，截断落在第二个占位中间 → 半截占位删掉，embeds 只剩第一个。
	n := maxItemText - 13
	body := ":codex-file-citation{path=\"/a.md\" purpose=\"output\"}\n" + strings.Repeat("x", n) + " :codex-file-citation{path=\"/b.md\"}"
	it := codexAgentItem(t, "/ws", body)
	if want := ph(0) + "\n" + strings.Repeat("x", n) + " …"; it.Text != want {
		t.Fatalf("tail = %q", it.Text[len(it.Text)-20:])
	}
	if len(it.Embeds) != 1 || it.Embeds[0].Path != "/a.md" {
		t.Fatalf("embeds = %#v", it.Embeds)
	}
}

// codexAgentItem 把一段 Codex 回复喂给投影，取出它的 text 条目。
func codexAgentItem(t *testing.T, cwd, text string) wire.ConvItem {
	t.Helper()
	p := New(Options{SessionID: "s1", Vendor: VendorCodex, Cwd: cwd})
	line := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":%q}]}}}`, iso(liveT0), text)
	p.FeedBatchNoDefer(batch(line), liveT0+1)
	for _, it := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
		if it.Kind == wire.ConvKindText {
			return it
		}
	}
	t.Fatal("missing text item")
	return wire.ConvItem{}
}

func TestCodexDirective_OnlyCodex(t *testing.T) {
	const body = "见 :codex-file-citation{path=\"/ws/a.md\" purpose=\"source\"} 这里"
	if it := codexAgentItem(t, "/ws", body); len(it.Embeds) != 1 || strings.Contains(it.Text, "codex-file-citation") {
		t.Fatalf("codex = %#v", it)
	}
	// Claude：同样的文字原样。
	p := New(Options{SessionID: "s2", Vendor: VendorClaude, Cwd: "/ws"})
	line := fmt.Sprintf(`{"type":"assistant","uuid":"a1","parentUuid":null,"timestamp":%q,"message":{"id":"m-a1","model":"claude-x","content":[{"type":"text","text":%q}]}}`, iso(liveT0), body)
	p.FeedBatchNoDefer(batch(line), liveT0+1)
	found := false
	for _, it := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
		if it.Kind == wire.ConvKindText {
			found = true
			if it.Text != body || it.Embeds != nil {
				t.Fatalf("claude = %#v", it)
			}
		}
	}
	if !found {
		t.Fatal("claude text missing")
	}
	// DeepSeek：同样原样。
	d, _ := newDSHProj(t)
	d.DSHTurnOpen("t", 1)
	d.DSHText("x", body, 2)
	if it, ok := findKind(dshItems(d), wire.ConvKindText); !ok || it.Text != body || it.Embeds != nil {
		t.Fatalf("dsh = %#v", it)
	}
	// 旧归档补算：只有 Codex 解析。
	jsonl := []byte(fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, body))
	if items := LegacyArchiveItems("s3", VendorCodex, jsonl, false); len(items) != 1 || len(items[0].Embeds) != 1 {
		t.Fatalf("legacy codex = %#v", items)
	}
	if items := LegacyArchiveItems("s4", VendorClaude, jsonl, false); len(items) != 1 || items[0].Text != body || items[0].Embeds != nil {
		t.Fatalf("legacy claude = %#v", items)
	}
}

func TestPlainText(t *testing.T) {
	it := wire.ConvItem{Kind: wire.ConvKindText, Text: "见 " + ph(0) + " 与 " + ph(1) + "，" + ph(2) + ph(7), Embeds: []wire.ConvEmbed{
		{Kind: "file", Name: "预算.xlsx", Format: "sheet"},
		{Kind: "followup", Label: "再看看"},
		{Kind: "other", Values: []string{"t", "b"}},
	}}
	if got := PlainText(it); got != "见 预算.xlsx 与 再看看，t b" {
		t.Fatalf("PlainText = %q", got)
	}
	rec := wire.ConvRecord{Items: []wire.ConvItem{it}}
	if s := RecordText(rec); !strings.Contains(s, "预算.xlsx") || strings.ContainsRune(s, wire.ConvEmbedOpen) {
		t.Fatalf("RecordText = %q", s)
	}
}

// TestCodexDirective_RealSamples：真实 Codex 会话里抽出来的消息（在那台电脑上先脱敏：字母换 a/x、数字换 0、汉字换「文」，
// 指令名、属性名、扩展名与标点原样保留），整条走 Codex 投影：正文里不留指令原文，占位与 embeds 一一对应。
// 抽样类别：中文输出文件（带尾部标签块）、表格、演示文稿、句中行内引用、可视化页面。真实记录里没有一条消息带多个指令。
func TestCodexDirective_RealSamples(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "codex_directives", "samples.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		kind, layout, format, purpose string
	}
	wants := map[string]want{
		"cnoutput":     {wire.ConvEmbedKindFile, wire.ConvEmbedLayoutBlock, wire.FileFormatSheet, wire.ConvEmbedPurposeOutput},
		"workbook":     {wire.ConvEmbedKindFile, wire.ConvEmbedLayoutBlock, wire.FileFormatSheet, wire.ConvEmbedPurposeOutput},
		"presentation": {wire.ConvEmbedKindFile, wire.ConvEmbedLayoutBlock, wire.FileFormatSlides, wire.ConvEmbedPurposeOutput},
		"inline":       {wire.ConvEmbedKindFile, wire.ConvEmbedLayoutInline, wire.FileFormatPDF, wire.ConvEmbedPurposeOutput},
		"inlinevis":    {wire.ConvEmbedKindFile, wire.ConvEmbedLayoutBlock, wire.FileFormatWeb, wire.ConvEmbedPurposeVisualization},
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var s struct{ Case, Text string }
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatal(err)
		}
		w, ok := wants[s.Case]
		if !ok {
			t.Fatalf("unexpected sample case %q", s.Case)
		}
		seen[s.Case] = true
		t.Run(s.Case, func(t *testing.T) {
			it := codexAgentItem(t, "/ws", s.Text)
			for _, bad := range []string{"codex-file-citation", "codex-inline-vis", "{path=", "{file="} {
				if strings.Contains(it.Text, bad) {
					t.Fatalf("text still has %q:\n%s", bad, it.Text)
				}
			}
			if len(it.Embeds) != 1 {
				t.Fatalf("embeds = %#v; want 1", it.Embeds)
			}
			if got := strings.Count(it.Text, string(wire.ConvEmbedOpen)); got != len(it.Embeds) || !strings.Contains(it.Text, ph(0)) {
				t.Fatalf("placeholders = %d (%q); want %d", got, it.Text, len(it.Embeds))
			}
			e := it.Embeds[0]
			if e.Kind != w.kind || e.Layout != w.layout || e.Format != w.format || e.Purpose != w.purpose {
				t.Fatalf("embed = %+v; want %+v", e, w)
			}
			if e.Name == "" || !strings.HasPrefix(e.Path, "/") || !strings.HasSuffix(e.Path, e.Name) {
				t.Fatalf("embed path/name = %q / %q", e.Path, e.Name)
			}
			// 指令以外的文字原样：去掉占位后，正文的其余部分在原文里都找得到。
			for _, part := range strings.Split(it.Text, ph(0)) {
				if p := strings.TrimSpace(part); p != "" && !strings.Contains(s.Text, p) {
					t.Fatalf("text part not from source: %q", p)
				}
			}
		})
	}
	for c := range wants {
		if !seen[c] {
			t.Fatalf("sample %q missing", c)
		}
	}
}
