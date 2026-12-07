package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

// No App or worker is constructed by the offline job. A deployment operator
// chooses when to run it after the new-session writer is deployed.
type lightActionJob struct {
	db    *sql.DB
	audit func(AuditEntry) error
	// Probe is supplied by the production readback runner: open /actions?session=,
	// read a running terminal and preflight native reopen for an ended session.
	// nil is explicitly pending, never a successful production verification.
	probe      func(context.Context, Session) error
	afterBatch func() error
	// afterInventoryLock is only assigned by tests, like afterBatch.
	afterInventoryLock func() error
	batchSize          int
	// lockConn is the connection id holding the job's GET_LOCK; every batch
	// checks the lock is still its own, so a dropped idle connection (proxy,
	// wait_timeout) stops the job instead of letting a second one in.
	lockConn int64
}
type lightActionCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail any    `json:"detail,omitempty"`
}
type lightActionReadback struct {
	Changed    int                `json:"changed"`
	Checks     []lightActionCheck `json:"checks"`
	Unresolved []string           `json:"unresolved"`
	Samples    []Session          `json:"samples"`
	Complete   bool               `json:"complete"`
}
type lightJobBaseline struct {
	RunID    int64             `json:"runId"`
	Sessions map[string]string `json:"sessions"`
}

func (j *lightActionJob) lock(ctx context.Context) (func(), error) {
	conn, err := j.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var acquired sql.NullInt64
	if err = conn.QueryRowContext(ctx, `SELECT GET_LOCK('kite-light-action-migration',0)`).Scan(&acquired); err != nil || !acquired.Valid || acquired.Int64 != 1 {
		conn.Close()
		if err == nil {
			err = errors.New("light_action_job_busy")
		}
		return nil, err
	}
	if err = conn.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&j.lockConn); err != nil {
		conn.Close()
		return nil, err
	}
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(cleanup, `DO RELEASE_LOCK('kite-light-action-migration')`)
		conn.Close()
		j.lockConn = 0
	}, nil
}

var errLightJobLockLost = errors.New("light_action_job_lock_lost")

// holdsLock reports whether this job's GET_LOCK is still held by its own
// connection. A job without a lock (tests driving batch directly) has nothing
// to lose.
func (j *lightActionJob) holdsLock(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	if j.lockConn == 0 {
		return nil
	}
	var holder sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT IS_USED_LOCK('kite-light-action-migration')`).Scan(&holder); err != nil {
		return err
	}
	if !holder.Valid || holder.Int64 != j.lockConn {
		return errLightJobLockLost
	}
	return nil
}
func (j *lightActionJob) record(ctx context.Context, kind string, value any) error {
	raw, err := lightActionEvidenceJSON(value)
	if err != nil {
		return err
	}
	if _, err = j.db.ExecContext(ctx, `INSERT INTO light_action_migration_log (kind,payload,created_at) VALUES (?,?,UTC_TIMESTAMP(6))`, kind, raw); err != nil {
		return err
	}
	return j.auditRecord(kind, value, raw)
}
func (j *lightActionJob) auditRecord(kind string, value any, raw []byte) error {
	if j.audit == nil {
		return errors.New("light_action_audit_required")
	}
	sum := sha256.Sum256(raw)
	detail := map[string]any{"kind": kind, "sha256": hex.EncodeToString(sum[:])}
	if r, ok := value.(lightActionReadback); ok {
		statuses := map[string]string{}
		for _, check := range r.Checks {
			statuses[check.Name] = check.Status
		}
		detail["checks"] = statuses
		detail["changed"] = r.Changed
		detail["unresolvedCount"] = len(r.Unresolved)
		detail["sampleCount"] = len(r.Samples)
		detail["complete"] = r.Complete
	}
	summary, _ := json.Marshal(detail)
	return j.audit(AuditEntry{Kind: AuditTaskDossier, Actor: "system", Result: "ok", Target: "light-actions:" + kind + ":" + hex.EncodeToString(sum[:]), Detail: "light_actions " + string(summary)})
}
func (j *lightActionJob) scanSessions(ctx context.Context, visit func(Session) error) error {
	after := ""
	for {
		rows, err := j.db.QueryContext(ctx, `SELECT id,machine_id,agent,vendor,kind,title,started_by,task_id,task_role,started_at,updated_at,ended_at,running FROM sessions WHERE id>? ORDER BY id LIMIT 500`, after)
		if err != nil {
			return err
		}
		page := []Session{}
		for rows.Next() {
			var s Session
			if err = rows.Scan(&s.ID, &s.MachineID, &s.Agent, &s.Vendor, &s.Kind, &s.Title, &s.StartedBy, &s.TaskID, &s.TaskRole, &s.StartedAt, &s.UpdatedAt, &s.EndedAt, &s.Running); err != nil {
				rows.Close()
				return err
			}
			page = append(page, s)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, s := range page {
			if err := visit(s); err != nil {
				return err
			}
			after = s.ID
		}
		if len(page) < 500 {
			return nil
		}
	}
}
func (j *lightActionJob) inventory(ctx context.Context) error {
	cohort := map[string]string{}
	err := j.scanSessions(ctx, func(s Session) error {
		owner, err := lightActionHistoricalOwner(ctx, j.db, s)
		if err != nil {
			return err
		}
		cohort[s.ID] = owner
		if s.TaskID != "" {
			return nil
		}
		// Re-inventory is safe after a crash: applied rows stay applied. Newly
		// resolvable owners are retried even if earlier than the last checkpoint.
		_, err = j.db.ExecContext(ctx, `INSERT INTO light_action_migration_rows (session_id,owner,task_id,previous_role,migrated_at) VALUES (?,?,?,?,UTC_TIMESTAMP(6)) ON DUPLICATE KEY UPDATE owner=IF(applied=0,VALUES(owner),owner)`, s.ID, owner, sessionLightActionID(s.ID, true), s.TaskRole)
		return err
	})
	if err != nil {
		return err
	}
	// Scan outside the short write transaction. Private state is decided only
	// from the locked row, then the job lock is checked, in that order. A second
	// job cannot complete between this read and the cohort write, even if the
	// independent GET_LOCK connection drops after holdsLock succeeds.
	tx, e := j.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback() }()
	var baseline sql.NullString
	var completed bool
	if e = tx.QueryRowContext(ctx, `SELECT baseline_json,completed FROM light_action_migration WHERE id=1 FOR UPDATE`).Scan(&baseline, &completed); e != nil {
		return e
	}
	if e = j.holdsLock(ctx, tx); e != nil {
		return e
	}
	if j.afterInventoryLock != nil {
		if e = j.afterInventoryLock(); e != nil {
			return e
		}
	}
	// Finished migrations verify against the ledger; never store account ids.
	if !baseline.Valid && !completed {
		res, e := tx.ExecContext(ctx, `INSERT INTO light_action_migration_log (kind,payload,created_at) VALUES ('backfill_start','{}',UTC_TIMESTAMP(6))`)
		var epoch int64
		if e == nil {
			epoch, e = res.LastInsertId()
		}
		if e != nil {
			return e
		}
		raw, _ := json.Marshal(lightJobBaseline{RunID: epoch, Sessions: cohort})
		if _, e = tx.ExecContext(ctx, `UPDATE light_action_migration SET baseline_json=?,updated_at=UTC_TIMESTAMP(6) WHERE id=1 AND baseline_json IS NULL`, raw); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (j *lightActionJob) run(ctx context.Context) (lightActionReadback, error) {
	release, err := j.lock(ctx)
	if err != nil {
		return lightActionReadback{}, err
	}
	defer release()
	// Residue from before this rule (or from a pass killed mid-way) is cleared
	// once, up front; this pass then writes none.
	if err := j.clearCompletedPrivateState(ctx); err != nil {
		return lightActionReadback{}, err
	}
	return j.runLocked(ctx)
}

// clearCompletedPrivateState drops the stored cohort and the last owner when the
// migration is finished; before that they are the resume state and stay. It only
// ever clears: the completion flag and its readback are not touched.
func (j *lightActionJob) clearCompletedPrivateState(ctx context.Context) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var row int
	if err = tx.QueryRowContext(ctx, `SELECT id FROM light_action_migration WHERE id=1 FOR UPDATE`).Scan(&row); err != nil {
		return err
	}
	if err = j.holdsLock(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE light_action_migration SET baseline_json=NULL,last_owner='',updated_at=UTC_TIMESTAMP(6) WHERE id=1 AND completed=1 AND (baseline_json IS NOT NULL OR last_owner<>'')`); err != nil {
		return err
	}
	return tx.Commit()
}

func (j *lightActionJob) runLocked(ctx context.Context) (lightActionReadback, error) {
	if err := j.inventory(ctx); err != nil {
		return lightActionReadback{}, err
	}
	changed := 0
	for {
		n, remaining, err := j.batch(ctx)
		changed += n
		if err != nil {
			return lightActionReadback{Changed: changed}, err
		}
		if !remaining {
			break
		}
		if j.afterBatch != nil {
			if err := j.afterBatch(); err != nil {
				return lightActionReadback{Changed: changed}, err
			}
		}
	}
	result, err := j.verify(ctx)
	result.Changed = changed
	if err != nil {
		return result, err
	}
	// Both the audit chain and the durable run record must be written before the
	// completion flag can enable the Start invariant in a running relay.
	if err := j.record(ctx, "readback", result); err != nil {
		return result, err
	}
	if result.Complete {
		err = j.commitCompletion(ctx, result)
	}
	return result, err
}

// commitCompletion is the single write of the completion state, shared by the
// backfill run and the explicit finalize. Two rules live in one statement:
//   - private state (the stored cohort and the last owner, both carrying account
//     ids) is cleared whenever the evidence is complete OR the migration is
//     already finished (backfill passes no longer write it once finished; this
//     also clears older residue on finalize);
//   - the completion flag and its readback only ever go up: a finished migration
//     keeps its readback, and a later failing or stale attempt lowers nothing
//     (the attempt stays in the append-only run record).
//
// completed is assigned last: MySQL evaluates SET assignments left to right and
// the earlier ones must see the value the row had before this statement.
// The transaction takes the row first and then checks the job's GET_LOCK is
// still its own, so a rollback that slipped in after a lost lock cannot be
// followed by a stale job writing the flag back.
func (j *lightActionJob) commitCompletion(ctx context.Context, result lightActionReadback) error {
	raw, _ := json.Marshal(result)
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var row int
	if err = tx.QueryRowContext(ctx, `SELECT id FROM light_action_migration WHERE id=1 FOR UPDATE`).Scan(&row); err != nil {
		return err
	}
	if err = j.holdsLock(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE light_action_migration SET baseline_json=IF(? OR completed,NULL,baseline_json),last_owner=IF(? OR completed,'',last_owner),readback_json=IF(completed,readback_json,?),completed=GREATEST(completed,?),updated_at=UTC_TIMESTAMP(6) WHERE id=1`, result.Complete, result.Complete, raw, result.Complete); err != nil {
		return err
	}
	return tx.Commit()
}
func (j *lightActionJob) batch(ctx context.Context) (int, bool, error) { return j.batchCA2(ctx) }

func (j *lightActionJob) rawBatchCA2(ctx context.Context) (int, bool, error) {
	size := j.batchSize
	if size < 1 || size > 500 {
		size = 500
	}
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := j.holdsLock(ctx, tx); err != nil {
		return 0, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT session_id,owner,task_id FROM light_action_migration_rows WHERE applied=0 AND owner<>'' ORDER BY owner,session_id LIMIT ? FOR UPDATE`, size)
	if err != nil {
		return 0, false, err
	}
	type candidate struct{ id, owner, task string }
	batch := []candidate{}
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.owner, &c.task); err != nil {
			rows.Close()
			return 0, false, err
		}
		batch = append(batch, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, err
	}
	changed := 0
	for _, c := range batch {
		var s Session
		err = tx.QueryRowContext(ctx, `SELECT id,machine_id,started_by,title,task_id,task_role,started_at,updated_at,ended_at,dispatched_by_session,dispatched_by_credential FROM sessions WHERE id=? FOR UPDATE`, c.id).Scan(&s.ID, &s.MachineID, &s.StartedBy, &s.Title, &s.TaskID, &s.TaskRole, &s.StartedAt, &s.UpdatedAt, &s.EndedAt, &s.DispatchedBySession, &s.DispatchedByCredential)
		state := 2 // Deleted or already assigned elsewhere: the CAS cannot take it.
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		if err == nil && s.TaskID == "" {
			currentOwner, e := lightActionHistoricalOwner(ctx, j.db, s)
			if e != nil {
				return 0, false, e
			}
			if currentOwner != c.owner {
				if _, e := tx.ExecContext(ctx, `UPDATE light_action_migration_rows SET owner=? WHERE session_id=?`, currentOwner, c.id); e != nil {
					return 0, false, e
				}
				continue
			}
			t := AgentTask{ID: c.task, Owner: c.owner, Title: taskTitleFrom(s.Title), MainSessionID: s.ID, CreatedAt: s.StartedAt, UpdatedAt: s.UpdatedAt, EndedAt: s.EndedAt, Origin: "migrated"}
			if s.EndedAt != nil {
				t.EndReason = taskEndSessionsEnded
			}
			if err := insertLightAction(ctx, tx, t); err != nil {
				return 0, false, err
			}
			if err := insertLightActionDispatcher(ctx, tx, t, s); err != nil {
				return 0, false, err
			}
			res, err := tx.ExecContext(ctx, `UPDATE sessions SET task_id=?,task_role='main' WHERE id=? AND task_id=''`, t.ID, s.ID)
			if err != nil {
				return 0, false, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return 0, false, err
			}
			if n != 1 {
				return 0, false, errors.New("light_action_cas_failed")
			}
			changed++
			state = 1
		}
		if _, err = tx.ExecContext(ctx, `UPDATE light_action_migration_rows SET applied=?,migrated_at=UTC_TIMESTAMP(6) WHERE session_id=?`, state, c.id); err != nil {
			return 0, false, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE light_action_migration SET last_owner=IF(completed,last_owner,?),last_session_id=IF(completed,last_session_id,?),updated_at=UTC_TIMESTAMP(6) WHERE id=1`, c.owner, c.id); err != nil {
			return 0, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return changed, len(batch) > 0, nil
}

var errLightBackfillRequired = errors.New("light_action_backfill_required")

// verifyBaseline reads the cohort verification compares against, never writing.
// While the migration is unfinished that is the inventory stored by backfill.
// After completion the stored cohort is gone and no pass writes it again
// (finalize clears it, older residue is cleared once at the start of a rerun),
// so the ledger (one row per session that had no action at inventory time)
// stands in for it. A job that
// was never run, or was rolled back, has neither and must be backfilled first.
func (j *lightActionJob) verifyBaseline(ctx context.Context) (lightJobBaseline, error) {
	var raw []byte
	var completed bool
	if err := j.db.QueryRowContext(ctx, `SELECT baseline_json,completed FROM light_action_migration WHERE id=1`).Scan(&raw, &completed); err != nil {
		return lightJobBaseline{}, err
	}
	if raw != nil {
		baseline := lightJobBaseline{}
		return baseline, json.Unmarshal(raw, &baseline)
	}
	if !completed {
		return lightJobBaseline{}, errLightBackfillRequired
	}
	baseline := lightJobBaseline{Sessions: map[string]string{}}
	if err := j.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM light_action_migration_log WHERE kind='backfill_start'`).Scan(&baseline.RunID); err != nil {
		return baseline, err
	}
	rows, err := j.db.QueryContext(ctx, `SELECT session_id,owner FROM light_action_migration_rows`)
	if err != nil {
		return baseline, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, owner string
		if err := rows.Scan(&id, &owner); err != nil {
			return baseline, err
		}
		baseline.Sessions[id] = owner
	}
	return baseline, rows.Err()
}
func (j *lightActionJob) verify(ctx context.Context) (lightActionReadback, error) {
	result := lightActionReadback{Checks: []lightActionCheck{}, Unresolved: []string{}, Samples: []Session{}}
	baseline, err := j.verifyBaseline(ctx)
	if err != nil {
		return result, err
	}
	before, counts := map[string]int{}, map[string]int{}
	present := map[string]bool{}
	added := 0
	missing := 0
	buckets := map[string][]Session{}
	err = j.scanSessions(ctx, func(s Session) error {
		owner, err := lightActionHistoricalOwner(ctx, j.db, s)
		if err != nil {
			return err
		}
		if original, tracked := baseline.Sessions[s.ID]; tracked {
			// Resolve previously unknown historical owners on retry; an assigned
			// action remains authoritative after machine grants change.
			if original == "" {
				original = owner
			}
			before[original]++
			counts[owner]++
			present[s.ID] = true
		} else {
			added++
		}
		if owner == "" && s.TaskID == "" {
			result.Unresolved = append(result.Unresolved, s.ID)
		}
		if s.TaskID == "" {
			missing++
		}
		state := "suspended"
		if s.Running {
			state = "running"
		}
		if s.EndedAt != nil {
			state = "ended"
		}
		key := state + ":" + s.Agent + ":" + s.Kind
		if len(buckets[key]) < 50 {
			buckets[key] = append(buckets[key], s)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	deleted := []string{}
	for id := range baseline.Sessions {
		if !present[id] {
			deleted = append(deleted, id)
		}
	}
	sort.Strings(deleted)
	status := "passed"
	if !equalLightCounts(before, counts) {
		status = "failed"
	}
	result.Checks = append(result.Checks, lightActionCheck{Name: "session_counts_by_owner", Status: status, Detail: map[string]any{"before": hashedLightCounts(before), "after": hashedLightCounts(counts), "deletedSinceInventory": deleted, "newSinceInventory": added}})
	status = "passed"
	if missing > 0 || len(result.Unresolved) > 0 {
		status = "failed"
	}
	result.Checks = append(result.Checks, lightActionCheck{Name: "no_unassigned_sessions_including_shell", Status: status, Detail: map[string]any{"missing": missing, "unresolvedOwners": result.Unresolved}})
	var invalid int
	if invalid, err = lightJobCountCA2(ctx, j.db, `SELECT COUNT(*) FROM agent_tasks t WHERE origin='migrated' AND codename='' AND EXISTS(SELECT 1 FROM sessions live WHERE live.task_id=t.id) AND ( (SELECT COUNT(*) FROM sessions s WHERE s.task_id=t.id)<>1 OR NOT EXISTS(SELECT 1 FROM sessions s WHERE s.task_id=t.id AND s.id=t.main_session_id AND s.task_role='main'))`); err != nil {
		return result, err
	}
	status = "passed"
	if invalid > 0 {
		status = "failed"
	}
	result.Checks = append(result.Checks, lightActionCheck{Name: "migrated_main_is_only_session", Status: status, Detail: invalid})
	// Round-robin stratified sample: ended/suspended/running and all vendors/shell
	// are represented before additional rows from any one bucket are selected.
	keys := []string{}
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for round := 0; len(result.Samples) < 50; round++ {
		added := false
		for _, key := range keys {
			if round < len(buckets[key]) && len(result.Samples) < 50 {
				result.Samples = append(result.Samples, buckets[key][round])
				added = true
			}
		}
		if !added {
			break
		}
	}
	status = "pending_production_probe"
	failures := []string{}
	if j.probe != nil {
		status = "passed"
		for _, s := range result.Samples {
			if err := j.probe(ctx, s); err != nil {
				status = "failed"
				failures = append(failures, s.ID+":"+err.Error())
			}
		}
	}
	result.Checks = append(result.Checks, lightActionCheck{Name: "actions_route_screen_and_reopen_sample", Status: status, Detail: failures})
	result.Complete = true
	for _, c := range result.Checks {
		if c.Status != "passed" {
			result.Complete = false
		}
	}
	return result, nil
}

// The unfinished baseline is private resumable state. Durable evidence and
// operator output retain only one-way account hashes, never account IDs.
func hashedLightCounts(counts map[string]int) map[string]int {
	out := make(map[string]int, len(counts))
	for owner, n := range counts {
		sum := sha256.Sum256([]byte(owner))
		out[hex.EncodeToString(sum[:])] = n
	}
	return out
}

func equalLightCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

type lightRollbackRow struct {
	TaskID      string `json:"taskId"`
	SessionID   string `json:"sessionId"`
	Owner       string `json:"owner"`
	Codename    string `json:"codename,omitempty"`
	Origin      string `json:"origin"`
	Title       string `json:"title"`
	TitleCustom bool   `json:"titleCustom"`
	EndReason   string `json:"endReason,omitempty"`
	EndedBy     string `json:"endedBy,omitempty"`

	Skip string `json:"skip,omitempty"`
}
type lightRollbackItem struct {
	TitleSHA256 string `json:"titleSha256"`
	Skip        string `json:"skip,omitempty"`
}
type lightRollbackPreview struct {
	RunID         int64               `json:"runId"`
	Rows          []lightRollbackRow  `json:"-"`
	RowCount      int                 `json:"rowCount"`
	EligibleCount int                 `json:"eligibleCount"`
	SkippedCount  int                 `json:"skippedCount"`
	Items         []lightRollbackItem `json:"items"`
	Truncated     bool                `json:"truncated"`
	RowsSHA256    string              `json:"rowsSha256"`
	Confirmation  string              `json:"confirmation"`
}

// lightRollbackLedgerMatch is the ledger probe for a dispatched action. It names
// the ledger primary key (session_id) so each probe is a single-row lookup.
const lightRollbackLedgerMatch = `m.session_id=t.main_session_id AND m.task_id=t.id AND m.owner=t.owner AND m.applied=1`

// rollbackPreview builds the rollback row set. lock=false is the operator
// preview: a plain consistent read that takes no row or gap locks and so cannot
// queue relay writes behind it. The rollback itself recomputes the same set
// with lock=true inside the maintenance transaction, where the digest is checked.
func (j *lightActionJob) rollbackPreview(ctx context.Context, tx *sql.Tx, lock bool) (lightRollbackPreview, error) {
	p := lightRollbackPreview{Rows: []lightRollbackRow{}}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM light_action_migration_log WHERE kind='backfill_start'`).Scan(&p.RunID); err != nil {
		return p, err
	}
	// A migrated action that its owner later dispatched from (MarkTaskDispatched
	// rewrites origin) is no longer migration output, but it must stay in the
	// preview as a skip so the operator can see what the ledger still holds.
	rowLock := ""
	if lock {
		rowLock = " FOR UPDATE"
	}
	var err error
	p.Rows, err = lightRollbackTasksCA2(ctx, tx, `SELECT t.id,t.main_session_id,t.owner,t.codename,t.origin,t.title,t.title_custom,t.end_reason,t.ended_by FROM agent_tasks t WHERE t.origin='migrated' OR (t.origin='dispatch' AND EXISTS(SELECT 1 FROM light_action_migration_rows m WHERE `+lightRollbackLedgerMatch+`)) ORDER BY t.id`+rowLock)
	if err != nil {
		return p, err
	}

	for i := range p.Rows {
		r := &p.Rows[i]
		if r.Codename != "" {
			r.Skip = "upgraded_to_codename"
			continue
		}
		if r.Origin != "migrated" {
			r.Skip = "action_became_dispatch"
			continue
		}
		if (r.EndedBy != "" && !(r.EndedBy == "system" && r.EndReason == taskEndSessionsEnded)) || (r.EndReason != "" && r.EndReason != taskEndSessionsEnded) {
			r.Skip = "action_ended_by_user"
			continue
		}
		if r.TitleCustom {
			r.Skip = "action_renamed"
			continue
		}
		var count, matched int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(id=?),0) FROM sessions WHERE task_id=? AND archived_at IS NULL`, r.SessionID, r.TaskID).Scan(&count, &matched); err != nil {
			return p, err
		}
		if count != 1 || matched != 1 {
			r.Skip = "membership_changed"
		}
		var tracked int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM light_action_migration_rows WHERE session_id=? AND task_id=? AND owner=? AND applied=1`, r.SessionID, r.TaskID, r.Owner).Scan(&tracked); err != nil {
			return p, err
		}
		if tracked != 1 {
			r.Skip = "migration_ledger_mismatch"
		}
		// Later approvals, grants, reservations and retained member history are user
		// state, not migration output. Preserve their parent instead of orphaning
		// them or deleting authority/tombstone records during a data rollback.
		var evolved int
		if evolved, err = lightJobCountCA2(ctx, tx, `SELECT
   (SELECT COUNT(*) FROM agent_task_members WHERE task_id=?)+
   (SELECT COUNT(*) FROM agent_task_handoffs WHERE task_id=?)+
   (SELECT COUNT(*) FROM agent_task_dispatch_grants WHERE task_id=?)+
   (SELECT COUNT(*) FROM agent_task_concurrency WHERE task_id=?)+
   (SELECT COUNT(*) FROM action_approvals WHERE task_id=?)+
   (SELECT COUNT(*) FROM action_member_reservations WHERE task_id=?)`, r.TaskID, r.TaskID, r.TaskID, r.TaskID, r.TaskID, r.TaskID); err != nil {
			return p, err
		}
		if evolved > 0 {
			r.Skip = "action_has_subsequent_state"
		}

	}
	raw, _ := json.Marshal(struct {
		RunID int64
		Rows  []lightRollbackRow
	}{p.RunID, p.Rows})
	sum := sha256.Sum256(raw)
	p.Confirmation = hex.EncodeToString(sum[:])
	rowJSON, _ := json.Marshal(p.Rows)
	rowSum := sha256.Sum256(rowJSON)
	p.RowsSHA256 = hex.EncodeToString(rowSum[:])
	p.RowCount = len(p.Rows)
	p.Items = []lightRollbackItem{}
	for _, row := range p.Rows {
		if row.Skip == "" {
			p.EligibleCount++
		} else {
			p.SkippedCount++
		}
		if len(p.Items) < 100 {
			titleSum := sha256.Sum256([]byte(row.Title))
			p.Items = append(p.Items, lightRollbackItem{TitleSHA256: hex.EncodeToString(titleSum[:4]), Skip: row.Skip})
		}
	}
	p.Truncated = p.RowCount > len(p.Items)
	return p, nil
}
func (j *lightActionJob) previewRollback(ctx context.Context) (lightRollbackPreview, error) {
	release, err := j.lock(ctx)
	if err != nil {
		return lightRollbackPreview{}, err
	}
	defer release()
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return lightRollbackPreview{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return j.rollbackPreview(ctx, tx, false)
}
func (j *lightActionJob) rollback(ctx context.Context, confirmation string) (lightRollbackPreview, error) {
	return j.rollbackCA2(ctx, confirmation)
}

func (j *lightActionJob) rawRollbackCA2(ctx context.Context, confirmation string) (lightRollbackPreview, error) {
	release, err := j.lock(ctx)
	if err != nil {
		return lightRollbackPreview{}, err
	}
	defer release()
	tx, writerRelease, err := beginLightActionMaintenance(ctx, j.db)
	if err != nil {
		return lightRollbackPreview{}, err
	}
	defer writerRelease()
	defer func() { _ = tx.Rollback() }()
	var epoch int64
	if err := j.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM light_action_migration_log WHERE kind='backfill_start'`).Scan(&epoch); err != nil {
		return lightRollbackPreview{}, err
	}
	var prior []byte
	priorErr := j.db.QueryRowContext(ctx, `SELECT payload FROM light_action_migration_log WHERE kind='rollback' AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.confirmation'))=? AND JSON_EXTRACT(payload,'$.runId')=? ORDER BY id DESC LIMIT 1`, confirmation, epoch).Scan(&prior)
	if priorErr == nil {
		var receipt lightRollbackPreview
		if err := json.Unmarshal(prior, &receipt); err != nil {
			return receipt, err
		}
		return receipt, j.auditRecord("rollback", receipt, prior)
	}
	if !errors.Is(priorErr, sql.ErrNoRows) {
		return lightRollbackPreview{}, priorErr
	}
	p, err := j.rollbackPreview(ctx, tx, true)
	if err != nil {
		return p, err
	}
	if len(confirmation) != 64 || confirmation != p.Confirmation {
		return p, errors.New("light_action_rollback_preview_stale")
	}
	for _, r := range p.Rows {
		if r.Skip != "" {
			continue
		}
		res, err := tx.ExecContext(ctx, `UPDATE sessions s JOIN light_action_migration_rows m ON m.session_id=s.id AND m.task_id=s.task_id SET s.task_id='',s.task_role=m.previous_role WHERE s.id=? AND s.task_id=?`, r.SessionID, r.TaskID)
		if err != nil {
			return p, err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			if err == nil {
				err = errors.New("light_action_rollback_conflict")
			}
			return p, err
		}
		hasBytes, guardErr := storageTaskHasBytesTx(ctx, tx, r.Owner, r.TaskID)
		if guardErr != nil {
			return p, guardErr
		}
		if hasBytes {
			return p, errors.New("light_action_rollback_has_dossier")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_task_dispatchers WHERE task_id=? AND owner=?`, r.TaskID, r.Owner); err != nil {
			return p, err
		}
		// Migrated rows never get dossier files until promoted, which is excluded.
		// Preserve historical records if the action has evolved beyond this job.
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_task_members WHERE task_id=? AND owner=?`, r.TaskID, r.Owner); err != nil {
			return p, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_tasks WHERE id=? AND owner=? AND origin='migrated' AND codename=''`, r.TaskID, r.Owner); err != nil {
			return p, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM light_action_migration_rows WHERE session_id=? AND task_id=?`, r.SessionID, r.TaskID); err != nil {
			return p, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE light_action_migration SET completed=0,last_owner='',last_session_id='',baseline_json=NULL,readback_json=NULL,updated_at=UTC_TIMESTAMP(6) WHERE id=1`); err != nil {
		return p, err
	}
	raw, _ := json.Marshal(p)
	if _, err := tx.ExecContext(ctx, `INSERT INTO light_action_migration_log (kind,payload,created_at) VALUES ('rollback',?,UTC_TIMESTAMP(6))`, raw); err != nil {
		return p, err
	}
	if err := tx.Commit(); err != nil {
		return p, err
	}
	return p, j.auditRecord("rollback", p, raw)
}

// Keep operator output free of terminal buffers and credential data.
func (r lightActionReadback) MarshalJSON() ([]byte, error) { return r.marshalOutput(true) }
func lightActionEvidenceJSON(value any) ([]byte, error) {
	if r, ok := value.(lightActionReadback); ok {
		return r.marshalOutput(false)
	}
	return json.Marshal(value)
}
func (r lightActionReadback) marshalOutput(bounded bool) ([]byte, error) {
	type safeSample struct {
		ID       string `json:"id"`
		ActionID string `json:"actionId"`
		Agent    string `json:"agent"`
		Kind     string `json:"kind,omitempty"`
		State    string `json:"state"`
		Route    string `json:"route"`
	}
	samples := []safeSample{}
	for _, s := range r.Samples {
		state := "suspended"
		if s.Running {
			state = "running"
		}
		if s.EndedAt != nil {
			state = "ended"
		}
		samples = append(samples, safeSample{ID: s.ID, ActionID: s.TaskID, Agent: s.Agent, Kind: s.Kind, State: state, Route: "/actions?session=" + s.ID})
	}
	unresolvedCount := len(r.Unresolved)
	if bounded {
		checks := append([]lightActionCheck(nil), r.Checks...)
		for i := range checks {
			checks[i].Detail = boundedLightDetail(checks[i].Detail)
		}
		r.Checks = checks
		if len(r.Unresolved) > 100 {
			r.Unresolved = r.Unresolved[:100]
		}
	}
	return json.Marshal(struct {
		Changed             int                `json:"changed"`
		Checks              []lightActionCheck `json:"checks"`
		Unresolved          []string           `json:"unresolved"`
		UnresolvedCount     int                `json:"unresolvedCount"`
		UnresolvedTruncated bool               `json:"unresolvedTruncated"`
		Samples             []safeSample       `json:"samples"`
		Complete            bool               `json:"complete"`
	}{r.Changed, r.Checks, r.Unresolved, unresolvedCount, unresolvedCount > len(r.Unresolved), samples, r.Complete})
}

func lightActionMode(args []string) (string, string, bool, error) {
	if len(args) != 1 || !strings.HasPrefix(args[0], "--light-actions-") {
		return "", "", false, nil
	}
	mode, token, _ := strings.Cut(strings.TrimPrefix(args[0], "--light-actions-"), "=")
	switch mode {
	case "backfill", "rollback-preview":
		if token != "" {
			return "", "", true, errors.New("invalid_light_action_mode")
		}
	case "verify":
	case "finalize":
		// The completion flag is only ever set against fresh evidence.
		if token == "" {
			return "", "", true, errors.New("finalize_requires_evidence_file")
		}
	case "rollback":
		if len(token) != 64 {
			return "", "", true, errors.New("rollback_requires_preview_confirmation")
		}
	default:
		return "", "", true, errors.New("invalid_light_action_mode")
	}
	return mode, token, true, nil
}

// finishVerification is the explicit finalize step: it records the readback and
// is the only verification path that may switch the completion flag. It never
// re-inventories; a job without a stored cohort must be backfilled first.
func (j *lightActionJob) finishVerification(ctx context.Context) (lightActionReadback, error) {
	if j.probe == nil {
		return lightActionReadback{}, errLightFinalizeEvidence
	}
	release, err := j.lock(ctx)
	if err != nil {
		return lightActionReadback{}, err
	}
	defer release()
	result, err := j.verify(ctx)
	if err != nil {
		return result, err
	}
	if err := j.record(ctx, "readback", result); err != nil {
		return result, err
	}
	return result, j.commitCompletion(ctx, result)
}

var errLightFinalizeEvidence = errors.New("light_action_finalize_requires_evidence")

// runLightActionMode is the dispatcher behind the --light-actions-* flags.
func runLightActionMode(ctx context.Context, job *lightActionJob, mode, token string) (any, error) {
	switch mode {
	case "backfill":
		return job.run(ctx)
	case "verify", "finalize":
		if token != "" {
			probe, err := lightActionProbeManifest(token)
			if err != nil {
				return nil, err
			}
			job.probe = probe
		}
		if mode == "verify" {
			return job.verifyReadOnly(ctx)
		}
		return job.finishVerification(ctx)
	case "rollback-preview":
		return job.previewRollback(ctx)
	case "rollback":
		return job.rollback(ctx, token)
	}
	return nil, errors.New("invalid_light_action_mode")
}

// The fourth check runs in the deployed UI/daemon environment. The explicit
// verify command consumes that runner's per-session proof, rechecks the sample
// against current DB state, and only then switches on the invariant. A missing,
// stale or incomplete proof cannot be silently interpreted as passed.
type lightActionProbeProof struct {
	SessionID        string    `json:"sessionId"`
	ActionID         string    `json:"actionId"`
	ObservedAt       time.Time `json:"observedAt"`
	RouteOpened      bool      `json:"routeOpened"`
	ScreenHasContent bool      `json:"screenHasContent"`
	ReopenPreflight  bool      `json:"reopenPreflight"`
	Evidence         string    `json:"evidence"`
}

func lightActionProbeManifest(path string) (func(context.Context, Session) error, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var proofs []lightActionProbeProof
	if err := json.Unmarshal(raw, &proofs); err != nil {
		return nil, err
	}
	index := map[string]lightActionProbeProof{}
	for _, p := range proofs {
		if _, duplicate := index[p.SessionID]; duplicate {
			return nil, errors.New("duplicate_readback_proof")
		}
		index[p.SessionID] = p
	}
	return func(_ context.Context, s Session) error {
		p, ok := index[s.ID]
		if !ok || p.ActionID != s.TaskID || p.Evidence == "" || !p.RouteOpened || p.ObservedAt.After(time.Now().Add(time.Minute)) || time.Since(p.ObservedAt) > time.Hour || p.ObservedAt.Before(s.UpdatedAt) {
			return errors.New("missing_or_stale_readback_proof")
		}
		if s.Running && !p.ScreenHasContent {
			return errors.New("running_screen_unverified")
		}
		if s.EndedAt != nil && !p.ReopenPreflight {
			return errors.New("reopen_preflight_unverified")
		}
		return nil
	}, nil
}

func boundedLightDetail(value any) any {
	switch v := value.(type) {
	case []string:
		if len(v) <= 100 {
			return v
		}
		raw, _ := json.Marshal(v)
		sum := sha256.Sum256(raw)
		return map[string]any{"items": v[:100], "count": len(v), "truncated": true, "sha256": hex.EncodeToString(sum[:])}
	case map[string]int:
		if len(v) <= 100 {
			return v
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		items := map[string]int{}
		for _, k := range keys[:100] {
			items[k] = v[k]
		}
		raw, _ := json.Marshal(v)
		sum := sha256.Sum256(raw)
		return map[string]any{"items": items, "count": len(v), "truncated": true, "sha256": hex.EncodeToString(sum[:])}
	case map[string]any:
		out := map[string]any{}
		for k, item := range v {
			out[k] = boundedLightDetail(item)
		}
		return out
	default:
		return value
	}
}

// verifyReadOnly runs the four readback checks without writing the migration
// state, ledger, run record, audit chain or completion flag.
func (j *lightActionJob) verifyReadOnly(ctx context.Context) (lightActionReadback, error) {
	release, err := j.lock(ctx)
	if err != nil {
		return lightActionReadback{}, err
	}
	defer release()
	return j.verify(ctx)
}
