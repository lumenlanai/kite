package wire

import (
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	tsLineComment  = regexp.MustCompile(`//[^\n]*`)
	tsBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	tsFieldName    = regexp.MustCompile(`^([A-Za-z0-9_]+)\??\s*:`)
)

// tsInterfaceFields 取 events.ts 里 `export interface name {…}` 的顶层字段名。
func tsInterfaceFields(t *testing.T, src, name string) []string {
	t.Helper()
	at := strings.Index(src, "export interface "+name+" {")
	if at < 0 {
		t.Fatalf("events.ts 里没有 interface %s", name)
	}
	i := at + len("export interface "+name+" ")
	depth, start := 0, i
	end := -1
	for j := i; j < len(src) && end < 0; j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = j
			}
		}
	}
	if end < 0 {
		t.Fatalf("interface %s 没有闭合", name)
	}
	body := src[start+1 : end]
	body = tsBlockComment.ReplaceAllString(body, "")
	body = tsLineComment.ReplaceAllString(body, "")
	var fields []string
	depth = 0
	seg := strings.Builder{}
	flush := func() {
		if m := tsFieldName.FindStringSubmatch(strings.TrimSpace(seg.String())); m != nil {
			fields = append(fields, m[1])
		}
		seg.Reset()
	}
	for _, r := range body {
		switch r {
		case '{', '[', '(', '<':
			depth++
		case '}', ']', ')', '>':
			depth--
		}
		if depth == 0 && (r == '\n' || r == ';') {
			flush()
			continue
		}
		seg.WriteRune(r)
	}
	flush()
	sort.Strings(fields)
	return fields
}

func goJSONFields(v any) []string {
	var out []string
	typ := reflect.TypeOf(v)
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		if name, _, _ := strings.Cut(tag, ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// 对话帧的 Go 结构与网页 events.ts 里的 interface 逐字段一致（改一处要改两处）。
func TestConvTypesMatchWebEvents(t *testing.T) {
	raw, err := os.ReadFile("../web/src/wire/events.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for name, v := range map[string]any{
		"ConvItem": ConvItem{}, "ConvDelta": ConvDelta{}, "ConvLive": ConvLive{}, "ConvSnapshot": ConvSnapshot{},
		"ConvSnapshotRequest": ConvSnapshotRequest{}, "ConvTurn": ConvTurn{}, "ConvShape": ConvShape{},
		"ConvEditRequest": ConvEditRequest{}, "ConvEdit": ConvEdit{}, "ConvChange": ConvChange{},
		"ConvActionResult": ConvActionResult{}, "ConvActionSummary": ConvActionSummary{},
		"ConvBodyRef":    ConvBodyRef{},
		"ConvAttachment": ConvAttachment{}, "ConvSender": ConvSender{}, "NoticeRef": NoticeRef{}, "ConvImage": ConvImage{}, "ConvCompacting": ConvCompacting{}, "ConvQueue": ConvQueue{},
		"ConvEmbed": ConvEmbed{}, "ConvEmbedLocator": ConvEmbedLocator{}, "ConvShell": ConvShell{},
		"ConvSubtask": ConvSubtask{}, "ConvSubtaskStep": ConvSubtaskStep{}, "ConvSubtaskSummary": ConvSubtaskSummary{},
		"ConvSubtaskRequest": ConvSubtaskRequest{}, "ConvSubtaskProcess": ConvSubtaskProcess{},
		"ConvIndex": ConvIndex{}, "ConvIndexEntry": ConvIndexEntry{},
		"TermQuestionCard": TermQuestionCard{}, "ConvOption": ConvOption{}, "ConvSupport": ConvSupport{}, "ConvSnapshotDenied": ConvSnapshotDenied{},
	} {
		if got, want := tsInterfaceFields(t, src, name), goJSONFields(v); !reflect.DeepEqual(got, want) {
			t.Errorf("%s 字段不一致：\n  events.ts %v\n  Go        %v", name, got, want)
		}
	}
}
