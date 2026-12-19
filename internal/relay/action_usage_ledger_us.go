package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type usageMetadataUS struct{ TaskID, SessionID, LaneKey, Agent, Source string }

// Keep Redis' owner/scope/id encoding unchanged; version only the usage ID.
func usageLedgerKeyUS(k actionUsageSummaryKeyUS) cache.LedgerKey {
	encode := base64.RawURLEncoding.EncodeToString
	return cache.LedgerKey{Owner: k.Owner, Scope: k.MachineID, ID: "task:v1:" + encode([]byte(k.TaskID)) + "." + encode([]byte(k.NativeSessionID))}
}
func usageKeyPartsUS(k cache.LedgerKey) (task, native string, err error) {
	if !strings.HasPrefix(k.ID, "task:v1:") {
		return "", k.ID, errors.New("usage_legacy_identity")
	}
	parts := strings.Split(strings.TrimPrefix(k.ID, "task:v1:"), ".")
	if len(parts) != 2 {
		return "", "", errors.New("invalid_usage_identity")
	}
	t, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", err
	}
	n, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", err
	}
	if len(t) == 0 || len(t) > 64 || len(n) == 0 || len(n) > 191 {
		return "", "", errors.New("invalid_usage_identity")
	}
	return string(t), string(n), nil
}
func usageNativeSessionUS(k cache.LedgerKey) string {
	_, native, err := usageKeyPartsUS(k)
	if err != nil {
		// Legacy dirty hashes can still drain using their metadata.
		return k.ID
	}
	return native
}

func usageFieldsUS(meta usageMetadataUS, s actionUsageSegmentUS) map[string]int64 {
	raw, _ := json.Marshal(meta)
	fields := map[string]int64{"input": s.Tokens.Input, "output": s.Tokens.Output, "cache_read": s.Tokens.CacheRead, "cache_write": s.Tokens.CacheWrite, "messages": s.Messages, "complete": 0, "first": s.FirstAt.UnixMilli(), "last": s.LastAt.UnixMilli(), "usd_known": 0, "usd_micros": 0, "@" + base64.RawURLEncoding.EncodeToString(raw): int64(s.Revision)}
	if s.Coverage == "complete" {
		fields["complete"] = 1
	}
	if s.EstimatedUSD != nil {
		fields["usd_known"] = 1
		fields["usd_micros"] = int64(math.Round(*s.EstimatedUSD * 1e6))
	}
	putUsageModelFieldsUS(fields, s.Models)
	return fields
}
func usageMetadataFromFieldsUS(fields map[string]int64) (usageMetadataUS, error) {
	names := make([]string, 0)
	for name := range fields {
		if strings.HasPrefix(name, "@") {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if fields[names[i]] != fields[names[j]] {
			return fields[names[i]] > fields[names[j]]
		}
		return names[i] > names[j]
	})
	if len(names) == 0 {
		return usageMetadataUS{}, errors.New("usage_metadata_missing")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(names[0], "@"))
	if err != nil {
		return usageMetadataUS{}, err
	}
	var meta usageMetadataUS
	err = json.Unmarshal(raw, &meta)
	return meta, err
}
func usageSnapshotUS(row actionUsageSummaryUS, s actionUsageSegmentUS) cache.Snapshot {
	return cache.Snapshot{Key: usageLedgerKeyUS(row.Key), Epoch: s.Epoch, Rev: s.Revision, SettledRev: s.SettledRevision, Final: s.Final, UpdatedAt: row.UpdatedAt, Fields: usageFieldsUS(usageMetadataUS{TaskID: row.Key.TaskID, SessionID: row.SessionID, LaneKey: row.LaneKey, Agent: row.Agent}, s)}
}
func usageRowFromSnapshotUS(s cache.Snapshot) (actionUsageSummaryUS, actionUsageSegmentUS, error) {
	meta, err := usageMetadataFromFieldsUS(s.Fields)
	if err != nil {
		return actionUsageSummaryUS{}, actionUsageSegmentUS{}, err
	}
	if task, _, e := usageKeyPartsUS(s.Key); e == nil && task != meta.TaskID {
		return actionUsageSummaryUS{}, actionUsageSegmentUS{}, errors.New("usage_identity_mismatch")
	}
	segment := actionUsageSegmentUS{Segment: usageagg.Segment{Epoch: s.Epoch, Revision: s.Rev, Final: s.Final, Coverage: "partial", Tokens: wire.UsageTokens{Input: s.Fields["input"], Output: s.Fields["output"], CacheRead: s.Fields["cache_read"], CacheWrite: s.Fields["cache_write"]}, Messages: s.Fields["messages"], FirstAt: time.UnixMilli(s.Fields["first"]).UTC(), LastAt: time.UnixMilli(s.Fields["last"]).UTC()}, SettledRevision: s.SettledRev}
	if s.Fields["complete"] == 1 {
		segment.Coverage = "complete"
	}
	if s.Fields["usd_known"] == 1 {
		v := float64(s.Fields["usd_micros"]) / 1e6
		segment.EstimatedUSD = &v
	}
	segment.Models = usageModelsFromFieldsUS(s.Fields)
	row := actionUsageSummaryUS{Key: actionUsageSummaryKeyUS{Owner: s.Key.Owner, TaskID: meta.TaskID, MachineID: s.Key.Scope, NativeSessionID: usageNativeSessionUS(s.Key)}, SessionID: meta.SessionID, LaneKey: meta.LaneKey, Agent: meta.Agent, UpdatedAt: s.UpdatedAt, Segments: []actionUsageSegmentUS{segment}}
	if !row.Key.valid() || !validUsageSegmentUS(segment) {
		return row, segment, errors.New("invalid_usage_snapshot")
	}
	return row, segment, nil
}

type usageSettlerUS struct {
	a     *App
	store *actionUsageSummaryStoreUS
}

var _ cache.Settler = (*usageSettlerUS)(nil)

func (st *usageSettlerUS) Checkpoint(ctx context.Context, s cache.Snapshot) (bool, error) {
	if st.store == nil {
		return false, nil
	}
	row, segment, err := usageRowFromSnapshotUS(s)
	if err != nil {
		return false, err
	}
	if st.a != nil {
		work, release, err := st.a.operationHooks().Admit(ctx, row.Key.Owner)
		if errors.Is(err, ErrWebTokenInvalid) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer release()
		ctx = work
	}
	return st.store.checkpoint(ctx, row, segment)
}
func (st *usageSettlerUS) Final(ctx context.Context, tx *sql.Tx, s cache.Snapshot) (bool, error) {
	if st.store == nil {
		return false, errors.New("usage_store_not_durable")
	}
	row, segment, err := usageRowFromSnapshotUS(s)
	if err != nil {
		return false, err
	}
	return st.store.final(ctx, tx, row, segment)
}
func (st *usageSettlerUS) Load(ctx context.Context, k cache.LedgerKey) (cache.Snapshot, bool, error) {
	if st.store == nil {
		return cache.Snapshot{}, false, nil
	}
	task, native, err := usageKeyPartsUS(k)
	if err != nil {
		return cache.Snapshot{}, false, nil
	}
	row, err := scanUsageSummaryUS(st.store.pg.db.QueryRowContext(ctx, `SELECT `+usageSummaryColumnsUS+` FROM action_usage_summaries WHERE owner=? AND task_id=? AND machine_id=? AND native_session_id=?`, k.Owner, task, k.Scope, native))
	if errors.Is(err, sql.ErrNoRows) {
		return cache.Snapshot{}, false, nil
	}
	if err != nil {
		return cache.Snapshot{}, false, err
	}
	total, ok := usageSummaryTotalUS(row)
	if !ok {
		return cache.Snapshot{}, false, nil
	}
	var floor uint64
	for _, segment := range row.Segments {
		if segment.Epoch == total.Epoch {
			floor = segment.SettledRevision
			break
		}
	}
	return usageSnapshotUS(row, actionUsageSegmentUS{Segment: total, SettledRevision: floor}), true, nil
}
func (st *usageSettlerUS) PurgeOwner(ctx context.Context, owner string) error {
	if st.store == nil {
		return nil
	}
	return st.store.purgeOwner(ctx, owner)
}

type usageBackendUS struct {
	cache.LedgerBackend
	a *App
}

func (b usageBackendUS) PurgeOwner(ctx context.Context, owner string) error {
	b.a.forgetUsageOwnerUS(owner)
	err := b.LedgerBackend.PurgeOwner(ctx, owner)
	if err != nil && b.a.usageRedis != nil {
		// SQL deletion remains authoritative during Redis outages. These keys hold
		// counters only and retain the documented maximum seven-day TTL.
		b.observeUS("purge", err)
		b.a.noteActionTelemetryFailure(err)
		return nil
	}
	return err
}

// Normal scheduler polling includes its 8x idle backoff and 10% jitter: dirty
// age 50m + at most 8.8m remains below the 60m checkpoint bound. Close has no
// schedule source and therefore flushes ALL recent dirty keys as well.
func (b usageBackendUS) DirtyBefore(ctx context.Context, before time.Time, limit int) ([]cache.LedgerKey, error) {
	if schedule.SourceOf(ctx) == schedule.TaskSource(usageCheckpointNameUS) {
		before = before.Add(-usageCheckpointAgeUS)
	}
	keys, err := b.LedgerBackend.DirtyBefore(ctx, before, limit)
	b.observeUS("flush_read", err)
	if b.a.usageRedis != nil && err == nil {
		if age, e := b.a.usageRedis.OldestDirtyAge(ctx); e == nil {
			infUsageCheckpointLag.WithLabelValues().Set(age.Seconds())
			infLedgerOldest.WithLabelValues("us.usage.checkpoint").Set(age.Seconds())
		}
	}
	return keys, err
}
func (b usageBackendUS) observeUS(op string, err error) {
	if b.a.usageRedis == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
		if errors.Is(err, context.DeadlineExceeded) {
			result = "timeout"
		}
	}
	infUsageRedisOps.WithLabelValues(op, result).Inc()
	value := float64(0)
	if !b.a.usageRedis.Healthy() {
		value = 1
	}
	infUsageRedisBreaker.WithLabelValues().Set(value)
}
func (b usageBackendUS) Apply(ctx context.Context, d cache.Delta) (cache.ApplyResult, error) {
	result, err := b.LedgerBackend.Apply(ctx, d)
	if b.a.usageRedis != nil && err == nil && (result == cache.Duplicate || result == cache.NeedResync) {
		label := "dup"
		if result == cache.NeedResync {
			label = "resync"
		}
		infUsageRedisOps.WithLabelValues("apply", label).Inc()
	} else {
		b.observeUS("apply", err)
	}
	return result, err
}
func (b usageBackendUS) Read(ctx context.Context, k cache.LedgerKey) (cache.Snapshot, bool, error) {
	s, ok, err := b.LedgerBackend.Read(ctx, k)
	b.observeUS("read", err)
	return s, ok, err
}
func (b usageBackendUS) MarkFlushed(ctx context.Context, k cache.LedgerKey, ep string, rev uint64) error {
	err := b.LedgerBackend.MarkFlushed(ctx, k, ep, rev)
	b.observeUS("mark", err)
	return err
}
func (b usageBackendUS) MarkFinal(ctx context.Context, k cache.LedgerKey, ep string, rev uint64) error {
	err := b.LedgerBackend.MarkFinal(ctx, k, ep, rev)
	b.observeUS("mark", err)
	return err
}

func usageReportSegmentUS(v wire.SessionUsageReport) usageagg.Segment {
	return usageagg.Segment{Epoch: v.LedgerEpoch, Revision: v.Revision, Final: v.Final, Coverage: v.Coverage, Tokens: v.Tokens, Messages: v.Messages, EstimatedUSD: v.EstimatedUSD, Models: usageagg.CloneModelTotals(v.Models), FirstAt: v.FirstAt, LastAt: v.LastAt}
}
