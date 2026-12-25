package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// A tool step keeps one operation call per attempt. It is inserted 'confirmed',
// which means it certainly has not left, and becomes 'running' in the last
// short transaction before it is sent. Only that order lets another process
// take over: it sends a confirmed call again and only reads a running one.

var errFlowNoCalls = errors.New("operation calls need a database")

// insertCall is the first part of a tool step: the call, the reservation and the
// step move together.
func (t *flowTx) insertCall(call opsCall, step wire.FlowStep, row *flowRunStep) error {
	if t.db == nil {
		return errFlowNoCalls
	}
	row.Attempt++
	call.ID, call.Via, call.Status, call.CreatedAt = newOpsID(flowMoment(t.now)), "flow", "confirmed", t.now
	call.Owner, call.Member = t.run.Owner, t.run.Owner
	call.IdemKey = flows.StepKey(t.run.ID, row.Group, row.StepID, row.Attempt)
	if err := insertOpsCall(t.ctx, t.db, call); err != nil {
		return err
	}
	if _, err := t.db.ExecContext(t.ctx, "UPDATE ops_calls SET flow_run_id=?,flow_epoch=?,decided_at_ms=?,decided_by=? WHERE id=?",
		t.run.ID, t.run.LeaseEpoch, t.now, mcpNullableString(t.run.ConfirmedBy), call.ID); err != nil {
		return err
	}
	t.run.ReservedMinor += flowStepCap(step)
	row.State, row.Code, row.CallID, row.StartedAt, row.FinishedAt = wire.FlowStepRunning, "", call.ID, t.now, 0
	t.log(row.StepID, "running")
	return nil
}

// voidCall retires a call that has not left, takes back a card still asking
// about it and gives its reservation back. It reports false when the call is
// past that point.
func (t *flowTx) voidCall(step wire.FlowStep, callID, code string) (bool, error) {
	if t.db == nil {
		return false, errFlowNoCalls
	}
	result, err := t.db.ExecContext(t.ctx, "UPDATE ops_calls SET status='stale',code=?,args_ct=NULL,finished_at_ms=? WHERE id=? AND status IN ('confirmed','awaiting_confirmation') AND via='flow'",
		mcpNullableString(code), t.now, callID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if err := withdrawFlowCardsTx(t.ctx, t.db, callID, flowMoment(t.now)); err != nil {
		return false, err
	}
	t.release(step)
	t.withdrawn = append(t.withdrawn, callID)
	return true, nil
}

// voidOwnerFlowCalls retires an erased account's unsent calls and drops their
// arguments.
func voidOwnerFlowCalls(ctx context.Context, tx *sql.Tx, owner string) error {
	_, err := tx.ExecContext(ctx, "UPDATE ops_calls SET status='stale',args_ct=NULL,finished_at_ms=? WHERE owner=? AND via='flow' AND status='confirmed'",
		mcpNow(), owner)
	return err
}

// takeCall moves an unsent call to the present lease, so only its holder may send it.
func (t *flowTx) takeCall(callID string) error {
	if t.db == nil {
		return errFlowNoCalls
	}
	_, err := t.db.ExecContext(t.ctx, "UPDATE ops_calls SET flow_epoch=? WHERE id=? AND status='confirmed' AND via='flow'", t.run.LeaseEpoch, callID)
	return err
}

// markSent is the last thing before a request leaves: under the run's lock it
// checks that this lease still holds and nothing has stopped the run, and records
// when and what is sent. Stopping takes the same lock, so one comes first.
func (a *App) markFlowSent(ctx context.Context, runID, callID string, epoch int64, send flowSend) (int64, bool, error) {
	var sentAt int64
	var cards []AgentDecision
	now := a.flowNow()
	err := a.flowStore().update(ctx, runID, now, func(t *flowTx) error {
		if t.db == nil {
			return errFlowNoCalls
		}
		row := t.sendingRow(callID)
		if row == nil || t.run.LeaseEpoch != epoch || t.run.LeaseUntil <= now {
			return nil
		}
		if send.ask != nil {
			var err error
			cards, err = a.askFlowCall(t, callID, send)
			return err
		}
		result, err := t.db.ExecContext(ctx, `UPDATE ops_calls SET status='running',flow_sent_at_ms=?,preview_hash=COALESCE(?,preview_hash),
			preview_json=COALESCE(?,preview_json),args_ct=COALESCE(?,args_ct),risk=COALESCE(?,risk),addon_version=COALESCE(?,addon_version) WHERE id=? AND status='confirmed' AND via='flow' AND flow_epoch=?`,
			now, mcpNullableString(send.previewHash), []byte(send.preview), send.argsCT,
			mcpNullableString(send.risk), mcpNullableString(send.version), callID, epoch)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return err
		}
		sentAt = now
		row.NextCheckAt = send.releaseAt // what the reply's release time is held to
		if send.releaseAt != 0 {
			t.run.ReleaseAt = send.releaseAt
			t.run.DeadlineAt = min(t.run.DeadlineAt, send.releaseAt-flowReleaseMargin.Milliseconds())
		}
		return nil
	})
	if err == nil {
		for _, card := range cards {
			a.broadcastDecision(card.Owner, card)
			a.emitDecisionEvent(card.Owner, card, "created")
		}
	}
	return sentAt, err == nil && sentAt != 0, err
}

// updateFlowAskTx sets an unsent call waiting for its card.
func updateFlowAskTx(ctx context.Context, tx *sql.Tx, call opsCall) error {
	_, err := tx.ExecContext(ctx, `UPDATE ops_calls SET status=?,expires_at_ms=?,preview_hash=?,preview_json=?,risk=?,approver_kind=?,addon_version=?,
		decided_at_ms=NULL,decided_by=NULL WHERE id=? AND status='confirmed' AND via='flow'`,
		call.Status, call.ExpiresAt, mcpNullableString(call.PreviewHash), []byte(call.Preview), call.Risk, call.ApproverKind, call.AddonVersion, call.ID)
	return err
}

// sendingRow is the step whose call may leave now: the current step of a running
// run within its deadline, or a cleanup step of a finishing one.
func (t *flowTx) sendingRow(callID string) *flowRunStep {
	if flowCleaning(t.run.State) {
		for _, clean := range flowCleanSteps(t.frozen.Definition, t.run.Outcome) {
			row := t.row(clean.group, clean.step.ID)
			if row != nil && row.CallID == callID && row.State == wire.FlowStepRunning && clean.step.Kind == wire.FlowStepTool {
				return row
			}
		}
		return nil
	}
	step, row, ok := flowCurrentStep(t.frozen.Definition, t.steps)
	if !ok || row.CallID != callID || row.State != wire.FlowStepRunning || step.Kind != wire.FlowStepTool ||
		t.run.State != wire.FlowRunRunning || t.run.DeadlineAt != 0 && t.run.DeadlineAt <= t.now {
		return nil
	}
	return t.row(row.Group, row.StepID)
}

type flowCallResult struct {
	status, code, risk string
	output, created    json.RawMessage
}

// readCall reads what became of a step's call. It takes no lock: a decided
// status never changes back.
func (a *App) readFlowCall(ctx context.Context, callID string) (flowCallResult, error) {
	var out flowCallResult
	db := a.sqlDB()
	if db == nil {
		return out, errFlowNoCalls
	}
	var output, created []byte
	err := db.QueryRowContext(ctx, "SELECT status,COALESCE(code,''),risk,flow_output,flow_created FROM ops_calls WHERE id=? AND via='flow'", callID).
		Scan(&out.status, &out.code, &out.risk, &output, &created)
	out.output, out.created = output, created
	if errors.Is(err, sql.ErrNoRows) {
		err = errFlowMissing
	}
	return out, err
}

// advance moves a step on from what its call came to.
func (t *flowTx) advance(step wire.FlowStep, row *flowRunStep, result flowCallResult) error {
	row.Created = result.created
	switch result.status {
	case "succeeded":
		// Carried out, but the values later steps read were too big to keep:
		// the step fails and what it may have cost stays reserved.
		if result.code == flowOutputTooLarge {
			if flowSpends(t.frozen, step) {
				book := readFlowBook(t.steps)
				if book.Made == nil {
					book.Made = map[string]bool{}
				}
				book.Made[step.ID] = true
				t.setBook(book)
			}
			return t.failStep(step, row, wire.FlowReasonStepFailed)
		}
		row.Output = result.output
		t.doneStep(row, "")
		if t.run.State == wire.FlowRunPaused && t.run.Code == wire.FlowReasonResultUnknown {
			t.resume()
		}
		if row.Group == wire.FlowGroupSteps && step.Tool != nil && step.Tool.MaxMinutes > 0 && row.NextCheckAt != 0 {
			return t.checkReleaseTime(row, result.output)
		}
		return nil
	case "unknown":
		if row.State == wire.FlowStepRunning {
			row.State, row.Code = wire.FlowStepUnknown, wire.FlowReasonResultUnknown
			t.log(row.StepID, "unknown")
			t.halt(wire.FlowReasonResultUnknown)
		}
		return nil
	}
	// Failed here means nothing was made: a cost step only fails when its
	// plugin says so or the call never left.
	t.release(step)
	code := wire.FlowReasonStepFailed
	if result.status == "denied" {
		code = wire.FlowReasonPolicyDenied
	}
	return t.failStep(step, row, code)
}

// flowQuoted is what a cost call was quoted as it was sent: sentAt is zero for a
// call never sent, built whether it is known to have made anything.
type flowQuoted struct {
	status string
	sentAt int64
	quote  *wire.OpsQuote
	built  bool
}

func (a *App) readFlowQuote(ctx context.Context, callID string) (out flowQuoted, err error) {
	db := a.sqlDB()
	if db == nil {
		return out, nil // without the database no call was ever sent
	}
	var sent sql.NullInt64
	var preview, created []byte
	err = db.QueryRowContext(ctx, "SELECT status,flow_sent_at_ms,preview_json,flow_created FROM ops_calls WHERE id=? AND via='flow'", callID).
		Scan(&out.status, &sent, &preview, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var made []flowCreated
	var shown opsStoredPreview
	_ = json.Unmarshal(created, &made)
	if json.Unmarshal(preview, &shown) == nil {
		out.quote = shown.Quote
	}
	out.sentAt, out.built = sent.Int64, len(made) != 0
	return out, nil
}

// lockFlowResultTx locks a flow call and returns what is known about it.
func lockFlowResultTx(ctx context.Context, tx *sql.Tx, callID string) (status string, created []flowCreated, err error) {
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT status,flow_created FROM ops_calls WHERE id=? AND via='flow' FOR UPDATE", callID).Scan(&status, &raw)
	if err != nil {
		return "", nil, err
	}
	_ = json.Unmarshal(raw, &created)
	return status, created, nil
}

// failFlowCallTx settles a call as failed and drops its arguments.
func failFlowCallTx(ctx context.Context, tx *sql.Tx, callID, code string, now int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE ops_calls SET status='failed',code=?,args_ct=NULL,finished_at_ms=? WHERE id=?", code, now, callID)
	return err
}
