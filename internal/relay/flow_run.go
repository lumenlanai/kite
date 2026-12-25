package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// A run moves only inside flowStore.update, which locks its row first and its
// steps after it. Operation calls are locked after both, never before.

const (
	flowLeaseTTL      = 60 * time.Second
	flowApprovalTTL   = 24 * time.Hour
	flowPauseTTL      = 24 * time.Hour
	flowReleaseMargin = 10 * time.Minute
)

// flowFrozen is what the confirmation freezes, stored in app_flow_runs.plan. A
// run reads it and never the flow's current version.
type flowFrozen struct {
	App        string              `json:"app"`
	Plan       wire.FlowPlan       `json:"plan"`
	Definition wire.FlowDefinition `json:"definition"`
	// Steps holds what each step is held to when it is sent, and Preflight the
	// tools the checks before the run used.
	Steps     []flowFrozenStep `json:"steps"`
	Preflight []flowFrozenStep `json:"preflight,omitempty"`
	// Latest is the flow's newest version when this was taken, and Changes what
	// differs from the version that last succeeded.
	Latest  int  `json:"latest,omitempty"`
	Changes *int `json:"changes,omitempty"`
	// RequestedBy is who asked for the run.
	RequestedBy wire.OpsActor `json:"requestedBy"`
	// Names is what each plugin the steps use is called. It is not agreed to.
	Names map[string]wire.LocalText `json:"names,omitempty"`
}

func (f flowFrozen) versionLabel() string {
	for _, input := range f.Definition.Inputs {
		if input.Role == "version" {
			return f.Plan.Inputs[input.ID]
		}
	}
	return ""
}

type flowRun struct {
	ID, FlowID                           string
	Version                              int
	Owner, ProductID, Kind, VersionLabel string
	Plan                                 string // flowFrozen as JSON
	PlanDigest                           string
	State, Code, Outcome                 string
	Rev                                  int64
	LeaseOwner                           string
	LeaseUntil, LeaseEpoch               int64
	DeadlineAt, PauseDeadlineAt          int64
	ReleaseAt, CapMinor, ReservedMinor   int64
	Currency                             string
	NotifySession, DecisionID, GrantID   string
	ConfirmedBy, RequestKey              string
	CreatedAt, StartedAt, FinishedAt     int64
}

type flowRunStep struct {
	Group, StepID, State, Code         string
	Attempt                            int
	CallID, JobID                      string
	NextCheckAt, StartedAt, FinishedAt int64
	// Output holds the values later steps read, keyed by the path they use. A
	// hold, which has none, counts its missed checks here.
	Output, Created json.RawMessage
}

func flowRunEnded(state string) bool {
	switch state {
	case wire.FlowRunSucceeded, wire.FlowRunFailed, wire.FlowRunUndone, wire.FlowRunStopped,
		wire.FlowRunRejected, wire.FlowRunExpired, wire.FlowRunStale:
		return true
	}
	return false
}

// Levels of a run's log. The text of a state line is a code, and of an omitted
// line the number of lines dropped; readers word both.
const (
	flowLogState   = "state"
	flowLogOmitted = "omitted"
)

// flowTx is one locked run. db is nil with the in-memory store, which has no
// operation calls.
type flowTx struct {
	ctx    context.Context
	db     *sql.Tx
	now    int64
	run    flowRun
	frozen flowFrozen
	steps  []flowRunStep
	events []wire.FlowEvent // the store numbers them
	// calls whose cards were taken back; open pages are told after the commit
	withdrawn []string
	// run cards to close with the change, and those put up or closed, which open
	// pages are told about after the commit
	ends  []flowCardEnd
	cards []string
}

func (t *flowTx) log(stepID, text string) {
	t.events = append(t.events, wire.FlowEvent{StepID: stepID, Level: flowLogState, Text: text})
}

func (t *flowTx) row(group, stepID string) *flowRunStep {
	for i := range t.steps {
		if t.steps[i].Group == group && t.steps[i].StepID == stepID {
			return &t.steps[i]
		}
	}
	return nil
}

// flowCurrentStep is the first step of the main list that still has work.
func flowCurrentStep(def wire.FlowDefinition, steps []flowRunStep) (wire.FlowStep, flowRunStep, bool) {
	for _, step := range def.Steps {
		for _, row := range steps {
			if row.Group == wire.FlowGroupSteps && row.StepID == step.ID && row.State != wire.FlowStepDone && row.State != wire.FlowStepSkipped {
				return step, row, true
			}
		}
	}
	return wire.FlowStep{}, flowRunStep{}, false
}

func flowStepCap(step wire.FlowStep) int64 {
	if step.Tool == nil || step.Tool.Cap == nil {
		return 0
	}
	return step.Tool.Cap.AmountMinor
}

// release gives back what a step reserved: its call never left, or is known to
// have made nothing.
func (t *flowTx) release(step wire.FlowStep) {
	t.run.ReservedMinor = max(0, t.run.ReservedMinor-flowStepCap(step))
}

func (t *flowTx) approve(by string) {
	t.run.State, t.run.ConfirmedBy, t.run.StartedAt = wire.FlowRunRunning, by, t.now
	t.run.DeadlineAt = t.now + int64(t.frozen.Definition.Limits.Minutes)*time.Minute.Milliseconds()
	t.closeCard(flowRunCardID(t.run.ID), decisionAnswered, "confirm")
	t.log("", "started")
}

// endNow settles a run that has nothing to clean up.
func (t *flowTx) endNow(state string) {
	t.run.State, t.run.Outcome, t.run.FinishedAt = state, state, t.now
	switch state {
	case wire.FlowRunRejected:
		t.closeCard(flowRunCardID(t.run.ID), decisionAnswered, "reject")
	case wire.FlowRunExpired:
		t.closeCard(flowRunCardID(t.run.ID), decisionExpired, "")
	default:
		t.closeCard(flowRunCardID(t.run.ID), decisionWithdrawn, "")
	}
	t.log("", state)
}

func (t *flowTx) pause(code string) {
	if t.run.State != wire.FlowRunRunning {
		return
	}
	t.run.State, t.run.Code = wire.FlowRunPaused, code
	t.run.PauseDeadlineAt = t.now + flowPauseTTL.Milliseconds()
	if t.run.DeadlineAt != 0 {
		t.run.PauseDeadlineAt = min(t.run.PauseDeadlineAt, t.run.DeadlineAt)
	}
	t.log("", "paused:"+code)
}

// halt pauses at a step that needs a look, without lifting or relabelling a
// pause someone asked for.
func (t *flowTx) halt(code string) {
	if t.run.State == wire.FlowRunPaused && t.run.Code != wire.FlowReasonByUser && t.run.Code != wire.FlowReasonByAgent {
		t.run.Code = code
	}
	t.pause(code)
}

// lookAtOnce makes an unleased run due, for a change the executor did not make.
func (t *flowTx) lookAtOnce() {
	if t.run.LeaseOwner == "" {
		t.run.LeaseUntil = 0
	}
}

func (t *flowTx) resume() {
	t.run.State, t.run.Code, t.run.PauseDeadlineAt = wire.FlowRunRunning, "", 0
	t.log("", "resumed")
}

// finish records how the run will end and stops everything that has not left:
// unsent calls are voided, checks and holds end. Calls already sent are waited
// for by the cleanup, which also lands the run on its outcome.
func (t *flowTx) finish(outcome, code string) error {
	if t.run.State != wire.FlowRunRunning && t.run.State != wire.FlowRunPaused {
		return nil
	}
	t.run.State, t.run.Outcome, t.run.Code, t.run.PauseDeadlineAt = wire.FlowRunFinishing, outcome, code, 0
	for _, step := range t.frozen.Definition.Steps {
		row := t.row(wire.FlowGroupSteps, step.ID)
		if row == nil {
			continue
		}
		switch {
		case row.State == wire.FlowStepPending:
		case row.State == wire.FlowStepRunning && step.Kind == wire.FlowStepConfirm:
			t.closeCard(readFlowConfirm(*row).Card, decisionWithdrawn, "")
		case row.State == wire.FlowStepRunning && (step.Kind == wire.FlowStepCheck || step.Kind == wire.FlowStepHold):
		case row.State == wire.FlowStepRunning && step.Kind == wire.FlowStepEntry && !flowMark(*row).Dispatched:
		case row.State == wire.FlowStepRunning && row.CallID != "":
			voided, err := t.voidCall(step, row.CallID, code)
			if err != nil {
				return err
			}
			if !voided {
				continue
			}
		default:
			continue
		}
		row.State, row.FinishedAt = wire.FlowStepSkipped, t.now
	}
	book := readFlowBook(t.steps)
	if err := t.closeUndo(&book, decisionWithdrawn, "", decisionByHost, "web"); err != nil {
		return err
	}
	book.Since, book.Reason = t.now, code
	t.setBook(book)
	t.log("", "finishing:"+outcome)
	return nil
}

// conclude ends a running run that has no step left or no time left. A test
// environment whose last hold reaches the deadline has lived its ordinary life.
func (t *flowTx) conclude() error {
	if t.run.State != wire.FlowRunRunning {
		return nil
	}
	step, row, ok := flowCurrentStep(t.frozen.Definition, t.steps)
	if !ok {
		return t.finish(wire.FlowRunSucceeded, "")
	}
	all := t.frozen.Definition.Steps
	if t.run.Kind == wire.FlowKindEnvironment && step.Kind == wire.FlowStepHold && step.ID == all[len(all)-1].ID &&
		row.State == wire.FlowStepRunning {
		held := t.row(row.Group, row.StepID)
		held.Output = nil
		t.doneStep(held, "")
		return t.finish(wire.FlowRunSucceeded, "")
	}
	return t.finish(wire.FlowRunFailed, wire.FlowReasonStepTimedOut)
}

// failStep records a step that did not succeed and does what it asks for then.
func (t *flowTx) failStep(step wire.FlowStep, row *flowRunStep, code string) error {
	row.State, row.Code, row.FinishedAt = wire.FlowStepFailed, code, t.now
	t.log(row.StepID, "failed:"+code)
	switch step.OnFail {
	case "undo":
		return t.finish(wire.FlowRunUndone, code)
	case "finish":
		return t.finish(wire.FlowRunFailed, code)
	}
	t.halt(code)
	return nil
}

func (t *flowTx) doneStep(row *flowRunStep, code string) {
	row.State, row.Code, row.FinishedAt = wire.FlowStepDone, code, t.now
	t.log(row.StepID, "done")
}

// flowActions lists what may be asked of a run in its present state.
func flowActions(frozen flowFrozen, run flowRun, steps []flowRunStep) []string {
	switch run.State {
	case wire.FlowRunAwaitingApproval:
		return []string{wire.FlowActionStop}
	case wire.FlowRunRunning, wire.FlowRunPaused:
		step, row, ok := flowCurrentStep(frozen.Definition, steps)
		var actions []string
		switch {
		case run.State == wire.FlowRunRunning:
			actions = []string{wire.FlowActionPause}
			if ok && step.Kind == wire.FlowStepHold && row.State == wire.FlowStepRunning {
				actions = append(actions, wire.FlowActionEndHold)
			}
		// A failed or unknown step is retried or judged, not resumed past.
		// Only the card of a confirm step goes past it.
		case ok && step.Kind == wire.FlowStepConfirm && row.State == wire.FlowStepRunning:
		case ok && (row.State == wire.FlowStepFailed || row.State == wire.FlowStepUnknown):
			actions = flowStoppedActions(frozen, step, row, readFlowBook(steps))
		default:
			actions = []string{wire.FlowActionResume}
		}
		actions = append(actions, wire.FlowActionStop)
		if len(frozen.Definition.Undo) != 0 {
			actions = append(actions, wire.FlowActionRequestUndo)
		}
		return actions
	case wire.FlowRunFinishing, wire.FlowRunCleanupFailed:
		actions := []string{}
		if run.State == wire.FlowRunCleanupFailed {
			actions = append(actions, wire.FlowActionRetry)
			// A server nobody has found cannot be waved through.
			if len(readFlowBook(steps).Open) == 0 {
				actions = append(actions, wire.FlowActionHandled)
			}
		}
		if run.Code == wire.FlowReasonVendorUnreachable {
			actions = append(actions, wire.FlowActionConsoleChecked)
		}
		return actions
	}
	return []string{}
}

func flowTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func flowSummary(frozen flowFrozen, run flowRun) wire.FlowRunSummary {
	return wire.FlowRunSummary{RunID: run.ID, FlowID: run.FlowID, App: frozen.App, Product: frozen.Definition.Product,
		Kind: run.Kind, VersionLabel: run.VersionLabel, State: run.State, Code: run.Code, Rev: run.Rev,
		StartedAt: flowTime(run.StartedAt), FinishedAt: flowTime(run.FinishedAt), By: frozen.RequestedBy}
}

// flowView is the run as its readers see it. eventsNext is the newest log line.
func flowView(run flowRun, steps []flowRunStep, eventsNext int64) (wire.FlowRun, error) {
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return wire.FlowRun{}, err
	}
	view := wire.FlowRun{FlowRunSummary: flowSummary(frozen, run), Plan: &frozen.Plan, Steps: []wire.FlowStepView{},
		Outcome: run.Outcome, SpentEstimate: wire.Money{Currency: run.Currency}, Deadline: flowTime(run.DeadlineAt),
		ReleaseAt: flowTime(run.ReleaseAt), EventsNext: eventsNext, NotifySession: run.NotifySession,
		DecisionID: run.DecisionID, Actions: flowActions(frozen, run, steps), Address: flowOpenAddress(frozen, run, steps)}
	// A run started under a grant may be held to less than its plan worked out.
	if run.GrantID != "" {
		view.Plan.Cap.Total.AmountMinor = run.CapMinor
	}
	groups := []struct {
		name  string
		steps []wire.FlowStep
	}{{wire.FlowGroupSteps, frozen.Definition.Steps}, {wire.FlowGroupUndo, frozen.Definition.Undo}, {wire.FlowGroupAlways, frozen.Definition.Always}}
	for _, group := range groups {
		for _, step := range group.steps {
			i := slices.IndexFunc(steps, func(row flowRunStep) bool { return row.Group == group.name && row.StepID == step.ID })
			if i < 0 || group.name != wire.FlowGroupSteps && steps[i].State == wire.FlowStepPending {
				continue
			}
			row := steps[i]
			view.Steps = append(view.Steps, wire.FlowStepView{StepID: step.ID, Label: step.Label, Kind: step.Kind,
				State: row.State, Code: row.Code, Attempt: row.Attempt, CallID: row.CallID,
				StartedAt: flowTime(row.StartedAt), FinishedAt: flowTime(row.FinishedAt)})
		}
	}
	return view, nil
}
