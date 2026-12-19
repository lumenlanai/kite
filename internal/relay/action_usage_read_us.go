package relay

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

type usageRowLoaderUS func(context.Context, actionUsageSummaryKeyUS) (actionUsageSummaryUS, bool, error)

// Only Ledger.Read may implement live; this reader never owns a Redis client.
// A failed live read falls through to durable facts, without turning a Redis
// outage into an MCP read error. Missing data remains missing, never zero.
func readUsageRowUS(ctx context.Context, k actionUsageSummaryKeyUS, live, load usageRowLoaderUS) (actionUsageSummaryUS, bool, error) {
	var best actionUsageSummaryUS
	found := false
	if live != nil {
		if s, ok, err := live(ctx, k); err == nil && ok && s.Key == k {
			best, found = copyUsageSummaryUS(s), true
		}
	}
	stored, exists, err := load(ctx, k)
	if err != nil {
		if found {
			return best, true, nil
		}
		return stored, false, err
	}
	if exists && stored.Key != k {
		return actionUsageSummaryUS{}, false, errors.New("usage_summary_identity_conflict")
	}
	if !found {
		return stored, exists, nil
	}
	if !exists {
		return best, true, nil
	}
	// Merge each epoch independently; an older Redis restore cannot lower a
	// revision or erase a committed settlement boundary.
	byEpoch := make(map[string]actionUsageSegmentUS)
	for _, s := range stored.Segments {
		byEpoch[s.Epoch] = copyUsageSegmentUS(s)
	}
	for _, s := range best.Segments {
		old, ok := byEpoch[s.Epoch]
		if !ok || s.Revision > old.Revision {
			s = copyUsageSegmentUS(s)
			s.SettledRevision = max(s.SettledRevision, old.SettledRevision)
			byEpoch[s.Epoch] = s
		}
	}
	result := copyUsageSummaryUS(stored)
	result.Segments = nil
	for _, s := range byEpoch {
		result.Segments = append(result.Segments, s)
	}
	sort.Slice(result.Segments, func(i, j int) bool { return result.Segments[i].Epoch < result.Segments[j].Epoch })
	if best.UpdatedAt.After(result.UpdatedAt) {
		result.UpdatedAt = best.UpdatedAt
		result.SessionID, result.LaneKey, result.Agent = best.SessionID, best.LaneKey, best.Agent
	}
	return result, true, nil
}

func usageSummaryFactUS(s actionUsageSummaryUS) (actionUsageFact, bool) {
	total, ok := usageSummaryTotalUS(s)
	if !ok {
		return actionUsageFact{}, false
	}
	return actionUsageFact{
		SessionID: s.SessionID, MachineID: s.Key.MachineID, LaneKey: s.LaneKey, Agent: s.Agent,
		Scope:        "native_session_lifetime",
		MessageCount: int(total.Messages),
		Event: wire.SessionUsage{SessionID: s.SessionID, NativeSessionID: s.Key.NativeSessionID,
			EventID: "summary", Kind: "aggregate", Source: "native.summary", At: s.UpdatedAt,
			Usage: &wire.Usage{InputTokens: total.Tokens.Input, OutputTokens: total.Tokens.Output,
				CacheReadTokens: total.Tokens.CacheRead, CacheCreationTokens: total.Tokens.CacheWrite},
			EstimatedUSD: total.EstimatedUSD},
		Models: usageagg.CloneModelTotals(total.Models), FirstAt: total.FirstAt, LastAt: total.LastAt,
	}, true
}

// Legacy facts are overlapping observations of a native session, not another
// charge. A complete new epoch wins; otherwise compare each bucket by maxima.
func mergeUsageFactsUS(legacy []actionUsageFact, rows []actionUsageSummaryUS) []actionUsageFact {
	type identity struct{ machine, native string }
	facts := make(map[identity]actionUsageFact)
	segments := make(map[identity][]usageagg.Segment)
	for _, f := range legacy {
		k := identity{f.MachineID, f.Event.NativeSessionID}
		facts[k] = f
		tokens := wire.UsageTokens{}
		if u := f.Event.Usage; u != nil {
			tokens = wire.UsageTokens{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheCreationTokens}
		}
		segments[k] = append(segments[k], usageagg.Segment{Epoch: "legacy", Revision: 1, Coverage: "partial", Tokens: tokens, Messages: int64(f.MessageCount), EstimatedUSD: f.Event.EstimatedUSD, Models: f.Models, FirstAt: f.Event.At, LastAt: f.Event.At})
	}
	for _, row := range rows {
		f, ok := usageSummaryFactUS(row)
		if !ok {
			continue
		}
		k := identity{row.Key.MachineID, row.Key.NativeSessionID}
		facts[k] = f
		for _, s := range row.Segments {
			segments[k] = append(segments[k], s.Segment)
		}
	}
	keys := make([]identity, 0, len(facts))
	for k := range facts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].machine != keys[j].machine {
			return keys[i].machine < keys[j].machine
		}
		return keys[i].native < keys[j].native
	})
	out := make([]actionUsageFact, 0, len(keys))
	for _, k := range keys {
		f := facts[k]
		// Preserve the old representation byte-for-byte when it is the only
		// source, including a missing token or cost field.
		if len(segments[k]) > 1 || f.Event.Source == "native.summary" {
			s, _ := usageagg.MergeSegments(segments[k])
			f.Event.Usage = &wire.Usage{InputTokens: s.Tokens.Input, OutputTokens: s.Tokens.Output, CacheReadTokens: s.Tokens.CacheRead, CacheCreationTokens: s.Tokens.CacheWrite}
			f.Event.EstimatedUSD, f.MessageCount = s.EstimatedUSD, int(s.Messages)
			f.Models, f.FirstAt, f.LastAt = usageagg.CloneModelTotals(s.Models), s.FirstAt, s.LastAt
		}
		if f.FirstAt.IsZero() {
			f.FirstAt, f.LastAt = f.Event.At, f.Event.At
		}
		out = append(out, f)
	}
	return out
}

func latestUsageAsOfUS(old *time.Time, at time.Time) *time.Time {
	if at.IsZero() || old != nil && !at.After(*old) {
		return old
	}
	v := at
	return &v
}

func (a *App) readActionUsageRowsUS(ctx context.Context, t AgentTask) ([]actionUsageSummaryUS, error) {
	store, ok := a.dossier.(*mysqlActionDossierStore)
	if !ok {
		return nil, nil
	}
	repo := &actionUsageSummaryStoreUS{pg: store.pg}
	stored, err := repo.list(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	keys := make(map[actionUsageSummaryKeyUS]bool)
	for _, row := range stored {
		keys[row.Key] = true
	}
	for _, known := range a.usageKeysUS(t.Owner, t.ID) {
		keys[actionUsageSummaryKeyUS{Owner: t.Owner, TaskID: t.ID, MachineID: known.Key.Scope, NativeSessionID: usageNativeSessionUS(known.Key)}] = true
	}
	out := make([]actionUsageSummaryUS, 0, len(keys))
	for key := range keys {
		live := func(ctx context.Context, k actionUsageSummaryKeyUS) (actionUsageSummaryUS, bool, error) {
			lk := usageLedgerKeyUS(k)
			snapshot, found := a.usageReplicaUS(lk)
			var err error
			if !found && a.usageLedger != nil {
				snapshot, found, err = a.usageLedger.Read(ctx, lk)
			}
			if err != nil || !found {
				return actionUsageSummaryUS{}, false, err
			}
			row, _, err := usageRowFromSnapshotUS(snapshot)
			if err != nil {
				return row, false, err
			}
			return row, row.Key == k, nil
		}
		row, found, err := readUsageRowUS(ctx, key, live, repo.load)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key.MachineID != out[j].Key.MachineID {
			return out[i].Key.MachineID < out[j].Key.MachineID
		}
		return out[i].Key.NativeSessionID < out[j].Key.NativeSessionID
	})
	return out, nil
}
