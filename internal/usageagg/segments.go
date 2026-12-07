package usageagg

import (
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Segment represents one daemon ledger epoch. Epochs overlap after lost local
// state, so their buckets are compared, never added.
type Segment struct {
	Epoch        string           `json:"epoch"`
	Revision     uint64           `json:"rev"`
	Final        bool             `json:"final"`
	Coverage     string           `json:"coverage"`
	Tokens       wire.UsageTokens `json:"tokens"`
	Messages     int64            `json:"messages"`
	EstimatedUSD *float64         `json:"estimatedUsd,omitempty"`
	FirstAt      time.Time        `json:"firstAt"`
	LastAt       time.Time        `json:"lastAt"`
}

// MergeSegments retains the highest revision per epoch, then selects the latest
// complete epoch. Without a complete epoch it takes maxima and marks partial.
func MergeSegments(in []Segment) (Segment, bool) {
	epochs := make(map[string]Segment)
	for _, s := range in {
		old, ok := epochs[s.Epoch]
		if !ok || s.Revision > old.Revision || (s.Revision == old.Revision && s.Final && !old.Final) {
			epochs[s.Epoch] = s
		}
	}
	values := make([]Segment, 0, len(epochs))
	for _, s := range epochs {
		values = append(values, s)
	}
	if len(values) == 0 {
		return Segment{}, false
	}
	sort.Slice(values, func(i, j int) bool {
		if !values[i].LastAt.Equal(values[j].LastAt) {
			return values[i].LastAt.After(values[j].LastAt)
		}
		return values[i].Epoch > values[j].Epoch
	})
	for _, s := range values {
		if s.Coverage == "complete" {
			return s, true
		}
	}
	result := values[0]
	result.Coverage = "partial"
	for _, s := range values[1:] {
		result.Tokens.Input = max(result.Tokens.Input, s.Tokens.Input)
		result.Tokens.Output = max(result.Tokens.Output, s.Tokens.Output)
		result.Tokens.CacheRead = max(result.Tokens.CacheRead, s.Tokens.CacheRead)
		result.Tokens.CacheWrite = max(result.Tokens.CacheWrite, s.Tokens.CacheWrite)
		result.Messages = max(result.Messages, s.Messages)
		if s.EstimatedUSD != nil && (result.EstimatedUSD == nil || *s.EstimatedUSD > *result.EstimatedUSD) {
			cost := *s.EstimatedUSD
			result.EstimatedUSD = &cost
		}
		if result.FirstAt.IsZero() || (!s.FirstAt.IsZero() && s.FirstAt.Before(result.FirstAt)) {
			result.FirstAt = s.FirstAt
		}
	}
	return result, true
}
