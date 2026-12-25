package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// What can be asked of a run that waits: a step that stopped is made again or
// judged, a hold is ended early, and the run is rolled back. flowActions is the
// one rule both for what is offered and for what is taken.

const (
	// A call is given this long to arrive before "no server" is believed.
	flowProbeSettle = 2 * time.Minute
	// How long a request to roll back waits for the user.
	flowUndoTTL = 24 * time.Hour
	// flowNotApplied is the code of a call whose result the user settled.
	flowNotApplied = "flow_not_applied"
)

// flowUndoAsk is a request to roll back that waits for the user. A run has at
// most one. Digest is what the answer has to carry, so an answer meant for
// another card settles nothing.
type flowUndoAsk struct {
	Card   string `json:"card"`
	Digest string `json:"digest"`
	Until  int64  `json:"until"`
}

type flowUndoAnswer struct {
	Digest  string `json:"digest"`
	Approve bool   `json:"approve"`
}

// flowUsersOwn lists the actions only the user takes, on the web. Trying again
// is theirs too while cleaning up, after an unknown result, and once the
// retries the step declares are used up.
var flowUsersOwn = []string{wire.FlowActionApplied, wire.FlowActionNotApplied, wire.FlowActionHandled, wire.FlowActionConsoleChecked}

// flowActionsFor is flowActions for one kind of caller.
func flowActionsFor(kind flows.CallerKind, frozen flowFrozen, run flowRun, steps []flowRunStep) []string {
	actions := flowActions(frozen, run, steps)
	if kind == flows.CallerWeb {
		return actions
	}
	book := readFlowBook(steps)
	step, row, _ := flowCurrentStep(frozen.Definition, steps)
	// A pause the user made is theirs to lift.
	held := run.State == wire.FlowRunPaused && run.Code == wire.FlowReasonByUser
	return slices.DeleteFunc(actions, func(action string) bool {
		switch action {
		case wire.FlowActionResume:
			return held
		case wire.FlowActionRetry:
			return held || run.State != wire.FlowRunPaused || row.State != wire.FlowStepFailed || book.Retried[step.ID] >= step.Retry
		case wire.FlowActionRequestUndo:
			return book.Undo != nil // already asked
		}
		return slices.Contains(flowUsersOwn, action)
	})
}

// flowSpends reports whether a step is one that costs money.
func flowSpends(frozen flowFrozen, step wire.FlowStep) bool {
	return step.Tool != nil && (step.Tool.Cap != nil || step.Tool.MaxMinutes > 0 ||
		slices.ContainsFunc(frozen.Steps, func(held flowFrozenStep) bool { return held.StepID == step.ID && held.Risk == "cost" }))
}

// flowReadLater reports whether any step, cleanup included, takes a value from
// this one.
func flowReadLater(def wire.FlowDefinition, id string) bool {
	return slices.ContainsFunc(slices.Concat(def.Steps, def.Undo, def.Always), func(step wire.FlowStep) bool {
		return slices.Contains(flowRefs(step), id)
	})
}

// flowStoppedActions are the ways past a step that failed or whose result is
// unknown. What spends is never made again while it may have made something.
func flowStoppedActions(frozen flowFrozen, step wire.FlowStep, row flowRunStep, book flowBook) (actions []string) {
	spends := flowSpends(frozen, step)
	unknown := row.State == wire.FlowStepUnknown
	if !spends || !unknown && !book.Made[step.ID] {
		actions = append(actions, wire.FlowActionRetry)
	}
	if !unknown {
		return actions
	}
	if !flowReadLater(frozen.Definition, step.ID) {
		actions = append(actions, wire.FlowActionApplied)
	}
	// For what spends, only after the vendor was read and had no such server.
	if present, answered := book.Seen[step.ID]; !spends || answered && !present {
		actions = append(actions, wire.FlowActionNotApplied)
	}
	return actions
}

// flowAct carries out an action flowActionsFor offered.
func (t *flowTx) flowAct(kind flows.CallerKind, action, question string) error {
	reason := wire.FlowReasonByUser
	if kind != flows.CallerWeb {
		reason = wire.FlowReasonByAgent
	}
	step, current, _ := flowCurrentStep(t.frozen.Definition, t.steps)
	row := t.row(wire.FlowGroupSteps, current.StepID)
	switch action {
	case wire.FlowActionPause:
		t.pause(reason)
	case wire.FlowActionResume:
		t.resume()
	case wire.FlowActionStop:
		if t.run.State == wire.FlowRunAwaitingApproval {
			t.endNow(wire.FlowRunStopped)
			return nil
		}
		return t.finish(wire.FlowRunStopped, reason)
	case wire.FlowActionRetry:
		book := readFlowBook(t.steps)
		if t.run.State != wire.FlowRunPaused {
			book.Asked++
			t.retryCleanup(&book, false)
			t.setBook(book)
			// Cleaning again, so failing once more is news again.
			t.run.State = wire.FlowRunFinishing
			return nil
		}
		if kind != flows.CallerWeb {
			if book.Retried == nil {
				book.Retried = map[string]int{}
			}
			book.Retried[step.ID]++
		}
		return t.redo(kind, step, row, book)
	case wire.FlowActionNotApplied:
		return t.redo(kind, step, row, readFlowBook(t.steps))
	case wire.FlowActionApplied:
		if err := t.stillUnknown(kind, step, row, false); err != nil {
			return err
		}
		t.doneStep(row, "")
		t.resume()
	case wire.FlowActionEndHold:
		row.Output = nil
		t.doneStep(row, "")
	case wire.FlowActionRequestUndo:
		if kind == flows.CallerWeb {
			return t.finish(wire.FlowRunUndone, reason)
		}
		return t.askUndo(question)
	case wire.FlowActionHandled:
		return t.handled()
	case wire.FlowActionConsoleChecked:
		book := readFlowBook(t.steps)
		book.Absent, book.Open = append(book.Absent, book.Open...), nil
		t.run.Code = book.Reason
		t.setBook(book)
		t.log("", "console_checked")
	}
	return nil
}

// stillUnknown locks the call of a step judged unknown and makes sure nothing
// has been found out since. A step without a call, a script, has nothing to
// look at. When the step is to be made again, a server the vendor has since
// named stands in the way.
func (t *flowTx) stillUnknown(kind flows.CallerKind, step wire.FlowStep, row *flowRunStep, again bool) error {
	if row.State != wire.FlowStepUnknown || row.CallID == "" {
		return nil
	}
	if t.db == nil {
		return errFlowNoCalls
	}
	var status string
	var raw []byte
	err := t.db.QueryRowContext(t.ctx, "SELECT status,flow_created FROM ops_calls WHERE id=? AND via='flow' FOR UPDATE", row.CallID).Scan(&status, &raw)
	if err != nil {
		return err
	}
	var created []flowCreated
	_ = json.Unmarshal(raw, &created)
	if status != "unknown" || again && flowSpends(t.frozen, step) && len(created) != 0 {
		return t.ended(kind, wire.FlowErrActionNotAllowed)
	}
	return nil
}

// redo puts a stopped step back so it is checked, priced and sent afresh. An
// unknown call is settled here as not applied, and what it reserved is given
// back with it, once: a failed one gave it back when it failed.
func (t *flowTx) redo(kind flows.CallerKind, step wire.FlowStep, row *flowRunStep, book flowBook) error {
	if err := t.stillUnknown(kind, step, row, true); err != nil {
		return err
	}
	if row.State == wire.FlowStepUnknown && row.CallID != "" {
		if _, err := t.db.ExecContext(t.ctx, "UPDATE ops_calls SET status='failed',code=?,args_ct=NULL,finished_at_ms=? WHERE id=?",
			flowNotApplied, t.now, row.CallID); err != nil {
			return err
		}
		t.release(step)
	}
	t.resetStep(row, &book)
	t.setBook(book)
	t.resume()
	return nil
}

// resetStep clears a step's row for a new attempt. Nothing of the old one, a
// late report of its script included, reaches the new one.
func (t *flowTx) resetStep(row *flowRunStep, book *flowBook) {
	row.State, row.Code, row.CallID, row.JobID, row.Output, row.Created = wire.FlowStepPending, "", "", "", nil, nil
	row.NextCheckAt, row.StartedAt, row.FinishedAt = 0, 0, 0
	// What was once sent may still need cleaning up.
	if book.Redone == nil {
		book.Redone = map[string]bool{}
	}
	book.Redone[row.StepID] = true
	delete(book.Probed, row.StepID)
	delete(book.Seen, row.StepID)
	t.log(row.StepID, "retry")
}

// autoRetry makes a rate limited script again while the step's retries last. It
// waits a little first.
func (t *flowTx) autoRetry(step wire.FlowStep, row *flowRunStep) bool {
	book := readFlowBook(t.steps)
	if row.Group != wire.FlowGroupSteps || t.run.State != wire.FlowRunRunning && t.run.State != wire.FlowRunPaused ||
		book.Retried[step.ID] >= step.Retry {
		return false
	}
	if book.Retried == nil {
		book.Retried = map[string]int{}
	}
	book.Retried[step.ID]++
	t.resetStep(row, &book)
	row.NextCheckAt = t.now + flowJobEvery.Milliseconds()
	t.setBook(book)
	return true
}

// noteProbe writes down what the vendor said about a step's server.
func (t *flowTx) noteProbe(book *flowBook, stepID string, answered, present bool) {
	if book.Probed == nil {
		book.Probed = map[string]int64{}
	}
	book.Probed[stepID] = t.now
	if !answered {
		delete(book.Seen, stepID)
		return
	}
	if book.Seen == nil {
		book.Seen = map[string]bool{}
	}
	book.Seen[stepID] = present
}

// probeStopped asks, while a run waits at a spending step with an unknown
// result, whether the server is there. The answer only decides whether the user
// may say it was not created.
func (a *App) probeStopped(ctx context.Context, runID string, epoch int64, frozen flowFrozen, steps []flowRunStep,
	step wire.FlowStep, row flowRunStep, now int64) error {
	last := readFlowBook(steps).Probed[step.ID]
	if !flowSpends(frozen, step) || now < row.StartedAt+flowProbeSettle.Milliseconds() || last != 0 && now < last+flowProbeEvery.Milliseconds() {
		return nil
	}
	answered, present := a.probeFlowServer(ctx, row.CallID)
	return a.moveFlow(ctx, runID, epoch, func(t *flowTx) error {
		if seen := t.row(row.Group, row.StepID); seen == nil || seen.CallID != row.CallID || seen.State != wire.FlowStepUnknown {
			return nil
		}
		book := readFlowBook(t.steps)
		before, known := book.Seen[step.ID]
		t.noteProbe(&book, step.ID, answered, present)
		t.setBook(book)
		// A line in the log, so open pages fetch the new actions.
		if answered && !present && (!known || before) {
			t.log(step.ID, "server_absent")
		}
		return nil
	})
}

// flowUndoQuestion is what the card asks, in the owner's language.
func (a *App) flowUndoQuestion(ctx context.Context, owner, runID string) (string, error) {
	run, _, err := a.flowStore().get(ctx, owner, runID)
	if errors.Is(err, errFlowMissing) {
		return "", flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return "", err
	}
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return "", err
	}
	what := strings.TrimSpace(flowClip(frozen.Definition.Product.Name, flowNoticeNameRunes) + " " + flowClip(run.VersionLabel, flowNoticeNameRunes))
	return agenttext.T(a.accountAgentLocale(owner), "flow.undo.question", agenttext.P{"what": what}), nil
}

// askUndo puts up the card that asks the user to roll back. The run goes on
// meanwhile.
func (t *flowTx) askUndo(question string) error {
	if t.db == nil {
		return errFlowNoCalls
	}
	id := flowRunCardPrefix + newOpsID(flowMoment(t.now))[3:]
	ask := &flowUndoAsk{Card: id, Digest: opsDigest([]byte(t.run.PlanDigest), []byte(id)), Until: t.now + flowUndoTTL.Milliseconds()}
	if t.run.DeadlineAt != 0 {
		ask.Until = min(ask.Until, t.run.DeadlineAt)
	}
	body, err := json.Marshal(map[string]string{"action": wire.FlowActionRequestUndo, "runId": t.run.ID, "planDigest": ask.Digest})
	if err != nil {
		return err
	}
	expires := flowMoment(ask.Until)
	card := AgentDecision{ID: id, Owner: t.run.Owner, Question: question, Options: []string{"confirm", "reject"}, Context: string(body),
		Persistent: true, Status: decisionPending, CreatedAt: flowMoment(t.now), ExpiresAt: &expires}
	if err := insertOpsDecisionCardTx(t.ctx, t.db, card); err != nil {
		return err
	}
	book := readFlowBook(t.steps)
	book.Undo = ask
	t.setBook(book)
	t.run.DecisionID = id
	t.cards = append(t.cards, id)
	t.log("", "undo_requested")
	return nil
}

// closeUndo ends the card of a pending request, in the run's transaction.
func (t *flowTx) closeUndo(book *flowBook, status, answer, by, via string) error {
	if book.Undo == nil {
		return nil
	}
	if t.db == nil {
		return errFlowNoCalls
	}
	id := book.Undo.Card
	if _, err := t.db.ExecContext(t.ctx, `UPDATE agent_decisions SET status=?, answer=?, resolved_by=?, resolved_via=?, resolved_at=?
		WHERE id=? AND status='pending'`, status, sql.NullString{String: answer, Valid: answer != ""}, by, via, flowMoment(t.now), id); err != nil {
		return err
	}
	book.Undo = nil
	t.run.DecisionID = ""
	t.cards = append(t.cards, id)
	return nil
}

// expireUndo closes a request nobody answered in time.
func (t *flowTx) expireUndo() error {
	book := readFlowBook(t.steps)
	if book.Undo == nil || t.now < book.Undo.Until {
		return nil
	}
	if err := t.closeUndo(&book, decisionExpired, "", decisionByHost, "web"); err != nil {
		return err
	}
	t.setBook(book)
	t.log("", "undo_expired")
	return nil
}

// decideFlowUndo records the user's answer to a request to roll back. Only the
// web confirmation may call it. The same answer again returns the same run.
func (a *App) decideFlowUndo(ctx context.Context, owner, runID, digest string, approve bool) (wire.FlowRun, error) {
	err := a.flowStore().update(ctx, runID, a.flowNow(), func(t *flowTx) error {
		book := readFlowBook(t.steps)
		switch {
		case t.run.Owner != owner:
			return flowRefusal(wire.FlowErrNotFound)
		case book.Answered != nil && *book.Answered == flowUndoAnswer{digest, approve}:
			return nil
		// Confirming a run is not taken here yet.
		case t.run.State == wire.FlowRunAwaitingApproval:
			return flowUnavailable()
		case t.run.State != wire.FlowRunRunning && t.run.State != wire.FlowRunPaused:
			return t.ended(flows.CallerWeb, wire.FlowErrRunEnded)
		case book.Undo == nil || book.Undo.Digest != digest || t.now >= book.Undo.Until:
			return t.ended(flows.CallerWeb, wire.FlowErrPlanStale)
		}
		answer := "reject"
		if approve {
			answer = "confirm"
		}
		if err := t.closeUndo(&book, decisionAnswered, answer, decisionByUser, "web"); err != nil {
			return err
		}
		book.Answered = &flowUndoAnswer{digest, approve}
		t.setBook(book)
		t.lookAtOnce()
		if !approve {
			t.log("", "undo_rejected")
			return nil
		}
		return t.finish(wire.FlowRunUndone, wire.FlowReasonByUser)
	})
	if errors.Is(err, errFlowMissing) {
		err = flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return wire.FlowRun{}, err
	}
	a.kickSA(flowRunsJob)
	return a.flowRunView(ctx, owner, runID)
}

// announceFlowCards tells open pages about the run cards a change put up or
// took away.
func (a *App) announceFlowCards(ctx context.Context, owner string, ids []string) {
	for _, id := range ids {
		if d, found, err := a.decisions.GetDecision(ctx, owner, id); err == nil && found {
			a.broadcastDecision(owner, d)
		}
	}
	if len(ids) != 0 {
		a.broadcastFleet()
	}
}
