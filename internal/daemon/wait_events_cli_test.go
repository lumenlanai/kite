package daemon

import (
	"encoding/json"
	"testing"
)

func TestBriefWaitEventsKeepsSubmissionRef(t *testing.T) {
	var events []any
	if err := json.Unmarshal([]byte(`[
		{"kind":"submission.requested","detail":{"submissionId":"sb_123","submissionVersion":1,"laneKey":"J","kind":"report","summary":"Ready","body":"Long body"}},
		{"kind":"submission.requested","detail":{"summary":"Old event"}}
	]`), &events); err != nil {
		t.Fatal(err)
	}
	brief := briefWaitEvents(events)
	if len(brief) != 2 {
		t.Fatalf("brief: %#v", brief)
	}
	for key, want := range map[string]any{
		"kind": "submission.requested", "submissionId": "sb_123", "submissionVersion": float64(1),
		"laneKey": "J", "submissionKind": "report", "summary": "Ready",
	} {
		if brief[0][key] != want {
			t.Errorf("%s = %v, want %v", key, brief[0][key], want)
		}
	}
	if _, ok := brief[0]["body"]; ok {
		t.Fatal("body appeared in brief output")
	}
	for _, key := range []string{"submissionId", "submissionVersion", "laneKey", "submissionKind"} {
		if _, ok := brief[1][key]; ok {
			t.Errorf("old event unexpectedly has %s", key)
		}
	}
}
