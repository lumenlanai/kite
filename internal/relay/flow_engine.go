package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

const flowRequestKeyBytes = 80

func flowRefusal(code string) *flows.Error {
	return &flows.Error{FlowErrorResponse: wire.FlowErrorResponse{Code: code}}
}

func (a *App) flowRunView(ctx context.Context, owner, runID string) (wire.FlowRun, error) {
	store := a.flowStore()
	run, steps, err := store.get(ctx, owner, runID)
	if errors.Is(err, errFlowMissing) {
		return wire.FlowRun{}, flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return wire.FlowRun{}, err
	}
	next, err := store.lastSeq(ctx, runID)
	if err != nil {
		return wire.FlowRun{}, err
	}
	return flowView(run, steps, next)
}

// repeatedRequest answers a request key seen before: the same request gets the
// run it made, a different one is refused.
func (a *App) repeatedRequest(ctx context.Context, owner, runID string, in wire.RequestRun) (wire.FlowRun, error) {
	view, err := a.flowRunView(ctx, owner, runID)
	if err != nil {
		return view, err
	}
	if view.FlowID != in.FlowID || view.Plan.PlanDigest != in.PlanDigest || in.Version != 0 && view.Plan.Version != in.Version ||
		!maps.Equal(view.Plan.Inputs, in.Inputs) || in.NotifySession != "" && view.NotifySession != in.NotifySession {
		return wire.FlowRun{}, flowRefusal("idempotency_conflict")
	}
	return view, nil
}

// flowRequest asks for a run. It starts nothing: the run waits for the user.
func (a *App) flowRequest(ctx context.Context, who flows.Caller, in wire.RequestRun) (wire.FlowRun, error) {
	var none wire.FlowRun
	if a.flow.planner == nil {
		return none, flowUnavailable()
	}
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > flowRequestKeyBytes {
		return none, flowRefusal(wire.FlowErrInvalid)
	}
	store := a.flowStore()
	if id, err := store.byKey(ctx, who.Owner, in.IdempotencyKey); err == nil {
		return a.repeatedRequest(ctx, who.Owner, id, in)
	} else if !errors.Is(err, errFlowMissing) {
		return none, err
	}
	notify := in.NotifySession
	if notify == "" {
		notify = who.SessionID
	}
	if notify != "" {
		if session, ok := a.sessions.Get(notify); !ok || session.StartedBy != who.Owner {
			return none, flowRefusal(wire.FlowErrInvalid)
		}
	}
	frozen, err := a.flow.planner(ctx, who.Owner, wire.RunInput{FlowID: in.FlowID, Version: in.Version, Inputs: in.Inputs})
	if err != nil {
		return none, err
	}
	if len(frozen.Plan.Blockers) != 0 {
		refused := flowRefusal(wire.FlowErrBlocked)
		refused.Blockers = frozen.Plan.Blockers
		return none, refused
	}
	if frozen.Plan.PlanDigest != in.PlanDigest {
		return none, flowRefusal(wire.FlowErrPlanStale)
	}
	run, steps, events, err := newFlowRun(who.Owner, frozen, in.IdempotencyKey, notify, a.flowNow())
	if err != nil {
		return none, err
	}
	if missing := flowUnlisted(frozen); len(missing) != 0 {
		refused := flowRefusal(wire.FlowErrInvalid)
		refused.Problems = missing
		return none, refused
	}
	// An agent with a grant for exactly this starts at once; anything else waits
	// for the user.
	var grant *flowGrantRow
	if who.Kind == flows.CallerAgent {
		if grant, err = a.matchFlowGrant(ctx, who.Owner, frozen); err != nil {
			return none, err
		}
	}
	if grant != nil {
		started, logged := grantedRun(run, frozen, events, *grant)
		err = store.create(ctx, started, steps, logged,
			func(tx *sql.Tx) error { return claimFlowGrant(ctx, tx, grant.GrantID, started) }, nil)
		if err == nil {
			a.noteGrantedRun(ctx, started, frozen)
		}
	}
	if grant == nil || errors.Is(err, errFlowGrantGone) {
		grant, err = nil, a.askFlowRun(ctx, store, run, frozen, steps, events)
	}
	switch {
	case errors.Is(err, errFlowKeyTaken):
		id, err := store.byKey(ctx, who.Owner, in.IdempotencyKey)
		if err != nil {
			return none, err
		}
		return a.repeatedRequest(ctx, who.Owner, id, in)
	case errors.Is(err, errFlowSlotTaken):
		return none, a.flowSlotTaken(ctx, run)
	case err != nil:
		return none, err
	}
	a.kickSA(flowRunsJob)
	return a.flowRunView(ctx, who.Owner, run.ID)
}

// askFlowRun makes a run that waits for the user, with its card.
func (a *App) askFlowRun(ctx context.Context, store flowStore, run flowRun, frozen flowFrozen, steps []flowRunStep, events []wire.FlowEvent) error {
	if a.sqlDB() == nil {
		return store.create(ctx, run, steps, events, nil, nil)
	}
	card, err := a.runCard(run, frozen)
	if err != nil {
		return err
	}
	if err := store.create(ctx, run, steps, events, nil, func(tx *sql.Tx) error { return insertOpsDecisionCardTx(ctx, tx, card) }); err != nil {
		return err
	}
	a.announceFlowCards(ctx, run.Owner, []string{card.ID})
	return nil
}

// flowSlotTaken refuses a second run and says which one is in the way.
func (a *App) flowSlotTaken(ctx context.Context, wanted flowRun) error {
	refused := flowRefusal(wire.FlowErrRunActive)
	id, err := a.flowStore().active(ctx, wanted.Owner, wanted.ProductID, wanted.Kind)
	if errors.Is(err, errFlowMissing) {
		return refused // it ended in the meantime
	}
	if err != nil {
		return err
	}
	view, err := a.flowRunView(ctx, wanted.Owner, id)
	if err != nil {
		return err
	}
	refused.Run = &view.FlowRunSummary
	return refused
}

func newFlowRun(owner string, frozen flowFrozen, key, notify string, now int64) (flowRun, []flowRunStep, []wire.FlowEvent, error) {
	plan, err := json.Marshal(frozen)
	if err != nil {
		return flowRun{}, nil, nil, err
	}
	def := frozen.Definition
	run := flowRun{ID: "rn_" + newOpsID(flowMoment(now))[3:], FlowID: frozen.Plan.FlowID, Version: frozen.Plan.Version,
		Owner: owner, ProductID: def.Product.ID, Kind: def.Kind, VersionLabel: frozen.versionLabel(), Plan: string(plan),
		PlanDigest: frozen.Plan.PlanDigest, State: wire.FlowRunAwaitingApproval, CapMinor: frozen.Plan.Cap.Total.AmountMinor,
		Currency: frozen.Plan.Cap.Total.Currency, NotifySession: notify, RequestKey: key, CreatedAt: now}
	steps := []flowRunStep{{Group: flowGroupFinish, State: wire.FlowStepPending}}
	for group, list := range map[string][]wire.FlowStep{wire.FlowGroupSteps: def.Steps, wire.FlowGroupUndo: def.Undo, wire.FlowGroupAlways: def.Always} {
		for _, step := range list {
			steps = append(steps, flowRunStep{Group: group, StepID: step.ID, State: wire.FlowStepPending})
		}
	}
	return run, steps, []wire.FlowEvent{{Level: flowLogState, Text: "requested"}}, nil
}

// decideFlowRun records the user's answer to a card of the run. Asking again
// with the same answer returns the same run. Only the web confirmation may call
// it.
func (a *App) decideFlowRun(ctx context.Context, owner, runID, planDigest string, approve bool) (wire.FlowRun, error) {
	var changed []string
	if approve {
		// Read outside the transaction: what was confirmed may have moved on.
		var err error
		if changed, err = a.flowRunDrift(ctx, owner, runID, planDigest); err != nil {
			return wire.FlowRun{}, err
		}
	}
	stale := false
	err := a.flowStore().update(ctx, runID, a.flowNow(), func(t *flowTx) error {
		if t.run.Owner != owner {
			return flowRefusal(wire.FlowErrNotFound)
		}
		if handled, err := t.decideConfirm(planDigest, approve); handled {
			return err
		}
		switch {
		case t.run.PlanDigest != planDigest:
			return flowRefusal(wire.FlowErrPlanStale)
		case t.run.State == wire.FlowRunAwaitingApproval && t.now >= t.run.CreatedAt+flowApprovalTTL.Milliseconds():
			t.endNow(wire.FlowRunExpired)
		case t.run.State == wire.FlowRunAwaitingApproval && approve && len(changed) != 0:
			t.endNow(wire.FlowRunStale)
			stale = true
		case t.run.State == wire.FlowRunAwaitingApproval && approve:
			t.approve(owner)
			if t.run.LeaseOwner == "" {
				t.run.LeaseUntil = 0
			}
		case t.run.State == wire.FlowRunAwaitingApproval:
			t.endNow(wire.FlowRunRejected)
		case approve && t.run.ConfirmedBy == owner, !approve && t.run.State == wire.FlowRunRejected:
		default:
			return t.ended(flows.CallerWeb, wire.FlowErrRunEnded)
		}
		return nil
	})
	if errors.Is(err, errFlowMissing) {
		err = flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return wire.FlowRun{}, err
	}
	a.kickSA(flowRunsJob)
	if stale {
		refused := flowRefusal(wire.FlowErrPlanStale)
		refused.Changed = changed
		return wire.FlowRun{}, refused
	}
	return a.flowRunView(ctx, owner, runID)
}

// answerFlowDecision hands the web user's answer to what it answers: a run that
// waits or a confirm step, told by the digest, and otherwise the request to roll
// back.
func (a *App) answerFlowDecision(ctx context.Context, owner, runID, digest string, approve bool) (wire.FlowRun, error) {
	run, steps, err := a.flowStore().get(ctx, owner, runID)
	if errors.Is(err, errFlowMissing) {
		return wire.FlowRun{}, flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return wire.FlowRun{}, err
	}
	if run.State == wire.FlowRunAwaitingApproval || run.PlanDigest == digest ||
		slices.ContainsFunc(steps, func(row flowRunStep) bool { return digest != "" && readFlowConfirm(row).Digest == digest }) {
		return a.decideFlowRun(ctx, owner, runID, digest, approve)
	}
	return a.decideFlowUndo(ctx, owner, runID, digest, approve)
}

// flowRunDrift names what changed since a run that waits was asked for.
func (a *App) flowRunDrift(ctx context.Context, owner, runID, planDigest string) ([]string, error) {
	run, _, err := a.flowStore().get(ctx, owner, runID)
	if errors.Is(err, errFlowMissing) {
		return nil, nil
	}
	if err != nil || run.State != wire.FlowRunAwaitingApproval || run.PlanDigest != planDigest {
		return nil, err
	}
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return nil, err
	}
	return a.flowDrift(withPluginIndex(ctx), owner, run.FlowID, frozen.Latest, flowPins(frozen))
}

// ended refuses with the run's present state and what may be done with it.
func (t *flowTx) ended(kind flows.CallerKind, code string) *flows.Error {
	refused := flowRefusal(code)
	rev := t.run.Rev
	refused.State, refused.Rev, refused.Actions = t.run.State, &rev, flowActionsFor(kind, t.frozen, t.run, t.steps)
	return refused
}

// flowControl takes an action on a run at the revision the caller saw.
func (a *App) flowControl(ctx context.Context, who flows.Caller, runID, action string, expectedRev int64) (wire.FlowRun, error) {
	question := ""
	if action == wire.FlowActionRequestUndo && who.Kind != flows.CallerWeb {
		var err error
		if question, err = a.flowUndoQuestion(ctx, who.Owner, runID); err != nil {
			return wire.FlowRun{}, err
		}
	}
	var offered []string
	err := a.flowStore().update(ctx, runID, a.flowNow(), func(t *flowTx) error {
		switch {
		case t.run.Owner != who.Owner:
			return flowRefusal(wire.FlowErrNotFound)
		case t.run.Rev != expectedRev:
			return t.ended(who.Kind, wire.FlowErrRevConflict)
		case flowRunEnded(t.run.State):
			return t.ended(who.Kind, wire.FlowErrRunEnded)
		case !slices.Contains(flowActionsFor(who.Kind, t.frozen, t.run, t.steps), action):
			// What only the user may do is told apart from what nobody may.
			if slices.Contains(flowActions(t.frozen, t.run, t.steps), action) {
				return t.ended(who.Kind, wire.FlowErrUserOnly)
			}
			return t.ended(who.Kind, wire.FlowErrActionNotAllowed)
		}
		if t.run.LeaseOwner == "" {
			t.run.LeaseUntil = 0 // nobody is on it: look at it at once
		}
		if err := t.flowAct(who.Kind, action, question); err != nil {
			return err
		}
		offered = flowActionsFor(who.Kind, t.frozen, t.run, t.steps)
		return nil
	})
	if errors.Is(err, errFlowMissing) {
		err = flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return wire.FlowRun{}, err
	}
	a.kickSA(flowRunsJob)
	view, err := a.flowRunView(ctx, who.Owner, runID)
	if err == nil {
		view.Actions = offered
	}
	return view, err
}
