package usageagg

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestSegmentsNeverSumAcrossEpochs(t *testing.T) {
	now := time.Now()
	s, ok := MergeSegments([]Segment{{Epoch: "old", Revision: 9, Coverage: "complete", Tokens: wire.UsageTokens{Input: 100}, LastAt: now}, {Epoch: "new", Revision: 1, Coverage: "complete", Tokens: wire.UsageTokens{Input: 100}, LastAt: now.Add(time.Second)}})
	if !ok || s.Tokens.Input != 100 || s.Epoch != "new" {
		t.Fatal(s)
	}
}
func TestPartialUsesMaxAndSameEpochHighestRevision(t *testing.T) {
	s, _ := MergeSegments([]Segment{{Epoch: "a", Revision: 2, Coverage: "partial", Tokens: wire.UsageTokens{Input: 100, Output: 5}}, {Epoch: "a", Revision: 1, Coverage: "partial", Tokens: wire.UsageTokens{Input: 900}}, {Epoch: "b", Revision: 1, Coverage: "partial", Tokens: wire.UsageTokens{Input: 80, Output: 8}}})
	if s.Tokens.Input != 100 || s.Tokens.Output != 8 || s.Coverage != "partial" {
		t.Fatal(s)
	}
}
func TestMergeDeduplicatesNativeMessages(t *testing.T) {
	fact := Fact{Event: wire.SessionUsage{Kind: "message", EventID: "message-1", Source: "test", Usage: &wire.Usage{InputTokens: 4}, At: time.Now()}}
	one, err := Merge(nil, fact)
	if err != nil {
		t.Fatal(err)
	}
	two, err := Merge(one, fact)
	if err != nil {
		t.Fatal(err)
	}
	var aggregate nativeUsageAggregate
	if err = json.Unmarshal(two, &aggregate); err != nil {
		t.Fatal(err)
	}
	if aggregate.Fact.MessageCount != 1 || aggregate.Fact.Event.Usage.InputTokens != 4 {
		t.Fatal("native replay double-counted")
	}
}
