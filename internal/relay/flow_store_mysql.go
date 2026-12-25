package relay

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

type mysqlFlowStore struct {
	db  *sql.DB
	app *App // tells a run's conversation what happened to it
}

const flowRunColumns = "id,flow_id,version,owner,product_id,kind,version_label,plan,plan_digest,state,code,outcome,rev," +
	"lease_owner,lease_until_ms,lease_epoch,deadline_at_ms,pause_deadline_at_ms,release_at_ms,cap_minor,reserved_minor,currency," +
	"notify_session,decision_id,grant_id,confirmed_by,request_key,created_at_ms,started_at_ms,finished_at_ms"

const flowStepColumns = "step_group,step_id,state,code,attempt,call_id,job_id,next_check_at_ms,output,created,started_at_ms,finished_at_ms"

func (s mysqlFlowStore) tx(ctx context.Context, run func(*sql.Tx) error) error {
	return (mcpStore{db: s.db}).transaction(ctx, run)
}

func scanFlowRun(row interface{ Scan(...any) error }) (flowRun, error) {
	var run flowRun
	var key sql.NullString
	var lease, deadline, pause, release, started, finished sql.NullInt64
	err := row.Scan(&run.ID, &run.FlowID, &run.Version, &run.Owner, &run.ProductID, &run.Kind, &run.VersionLabel,
		&run.Plan, &run.PlanDigest, &run.State, &run.Code, &run.Outcome, &run.Rev, &run.LeaseOwner, &lease, &run.LeaseEpoch,
		&deadline, &pause, &release, &run.CapMinor, &run.ReservedMinor, &run.Currency, &run.NotifySession, &run.DecisionID,
		&run.GrantID, &run.ConfirmedBy, &key, &run.CreatedAt, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		err = errFlowMissing
	}
	run.RequestKey, run.LeaseUntil, run.DeadlineAt = key.String, lease.Int64, deadline.Int64
	run.PauseDeadlineAt, run.ReleaseAt, run.StartedAt, run.FinishedAt = pause.Int64, release.Int64, started.Int64, finished.Int64
	return run, err
}

func scanFlowStep(row interface{ Scan(...any) error }) (flowRunStep, error) {
	var step flowRunStep
	var next, started, finished sql.NullInt64
	var output, created []byte
	err := row.Scan(&step.Group, &step.StepID, &step.State, &step.Code, &step.Attempt, &step.CallID, &step.JobID,
		&next, &output, &created, &started, &finished)
	step.NextCheckAt, step.StartedAt, step.FinishedAt = next.Int64, started.Int64, finished.Int64
	step.Output, step.Created = output, created
	return step, err
}

func (s mysqlFlowStore) create(ctx context.Context, run flowRun, steps []flowRunStep, events []wire.FlowEvent, before, after func(*sql.Tx) error) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if before != nil {
			if err := before(tx); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO app_flow_runs ("+flowRunColumns+") VALUES ("+mcpSQLSlots(30)+")",
			run.ID, run.FlowID, run.Version, run.Owner, run.ProductID, run.Kind, run.VersionLabel, run.Plan, run.PlanDigest,
			run.State, run.Code, run.Outcome, run.Rev, run.LeaseOwner, opsTimestamp(run.LeaseUntil), run.LeaseEpoch,
			opsTimestamp(run.DeadlineAt), opsTimestamp(run.PauseDeadlineAt), opsTimestamp(run.ReleaseAt), run.CapMinor,
			run.ReservedMinor, run.Currency, run.NotifySession, run.DecisionID, run.GrantID, run.ConfirmedBy,
			mcpNullableString(run.RequestKey), run.CreatedAt, opsTimestamp(run.StartedAt), opsTimestamp(run.FinishedAt))
		if err != nil {
			return err
		}
		for _, step := range steps {
			if _, err := tx.ExecContext(ctx, "INSERT INTO app_flow_run_steps (run_id,step_group,step_id,state) VALUES (?,?,?,?)",
				run.ID, step.Group, step.StepID, step.State); err != nil {
				return err
			}
		}
		if err := appendFlowEvents(ctx, tx, run.ID, run.CreatedAt, events); err != nil || after == nil {
			return err
		}
		return after(tx)
	})
	if !mcpDuplicate(err) {
		return err
	}
	if _, lookup := s.byKey(ctx, run.Owner, run.RequestKey); lookup == nil {
		return errFlowKeyTaken
	} else if !errors.Is(lookup, errFlowMissing) {
		return lookup
	}
	return errFlowSlotTaken
}

func appendFlowEvents(ctx context.Context, tx *sql.Tx, runID string, now int64, events []wire.FlowEvent) error {
	if len(events) == 0 {
		return nil
	}
	var last int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM app_flow_run_events WHERE run_id=?", runID).Scan(&last); err != nil {
		return err
	}
	insert := func(event wire.FlowEvent) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO app_flow_run_events (run_id,seq,at_ms,step_id,level,text) VALUES (?,?,?,?,?,?)",
			runID, event.Seq, now, event.StepID, event.Level, event.Text)
		return err
	}
	for _, event := range events {
		last++
		event.Seq = last
		if err := insert(event); err != nil {
			return err
		}
	}
	if last <= flowLogMaxLines {
		return nil
	}
	cut := last - flowLogMaxLines + 1
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_flow_run_events WHERE run_id=? AND seq<=?", runID, cut); err != nil {
		return err
	}
	return insert(flowOmitted(cut))
}

func (s mysqlFlowStore) get(ctx context.Context, owner, runID string) (flowRun, []flowRunStep, error) {
	run, err := scanFlowRun(s.db.QueryRowContext(ctx, "SELECT "+flowRunColumns+" FROM app_flow_runs WHERE id=?", runID))
	if err == nil && owner != "" && run.Owner != owner {
		err = errFlowMissing
	}
	if err != nil {
		return flowRun{}, nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+flowStepColumns+" FROM app_flow_run_steps WHERE run_id=?", runID)
	steps, err := mcpRows(rows, err, scanFlowStep)
	return run, steps, err
}

func (s mysqlFlowStore) one(ctx context.Context, query string, args ...any) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = errFlowMissing
	}
	return id, err
}

func (s mysqlFlowStore) byKey(ctx context.Context, owner, key string) (string, error) {
	return s.one(ctx, "SELECT id FROM app_flow_runs WHERE owner=? AND request_key=?", owner, key)
}

func (s mysqlFlowStore) active(ctx context.Context, owner, productID, kind string) (string, error) {
	return s.one(ctx, "SELECT id FROM app_flow_runs WHERE active_key=CONCAT(?,'|',?,'|',?)", owner, productID, kind)
}

// jobRun walks the unended runs, which active_key indexes, and their steps.
func (s mysqlFlowStore) jobRun(ctx context.Context, jobID string) (string, error) {
	return s.one(ctx, `SELECT s.run_id FROM app_flow_runs r JOIN app_flow_run_steps s ON s.run_id=r.id
		WHERE r.active_key IS NOT NULL AND s.job_id=? LIMIT 1`, jobID)
}

func (s mysqlFlowStore) update(ctx context.Context, runID string, now int64, change func(*flowTx) error) error {
	notice, err := s.noticer(ctx, runID)
	if err != nil {
		return err
	}
	if notice.session != "" {
		ctx = dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite)
	}
	var wake *wakeRow
	var withdrawn, cards []string
	var owner string
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if err := notice.lock(ctx, tx); err != nil {
			return err
		}
		run, err := scanFlowRun(tx.QueryRowContext(ctx, "SELECT "+flowRunColumns+" FROM app_flow_runs WHERE id=? FOR UPDATE", runID))
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+flowStepColumns+" FROM app_flow_run_steps WHERE run_id=? FOR UPDATE", runID)
		steps, err := mcpRows(rows, err, scanFlowStep)
		if err != nil {
			return err
		}
		t := &flowTx{ctx: ctx, db: tx, now: now, run: run, steps: slices.Clone(steps)}
		changed, err := flowChanged(t, change)
		if err != nil || !changed {
			return err
		}
		r := t.run
		if _, err := tx.ExecContext(ctx, `UPDATE app_flow_runs SET state=?,code=?,outcome=?,rev=?,lease_owner=?,lease_until_ms=?,
			lease_epoch=?,deadline_at_ms=?,pause_deadline_at_ms=?,release_at_ms=?,reserved_minor=?,decision_id=?,grant_id=?,
			confirmed_by=?,started_at_ms=?,finished_at_ms=? WHERE id=?`,
			r.State, r.Code, r.Outcome, r.Rev, r.LeaseOwner, opsTimestamp(r.LeaseUntil), r.LeaseEpoch, opsTimestamp(r.DeadlineAt),
			opsTimestamp(r.PauseDeadlineAt), opsTimestamp(r.ReleaseAt), r.ReservedMinor, r.DecisionID, r.GrantID, r.ConfirmedBy,
			opsTimestamp(r.StartedAt), opsTimestamp(r.FinishedAt), r.ID); err != nil {
			return err
		}
		for i, step := range t.steps {
			if reflect.DeepEqual(step, steps[i]) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE app_flow_run_steps SET state=?,code=?,attempt=?,call_id=?,job_id=?,
				next_check_at_ms=?,output=?,created=?,started_at_ms=?,finished_at_ms=? WHERE run_id=? AND step_group=? AND step_id=?`,
				step.State, step.Code, step.Attempt, step.CallID, step.JobID, opsTimestamp(step.NextCheckAt), []byte(step.Output),
				[]byte(step.Created), opsTimestamp(step.StartedAt), opsTimestamp(step.FinishedAt), r.ID, step.Group, step.StepID); err != nil {
				return err
			}
		}
		if err := appendFlowEvents(ctx, tx, r.ID, now, t.events); err != nil {
			return err
		}
		for _, end := range t.ends {
			if err := resolveFlowCardTx(ctx, tx, end.id, end.status, end.answer, end.by, "web", flowMoment(now)); err != nil {
				return err
			}
		}
		withdrawn, cards, owner = t.withdrawn, t.cards, r.Owner
		wake, err = notice.write(ctx, tx, run.State, t)
		return err
	})
	if err == nil && wake != nil {
		s.app.watch.deliverWake(context.WithoutCancel(ctx), *wake)
	}
	if err == nil && s.app != nil {
		// Open pages hear that the cards taken back can no longer be answered.
		for _, callID := range withdrawn {
			s.app.emitOpsSettlement(context.WithoutCancel(ctx), callID)
		}
		s.app.announceFlowCards(context.WithoutCancel(ctx), owner, cards)
	}
	return err
}

// due is flowDue as a query.
func (s mysqlFlowStore) due(ctx context.Context, now int64, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM app_flow_runs WHERE state IN ('awaiting_approval','running','paused','finishing','cleanup_failed')
		AND (lease_until_ms IS NULL OR lease_until_ms<=?)
		AND (state<>'awaiting_approval' OR created_at_ms<=?)
		ORDER BY COALESCE(lease_until_ms,0),id LIMIT ?`,
		now, now-flowApprovalTTL.Milliseconds(), limit)
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}

func (s mysqlFlowStore) postpone(ctx context.Context, runID string, now, until int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE app_flow_runs SET lease_until_ms=? WHERE id=? AND COALESCE(lease_until_ms,0)<=?", until, runID, now)
	return err
}

func (s mysqlFlowStore) lastSeq(ctx context.Context, runID string) (int64, error) {
	var last int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM app_flow_run_events WHERE run_id=?", runID).Scan(&last)
	return last, err
}

// lockFlowRuns locks runs before anything of theirs is removed, the order every
// other writer takes.
func lockFlowRuns(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]any, error) {
	rows, err := tx.QueryContext(ctx, query+" FOR UPDATE", args...)
	return mcpRows(rows, err, scanFlowID)
}

func scanFlowID(row interface{ Scan(...any) error }) (any, error) {
	var id string
	err := row.Scan(&id)
	return id, err
}

// deleteByID runs each delete, which ends in "IN", over the ids.
func deleteByID(ctx context.Context, tx *sql.Tx, ids []any, queries ...string) error {
	if len(ids) == 0 {
		return nil
	}
	slots := " (" + mcpSQLSlots(len(ids)) + ")"
	for _, query := range queries {
		if _, err := tx.ExecContext(ctx, query+slots, ids...); err != nil {
			return err
		}
	}
	return nil
}

const (
	deleteFlowEvents = "DELETE FROM app_flow_run_events WHERE run_id IN"
	deleteFlowSteps  = "DELETE FROM app_flow_run_steps WHERE run_id IN"
	deleteFlowRuns   = "DELETE FROM app_flow_runs WHERE id IN"
)

// purgeOwner removes everything the flow tables hold for an account. Runs still
// going are dropped without cleanup.
func (s mysqlFlowStore) purgeOwner(ctx context.Context, owner string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		// Grants first, the order a request under a grant takes its locks in.
		if _, err := tx.ExecContext(ctx, "DELETE FROM app_flow_grants WHERE owner=?", owner); err != nil {
			return err
		}
		ids, err := lockFlowRuns(ctx, tx, "SELECT id FROM app_flow_runs WHERE owner=?", owner)
		if err != nil {
			return err
		}
		if err := voidOwnerFlowCalls(ctx, tx, owner); err != nil {
			return err
		}
		if err := purgeFlowCardsTx(ctx, tx, owner); err != nil {
			return err
		}
		if err := deleteByID(ctx, tx, ids, deleteFlowEvents, deleteFlowSteps, deleteFlowRuns); err != nil {
			return err
		}
		for _, query := range []string{
			"DELETE FROM app_flow_versions WHERE flow_id IN (SELECT id FROM app_flows WHERE owner=?)",
			"DELETE FROM app_flows WHERE owner=?",
		} {
			if _, err := tx.ExecContext(ctx, query, owner); err != nil {
				return err
			}
		}
		return nil
	})
}

// prune drops logs after 90 days and ended runs after 180, a batch at a time.
// Candidates are read unlocked and then locked by key: an ended run stays ended,
// and a locking scan would hold every run.
func (s mysqlFlowStore) prune(ctx context.Context, now int64) error {
	for _, batch := range []struct {
		query   string
		before  int64
		deletes []string
	}{
		{"SELECT id FROM app_flow_runs r WHERE finished_at_ms<? AND EXISTS(SELECT 1 FROM app_flow_run_events e WHERE e.run_id=r.id) LIMIT 50",
			now - flowLogKept.Milliseconds(), []string{deleteFlowEvents}},
		{"SELECT id FROM app_flow_runs WHERE finished_at_ms<? LIMIT 200",
			now - flowRunKept.Milliseconds(), []string{deleteFlowEvents, deleteFlowSteps, deleteFlowRuns}},
	} {
		rows, err := s.db.QueryContext(ctx, batch.query, batch.before)
		ids, err := mcpRows(rows, err, scanFlowID)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			continue
		}
		if err := s.tx(ctx, func(tx *sql.Tx) error {
			locked, err := lockFlowRuns(ctx, tx, "SELECT id FROM app_flow_runs WHERE id IN ("+mcpSQLSlots(len(ids))+")", ids...)
			if err != nil {
				return err
			}
			return deleteByID(ctx, tx, locked, batch.deletes...)
		}); err != nil {
			return err
		}
	}
	return nil
}
