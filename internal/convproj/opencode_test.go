package convproj

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func ocProjection() *Projection {
	return New(Options{SessionID: "s-oc", Vendor: VendorOpenCode, Version: "2.0.32", Epoch: "oc-test"})
}
func ocLines(t *testing.T) []Line {
	t.Helper()
	raw := readSample(t, "opencode/oc-a-tui-live.jsonl")
	var lines []Line
	for _, b := range bytes.Split(raw, []byte("\n")) {
		if len(b) > 0 {
			lines = append(lines, Line{Data: b})
		}
	}
	return lines
}
func ocItems(p *Projection) []wire.ConvItem {
	return p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems}).Items
}
func ocFind(t *testing.T, items []wire.ConvItem, id string) wire.ConvItem {
	t.Helper()
	for _, it := range items {
		if it.ID == "s-oc:"+id {
			return it
		}
	}
	t.Fatalf("missing %s", id)
	return wire.ConvItem{}
}
func TestOpenCodeReplay(t *testing.T) {
	p := ocProjection()
	p.FeedBatchNoDefer(ocLines(t), 0)
	items := ocItems(p)
	if user := ocFind(t, items, "msg_2232678060c110413fc09dc927"); user.At != 1793864461047 {
		t.Fatalf("live enqueue timestamp lost: %d", user.At)
	}
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Kind]++
	}
	if counts[wire.ConvKindUser] != 7 || counts[wire.ConvKindText] != 5 || counts[wire.ConvKindThinking] != 9 || counts[wire.ConvKindAction] != 11 || counts[wire.ConvKindTurn] != 7 {
		t.Fatalf("native item counts=%v", counts)
	}
	failed := ocFind(t, items, "call_df_77bad83d3d829ae404594d5c")
	if failed.State != wire.ConvActionFailed || failed.ActionKind != wire.ConvActionRead || !strings.HasSuffix(failed.Summary.Path, "result.txt") || failed.Result == nil || !strings.Contains(failed.Result.Preview, "File not found") {
		t.Fatalf("failed action=%+v", failed)
	}
	denied := ocFind(t, items, "call_00_HnnOGzycg4iEfgCbGS4C1008")
	if denied.State != wire.ConvActionFailed || denied.Summary.Command != "printf XKG_DENY_ONCE" {
		t.Fatalf("denied=%+v", denied)
	}
	for _, pair := range []struct {
		id       string
		decision wire.Decision
		answer   string
	}{{"call_81_04d52f528d820ef5546056f3", wire.DecisionAllowOnce, ""}, {"call_00_HnnOGzycg4iEfgCbGS4C1008", wire.DecisionDenyOnce, wire.ConvAnswerDenied}} {
		it := ocFind(t, items, "oc:p:"+pair.id)
		if it.Kind != wire.ConvKindWaiting || it.State != wire.ConvWaitAnswered || it.Answer != pair.answer || it.PermissionDecision != pair.decision || it.Drive != nil {
			t.Fatalf("permission=%+v", it)
		}
	}
	changed := ocFind(t, items, "call_25_634a2e36b8a13e7874980483")
	if len(changed.Changes) != 1 || !strings.HasSuffix(changed.Changes[0].Path, "result.txt") || changed.Changes[0].Diffable {
		t.Fatalf("native change path=%+v", changed.Changes)
	}
	q := ocFind(t, items, "oc:q:call_09_91745710a76c219b505897cf")
	assertOCQuestion(t, q)
	last := ocFind(t, items, "turn:oc:turn:msg_9713baed2c917eb17d5a0f2044")
	if last.State != wire.ConvTurnInterrupted {
		t.Fatalf("user interrupt=%+v", last)
	}
}

func TestOpenCodeUnknownChangeCountsOmitted(t *testing.T) {
	p := ocProjection()
	p.FeedBatchNoDefer(ocLines(t), 0)
	change := ocFind(t, ocItems(p), "call_25_634a2e36b8a13e7874980483").Changes[0]
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"added", "removed"} {
		if _, exists := fields[key]; exists {
			t.Fatalf("unknown native %s must be absent: %s", key, raw)
		}
	}
	// A native patch proves zero removed lines; zero must remain distinguishable
	// from missing counts on a path-only change.
	known, err := json.Marshal(createPatch("new.txt", "one line\n").Change)
	if err != nil || !bytes.Contains(known, []byte(`"removed":0`)) || !bytes.Contains(known, []byte(`"added":1`)) {
		t.Fatalf("known counts lost: %s %v", known, err)
	}
}
func assertOCQuestion(t *testing.T, q wire.ConvItem) {
	t.Helper()
	if q.State != wire.ConvWaitAnswered || q.WaitKind != wire.ConvWaitQuestion || q.Answer != "alpha" || len(q.Questions) != 1 || q.Questions[0].Text != "Which option do you prefer: alpha or beta?" || len(q.Questions[0].Options) != 2 || q.Questions[0].Options[0].Label != "alpha" || q.Questions[0].Options[1].Label != "beta" {
		t.Fatalf("question=%+v", q)
	}
}
func TestOpenCodeExportQuestionCard(t *testing.T) {
	p := ocProjection()
	if err := p.ReplayOpenCodeExport(readSample(t, "opencode/oc-a-tui-export.json")); err != nil {
		t.Fatal(err)
	}
	assertOCQuestion(t, ocFind(t, ocItems(p), "oc:q:call_09_91745710a76c219b505897cf"))
	if user := ocFind(t, ocItems(p), "msg_2232678060c110413fc09dc927"); user.At != 1793864461056 {
		t.Fatalf("native export creation timestamp lost: %d", user.At)
	}
}
func TestOpenCodeExportThenLive(t *testing.T) {
	lines := ocLines(t)
	cut, n := 0, 0
	for i, line := range lines {
		var e struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(line.Data, &e)
		if e.Type == "session.execution.succeeded" {
			n++
			if n == 2 {
				cut = i + 1
				break
			}
		}
	}
	if cut == 0 {
		t.Fatal("second native success missing")
	}
	live := ocProjection()
	live.FeedBatchNoDefer(lines, 0)
	seenLive := map[string]bool{}
	var lastLive int64
	liveQuestions := 0
	for _, it := range ocItems(live) {
		if seenLive[it.ID] || it.Seq <= lastLive {
			t.Fatal("live native identity duplicated or sequence regressed")
		}
		seenLive[it.ID] = true
		lastLive = it.Seq
		if it.WaitKind == wire.ConvWaitQuestion {
			liveQuestions++
		}
	}
	if liveQuestions != 1 {
		t.Fatalf("live question cards=%d", liveQuestions)
	}

	before := ocProjection()
	before.FeedBatchNoDefer(lines[:cut], 0)
	expectedMissing := map[string]bool{}
	for _, it := range ocItems(before) {
		if it.WaitKind == wire.ConvWaitApproval && it.State != wire.ConvWaitOpen {
			expectedMissing[it.ID] = true
		}
	}
	// Pin exactly the cards whose answers predated the restart.
	wantMissing := []string{"call_81_04d52f528d820ef5546056f3", "call_00_HnnOGzycg4iEfgCbGS4C1008", "call_54_7056cbdea2fa9c16617ebe03", "call_df_77bad83d3d829ae404594d5c", "call_25_634a2e36b8a13e7874980483", "call_89_d4_aac8bde73553feb6e1f77291", "call_09_91745710a76c219b505897cf", "call_75_42_5ffb078f1d304e646beffadd", "call_b1_4b5181ceef3ccc689860c773"}
	if len(expectedMissing) != len(wantMissing) {
		t.Fatalf("pre-restart approvals=%v", expectedMissing)
	}
	for _, id := range wantMissing {
		if !expectedMissing["s-oc:oc:p:"+id] {
			t.Fatalf("expected missing %s", id)
		}
	}
	restarted := ocProjection()
	if err := restarted.ReplayOpenCodeExport(readSample(t, "opencode/oc-a-tui-export.json")); err != nil {
		t.Fatal(err)
	}
	restarted.FeedBatchNoDefer(lines[cut:], 0)
	liveItems, replayItems := ocItems(live), ocItems(restarted)
	if err := compareOpenCodeTimes(liveItems, replayItems); err != nil {
		t.Error(err)
	}
	// Ruling 7: time facts are checked separately with a 1s tolerance and
	// consistent chronology; content still compares exactly, seq is per epoch.
	normalize := func(items []wire.ConvItem) map[string]wire.ConvItem {
		out := map[string]wire.ConvItem{}
		for _, it := range items {
			it.Seq, it.At, it.StartedAt, it.EndedAt, it.DurationMs = 0, 0, 0, 0, 0
			out[it.ID] = it
		}
		return out
	}
	want := normalize(ocItems(live))
	for id := range expectedMissing {
		delete(want, id)
	}
	got := normalize(ocItems(restarted))
	if len(got) != len(want) {
		t.Fatalf("replay items=%d live-minus-cards=%d", len(got), len(want))
	}
	for id, it := range want {
		if !reflect.DeepEqual(got[id], it) {
			t.Errorf("%s\nreplayed=%+v\nlive=%+v", id, got[id], it)
		}
	}
	ids := map[string]bool{}
	var prev int64
	questions := 0
	for _, it := range ocItems(restarted) {
		if ids[it.ID] || it.Seq <= prev {
			t.Fatal("duplicate native id or nonmonotone sequence")
		}
		ids[it.ID] = true
		prev = it.Seq
		if strings.Contains(it.ID, ":oc:q:") {
			questions++
		}
	}
	if questions != 1 {
		t.Fatalf("question cards=%d", questions)
	}
}

func compareOpenCodeTimes(live, replay []wire.ConvItem) error {
	type fact struct{ live, replay int64 }
	want := map[string]wire.ConvItem{}
	for _, item := range live {
		want[item.ID] = item
	}
	timeline := map[string]fact{}
	var failures []error
	for _, item := range replay {
		other, ok := want[item.ID]
		if !ok {
			return fmt.Errorf("time comparison missing native ID %s", item.ID)
		}
		for field, values := range map[string]fact{
			"at": {other.At, item.At}, "startedAt": {other.StartedAt, item.StartedAt},
			"endedAt": {other.EndedAt, item.EndedAt}, "durationMs": {other.DurationMs, item.DurationMs},
		} {
			// Zero means the source does not have this fact (some official
			// export text parts omit time entirely). Never invent a timestamp.
			if values.live == 0 || values.replay == 0 {
				continue
			}
			delta := values.live - values.replay
			if delta < -1000 || delta > 1000 {
				failures = append(failures, fmt.Errorf("%s.%s time difference=%dms exceeds 1s", item.ID, field, delta))
			}
			if field != "durationMs" {
				timeline[item.ID+"."+field] = values
			}
		}
	}
	if len(timeline) == 0 {
		return fmt.Errorf("no native timestamps compared")
	}
	for id, a := range timeline {
		for next, b := range timeline {
			if (a.live < b.live && a.replay > b.replay) || (a.live > b.live && a.replay < b.replay) {
				failures = append(failures, fmt.Errorf("native time order inverted: %s vs %s", id, next))
			}
		}
	}
	return errors.Join(failures...)
}

func TestOpenCodeTimePrecision(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b int64
		fail bool
	}{{"positive_boundary", 11000, 20000, false}, {"negative_boundary", 9000, 20000, false},
		{"positive_drift", 12000, 20000, true}, {"negative_drift", 8000, 20000, true},
		{"order_inverted_under_budget", 10500, 10000, true}} {
		t.Run(tc.name, func(t *testing.T) {
			second := int64(20000)
			if tc.name == "order_inverted_under_budget" {
				second = 10500
			}
			live := []wire.ConvItem{{ID: "a", At: 10000}, {ID: "b", At: second}}
			replay := []wire.ConvItem{{ID: "a", At: tc.a}, {ID: "b", At: tc.b}}
			if err := compareOpenCodeTimes(live, replay); (err != nil) != tc.fail {
				t.Fatalf("comparison error=%v want failure=%v", err, tc.fail)
			}
		})
	}
}

func TestOpenCodeOpenQuestionUsesNativeCardIdentity(t *testing.T) {
	p := ocProjection()
	for _, line := range ocLines(t) {
		p.FeedBatchNoDefer([]Line{line}, 0)
		if bytes.Contains(line.Data, []byte(`"type":"form.created"`)) {
			break
		}
	}
	open, ok := p.OpenQuestionItem()
	if !ok {
		t.Fatal("native question not open")
	}
	read, ok := p.QuestionItem(open.MenuID)
	if !ok || read.ID != open.ID || read.Drive == nil {
		t.Fatal("question API lost native card/request identity")
	}
	p.SetQuestionView(open.MenuID, "", read.Drive, false)
	read, ok = p.QuestionItem(open.MenuID)
	if !ok || read.ID != open.ID || read.Drive.RequestID != "frm_1aaaf7b40001C1qDg3oUSt5Z0E" {
		t.Fatal("question view replaced native identity")
	}
}
