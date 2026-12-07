package convproj

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// XKR @2: old Codex normalized archives have more tool_use blocks than
// tool_result blocks, with neither id nor tool_use_id. Preserve actions without
// inventing result associations. This is a regression example, not C2 corpus.
func TestLegacyCodexActionsWithoutIDs(t *testing.T) {
	raw := []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.txt"}},{"type":"tool_use","name":"Bash","input":{"command":"pwd"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"unidentified result"}]}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"call_known","name":"Read","input":{"file_path":"b.txt"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_known","content":"identified result"}]}}`)
	items := LegacyArchiveItems("s-old-codex", VendorCodex, raw, false)
	if facts := LegacyRecordFacts(items); facts.Actions != 3 || facts.Results != 2 || len(items) != 4 {
		t.Fatalf("source facts lost: %+v, want three actions and two independent results", facts)
	}
	seen := map[string]bool{}
	for i, item := range items {
		if item.ID == "" || seen[item.ID] {
			t.Fatalf("action %d lost or repeated: %+v", i, item)
		}
		seen[item.ID] = true
		if i < 2 && (item.Kind != wire.ConvKindAction || item.Result != nil) {
			t.Fatalf("action %d received an unidentifiable result", i)
		}
	}
	if items[2].Kind != wire.ConvKindText || items[2].Result == nil || items[2].Text != "unidentified result" || items[2].ActionID != "" {
		t.Fatal("unidentified result was lost or guessed an action association")
	}
	if items[3].Result == nil || items[3].Result.Preview != "identified result" {
		t.Fatal("identified result pairing changed")
	}
}
