package relay

import (
	"context"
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

// flowMade reports whether a call is known to have made something.
func flowMade(raw json.RawMessage) bool {
	var created []flowCreated
	_ = json.Unmarshal(raw, &created)
	return len(created) != 0
}

// flowStoppedActions are the ways past a step that failed or whose result is
// unknown. Nothing is made again once it is seen to have made something, and
// what spends never is after an unknown result.
func flowStoppedActions(frozen flowFrozen, step wire.FlowStep, row flowRunStep, book flowBook) (actions []string) {
	spends := flowSpends(frozen, step)
	unknown := row.State == wire.FlowStepUnknown
	// A write or a delete is first looked up by the engine itself.
	if unknown && !spends && row.CallID != "" && !book.Judge[step.ID] {
		return nil
	}
	redo := !flowMade(row.Created) && (!spends || !unknown && !book.Made[step.ID])
	if redo {
		actions = append(actions, wire.FlowActionRetry)
	}
	if !unknown {
		return actions
	}
	if !flowReadLater(frozen.Definition, step.ID) {
		actions = append(actions, wire.FlowActionApplied)
	}
	if redo {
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
		return t.redo(kind, row, book)
	case wire.FlowActionNotApplied:
		return t.redo(kind, row, readFlowBook(t.steps))
	case wire.FlowActionApplied:
		if err := t.stillUnknown(kind, row, false); err != nil {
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

// stillUnknown locks a step's call and makes sure it still allows the action:
// a step judged unknown has not been settled since, and one to be made again
// has not been seen to make anything. A script has no call to look at.
func (t *flowTx) stillUnknown(kind flows.CallerKind, row *flowRunStep, again bool) error {
	if row.CallID == "" || !again && row.State != wire.FlowStepUnknown {
		return nil
	}
	if t.db == nil {
		return errFlowNoCalls
	}
	status, created, err := lockFlowResultTx(t.ctx, t.db, row.CallID)
	if err != nil {
		return err
	}
	if row.State == wire.FlowStepUnknown && status != "unknown" || again && len(created) != 0 {
		return t.ended(kind, wire.FlowErrActionNotAllowed)
	}
	return nil
}

// redo puts a stopped step back so it is checked, priced and sent afresh. The
// unknown call of a write or a delete is settled here as not applied.
func (t *flowTx) redo(kind flows.CallerKind, row *flowRunStep, book flowBook) error {
	if err := t.stillUnknown(kind, row, true); err != nil {
		return err
	}
	if row.State == wire.FlowStepUnknown && row.CallID != "" {
		if err := failFlowCallTx(t.ctx, t.db, row.CallID, flowNotApplied, t.now); err != nil {
			return err
		}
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
	delete(book.Judge, row.StepID)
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

// reconcileStopped looks up the call of a write or a delete whose result is
// unknown, before the user is left to judge it. Only what is read once the call
// can no longer be on its way counts. A plugin that gives no answer is asked
// again until the reconcile window is over.
func (a *App) reconcileStopped(ctx context.Context, runID string, epoch int64, frozen flowFrozen, steps []flowRunStep,
	step wire.FlowStep, row flowRunStep, now int64) error {
	book := readFlowBook(steps)
	if row.CallID == "" || flowSpends(frozen, step) || book.Judge[step.ID] {
		return nil
	}
	if last := book.Probed[step.ID]; last != 0 && now < last+flowProbeEvery.Milliseconds() {
		return nil
	}
	call, err := a.opsCalls().get(ctx, row.CallID)
	if err != nil || now < call.FlowSentAt+(flowSendWindow+flowProbeSettle).Milliseconds() {
		return err
	}
	answered, reconcilable := a.lookUpFlowCall(ctx, call)
	judge := answered || !reconcilable || now >= call.FlowSentAt+opsReconcileWindow.Milliseconds()
	return a.moveFlow(ctx, runID, epoch, func(t *flowTx) error {
		if seen := t.row(row.Group, row.StepID); seen == nil || seen.CallID != row.CallID || seen.State != wire.FlowStepUnknown {
			return nil
		}
		book := readFlowBook(t.steps)
		if book.Probed == nil {
			book.Probed = map[string]int64{}
		}
		book.Probed[step.ID] = t.now
		if judge {
			if book.Judge == nil {
				book.Judge = map[string]bool{}
			}
			book.Judge[step.ID] = true
		}
		t.setBook(book)
		// A line in the log, so open pages fetch the new actions.
		switch {
		case answered:
			t.log(step.ID, "reconciled")
		case judge:
			t.log(step.ID, "unanswered")
		}
		return nil
	})
}

// lookUpFlowCall asks the plugin what became of a call and records the answer.
// It reports reconcilable false when there is nothing that can be asked.
func (a *App) lookUpFlowCall(ctx context.Context, call opsCall) (answered, reconcilable bool) {
	svc, err := a.mcp.store.getService(ctx, call.ServiceID)
	if err != nil {
		return false, true
	}
	if svc.AddonInstallID == "" {
		return false, false
	}
	install, definition, err := a.addonOpsDefinition(ctx, svc, call.Tool)
	if err != nil {
		return false, true
	}
	// A plugin updated since the call was made is not asked about it.
	if !definition.Reconcilable || install.Version != call.AddonVersion {
		return false, false
	}
	reply, ok := a.askAddonReconcile(ctx, svc, install, call)
	return ok && a.settleFlowReconcile(ctx, call.ID, reply.Status, reply.Result, reply.NotCreated), true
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
	if err := resolveFlowCardTx(t.ctx, t.db, id, status, answer, by, via, flowMoment(t.now)); err != nil {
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
		ask := book.Undo
		book.Answered = &flowUndoAnswer{digest, approve}
		t.lookAtOnce()
		if approve {
			// finish voids calls; the card is changed after them, in lock order.
			book.Undo = nil
			t.setBook(book)
			if err := t.finish(wire.FlowRunUndone, wire.FlowReasonByUser); err != nil {
				return err
			}
			book = readFlowBook(t.steps)
			book.Undo = ask
		} else {
			t.log("", "undo_rejected")
		}
		if err := t.closeUndo(&book, decisionAnswered, answer, decisionByUser, "web"); err != nil {
			return err
		}
		t.setBook(book)
		return nil
	})
	if errors.Is(err, errFlowMissing) {
		err = flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return wire.FlowRun{}, err
	}
	a.kickSA(flowRunsJob)
	return a.flowReadRun(ctx, flowWebCaller(owner), runID, false)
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
