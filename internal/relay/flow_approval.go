package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// What the user answers for a run: the card that confirms it, and the card of a
// confirm step. A card is put up and closed in the run's own transaction.

// flowCapPercent is what a confirmation allows over the worst case quoted, so
// that a price which moves a little does not stop the run.
const flowCapPercent = 120

// flowWithMargin is the limit shown and frozen for a worst case: rounded up to
// the smallest unit and never over the flow's own limit. A worst case already
// over it is returned as it is, for the preview to refuse.
func flowWithMargin(worst, limit int64) int64 {
	allowed := flowRoundUp(new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(worst), big.NewInt(flowCapPercent)), big.NewInt(100)))
	if !allowed.IsInt64() || allowed.Int64() > limit {
		return max(worst, limit)
	}
	return allowed.Int64()
}

// flowUnlisted names the steps that spend or change something and are not among
// what the user is asked to agree to. A run with one is not made.
func flowUnlisted(frozen flowFrozen) (problems []wire.FlowProblem) {
	listed := map[string]bool{}
	for _, ask := range frozen.Plan.Asks {
		listed[ask.StepID] = true
	}
	need := func(stepID, risk string) {
		if risk != "read" && !listed[stepID] {
			listed[stepID] = true
			problems = append(problems, wire.FlowProblem{StepID: stepID, Field: "asks", Code: "not_listed"})
		}
	}
	for _, step := range frozen.Plan.Steps {
		need(step.StepID, step.Risk)
	}
	for _, step := range frozen.Steps {
		need(step.StepID, step.Risk)
	}
	return problems
}

func flowProductVersion(frozen flowFrozen, version string) string {
	name := flowClip(frozen.Definition.Product.Name, flowNoticeNameRunes)
	if version == "" {
		return name
	}
	return name + " " + flowClip(version, flowNoticeNameRunes)
}

// newFlowCard is a card of a run. It belongs to no conversation: it waits in the
// user's own list.
func newFlowCard(id, owner, question string, body any, now, until int64) (AgentDecision, error) {
	raw, err := json.Marshal(body)
	expires := flowMoment(until)
	return AgentDecision{ID: id, Owner: owner, Question: question, Options: []string{"confirm", "reject"}, Context: string(raw),
		Persistent: true, Status: decisionPending, CreatedAt: flowMoment(now), ExpiresAt: &expires}, err
}

func newFlowCardID(now int64) string { return flowRunCardPrefix + newOpsID(flowMoment(now))[3:] }

// runCard is the card that confirms a run.
func (a *App) runCard(run flowRun, frozen flowFrozen) (AgentDecision, error) {
	def, plan := frozen.Definition, frozen.Plan
	until := run.CreatedAt + flowApprovalTTL.Milliseconds()
	body := wire.FlowRunCard{Action: wire.FlowCardRun, RunID: run.ID, PlanDigest: run.PlanDigest, Product: def.Product, Kind: run.Kind,
		VersionLabel: run.VersionLabel, Cap: plan.Cap, Steps: []wire.FlowCardStep{}, Machines: []string{}, Changes: frozen.Changes,
		ReleasedBefore: plan.ReleasedBefore, ExpiresAt: flowTime(until)}
	var kinds []string
	removes := 0
	for _, group := range []struct {
		name  string
		steps []wire.FlowStep
	}{{wire.FlowGroupSteps, def.Steps}, {wire.FlowGroupUndo, def.Undo}, {wire.FlowGroupAlways, def.Always}} {
		for _, step := range group.steps {
			if step.Entry != nil {
				name := a.machineDisplayName(step.Entry.Machine)
				if name == "" {
					name = step.Entry.Machine
				}
				if !slices.Contains(body.Machines, name) {
					body.Machines = append(body.Machines, name)
				}
			}
			i := slices.IndexFunc(plan.Asks, func(ask wire.FlowAsk) bool { return ask.StepID == step.ID })
			if i < 0 {
				continue
			}
			ask := plan.Asks[i]
			body.Steps = append(body.Steps, wire.FlowCardStep{StepID: step.ID, Group: group.name, Label: step.Label, Kind: step.Kind,
				Risk: ask.Risk, ServiceName: ask.ServiceName, Target: ask.Target, Cap: ask.Cap, Deletes: ask.Deletes, Separate: ask.Separate})
			if ask.Deletes != nil {
				removes += ask.Deletes.Max
				kinds = append(kinds, ask.Deletes.Kinds...)
			}
		}
	}
	if len(kinds) != 0 {
		slices.Sort(kinds)
		body.Deletes = &wire.FlowDeletes{Kinds: slices.Compact(kinds), Max: removes}
	}
	question := agenttext.T(a.accountAgentLocale(run.Owner), "flow.run.question."+run.Kind,
		agenttext.P{"what": flowProductVersion(frozen, run.VersionLabel)})
	return newFlowCard(run.DecisionID, run.Owner, question, body, run.CreatedAt, until)
}

// flowPin is what one step is held to. A run confirmed or granted against other
// values is not the same run.
type flowPin struct {
	Group         string `json:"group"`
	StepID        string `json:"stepId"`
	Plugin        string `json:"plugin,omitempty"`
	Tool          string `json:"tool,omitempty"`
	InstallDigest string `json:"installDigest,omitempty"`
	ServiceID     string `json:"serviceId,omitempty"`
	BindingEpoch  string `json:"bindingEpoch,omitempty"`
	Risk          string `json:"risk"`
	Script        string `json:"script,omitempty"`
}

func flowPins(frozen flowFrozen) []flowPin {
	def := frozen.Definition
	pins := []flowPin{}
	add := func(held flowFrozenStep, ref *wire.FlowTool) {
		pin := flowPin{Group: held.Group, StepID: held.StepID, Risk: held.Risk, InstallDigest: held.InstallDigest,
			ServiceID: held.ServiceID, BindingEpoch: held.BindingEpoch}
		if ref != nil {
			pin.Plugin, pin.Tool = ref.Plugin, ref.Name
		}
		if held.Script != nil {
			pin.Script = held.Script.Commit + ":" + held.Script.SHA256
		}
		pins = append(pins, pin)
	}
	for _, held := range frozen.Preflight {
		var ref *wire.FlowTool
		if i := slices.IndexFunc(def.Preflight, func(p wire.FlowPreflight) bool { return p.ID == held.StepID }); i >= 0 {
			ref = def.Preflight[i].Check.Tool
		}
		add(held, ref)
	}
	for _, held := range frozen.Steps {
		step, _ := flowGroupStep(def, held.Group, held.StepID)
		ref := step.Tool
		switch {
		case step.Check != nil:
			ref = step.Check.Tool
		case step.Hold != nil && step.Hold.While != nil:
			ref = step.Hold.While.Tool
		}
		add(held, ref)
	}
	return pins
}

// flowDrift names what changed since the pins were taken: "flow" for a newer
// version of the flow, "plugin" for a plugin, its account or what it may do.
// latest is zero when there is no stored flow to compare with.
func (a *App) flowDrift(ctx context.Context, owner, flowID string, latest int, pins []flowPin) ([]string, error) {
	var changed []string
	if latest != 0 {
		f, err := a.flowDefs().flow(ctx, owner, flowID)
		var refused *flows.Error
		switch {
		case errors.As(err, &refused):
			changed = append(changed, "flow")
		case err != nil:
			return nil, err
		case f.Version != latest:
			changed = append(changed, "flow")
		}
	}
	for _, pin := range pins {
		if pin.Plugin == "" || pin.InstallDigest == "" {
			continue
		}
		target, code, err := flowPlugins{a}.target(ctx, owner, wire.FlowTool{Plugin: pin.Plugin, Name: pin.Tool},
			flowFrozenStep{ServiceID: pin.ServiceID, BindingEpoch: pin.BindingEpoch})
		if err != nil {
			return nil, err
		}
		if code != "" || target.digest != pin.InstallDigest || opsRisk(target.tool) != pin.Risk {
			return append(changed, "plugin"), nil
		}
	}
	return changed, nil
}

// flowCardEnd is a card the run's transaction closes.
type flowCardEnd struct{ id, status, answer, by string }

// closeCard ends a card of this run, if it is still open, with the change that
// makes it moot.
func (t *flowTx) closeCard(id, status, answer string) {
	if id == "" {
		return
	}
	by := decisionByHost
	if status == decisionAnswered {
		by = decisionByUser
	}
	t.ends = append(t.ends, flowCardEnd{id, status, answer, by})
	t.cards = append(t.cards, id)
	if t.run.DecisionID == id {
		t.run.DecisionID = ""
	}
}

// resolveFlowCardTx ends a run's card if it is still open.
func resolveFlowCardTx(ctx context.Context, tx *sql.Tx, id, status, answer, by, via string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET status=?, answer=?, resolved_by=?, resolved_via=?, resolved_at=?
		WHERE id=? AND status='pending'`, status, sql.NullString{String: answer, Valid: answer != ""}, by, via, at, id)
	return err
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

// flowConfirm is the card of a confirm step and its answer, kept in the step's
// row.
type flowConfirm struct {
	Card   string `json:"card"`
	Digest string `json:"digest"`
	Until  int64  `json:"until"`
	Answer *bool  `json:"answer,omitempty"`
}

func readFlowConfirm(row flowRunStep) (mark flowConfirm) {
	_ = json.Unmarshal(row.Output, &mark)
	return mark
}

// driveConfirm stops a running run at a confirm step and asks the user.
func (a *App) driveConfirm(ctx context.Context, run flowRun, frozen flowFrozen, step wire.FlowStep, row flowRunStep, epoch int64) (flowWait, error) {
	question := agenttext.T(a.accountAgentLocale(run.Owner), "flow.confirm.question", agenttext.P{
		"what": flowProductVersion(frozen, run.VersionLabel), "step": flowLabel(a.accountAgentLocale(run.Owner), step.Label)})
	return a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
		// Without a database there are no cards, and a waiting step is already asked.
		if t.db == nil || row.State != wire.FlowStepPending {
			t.pause(wire.FlowReasonNeedsPerson)
			return nil
		}
		return t.askConfirm(step, row, question)
	})
}

// askConfirm waits for the step's own time or what is left of the pause,
// whichever ends first.
func (t *flowTx) askConfirm(step wire.FlowStep, row *flowRunStep, question string) error {
	row.Attempt++
	row.State, row.Code, row.StartedAt, row.FinishedAt = wire.FlowStepRunning, "", t.now, 0
	t.pause(wire.FlowReasonNeedsPerson)
	mark := flowConfirm{Card: newFlowCardID(t.now), Until: min(t.now+int64(step.TimeoutSec)*1000, t.run.PauseDeadlineAt)}
	mark.Digest = opsDigest([]byte(t.run.PlanDigest), []byte(mark.Card))
	card, err := newFlowCard(mark.Card, t.run.Owner, question, wire.FlowConfirmCard{Action: wire.FlowCardConfirm, RunID: t.run.ID,
		PlanDigest: mark.Digest, Product: t.frozen.Definition.Product, Kind: t.run.Kind, VersionLabel: t.run.VersionLabel,
		StepID: step.ID, Label: step.Label, ExpiresAt: flowTime(mark.Until)}, t.now, mark.Until)
	if err != nil {
		return err
	}
	if err := insertOpsDecisionCardTx(t.ctx, t.db, card); err != nil {
		return err
	}
	if row.Output, err = json.Marshal(mark); err != nil {
		return err
	}
	t.run.DecisionID = mark.Card
	t.cards = append(t.cards, mark.Card)
	return nil
}

// waitingConfirm is the confirm step the run is held at, if it is.
func (t *flowTx) waitingConfirm() (wire.FlowStep, *flowRunStep, flowConfirm, bool) {
	step, row, ok := flowCurrentStep(t.frozen.Definition, t.steps)
	if !ok || t.run.State != wire.FlowRunPaused || step.Kind != wire.FlowStepConfirm || row.State != wire.FlowStepRunning {
		return step, nil, flowConfirm{}, false
	}
	return step, t.row(row.Group, row.StepID), readFlowConfirm(row), true
}

// expireConfirm fails a confirm step nobody answered in time.
func (t *flowTx) expireConfirm() error {
	step, row, mark, ok := t.waitingConfirm()
	if !ok || mark.Card == "" || t.now < mark.Until {
		return nil
	}
	t.closeCard(mark.Card, decisionExpired, "")
	return t.failStep(step, row, wire.FlowReasonStepTimedOut)
}

// decideConfirm takes the answer to a confirm step's card, if digest is one:
// confirm goes on, reject stops the run. The same answer again changes nothing.
func (t *flowTx) decideConfirm(digest string, approve bool) (bool, error) {
	i := slices.IndexFunc(t.steps, func(row flowRunStep) bool {
		return row.Group == wire.FlowGroupSteps && digest != "" && readFlowConfirm(row).Digest == digest
	})
	if i < 0 {
		return false, nil
	}
	if mark := readFlowConfirm(t.steps[i]); mark.Answer != nil {
		if *mark.Answer == approve {
			return true, nil
		}
		return true, t.ended(wire.FlowErrRunEnded)
	}
	step, row, mark, ok := t.waitingConfirm()
	if !ok || mark.Digest != digest {
		return true, t.ended(wire.FlowErrPlanStale)
	}
	if t.now >= mark.Until {
		return true, t.expireConfirm()
	}
	answer := "reject"
	if approve {
		answer = "confirm"
	}
	mark.Answer = &approve
	var err error
	if row.Output, err = json.Marshal(mark); err != nil {
		return true, err
	}
	t.closeCard(mark.Card, decisionAnswered, answer)
	t.lookAtOnce()
	if !approve {
		return true, t.finish(wire.FlowRunStopped, wire.FlowReasonByUser)
	}
	t.doneStep(row, "")
	t.resume()
	return true, nil
}
