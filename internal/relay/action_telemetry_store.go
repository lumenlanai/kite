package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"time"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/wire"
)

// Bounded best-effort observations, separate from workflow commands. One row
// per native session (usage), one per Kite session (carrier); no task-row lock
// or workflow idempotency journal. At capacity new facts remain unreported.
const actionTelemetryRowsMax = 512

// Only recent snapshots are retained; lifetime totals and counts have no window cap.
const actionTelemetryMessagesMax = 256
const actionTelemetryStartsMax = 256
const actionTelemetryBytesMax = 64 << 10

type ActionTelemetryWrite struct {
	Owner, TaskID, Kind, ID, Key string
	Usage                        *actionUsageFact
	Carrier                      *actionCarrierFact
	Now                          time.Time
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
	usageagg.CostSnapshot
	EvictedThrough *usageWatermark                 `json:"evictedThrough,omitempty"`
	Fact           actionUsageFact                 `json:"fact"`
	Messages       map[string]usageMessageSnapshot `json:"messages,omitempty"`
	Counter        *usageMessageSnapshot           `json:"counter,omitempty"`
	CostAt         time.Time                       `json:"costAt,omitempty"`
	ContextAt      time.Time                       `json:"contextAt,omitempty"`
}
type carrierAggregate struct {
	Latest     actionCarrierFact `json:"latest"`
	Keys       map[string]bool   `json:"keys,omitempty"`
	Starts     int               `json:"starts"`
	Resumes    *int              `json:"resumes"`
	Unreported int               `json:"unreported"`
	Truncated  bool              `json:"truncated"`
}

func mergeNativeUsage(old json.RawMessage, fact actionUsageFact) ([]byte, error) {
	a := nativeUsageAggregate{Messages: map[string]usageMessageSnapshot{}}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &a); err != nil {
			return nil, err
		}
	}
	v := fact.Event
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
		a.Fact.Event.EstimatedUSD = a.CostSnapshot.Add(*v.EstimatedUSD, a.Fact.Event.EstimatedUSD)
		a.CostAt = v.At
	case "context":
		if !v.At.After(a.ContextAt) {
			return json.Marshal(a)
		}
		a.Fact.Event.ContextUsed, a.Fact.Event.ContextWindow = v.ContextUsed, v.ContextWindow
		a.ContextAt = v.At
	default:
		return nil, errInvalidArguments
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
	key := digest.JSON([]string{v.Source, v.EventID})[:32]
	prev, exists := a.Messages[key]
	if exists && !v.At.After(prev.At) {
		return false
	}
	position := usageWatermark{At: v.At, Key: key}
	if !exists {
		if a.EvictedThrough != nil && !usagePositionBefore(*a.EvictedThrough, position) {
			return false
		}
		if len(a.Messages) >= actionTelemetryMessagesMax {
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

func mergeCarrier(old json.RawMessage, fact actionCarrierFact, key string) ([]byte, error) {
	a := carrierAggregate{Keys: map[string]bool{}}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &a); err != nil {
			return nil, err
		}
	}
	if fact.Kind == "started" {
		key = digest.JSON(key)[:32]
		if a.Keys[key] {
			return json.Marshal(a)
		}
		if len(a.Keys) >= actionTelemetryStartsMax {
			a.Truncated = true
			return json.Marshal(a)
		}
		a.Keys[key] = true
		a.Starts++
		if fact.Resumed == nil {
			a.Unreported++
		} else {
			if a.Resumes == nil {
				a.Resumes = new(int)
			}
			if *fact.Resumed {
				*a.Resumes++
			}
		}
	}
	if !fact.At.Before(a.Latest.At) {
		a.Latest = fact
	}
	return json.Marshal(a)
}

func nextTelemetryRecord(in ActionTelemetryWrite, old ActionWorkRecord) (ActionWorkRecord, error) {
	r := ActionWorkRecord{Owner: in.Owner, TaskID: in.TaskID, Kind: in.Kind, ID: in.ID, Version: old.Version + 1, CreatedAt: old.CreatedAt, UpdatedAt: in.Now.UTC()}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = r.UpdatedAt
	}
	var err error
	switch {
	case in.Kind == "usage" && in.Usage != nil:
		r.Data, err = mergeNativeUsage(old.Data, *in.Usage)
	case in.Kind == "session_start" && in.Carrier != nil:
		r.Data, err = mergeCarrier(old.Data, *in.Carrier, in.Key)
	default:
		return r, errInvalidArguments
	}
	if err == nil && (len(r.Data) > actionTelemetryBytesMax || in.Owner == "" || in.TaskID == "" || in.ID == "") {
		err = errInvalidArguments
	}
	return r, err
}

// MySQL normalizes JSON formatting and object key order; decode numbers without
// floating point conversion so distinct large counters cannot compare equal.
func telemetryDataEqual(a, b []byte) bool {
	var x, y any
	left := json.NewDecoder(bytes.NewReader(a))
	left.UseNumber()
	right := json.NewDecoder(bytes.NewReader(b))
	right.UseNumber()
	return left.Decode(&x) == nil && right.Decode(&y) == nil && reflect.DeepEqual(x, y)
}

func (s *memActionDossierStore) UpdateActionTelemetry(ctx context.Context, in ActionTelemetryWrite) (ActionWorkRecord, error) {
	return s.updateTelemetryCA2(ctx, in)
}
