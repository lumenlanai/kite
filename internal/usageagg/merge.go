// Package usageagg shares native usage aggregation between daemon and relay.
package usageagg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const MessagesMax = 256

var ErrInvalid = errors.New("usageagg: invalid event")

func digest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func addNativeTokens(to *wire.Usage, from wire.Usage) {
	to.InputTokens += from.InputTokens
	to.OutputTokens += from.OutputTokens
	to.CacheReadTokens += from.CacheReadTokens
	to.CacheCreationTokens += from.CacheCreationTokens
	to.ReasoningTokens += from.ReasoningTokens
}

type Fact struct {
	Truncated    bool              `json:"truncated"`
	MessageCount int               `json:"messageCount"`
	SessionID    string            `json:"sessionId"`
	MachineID    string            `json:"machineId"`
	Agent        string            `json:"agent"`
	Vendor       string            `json:"vendor,omitempty"`
	LaneKey      string            `json:"laneKey,omitempty"`
	Scope        string            `json:"scope"`
	Event        wire.SessionUsage `json:"event"`
	// Models 是按模型分开的累计（见 wire.UsageModelTotal）。
	Models []wire.UsageModelTotal `json:"models,omitempty"`
}

type usageMessageSnapshot struct {
	Usage  wire.Usage `json:"usage"`
	At     time.Time  `json:"at"`
	Model  string     `json:"model,omitempty"`
	CLIUSD *float64   `json:"cliUsd,omitempty"`
}
type usageWatermark struct {
	At  time.Time `json:"at"`
	Key string    `json:"key"`
}

type nativeUsageAggregate struct {
	CostSnapshot
	EvictedThrough *usageWatermark                 `json:"evictedThrough,omitempty"`
	Fact           Fact                            `json:"fact"`
	Messages       map[string]usageMessageSnapshot `json:"messages,omitempty"`
	Counter        *usageMessageSnapshot           `json:"counter,omitempty"`
	CostAt         time.Time                       `json:"costAt,omitempty"`
	ContextAt      time.Time                       `json:"contextAt,omitempty"`
	// Models 按模型记累计；Messages 窗口外被挤掉的消息照样留在这里，与总数同一口径。
	Models map[string]*wire.UsageModelTotal `json:"models,omitempty"`
	// MessageUSD 是逐条消息自报金额的合计（OpenCode）。Claude 的金额走 cost 快照，不进这里。
	MessageUSD *float64 `json:"messageUsd,omitempty"`
}

// CostSnapshot remembers the last raw tool amount and the total of completed runs.
// Older aggregates have neither field, so their previous cost is the raw amount.
type CostSnapshot struct {
	LastCostUSD   *float64 `json:"lastCostUsd,omitempty"`
	CostOffsetUSD float64  `json:"costOffsetUsd,omitempty"`
}

// Add accepts a snapshot that the caller has already checked is newer than its last cost event.
func (s *CostSnapshot) Add(next float64, previousTotal *float64) *float64 {
	previous := s.LastCostUSD
	if previous == nil {
		previous = previousTotal
	}
	if previous != nil && next < *previous {
		s.CostOffsetUSD += *previous
	}
	s.LastCostUSD = &next
	total := s.CostOffsetUSD + next
	return &total
}

func Merge(old json.RawMessage, fact Fact) ([]byte, error) {
	a := nativeUsageAggregate{Messages: map[string]usageMessageSnapshot{}}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &a); err != nil {
			return nil, err
		}
	}
	v := fact.Event
	if ((v.Kind == "message" || v.Kind == "cumulative") && v.Usage == nil) || (v.Kind == "cost" && v.EstimatedUSD == nil) {
		return nil, ErrInvalid
	}
	switch v.Kind {
	case "message":
		if !a.mergeMessage(v) {
			return json.Marshal(a)
		}
	case "cumulative":
		if a.Counter != nil && !v.At.After(a.Counter.At) {
			return json.Marshal(a)
		}
		if a.Fact.Event.Usage == nil {
			a.Fact.Event.Usage = &wire.Usage{}
		}
		if a.Counter != nil {
			subtractNativeTokens(a.Fact.Event.Usage, a.Counter.Usage)
		}
		if a.Counter != nil {
			delta := *v.Usage
			subtractNativeTokens(&delta, a.Counter.Usage)
			// 计数回退（缓存回退等）：总数照旧跟着累计值走，这一段不归到任何模型名下。
			if delta.InputTokens >= 0 && delta.OutputTokens >= 0 && delta.CacheReadTokens >= 0 && delta.CacheCreationTokens >= 0 {
				a.addModel(v.Model, delta, nil, false, false)
			}
		} else {
			a.addModel(v.Model, *v.Usage, nil, false, false)
		}
		addNativeTokens(a.Fact.Event.Usage, *v.Usage)
		a.Counter = &usageMessageSnapshot{Usage: *v.Usage, At: v.At}
	case "cost":
		if !v.At.After(a.CostAt) {
			return json.Marshal(a)
		}
		var previous *float64
		if !a.CostAt.IsZero() {
			previous = a.Fact.Event.EstimatedUSD
		}
		a.Fact.Event.EstimatedUSD = a.CostSnapshot.Add(*v.EstimatedUSD, previous)
		a.CostAt = v.At
	case "context":
		if !v.At.After(a.ContextAt) {
			return json.Marshal(a)
		}
		a.Fact.Event.ContextUsed, a.Fact.Event.ContextWindow = v.ContextUsed, v.ContextWindow
		a.ContextAt = v.At
	default:
		return nil, ErrInvalid
	}
	if a.MessageUSD != nil && a.CostAt.IsZero() {
		cost := *a.MessageUSD
		a.Fact.Event.EstimatedUSD = &cost
	}
	usage, cost, used, window := a.Fact.Event.Usage, a.Fact.Event.EstimatedUSD, a.Fact.Event.ContextUsed, a.Fact.Event.ContextWindow
	if !v.At.Before(a.Fact.Event.At) {
		truncated, count := a.Fact.Truncated, a.Fact.MessageCount
		a.Fact = fact
		a.Fact.Truncated, a.Fact.MessageCount = truncated, count
	}
	a.Fact.Event.Usage, a.Fact.Event.EstimatedUSD = usage, cost
	a.Fact.Event.ContextUsed, a.Fact.Event.ContextWindow = used, window
	a.Fact.Event.Kind, a.Fact.Event.EventID = "aggregate", "native-session"
	a.Fact.Models = a.ModelTotals()
	return json.Marshal(a)
}

// Order native snapshots by their source timestamp, then the hashed message ID
// for deterministic ties. Persist the greatest evicted position so replay after
// restart cannot count an old, forgotten message again. Updates inside the
// retained window replace the old contribution, rather than adding it twice.
func (a *nativeUsageAggregate) mergeMessage(v wire.SessionUsage) bool {
	key := digest([]string{v.Source, v.EventID})[:32]
	prev, exists := a.Messages[key]
	if exists && !v.At.After(prev.At) {
		return false
	}
	position := usageWatermark{At: v.At, Key: key}
	if !exists {
		if a.EvictedThrough != nil && !usagePositionBefore(*a.EvictedThrough, position) {
			return false
		}
		if len(a.Messages) >= MessagesMax {
			oldest := a.oldestMessage()
			if !usagePositionBefore(oldest, position) {
				return false
			}
			delete(a.Messages, oldest.Key)
			a.EvictedThrough = &oldest
		}
		a.Fact.MessageCount++
	}
	if a.Fact.Event.Usage == nil {
		a.Fact.Event.Usage = &wire.Usage{}
	}
	turn := v.Source == "daemon.turn"
	if exists {
		subtractNativeTokens(a.Fact.Event.Usage, prev.Usage)
		neg := prev.Usage
		negateNativeTokens(&neg)
		var negUSD *float64
		if prev.CLIUSD != nil {
			x := -*prev.CLIUSD
			negUSD = &x
		}
		a.addModel(prev.Model, neg, negUSD, false, false)
	}
	addNativeTokens(a.Fact.Event.Usage, *v.Usage)
	a.addModel(v.Model, *v.Usage, v.EstimatedUSD, !exists && !turn, !exists && turn)
	if a.Messages == nil {
		a.Messages = map[string]usageMessageSnapshot{}
	}
	snapshot := usageMessageSnapshot{Usage: *v.Usage, At: v.At, Model: v.Model}
	if v.EstimatedUSD != nil {
		cost := *v.EstimatedUSD
		snapshot.CLIUSD = &cost
	}
	a.Messages[key] = snapshot
	return true
}

func usagePositionBefore(a, b usageWatermark) bool {
	return a.At.Before(b.At) || a.At.Equal(b.At) && a.Key < b.Key
}

func (a *nativeUsageAggregate) oldestMessage() usageWatermark {
	var oldest usageWatermark
	for key, snapshot := range a.Messages {
		position := usageWatermark{At: snapshot.At, Key: key}
		if oldest.Key == "" || usagePositionBefore(position, oldest) {
			oldest = position
		}
	}
	return oldest
}

func subtractNativeTokens(to *wire.Usage, from wire.Usage) {
	to.InputTokens -= from.InputTokens
	to.OutputTokens -= from.OutputTokens
	to.CacheReadTokens -= from.CacheReadTokens
	to.CacheCreationTokens -= from.CacheCreationTokens
	to.ReasoningTokens -= from.ReasoningTokens
}

func negateNativeTokens(u *wire.Usage) {
	u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheCreationTokens, u.ReasoningTokens = -u.InputTokens, -u.OutputTokens, -u.CacheReadTokens, -u.CacheCreationTokens, -u.ReasoningTokens
}

// addModel 把一段用量记到模型名下。模型数到上限后，新模型并入空名那一项（模型未知）。
// usd 是这条消息自报的金额（可为负，用于撤回被修订的旧快照），同时进 MessageUSD 合计。
func (a *nativeUsageAggregate) addModel(model string, u wire.Usage, usd *float64, call, turn bool) {
	if a.Models == nil {
		a.Models = map[string]*wire.UsageModelTotal{}
	}
	m := a.Models[model]
	if m == nil {
		if len(a.Models) >= wire.UsageModelsMax {
			model = ""
			m = a.Models[model]
		}
		if m == nil {
			m = &wire.UsageModelTotal{Model: model}
			a.Models[model] = m
		}
	}
	m.Tokens.Input += u.InputTokens
	m.Tokens.Output += u.OutputTokens
	m.Tokens.CacheRead += u.CacheReadTokens
	m.Tokens.CacheWrite += u.CacheCreationTokens
	m.Reasoning += u.ReasoningTokens
	if call {
		m.Calls++
	}
	if turn {
		m.Turns++
	}
	if usd != nil {
		x := *usd
		if m.CLIUSD != nil {
			x += *m.CLIUSD
		}
		m.CLIUSD = &x
		total := *usd
		if a.MessageUSD != nil {
			total += *a.MessageUSD
		}
		a.MessageUSD = &total
	}
}

// ModelTotals 按模型名排序给出累计（拷贝）。
func (a *nativeUsageAggregate) ModelTotals() []wire.UsageModelTotal {
	if len(a.Models) == 0 {
		return nil
	}
	names := make([]string, 0, len(a.Models))
	for name := range a.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]wire.UsageModelTotal, 0, len(names))
	for _, name := range names {
		out = append(out, cloneModelTotal(*a.Models[name]))
	}
	return out
}

// Aggregate is the persisted native-message aggregation state shared with daemon.
type Aggregate = nativeUsageAggregate

// 账本桶键 = 规范模型键 + 可选计价分档后缀（「键@分档」）。分档只有下面两种，由适配层拼上。
// 消息修订、累计、跨段合并、Redis 字段、复盘、未定价明细都原样传递整个桶键；
// 拆分只在 BucketParts 这一处，且只认末尾的这两种后缀。
const (
	TierOffPeak = "offpeak" // DSH 低谷时段
	TierLong    = "long"    // codex 输入超过 272K 的长上下文
)

// JoinBucket 把规范键与分档拼成桶键；分档为空时桶键就是键。
func JoinBucket(key, tier string) string {
	if tier == "" {
		return key
	}
	return key + "@" + tier
}

// BucketParts 把账本桶键拆成规范键与计价分档。只认末尾的 @offpeak / @long，其它 `@` 都是模型名的一部分。
func BucketParts(bucket string) (key, tier string) {
	for _, t := range [...]string{TierOffPeak, TierLong} {
		if suffix := "@" + t; len(bucket) > len(suffix) && bucket[len(bucket)-len(suffix):] == suffix {
			return bucket[:len(bucket)-len(suffix)], t
		}
	}
	return bucket, ""
}
