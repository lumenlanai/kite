package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

func (s *memActionDossierStore) rawUpdateTelemetryCA2(_ context.Context, in ActionTelemetryWrite) (ActionWorkRecord, int, error) {
	reservedCount := 0
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]ActionWorkRecord{}
	}
	key := in.TaskID + "\x00" + in.Kind + "\x00" + in.ID
	old, found := s.records[key]
	if found && old.Owner != in.Owner {
		return ActionWorkRecord{}, 0, errActionNotFound
	}
	if !found {
		n := 0
		for _, r := range s.records {
			if r.Owner == in.Owner && r.TaskID == in.TaskID && r.Kind == in.Kind {
				n++
			}
		}
		if n >= actionTelemetryRowsMax {
			return ActionWorkRecord{}, 0, errDossierFull
		}
		reservedCount = n + 1
	}
	next, err := nextTelemetryRecord(in, old)
	if err != nil {
		return next, 0, err
	}
	if found && telemetryDataEqual(old.Data, next.Data) {
		return cloneWorkRecord(old), 0, nil
	}
	s.records[key] = cloneWorkRecord(next)
	return next, reservedCount, nil
}
func (s *mysqlActionDossierStore) rawUpdateTelemetryCA2(ctx context.Context, in ActionTelemetryWrite) (ActionWorkRecord, int, error) {
	if _, err := nextTelemetryRecord(in, ActionWorkRecord{}); err != nil {
		return ActionWorkRecord{}, 0, err
	}
	if err := s.ensureTelemetryBudgetCA2(ctx, in); err != nil {
		return ActionWorkRecord{}, 0, err
	}
	reservedCount := 0

	// Only the aggregate row is locked for normal updates. First insertion uses
	// a separate bounded-capacity row, never agent_tasks or action write keys.
	tx, err := s.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return ActionWorkRecord{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	old, err := scanWorkRecord(tx.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=? FOR UPDATE`, in.Owner, in.TaskID, in.Kind, in.ID))
	if errors.Is(err, sql.ErrNoRows) {
		if reservedCount, err = s.reserveTelemetryRowCA2(ctx, tx, in); err != nil {
			return old, 0, err
		}
		// A competing first insert may have committed while the budget was locked.
		old, err = scanWorkRecord(tx.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=? FOR UPDATE`, in.Owner, in.TaskID, in.Kind, in.ID))
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return old, 0, err
	}
	next, err := nextTelemetryRecord(in, old)
	if err != nil {
		return next, 0, err
	}
	if old.Version > 0 && telemetryDataEqual(old.Data, next.Data) {
		return old, 0, tx.Commit()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_task_work_records (`+actionWorkRecordColumns+`) VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE version=VALUES(version),data_json=VALUES(data_json),updated_at=VALUES(updated_at)`, next.Owner, next.TaskID, next.Kind, next.ID, next.Version, string(next.Data), next.CreatedAt, next.UpdatedAt)
	if err != nil {
		return next, 0, err
	}
	return next, reservedCount, tx.Commit()
}
func (s *mysqlActionDossierStore) reserveTelemetryRowCA2(ctx context.Context, tx *sql.Tx, in ActionTelemetryWrite) (int, error) {
	if !validTelemetryKindCA2(in.Kind) {
		return 0, errInvalidArguments
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT data_json FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind='telemetry_budget' AND id='capacity' FOR UPDATE`, in.Owner, in.TaskID).Scan(&raw); err != nil {
		return 0, err
	}
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=?`, in.Owner, in.TaskID, in.Kind, in.ID).Scan(&existing); err != nil {
		return 0, err
	}
	if existing > 0 {
		return 0, nil
	}
	counts := map[string]int{}
	if err := json.Unmarshal(raw, &counts); err != nil {
		return 0, err
	}
	// Persisted rows remain the capacity authority across processes and restart.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=?`, in.Owner, in.TaskID, in.Kind).Scan(&count); err != nil {
		return 0, err
	}
	if count >= actionTelemetryRowsMax {
		return 0, errDossierFull
	}
	return count + 1, nil
}

const telemetryBudgetThresholdCA2 = 16

type ca2TelemetryKey struct{ Owner, TaskID, Kind string }
type ca2TelemetryBinding struct {
	budgetMu sync.Mutex
	budget   *cache.Runtime[ca2TelemetryKey, int]
}

func validTelemetryKindCA2(kind string) bool { return kind == "usage" || kind == "session_start" }
func (b *ca2TelemetryBinding) noteTelemetryBudgetCA2(in ActionTelemetryWrite, count int) {
	if b.budget == nil || count <= 0 {
		return
	}
	b.budgetMu.Lock()
	defer b.budgetMu.Unlock()
	key := ca2TelemetryKey{in.Owner, in.TaskID, in.Kind}
	old, found := b.budget.Get(key)
	if !found {
		zap.L().Warn("telemetry budget projection unavailable")
		return
	}
	if count > old {
		b.budget.Set(key, count)
	}
}
func (s *memActionDossierStore) updateTelemetryCA2(ctx context.Context, in ActionTelemetryWrite) (ActionWorkRecord, error) {
	row, count, err := s.rawUpdateTelemetryCA2(ctx, in)
	if err == nil {
		s.noteTelemetryBudgetCA2(in, count)
	}
	return row, err
}
func (s *mysqlActionDossierStore) updateTelemetryCA2(ctx context.Context, in ActionTelemetryWrite) (ActionWorkRecord, error) {
	row, count, err := s.rawUpdateTelemetryCA2(ctx, in)
	if err == nil {
		s.noteTelemetryBudgetCA2(in, count)
	}
	return row, err
}
func (s *mysqlActionDossierStore) ensureTelemetryBudgetCA2(ctx context.Context, in ActionTelemetryWrite) error {
	var one int
	err := s.pg.db.QueryRowContext(ctx, `SELECT 1 FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind='telemetry_budget' AND id='capacity'`, in.Owner, in.TaskID).Scan(&one)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Initialize the lock row outside the fact transaction, avoiding shared-lock
	// upgrades between concurrent first inserts. This never advances a counter.
	_, err = s.pg.db.ExecContext(ctx, `INSERT IGNORE INTO agent_task_work_records (`+actionWorkRecordColumns+`) VALUES (?,?,'telemetry_budget','capacity',1,'{}',?,?)`, in.Owner, in.TaskID, in.Now.UTC(), in.Now.UTC())
	return err
}
func (s *mysqlActionDossierStore) loadTelemetryBudgetCA2(ctx context.Context, k ca2TelemetryKey) (int, bool, error) {
	var raw []byte
	err := s.pg.db.QueryRowContext(ctx, `SELECT data_json FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind='telemetry_budget' AND id='capacity'`, k.Owner, k.TaskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	counts := map[string]int{}
	err = json.Unmarshal(raw, &counts)
	return counts[k.Kind], err == nil, err
}
func (s *memActionDossierStore) loadTelemetryBudgetCA2(_ context.Context, k ca2TelemetryKey) (int, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found := s.records[k.TaskID+"\x00telemetry_budget\x00capacity"]
	if !found || r.Owner != k.Owner {
		return 0, true, nil
	}
	counts := map[string]int{}
	err := json.Unmarshal(r.Data, &counts)
	return counts[k.Kind], err == nil, err
}
func (s *mysqlActionDossierStore) flushTelemetryBudgetCA2(ctx context.Context, k ca2TelemetryKey, count int) error {
	if !validTelemetryKindCA2(k.Kind) {
		return errInvalidArguments
	}
	raw, err := json.Marshal(map[string]int{k.Kind: count})
	if err != nil {
		return err
	}
	path := "$." + k.Kind
	_, err = s.pg.db.ExecContext(ctx, `INSERT INTO agent_task_work_records (`+actionWorkRecordColumns+`) VALUES (?,?,'telemetry_budget','capacity',1,?,NOW(6),NOW(6)) ON DUPLICATE KEY UPDATE data_json=JSON_SET(data_json,?,GREATEST(COALESCE(CAST(JSON_UNQUOTE(JSON_EXTRACT(data_json,?)) AS UNSIGNED),0),?)),updated_at=NOW(6)`, k.Owner, k.TaskID, string(raw), path, path, count)
	return err
}
func (s *memActionDossierStore) flushTelemetryBudgetCA2(_ context.Context, k ca2TelemetryKey, count int) error {
	if !validTelemetryKindCA2(k.Kind) {
		return errInvalidArguments
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]ActionWorkRecord{}
	}
	key := k.TaskID + "\x00telemetry_budget\x00capacity"
	r, found := s.records[key]
	counts := map[string]int{}
	if found {
		if err := json.Unmarshal(r.Data, &counts); err != nil {
			return err
		}
	}
	if count > counts[k.Kind] {
		counts[k.Kind] = count
	}
	raw, err := json.Marshal(counts)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if !found {
		r = ActionWorkRecord{Owner: k.Owner, TaskID: k.TaskID, Kind: "telemetry_budget", ID: "capacity", Version: 1, CreatedAt: now}
	}
	r.Data, r.UpdatedAt = raw, now
	s.records[key] = r
	return nil
}
func (a *App) bindTelemetryBudgetCA2(scheduler *schedule.Scheduler) error {
	return a.bindTelemetryRegistryCA2(a.cache, scheduler)
}
func (a *App) bindTelemetryRegistryCA2(registry *cache.Registry, scheduler *schedule.Scheduler) error {
	var binding *ca2TelemetryBinding
	var load func(context.Context, ca2TelemetryKey) (int, bool, error)
	var flush func(context.Context, ca2TelemetryKey, int) error
	switch s := a.dossier.(type) {
	case *memActionDossierStore:
		binding = &s.ca2TelemetryBinding
		load = s.loadTelemetryBudgetCA2
		flush = s.flushTelemetryBudgetCA2
	case *mysqlActionDossierStore:
		binding = &s.ca2TelemetryBinding
		load = s.loadTelemetryBudgetCA2
		flush = s.flushTelemetryBudgetCA2
	default:
		return nil
	}
	runtime, err := cache.NewRuntime(registry, scheduler, cache.RuntimeSpec[ca2TelemetryKey, int]{
		Name: "ca2.telemetry.budget", Table: "agent_task_work_records", Column: "telemetry_budget", Every: time.Minute,
		Owner:    func(k ca2TelemetryKey) string { return k.Owner },
		Changed:  func(old, next int) bool { return old/telemetryBudgetThresholdCA2 != next/telemetryBudgetThresholdCA2 },
		LossNote: "Unflushed telemetry budget projections may be lost on abrupt exit; persisted fact counts under the budget row lock remain the capacity authority.", Load: load,
		Flush: func(ctx context.Context, batch map[ca2TelemetryKey]int) error {
			for k, count := range batch {
				work, done, err := a.operationHooks().Admit(ctx, k.Owner)
				if errors.Is(err, ErrWebTokenInvalid) {
					continue
				}
				if err != nil {
					return err
				}
				err = flush(work, k, count)
				done()
				if err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err == nil {
		binding.budget = runtime
	}
	return err
}
