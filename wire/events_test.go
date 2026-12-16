package wire

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
)

func TestPermissionModeVocabularyMatchesSupported(t *testing.T) {
	for _, s := range SupportedVendors {
		got := PermissionModeVocabulary(s.Name)
		want := PermissionModeVocabulary(s.Vendor)
		if !slices.Equal(got, want) {
			t.Errorf("实例名 %q 的档位 = %v，vendor %q 的档位 = %v", s.Name, got, s.Vendor, want)
		}
	}
	// 返回副本：调用方改不动词表本身。
	got := PermissionModeVocabulary("codex")
	if len(got) == 0 {
		t.Fatal("codex 词表不应为空")
	}
	got[0] = "tampered"
	if again := PermissionModeVocabulary("codex"); again[0] == "tampered" {
		t.Fatal("PermissionModeVocabulary 必须返回副本，调用方不得改到词表本身")
	}
	// 未知 vendor 无专属档，且不因此 panic。
	if len(PermissionModeVocabulary("totally-unknown")) != 0 {
		t.Error("未知 vendor 不该有专属档位")
	}
	for vendor, ranks := range permissionRanks {
		vocabulary := PermissionModeVocabulary(vendor)
		for mode := range ranks {
			if !slices.Contains(vocabulary, mode) && !slices.Contains(PermissionModeUniversal, mode) {
				t.Errorf("%s permission rank has unrecognized mode %q", vendor, mode)
			}
		}
		for _, mode := range vocabulary {
			if _, ok := PermissionModeRank(vendor, mode); !ok {
				t.Errorf("%s permission vocabulary has unranked mode %q", vendor, mode)
			}
		}
	}
}

// 登记表里的图标与动作必须落得了地：动作在六种之内，登记了的图标文件真的在网页的图标目录里。
func TestVendorLooksResolve(t *testing.T) {
	for _, s := range SupportedVendors {
		if s.Vendor == "claude-code" && s.Motion != "bloom" {
			t.Errorf("claude-code 的动作应为 bloom，实为 %q", s.Motion)
		}
	}
	for _, s := range SupportedVendors {
		if s.Motion != "" && !slices.Contains(VendorMotions, s.Motion) {
			t.Errorf("%s：动作 %q 不在 %v 之内", s.Vendor, s.Motion, VendorMotions)
		}
		if s.Icon == "" {
			if s.IconMono || s.IconDark {
				t.Errorf("%s：没有登记图标却标了单色 / 深色版", s.Vendor)
			}
			continue
		}
		files := []string{s.Icon + ".svg"}
		if s.IconDark {
			files = append(files, s.Icon+".dark.svg")
		}
		for _, f := range files {
			if _, err := os.Stat("../web/public/icons/agents/" + f); err != nil {
				t.Errorf("%s：登记的图标文件缺失：%v", s.Vendor, err)
			}
		}
	}
}

func TestTerminalSessionSharedFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/terminal_session.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	zero := 0
	payload := struct {
		Target TerminalTarget     `json:"target"`
		Update SessionLastCommand `json:"update"`
	}{
		Target: TerminalTarget{Kind: "server", Name: "Example SSH", User: "operator", Address: "example.test:22"},
		Update: SessionLastCommand{SessionID: "s1", LastCommand: LastCommand{Text: "pwd", Running: false, ExitCode: &zero, At: 1777636801050}},
	}
	frame, err := NewFrame("session.last_command", payload)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := frame.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("wire payload = %s, want %s (%v)", frame.Payload, data, err)
	}
}
