package wire

import (
	"os"
	"reflect"
	"regexp"
	"strconv"
	"testing"
)

// 暂存帧的 Go 结构与网页 events.ts 里的 interface 逐字段一致（改一处要改两处）。
func TestStagedTypesMatchWebEvents(t *testing.T) {
	raw, err := os.ReadFile("../web/src/wire/events.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for name, v := range map[string]any{
		"StagedItem": StagedItem{}, "StagedList": StagedList{}, "StagedAttachment": DeliverAttachment{},
	} {
		if got, want := tsInterfaceFields(t, src, name), goJSONFields(v); !reflect.DeepEqual(got, want) {
			t.Errorf("%s 字段不一致：\n  events.ts %v\n  Go        %v", name, got, want)
		}
	}
}

// 上限只有一个来源：网页的 STAGED_MAX 与 wire.StagedMax 是同一个数。
func TestStagedMaxMatchesWebEvents(t *testing.T) {
	raw, err := os.ReadFile("../web/src/wire/events.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`export const STAGED_MAX = (\d+)`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("events.ts 里没有 STAGED_MAX")
	}
	if n, _ := strconv.Atoi(string(m[1])); n != StagedMax {
		t.Fatalf("STAGED_MAX=%d，Go 的 StagedMax=%d", n, StagedMax)
	}
}

// 被拒原因码与模式在网页的联合类型里一个不少。
func TestStagedCodesMatchWebEvents(t *testing.T) {
	raw, err := os.ReadFile("../web/src/wire/events.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, code := range []string{StagedStale, StagedFull, StagedSent, StagedVoid, StagedMissing, StagedEditing, StagedTooFew, StagedEmpty, StagedNotHeld, StagedEnded,
		StagedModeAuto, StagedModeHeld, StagedModeEnded} {
		if !regexp.MustCompile(`'` + code + `'`).MatchString(src) {
			t.Errorf("events.ts 缺少暂存码 %q", code)
		}
	}
}
