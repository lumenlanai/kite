package sessiontools

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/namingtest"
)

// kite_skill.json 是公开 Skill 的原文：云版按 kitecloud 的公开 Skill 门再查一遍，查出弃用叫法要等下次换钉才红
// （REL-0442）。这里在 kite 自己的 CI 上用同一条规则扫它的每个字符串字段，存量命中记在
// scripts/naming/baseline.json 的 skill 一节：新命中即红，已改好的基线条目也红（要求删掉，基线只许变短）。
func TestKiteSkillHasNoNewRetiredTerms(t *testing.T) {
	scanner := namingtest.New(t, "..")
	raw, err := os.ReadFile("kite_skill.json")
	if err != nil {
		t.Fatal(err)
	}
	var skill map[string]any
	if err = json.Unmarshal(raw, &skill); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case string:
			if hits := publicSkillHits(scanner, v); len(hits) > 0 {
				got[path] = hits
			}
		case []any:
			for i, x := range v {
				key := fmt.Sprint(i)
				if m, ok := x.(map[string]any); ok {
					if id, ok := m["id"].(string); ok && id != "" {
						key = id // 小节按 id 记，增删小节不会让基线整体错位
					}
				}
				walk(path+"/"+key, x)
			}
		case map[string]any:
			for k, x := range v {
				if k == "id" || k == "$comment" {
					continue
				}
				walk(strings.TrimPrefix(path+"/"+k, "/"), x)
			}
		}
	}
	walk("", skill)

	rawBaseline, err := os.ReadFile("../scripts/naming/baseline.json")
	if err != nil {
		t.Fatal(err)
	}
	var baseline struct {
		Skill map[string][]string `json:"skill"`
	}
	if err = json.Unmarshal(rawBaseline, &baseline); err != nil {
		t.Fatal(err)
	}
	for path, hits := range got {
		for _, hit := range hits {
			if !slices.Contains(baseline.Skill[path], hit) {
				t.Errorf("mcptools/kite_skill.json %s：弃用叫法 %q（对照表见 scripts/naming/terms.json；工具字段名放进「工具里叫 …」桥接句）\n%s", path, hit, excerpt(skill, path))
			}
		}
	}
	for path, hits := range baseline.Skill {
		for _, hit := range hits {
			if !slices.Contains(got[path], hit) {
				t.Errorf("scripts/naming/baseline.json skill/%s 的 %q 已经改好，删掉这条基线（基线只许变短）", path, hit)
			}
		}
	}
	// 统一发卡与授权按派发时判断之后的写法：要用户同意的工具没有确认票，提问写三段式，授权范围不再说「已在线」。
	// team-edition 一节讲的是团队版插件自己的工具，确认票随插件按兼容表退出，不在这里查。
	sections, _ := skill["sections"].([]any)
	var reviewParagraphs int
	for _, raw := range sections {
		section, _ := raw.(map[string]any)
		for field, value := range section {
			text, ok := value.(string)
			if !ok || field == "id" || section["id"] == "team-edition" {
				continue
			}
			for _, paragraph := range strings.Split(text, "\n") {
				if strings.Contains(paragraph, "confirmationToken") || strings.Contains(paragraph, "确认票") {
					t.Errorf("Skill %s.%s 还让智能体带确认票：%s", section["id"], field, paragraph)
				}
				if strings.Contains(paragraph, "已在线") || strings.Contains(paragraph, "online now") {
					t.Errorf("Skill %s.%s 还按「已在线」讲授权范围：%s", section["id"], field, paragraph)
				}
				if strings.Contains(paragraph, "请用户拍板用 kite_request_review") {
					reviewParagraphs++
					for _, want := range []string{"points", "recommend", "basis"} {
						if !strings.Contains(paragraph, want) {
							t.Errorf("Skill %s.%s 讲 kite_request_review 时没写 %s", section["id"], field, want)
						}
					}
					if strings.Contains(paragraph, "都必填") {
						t.Errorf("Skill %s.%s 还写着 context 必填：%s", section["id"], field, paragraph)
					}
				}
			}
		}
	}
	if reviewParagraphs == 0 {
		t.Error("Skill 里找不到讲 kite_request_review 的段落")
	}
	for _, tool := range ActionCreateTools() {
		described, _ := json.Marshal(tool)
		if strings.Contains(string(described), "已在线") || strings.Contains(string(described), "online now") {
			t.Errorf("%s 的说明还按「已在线」讲授权范围", tool.Name)
		}
	}
	// 要用户同意的工具只发卡：说明里不再教智能体「带确认票再调一次」。
	surfaces := [][]Tool{AgentTools(), DossierTools(), ActionCreateTools(), LoopTools(true), GroupTools(), BotTools(), SSHServerTools(), AgentInstallTools(), RestartTools(), MachineUpdateTools()}
	consent := 0
	for _, tools := range surfaces {
		for _, tool := range tools {
			if !IsConsentTool(tool.Name) {
				continue
			}
			consent++
			if strings.Contains(tool.Description, "confirmationToken") || strings.Contains(tool.Description, "确认票") {
				t.Errorf("%s 的说明还教智能体带确认票确认", tool.Name)
			}
		}
	}
	if consent < 20 {
		t.Errorf("只找到 %d 件要用户同意的工具，工具面清单不全", consent)
	}
}

func excerpt(skill map[string]any, path string) string {
	var cur any = skill
	for _, part := range strings.Split(path, "/") {
		switch v := cur.(type) {
		case map[string]any:
			cur = v[part]
		case []any:
			for _, x := range v {
				if m, ok := x.(map[string]any); ok && m["id"] == part {
					cur = x
					break
				}
			}
		}
	}
	text, _ := cur.(string)
	if r := []rune(text); len(r) > 400 {
		text = string(r[:400]) + "…"
	}
	return text
}

// 「领队预算」句只豁免限定词（如 Lead），句中本身是弃用词的「领队」照拦——与云版门一致。
func TestPublicSkillHitsLeadBudgetExemptsOnlyScopedTerms(t *testing.T) {
	scanner := namingtest.New(t, "..")
	hits := publicSkillHits(scanner, "领队预算里 Lead 负责收口。")
	if slices.Contains(hits, `\bLead\b`) || !slices.Contains(hits, "领队") {
		t.Fatalf("领队预算句的命中应只有「领队」，实际 %v", hits)
	}
}

// 同一条规则的边界：网址、工具名、桥接句、受控工作流 / 领队预算句里的限定词不算；正文里的弃用词照拦。
func TestPublicSkillHitsMatchesTheCloudRule(t *testing.T) {
	scanner := namingtest.New(t, "..")
	for text, want := range map[string]bool{
		"省略 lane。":                      true,
		"成员对象（工具里叫 lane）。":              false,
		"打开 https://kite.test/lane 看看。": false,
		"用 kite_list_action_lanes 读取。":  false,
		"按行动的顺序走。":                      true,
		"按会话的顺序走。":                      false,
		"Lead 负责收口。":                    true,
		"受控工作流里 Lead 负责收口。":             false,
	} {
		if got := len(publicSkillHits(scanner, text)) > 0; got != want {
			t.Errorf("PublicSkillHits(%q) 命中=%v，期望 %v：%v", text, got, want, publicSkillHits(scanner, text))
		}
	}
}

var publicToolIdentifier = regexp.MustCompile(`\b(?:lumenlan\.kite\.|kite_|mcp__kite__)[a-zA-Z0-9_]+\b`)
var publicSentences = regexp.MustCompile(`[。！？\n]|[.!?]\s`)
var publicLink = regexp.MustCompile("(?:https?://|kite-action://)[^\\s`）]*")

// publicBridges are the explicit "在工具里叫…" bridges that may quote an internal word.
var publicBridges = []string{"工具里叫 action", "工具里叫 session", "工具里叫 lane", "工具里的 action", "工具里的 session", "先按 action 找", "才按 session 找", "host / `lane`", "host / lane", "`conversation.live.actions`"}

// publicSkillHits is the same rule the cloud edition applies to its rendered public
// Skill (kitecloud scripts/naming/check-public-skill.mjs, retiredPublicTerms), so a
// retired word in mcptools/kite_skill.json fails here instead of after the next pin.
// Unlike Hits it strips URLs, keeps backticked words (the public Skill has no schema
// to tell identifiers apart), and also exempts sentences about the lead budget.
func publicSkillHits(s *namingtest.Scanner, content string) []string {
	text := publicToolIdentifier.ReplaceAllString(content, "")
	text = publicLink.ReplaceAllString(text, "")
	for _, bridge := range publicBridges {
		text = strings.ReplaceAll(text, bridge, "")
	}
	for _, pattern := range s.Terms.Technical {
		text = regexp.MustCompile(pattern).ReplaceAllString(text, "")
	}
	var hits []string
	for _, word := range s.Terms.Retired.ZH {
		if strings.Contains(text, word) {
			hits = append(hits, word)
		}
	}
	for _, pattern := range append(append([]string{}, s.Terms.Retired.Patterns...), s.Terms.Retired.EN...) {
		// Go regexp has no lookahead: "X(?![abc])" is matched as X and then the next rune is checked.
		base, suffix, _ := strings.Cut(pattern, "(?![")
		excluded := strings.TrimSuffix(suffix, "])")
		for _, loc := range regexp.MustCompile("(?i)"+base).FindAllStringIndex(text, -1) {
			if excluded != "" && loc[1] < len(text) && strings.ContainsRune(excluded, []rune(text[loc[1]:])[0]) {
				continue
			}
			hits = append(hits, pattern)
			break
		}
	}
	for _, sentence := range publicSentences.Split(text, -1) {
		if strings.Contains(sentence, "受控工作流") || strings.Contains(sentence, "direct/route") || strings.Contains(sentence, "领队预算") {
			continue
		}
		for pattern := range s.Terms.Scoped {
			if regexp.MustCompile(pattern).MatchString(sentence) {
				hits = append(hits, pattern)
			}
		}
	}
	slices.Sort(hits)
	return slices.Compact(hits)
}

// F-MCP-J11：Skill 讲清 toolsAttached 与 unappliedDetails 各指什么，主持据此决定何时让成员交回结果。
func TestKiteSkillExplainsToolConnection(t *testing.T) {
	// 新工具的英文说明里必须有这两句，成员在英文环境里也能读到「用它等、不要轮询」。
	english := map[string]string{
		"kite_start_watch": "Use this to wait for CI, builds or remote jobs: Kite runs it on your computer and wakes you when it ends. Do not poll with timers.",
		"kite_set_timer":   "Only for checking back at a specific time; to wait for a command, use kite_start_watch.",
	}
	for _, tool := range LoopTools(false) {
		if sentence, ok := english[tool.Name]; ok {
			if !strings.Contains(tool.Description, sentence) {
				t.Errorf("%s 的说明缺少英文句子 %q", tool.Name, sentence)
			}
			delete(english, tool.Name)
		}
	}
	if len(english) != 0 {
		t.Errorf("工具清单缺少 %v", english)
	}
	for _, section := range KiteSkill().Sections {
		if section.ID == "member" { // 成员等外部任务：交给云鸢托管观察；观察不可用才退回后台命令 / 前台阻塞
			for _, want := range []string{"用云鸢托管观察", "kite_start_watch", "kite_resume_watch", "kite_set_timer", "`gh run watch <id> --exit-status`", "不会叫醒你", "启动后确认没有执行", "load_tools", "续接后重新展开"} {
				if !strings.Contains(section.Body, want) {
					t.Errorf("成员小节缺少等待外部任务的规则：%q", want)
				}
			}
			head, tail, ok := strings.Cut(section.Body, "托管观察不可用时")
			if !ok || strings.Contains(head, "每次不超过 10 分钟") || !strings.Contains(tail, "每次不超过 10 分钟") || strings.Contains(section.Body, "不用定时器轮询") {
				t.Errorf("退路（前台阻塞、每次不超过 10 分钟）只能出现在「托管观察不可用时」之后，且不再保留旧的首推句")
			}
			if !strings.Contains(tail, "展开后仍找不到") {
				t.Errorf("退路条件缺少「load_tools 展开后仍找不到 kite_start_watch」")
			}
			// Skill 点名的工具必须真在成员对话的工具清单里。
			listed := map[string]bool{}
			for _, tool := range LoopTools(false) {
				listed[tool.Name] = true
			}
			for _, name := range []string{"kite_start_watch", "kite_resume_watch", "kite_set_timer"} {
				if !listed[name] {
					t.Errorf("Skill 点名的 %s 不在工具清单里", name)
				}
			}
		}
		if section.ID == "effort" && strings.Contains(section.Body, "`toolsAttached` 为 false 表示这个会话现在用不了云鸢工具") &&
			strings.Contains(section.Body, "`unappliedDetails` 只列用户选了但没生效的设置") {
			return
		}
	}
	t.Fatal("Skill does not explain toolsAttached and unappliedDetails")
}

// 用量回执的分档说明：Skill 与两种语言的回执注记都要写明「转述用 modelLabel 和 priceTierLabel，回填用 model」，
// 并且用到的字段名与回执里真实输出的一致（回执一侧的字段名由 internal/relay 的用量用例对着真实回执核）。
func TestUsageTierNoteNamesRelayAndRefillFields(t *testing.T) {
	load := func(path string, v any) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, v)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var skill struct{ Sections []struct{ ID, Body string } }
	load("kite_skill.json", &skill)
	var usage string
	for _, section := range skill.Sections {
		if section.ID == "usage" {
			usage = section.Body
		}
	}
	cases := map[string][2]string{"Skill usage": {usage, "回填用 model"}}
	for name, want := range map[string]string{"zh": "回填用 model", "en": "use model to fill a value back in"} {
		var catalog map[string]string
		load("../kit/agenttext/catalog/"+name+".json", &catalog)
		cases["catalog "+name] = [2]string{catalog["usage_report.note.tiers"], want}
	}
	for where, c := range cases {
		for _, field := range []string{"modelLabel", "priceTierLabel", "model"} {
			if !strings.Contains(c[0], field) {
				t.Errorf("%s 没写 %s", where, field)
			}
		}
		if !strings.Contains(c[0], c[1]) {
			t.Errorf("%s 没写「%s」", where, c[1])
		}
		if strings.Contains(c[0], "@long") || strings.Contains(c[0], "@offpeak") {
			t.Errorf("%s 还在讲带 @ 的内部分档写法", where)
		}
	}
}
