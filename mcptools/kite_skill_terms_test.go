package sessiontools

import (
	"encoding/json"
	"fmt"
	"os"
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
			if hits := scanner.PublicSkillHits(v); len(hits) > 0 {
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
		"领队预算里 Lead 负责收口。":              false,
		"受控工作流里 Lead 负责收口。":             false,
	} {
		if got := len(scanner.PublicSkillHits(text)) > 0; got != want {
			t.Errorf("PublicSkillHits(%q) 命中=%v，期望 %v：%v", text, got, want, scanner.PublicSkillHits(text))
		}
	}
}
