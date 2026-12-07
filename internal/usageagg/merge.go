// Package usageagg shares native usage aggregation between daemon and relay.
package usageagg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
}

type usageMessageSnapshot struct {
	Usage wire.Usage `json:"usage"`
	At    time.Time  `json:"at"`
}
type usageWatermark struct {
	At  time.Time `json:"at"`
	Key string    `json:"key"`
}

type nativeUsageAggregate struct {
	EvictedThrough *usageWatermark                 `json:"evictedThrough,omitempty"`
	Fact           Fact                            `json:"fact"`
	Messages       map[string]usageMessageSnapshot `json:"messages,omitempty"`
	Counter        *usageMessageSnapshot           `json:"counter,omitempty"`
	CostAt         time.Time                       `json:"costAt,omitempty"`
	ContextAt      time.Time                       `json:"contextAt,omitempty"`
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
		addNativeTokens(a.Fact.Event.Usage, *v.Usage)
		a.Counter = &usageMessageSnapshot{Usage: *v.Usage, At: v.At}
	case "cost":
		if !v.At.After(a.CostAt) {
			return json.Marshal(a)
		}
		cost := *v.EstimatedUSD
		a.Fact.Event.EstimatedUSD = &cost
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
	usage, cost, used, window := a.Fact.Event.Usage, a.Fact.Event.EstimatedUSD, a.Fact.Event.ContextUsed, a.Fact.Event.ContextWindow
	if !v.At.Before(a.Fact.Event.At) {
		truncated, count := a.Fact.Truncated, a.Fact.MessageCount
		a.Fact = fact
		a.Fact.Truncated, a.Fact.MessageCount = truncated, count
	}
	a.Fact.Event.Usage, a.Fact.Event.EstimatedUSD = usage, cost
	a.Fact.Event.ContextUsed, a.Fact.Event.ContextWindow = used, window
	a.Fact.Event.Kind, a.Fact.Event.EventID = "aggregate", "native-session"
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
	if exists {
		subtractNativeTokens(a.Fact.Event.Usage, prev.Usage)
	}
	addNativeTokens(a.Fact.Event.Usage, *v.Usage)
	if a.Messages == nil {
		a.Messages = map[string]usageMessageSnapshot{}
	}
	a.Messages[key] = usageMessageSnapshot{Usage: *v.Usage, At: v.At}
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
}

// Aggregate is the persisted native-message aggregation state shared with daemon.
type Aggregate = nativeUsageAggregate
