package wire

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestConvSubtaskWireShape(t *testing.T) {
	raw, err := os.ReadFile("testdata/conv_subtask.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Items   []ConvItem         `json:"items"`
		Summary ConvSubtaskSummary `json:"summary"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	states := []string{ConvSubtaskRunning, ConvSubtaskDone, ConvSubtaskFailed, ConvSubtaskStopped}
	if len(fixture.Items) != len(states) {
		t.Fatal("missing lifecycle states")
	}
	for i, item := range fixture.Items {
		if item.Subtask == nil || item.Subtask.State != states[i] || item.Subtask.Title != "检查发布" || item.Subtask.StartedAt != 1000 || item.State != ConvActionDone || item.ActionKind != ConvActionAgent {
			t.Fatalf("state %d: %+v", i, item)
		}
	}
	if fixture.Items[0].Subtask.Rounds != 2 || fixture.Items[1].Subtask.Tokens != 263000 || fixture.Items[1].Subtask.TokenBasis != ConvTokenBasisClaude || fixture.Items[1].Subtask.Result != "检查完成" {
		t.Fatal("missing reported usage/result")
	}
	if fixture.Summary != (ConvSubtaskSummary{SessionID: "s1", Running: 1, Done: 1, Failed: 1, Stopped: 1, LongestRunningSince: 1000}) {
		t.Fatalf("summary=%+v", fixture.Summary)
	}
	round, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var before, after any
	if err = json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(round, &after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("wire field/value loss:\n%s\n%s", raw, round)
	}
	old, err := json.Marshal(ConvItem{ID: "old", Seq: 1, Kind: ConvKindAction})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err = json.Unmarshal(old, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["subtask"]; ok {
		t.Fatal("legacy records must omit absent subtask")
	}
	for _, sample := range []struct {
		kind Type
		body any
	}{
		{TypeSessionStart, &SessionStart{}},
		{TypeSessionStarted, &SessionStarted{}},
	} {
		if err := json.Unmarshal([]byte(`{"delegationId":"retired"}`), sample.body); err != nil {
			t.Fatal(err)
		}
		frame, err := NewFrame(sample.kind, sample.body)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(frame)
		if err != nil || strings.Contains(string(encoded), "delegationId") {
			t.Fatalf("%s retained retired field: %s (%v)", sample.kind, encoded, err)
		}
	}
}
