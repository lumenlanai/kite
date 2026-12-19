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
	// Models 是按模型分开的累计；旧版本写入的段没有这一项。
	Models  []wire.UsageModelTotal `json:"models,omitempty"`
	FirstAt time.Time              `json:"firstAt"`
	LastAt  time.Time              `json:"lastAt"`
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
		result.Models = maxModelTotals(result.Models, s.Models)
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

// maxModelTotals 按模型逐桶取较大值：两个都不完整的纪元不相加，与总数的取法一致。
func maxModelTotals(a, b []wire.UsageModelTotal) []wire.UsageModelTotal {
	if len(b) == 0 {
		return a
	}
	byModel := make(map[string]wire.UsageModelTotal, len(a)+len(b))
	order := make([]string, 0, len(a)+len(b))
	for _, list := range [][]wire.UsageModelTotal{a, b} {
		for _, m := range list {
			old, ok := byModel[m.Model]
			if !ok {
				order = append(order, m.Model)
				byModel[m.Model] = cloneModelTotal(m)
				continue
			}
			old.Tokens.Input = max(old.Tokens.Input, m.Tokens.Input)
			old.Tokens.Output = max(old.Tokens.Output, m.Tokens.Output)
			old.Tokens.CacheRead = max(old.Tokens.CacheRead, m.Tokens.CacheRead)
			old.Tokens.CacheWrite = max(old.Tokens.CacheWrite, m.Tokens.CacheWrite)
			old.Reasoning = max(old.Reasoning, m.Reasoning)
			old.Calls = max(old.Calls, m.Calls)
			old.Turns = max(old.Turns, m.Turns)
			if m.CLIUSD != nil && (old.CLIUSD == nil || *m.CLIUSD > *old.CLIUSD) {
				v := *m.CLIUSD
				old.CLIUSD = &v
			}
			byModel[m.Model] = old
		}
	}
	sort.Strings(order)
	out := make([]wire.UsageModelTotal, 0, len(order))
	for _, model := range order {
		out = append(out, byModel[model])
	}
	return out
}

func cloneModelTotal(m wire.UsageModelTotal) wire.UsageModelTotal {
	if m.CLIUSD != nil {
		v := *m.CLIUSD
		m.CLIUSD = &v
	}
	return m
}

// CloneModelTotals 深拷贝（金额是指针）。
func CloneModelTotals(in []wire.UsageModelTotal) []wire.UsageModelTotal {
	if in == nil {
		return nil
	}
	out := make([]wire.UsageModelTotal, len(in))
	for i, m := range in {
		out[i] = cloneModelTotal(m)
	}
	return out
}
