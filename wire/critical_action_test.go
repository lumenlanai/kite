package wire

import (
	"testing"
)

// TestCriticalActionVocabularyMatchesRobin 把跨仓词表逐字钉住。
//
// 🔴 这六个字符串必须与项目管理应用 plan.CriticalAction 完全一致。改动其中任何一个都不是
// 「重命名一个常量」，而是让项目管理应用发出来的取值当场被判非法——这条断言就是那道人工核对的门。
func TestCriticalActionVocabularyMatchesRobin(t *testing.T) {
	want := []string{"merge", "release", "promote", "production", "credentials", "destructive"}
	got := CriticalActionVocabulary()
	if len(got) != len(want) {
		t.Fatalf("词表长度 = %d，want %d（%v）", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("词表第 %d 项 = %q，want %q", i, got[i], want[i])
		}
	}
}

func TestNormalizeCriticalActionsRejectsOutOfVocabulary(t *testing.T) {
	cases := map[string][]string{
		"词表外":     {"deploy"},
		"大小写不同":   {"Merge"},
		"空串":      {""},
		"只有空白":    {"   "},
		"混进一个词表外": {"merge", "rollback"},
		"内部动作面串":  {"workspaceWrite"},
		"超出原始上界":  make([]string, MaxCriticalActionsRaw+1),
	}
	for name, actions := range cases {
		if name == "超出原始上界" {
			for i := range actions {
				actions[i] = CriticalActionMerge
			}
		}
		if got, ok := NormalizeCriticalActions(actions); ok {
			t.Fatalf("%s：本该被拒的声明被受理成 %v", name, got)
		}
	}
}
