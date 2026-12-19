package relay

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

const actionUsageEpochsUS = 4

// The row identity includes the action. A native session reused by another
// action must never let that action read or settle the previous action's row.
type actionUsageSummaryKeyUS struct {
	Owner, TaskID, MachineID, NativeSessionID string
}

type actionUsageSegmentUS struct {
	usageagg.Segment
	SettledRevision uint64 `json:"settled_revision"`
}

// Independent SQL accounting facts. Checkpoints only change Segments; neither
// these cumulative paid fields nor LastSettlement are taken from Redis.
type actionUsageSettlementUS = ext.ActionUsageSettlementUS
type actionUsageDocumentUS struct {
	Segments       []actionUsageSegmentUS  `json:"segments"`
	Settled        actionUsageSettlementUS `json:"settled"`
	LastSettlement actionUsageSettlementUS `json:"lastSettlement"`
}
type actionUsageSummaryUS struct {
	Key                       actionUsageSummaryKeyUS
	SessionID, LaneKey, Agent string
	Segments                  []actionUsageSegmentUS
	Settled                   actionUsageSettlementUS
	LastSettlement            actionUsageSettlementUS
	Version                   uint64
	UpdatedAt                 time.Time
}

func (k actionUsageSummaryKeyUS) valid() bool {
	for _, v := range []struct {
		s   string
		max int
	}{
		{k.Owner, 191}, {k.TaskID, 64}, {k.MachineID, 191}, {k.NativeSessionID, 191},
	} {
		if v.s == "" || strings.TrimSpace(v.s) != v.s || len(v.s) > v.max {
			return false
		}
	}
	return true
}

func validUsageSegmentUS(s actionUsageSegmentUS) bool {
	if s.Epoch == "" || len(s.Epoch) > 191 || s.Revision == 0 || s.SettledRevision > s.Revision ||
		s.Coverage != "complete" && s.Coverage != "partial" || s.FirstAt.IsZero() ||
		s.LastAt.Before(s.FirstAt) || s.Tokens.Input < 0 || s.Tokens.Output < 0 ||
		s.Tokens.CacheRead < 0 || s.Tokens.CacheWrite < 0 || s.Messages < 0 {
		return false
	}
	return validUsageModelsUS(s.Models) && (s.EstimatedUSD == nil || !math.IsNaN(*s.EstimatedUSD) && !math.IsInf(*s.EstimatedUSD, 0) &&
		*s.EstimatedUSD >= 0 && *s.EstimatedUSD < float64(math.MaxInt64)/1e6)
}

func copyUsageSegmentUS(s actionUsageSegmentUS) actionUsageSegmentUS {
	if s.EstimatedUSD != nil {
		v := *s.EstimatedUSD
		s.EstimatedUSD = &v
	}
	s.Models = usageagg.CloneModelTotals(s.Models)
	return s
}

func copyUsageSettlementUS(s actionUsageSettlementUS) actionUsageSettlementUS {
	if s.EstimatedUSD != nil {
		v := *s.EstimatedUSD
		s.EstimatedUSD = &v
	}
	return s
}
func copyUsageSummaryUS(s actionUsageSummaryUS) actionUsageSummaryUS {
	s.Settled = copyUsageSettlementUS(s.Settled)
	s.LastSettlement = copyUsageSettlementUS(s.LastSettlement)
	s.Segments = append([]actionUsageSegmentUS(nil), s.Segments...)
	for i := range s.Segments {
		s.Segments[i] = copyUsageSegmentUS(s.Segments[i])
	}
	return s
}

func usageSummaryTotalUS(s actionUsageSummaryUS) (usageagg.Segment, bool) {
	segments := make([]usageagg.Segment, 0, len(s.Segments))
	for _, segment := range s.Segments {
		segments = append(segments, segment.Segment)
	}
	return usageagg.MergeSegments(segments)
}

// mergeUsageSummaryUS only replaces cumulative facts; overlapping epochs are
// never added. SettledRevision is durable, separate from a newer checkpoint's
// revision, and advances only in the final transaction (D40 / INB-D 10.6).
func mergeUsageSummaryUS(old actionUsageSummaryUS, incoming actionUsageSegmentUS, final bool) (actionUsageSummaryUS, bool, error) {
	if !validUsageSegmentUS(incoming) {
		return old, false, errors.New("invalid_usage_summary")
	}
	next := copyUsageSummaryUS(old)
	incoming = copyUsageSegmentUS(incoming)
	incoming.Final = final
	incoming.SettledRevision = 0 // Never trust a sender's settlement boundary.
	found := -1
	for i, s := range next.Segments {
		if s.Epoch == incoming.Epoch {
			found = i
			break
		}
	}
	if found >= 0 {
		previous := next.Segments[found]
		if final {
			if incoming.Revision <= previous.SettledRevision {
				return old, false, nil
			}
			// A delayed final may settle an earlier boundary without replacing
			// facts from a continuation that already reached a higher revision.
			if incoming.Revision < previous.Revision {
				previous.SettledRevision = incoming.Revision
				advanceUsageSettlementUS(&next, incoming)
				previous.Final = false
				next.Segments[found] = previous
				return next, true, nil
			}
			incoming.SettledRevision = incoming.Revision
		} else {
			if incoming.Revision <= previous.Revision || incoming.Revision <= previous.SettledRevision {
				return old, false, nil
			}
			incoming.SettledRevision = previous.SettledRevision
		}
		next.Segments[found] = incoming
	} else {
		if final {
			incoming.SettledRevision = incoming.Revision
		}
		next.Segments = append(next.Segments, incoming)
	}
	if final {
		advanceUsageSettlementUS(&next, incoming)
	}
	sort.Slice(next.Segments, func(i, j int) bool {
		a, b := next.Segments[i], next.Segments[j]
		if !a.LastAt.Equal(b.LastAt) {
			return a.LastAt.After(b.LastAt)
		}
		return a.Epoch > b.Epoch
	})
	if len(next.Segments) > actionUsageEpochsUS {
		next.Segments = next.Segments[:actionUsageEpochsUS]
		for i := range next.Segments {
			next.Segments[i].Coverage = "partial"
		}
	}
	return next, true, nil
}

// commitUsageFinalUS owns the real transaction boundary. The caller's settle
// closure includes both Settler.Final and the delivery watermark. Redis marking
// happens only after Commit succeeds; its error is evidence, never a reason to
// retry the already committed settlement.
func commitUsageFinalUS(ctx context.Context, tx *sql.Tx, settle func(context.Context, *sql.Tx) (bool, error), notify func(context.Context) error) (written bool, markErr error, err error) {
	if tx == nil || settle == nil || notify == nil {
		return false, nil, errors.New("invalid_usage_transaction")
	}
	defer func() { _ = tx.Rollback() }()
	written, err = settle(ctx, tx)
	if err != nil {
		return false, nil, err
	}
	if err = tx.Commit(); err != nil {
		return false, nil, err
	}
	if written {
		markErr = notify(ctx)
	}
	return written, markErr, nil
}

// A reconstructed epoch overlaps earlier epochs. The durable paid floor never
// decreases, even if a complete reread corrects the current display downward.
// This records the usage floor. The downstream outbox described in INB-D 10.7
// is deliberately not implemented here.
func advanceUsageSettlementUS(row *actionUsageSummaryUS, s actionUsageSegmentUS) {
	old := row.Settled
	next := actionUsageSettlementUS{Tokens: s.Tokens, Messages: s.Messages, EstimatedUSD: s.EstimatedUSD}
	delta := actionUsageSettlementUS{Tokens: wire.UsageTokens{
		Input: max(int64(0), next.Tokens.Input-old.Tokens.Input), Output: max(int64(0), next.Tokens.Output-old.Tokens.Output),
		CacheRead: max(int64(0), next.Tokens.CacheRead-old.Tokens.CacheRead), CacheWrite: max(int64(0), next.Tokens.CacheWrite-old.Tokens.CacheWrite)}, Messages: max(int64(0), next.Messages-old.Messages)}
	next.Tokens.Input = max(next.Tokens.Input, old.Tokens.Input)
	next.Tokens.Output = max(next.Tokens.Output, old.Tokens.Output)
	next.Tokens.CacheRead = max(next.Tokens.CacheRead, old.Tokens.CacheRead)
	next.Tokens.CacheWrite = max(next.Tokens.CacheWrite, old.Tokens.CacheWrite)
	next.Messages = max(next.Messages, old.Messages)
	if next.EstimatedUSD != nil {
		paid := 0.0
		if old.EstimatedUSD != nil {
			paid = *old.EstimatedUSD
		}
		d := max(0.0, *next.EstimatedUSD-paid)
		delta.EstimatedUSD = &d
		if *next.EstimatedUSD < paid {
			next.EstimatedUSD = old.EstimatedUSD
		}
	} else {
		next.EstimatedUSD = old.EstimatedUSD
	}
	row.Settled = copyUsageSettlementUS(next)
	row.LastSettlement = copyUsageSettlementUS(delta)
}
