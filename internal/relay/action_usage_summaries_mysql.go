package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"
)

// The durable projection and settled baseline share the caller transaction.
type actionUsageSummaryStoreUS struct{ pg *MySQLStore }

const usageSummaryColumnsUS = `owner,task_id,machine_id,native_session_id,session_id,lane_key,agent,segments_json,version,updated_at`

func scanUsageSummaryUS(row interface{ Scan(...any) error }) (actionUsageSummaryUS, error) {
	var s actionUsageSummaryUS
	var raw []byte
	err := row.Scan(&s.Key.Owner, &s.Key.TaskID, &s.Key.MachineID, &s.Key.NativeSessionID, &s.SessionID, &s.LaneKey, &s.Agent, &raw, &s.Version, &s.UpdatedAt)
	if err != nil {
		return s, err
	}
	if len(raw) > 0 && raw[0] == '[' {
		if err = json.Unmarshal(raw, &s.Segments); err != nil {
			return s, err
		}
	} else {
		var doc actionUsageDocumentUS
		if err = json.Unmarshal(raw, &doc); err != nil {
			return s, err
		}
		s.Segments, s.Settled, s.LastSettlement = doc.Segments, doc.Settled, doc.LastSettlement
	}
	if len(s.Segments) > actionUsageEpochsUS {
		return s, errors.New("invalid_usage_segments")
	}
	for i := range s.Segments {
		// 已存的旧桶（DSH 数组、没有厂商的原生值）读出时换成键，换算后同名的桶逐字段相加。
		models, ok := mergeLegacyUsageModelsUS(modelVendor(s.Agent), true, s.Segments[i].Models)
		if !ok {
			return s, errors.New("invalid_usage_segments")
		}
		s.Segments[i].Models = models
		if !validUsageSegmentUS(s.Segments[i]) {
			return s, errors.New("invalid_usage_segments")
		}
	}
	return s, nil
}

func (r *actionUsageSummaryStoreUS) load(ctx context.Context, k actionUsageSummaryKeyUS) (actionUsageSummaryUS, bool, error) {
	s, err := scanUsageSummaryUS(r.pg.db.QueryRowContext(ctx, `SELECT `+usageSummaryColumnsUS+` FROM action_usage_summaries WHERE owner=? AND task_id=? AND machine_id=? AND native_session_id=?`, k.Owner, k.TaskID, k.MachineID, k.NativeSessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

func (r *actionUsageSummaryStoreUS) list(ctx context.Context, owner, task string) ([]actionUsageSummaryUS, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT `+usageSummaryColumnsUS+` FROM action_usage_summaries WHERE owner=? AND task_id=? ORDER BY machine_id,native_session_id`, owner, task)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []actionUsageSummaryUS{}
	for rows.Next() {
		s, err := scanUsageSummaryUS(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// The no-op UPSERT acquires an exclusive lock even for an existing row, then
// SELECT FOR UPDATE protects its per-epoch revision and settlement boundaries.
func (r *actionUsageSummaryStoreUS) lock(ctx context.Context, tx *sql.Tx, seed actionUsageSummaryUS) (actionUsageSummaryUS, error) {
	if !seed.Key.valid() || seed.SessionID == "" || len(seed.SessionID) > 191 || len(seed.LaneKey) > 64 || len(seed.Agent) > 32 {
		return seed, errors.New("invalid_usage_summary_key")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO action_usage_summaries (owner,task_id,machine_id,native_session_id,session_id,lane_key,agent,segments_json,coverage,final,version,updated_at) VALUES (?,?,?,?,?,?,?,'[]','partial',0,0,?) ON DUPLICATE KEY UPDATE version=version`, seed.Key.Owner, seed.Key.TaskID, seed.Key.MachineID, seed.Key.NativeSessionID, seed.SessionID, seed.LaneKey, seed.Agent, time.Now().UTC())
	if err != nil {
		return seed, err
	}
	old, err := scanUsageSummaryUS(tx.QueryRowContext(ctx, `SELECT `+usageSummaryColumnsUS+` FROM action_usage_summaries WHERE task_id=? AND machine_id=? AND native_session_id=? FOR UPDATE`, seed.Key.TaskID, seed.Key.MachineID, seed.Key.NativeSessionID))
	if err != nil {
		return seed, err
	}
	if old.Key.Owner != seed.Key.Owner {
		return seed, errors.New("usage_summary_owner_conflict")
	}
	return old, nil
}

func (r *actionUsageSummaryStoreUS) persistCAS(ctx context.Context, tx *sql.Tx, old, next actionUsageSummaryUS, reopen bool) (bool, error) {
	if old.Key != next.Key || old.Version >= math.MaxInt64 {
		return false, errors.New("invalid_usage_summary_cas")
	}
	total, ok := usageSummaryTotalUS(next)
	if !ok {
		return false, errors.New("empty_usage_summary")
	}
	raw, err := json.Marshal(actionUsageDocumentUS{Segments: next.Segments, Settled: next.Settled, LastSettlement: next.LastSettlement})
	if err != nil {
		return false, err
	}
	var usd any
	if total.EstimatedUSD != nil {
		usd = int64(math.Round(*total.EstimatedUSD * 1e6))
	}
	// final=0 is the write fence. Reopening is allowed only after the locked
	// per-epoch comparison above proved an unsettled, strictly newer revision.
	result, err := tx.ExecContext(ctx, `UPDATE action_usage_summaries SET session_id=?,lane_key=?,agent=?,segments_json=?,input_tokens=?,output_tokens=?,cache_read_tokens=?,cache_write_tokens=?,estimated_usd_micros=?,coverage=?,final=?,version=version+1,updated_at=? WHERE owner=? AND task_id=? AND machine_id=? AND native_session_id=? AND version=? AND (final=0 OR ?)`, next.SessionID, next.LaneKey, next.Agent, raw, total.Tokens.Input, total.Tokens.Output, total.Tokens.CacheRead, total.Tokens.CacheWrite, usd, total.Coverage, total.Final, time.Now().UTC(), old.Key.Owner, old.Key.TaskID, old.Key.MachineID, old.Key.NativeSessionID, old.Version, reopen)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *actionUsageSummaryStoreUS) apply(ctx context.Context, tx *sql.Tx, seed actionUsageSummaryUS, segment actionUsageSegmentUS, final bool) (bool, error) {
	if !validUsageSegmentUS(segment) {
		return false, errors.New("invalid_usage_summary")
	}
	old, err := r.lock(ctx, tx, seed)
	if err != nil {
		return false, err
	}
	next, changed, err := mergeUsageSummaryUS(old, segment, final)
	if err != nil {
		return false, err
	}
	if !changed {
		previous, _ := usageSummaryTotalUS(old)
		if final && previous.Final && previous.Epoch == segment.Epoch {
			return r.persistCAS(ctx, tx, old, old, false)
		}
		return false, nil
	}
	next.SessionID, next.LaneKey, next.Agent = seed.SessionID, seed.LaneKey, seed.Agent
	// mergeUsageSummaryUS rejected any already settled final and stale
	// checkpoint; a change on an old final can therefore reopen it safely.
	previous, _ := usageSummaryTotalUS(old)
	return r.persistCAS(ctx, tx, old, next, previous.Final)
}

func (r *actionUsageSummaryStoreUS) checkpoint(ctx context.Context, seed actionUsageSummaryUS, segment actionUsageSegmentUS) (bool, error) {
	// The lock lives on the same connection through Commit. A busy executor
	// returns an error so Ledger leaves dirty intact rather than marking an
	// unpersisted snapshot flushed.
	conn, err := r.pg.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	var locked sql.NullInt64
	if err = conn.QueryRowContext(ctx, `SELECT GET_LOCK('kite_usage_flush',0)`).Scan(&locked); err != nil {
		return false, err
	}
	if !locked.Valid || locked.Int64 != 1 {
		return false, errors.New("usage_checkpoint_executor_busy")
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var released sql.NullInt64
		_ = conn.QueryRowContext(release, `SELECT RELEASE_LOCK('kite_usage_flush')`).Scan(&released)
	}()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	written, err := r.apply(ctx, tx, seed, segment, false)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return written, nil
}

func (r *actionUsageSummaryStoreUS) final(ctx context.Context, tx *sql.Tx, seed actionUsageSummaryUS, segment actionUsageSegmentUS) (bool, error) {
	if tx == nil {
		return false, errors.New("usage_final_requires_transaction")
	}
	return r.apply(ctx, tx, seed, segment, true)
}

func (r *actionUsageSummaryStoreUS) purgeOwner(ctx context.Context, owner string) error {
	_, err := r.pg.db.ExecContext(ctx, `DELETE FROM action_usage_summaries WHERE owner=?`, owner)
	return err
}

// usageRetentionCandidatesUS inventories facts, not action state. Action state
// comes through TaskEntity so US never bypasses the Cached task entity.
func (r *actionUsageSummaryStoreUS) usageRetentionCandidatesUS(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT owner,task_id FROM action_usage_summaries UNION SELECT owner,task_id FROM agent_task_work_records WHERE kind='usage'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	owners := map[string]map[string]bool{}
	for rows.Next() {
		var owner, task string
		if err := rows.Scan(&owner, &task); err != nil {
			return nil, err
		}
		if owners[owner] == nil {
			owners[owner] = map[string]bool{}
		}
		owners[owner][task] = true
	}
	return owners, rows.Err()
}
func (a *App) usageRetentionProbeUS(ctx context.Context) (bool, error) {
	if a.usageSettler.store == nil {
		return false, nil
	}
	var found bool
	err := a.usageSettler.store.pg.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM action_usage_summaries LIMIT 1) OR EXISTS(SELECT 1 FROM agent_task_work_records WHERE kind='usage' LIMIT 1)`).Scan(&found)
	return found, err
}
func (a *App) pruneUsageUS(ctx context.Context, now time.Time) (int64, error) {
	if a.usageSettler.store == nil {
		return 0, nil
	}
	r := a.usageSettler.store
	candidates, err := r.usageRetentionCandidatesUS(ctx)
	if err != nil {
		return 0, err
	}
	owners := make([]string, 0, len(candidates))
	for owner := range candidates {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	cutoff := now.Add(-90 * 24 * time.Hour)
	var deleted int64

	for _, owner := range owners {
		ids := make([]string, 0, len(candidates[owner]))
		for id := range candidates[owner] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			// ListTasksPage deliberately hides soft-deleted actions. Entity.Get is
			// required here so their usage facts still obey the same retention clock.
			task, found, err := a.TaskEntity().Get(ctx, id)
			if err != nil {
				return deleted, err
			}
			if !found || task.Owner != owner || task.EndedAt == nil || !task.EndedAt.Before(cutoff) {
				continue
			}
			for _, query := range []string{`DELETE FROM action_usage_summaries WHERE owner=? AND task_id=? LIMIT 500`, `DELETE FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind='usage' LIMIT 500`} {
				result, err := r.pg.db.ExecContext(ctx, query, owner, id)
				if err != nil {
					return deleted, err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return deleted, err
				}
				deleted += n
			}
			if deleted >= 10000 {
				return deleted, nil
			}
		}
	}
	return deleted, nil
}
