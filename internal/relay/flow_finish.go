package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// A finishing run first waits for what already left, then runs its cleanup lists
// one step at a time. No step's failure stops the others. While a server may
// exist that nobody has found, the run does not end and keeps its slot.

const (
	// flowGroupFinish is a row every run has besides its steps: what the
	// cleanup remembers between rounds.
	flowGroupFinish = "finish"

	flowWaitForScript = 3 * time.Minute
	flowRetryEvery    = 5 * time.Minute
	flowRetryRounds   = 12
	flowProbeEvery    = time.Minute
	flowProbeLate     = 5 * time.Minute
	flowGoneGrace     = 10 * time.Minute
	flowReleaseSlack  = time.Minute
	flowCheckRedos    = 2
	flowParkedEvery   = 24 * time.Hour
	flowHandled       = "handled"
)

type flowBook struct {
	Since   int64  `json:"since,omitempty"`  // when the run began finishing
	Reason  string `json:"reason,omitempty"` // why it did
	Rounds  int    `json:"rounds,omitempty"` // automatic retries made
	RetryAt int64  `json:"retryAt,omitempty"`
	// Redo counts, by check, how often the write before it was made again.
	Redo map[string]int `json:"redo,omitempty"`
	// Open lists the cost steps whose server is still unaccounted for, Absent
	// those confirmed to have left none.
	Open   []string         `json:"open,omitempty"`
	Absent []string         `json:"absent,omitempty"`
	Probed map[string]int64 `json:"probed,omitempty"`
	Seen   map[string]bool  `json:"seen,omitempty"`  // whether the last probe found it; no entry: unreadable
	Asked  int              `json:"asked,omitempty"` // retries the user asked for
	// Retried counts, by step, the retries its limit allows that were used:
	// those of agents and applications and those made on their own. Redone lists
	// the steps put back for another attempt, Made the spending steps that were
	// carried out and still failed.
	Retried map[string]int  `json:"retried,omitempty"`
	Redone  map[string]bool `json:"redone,omitempty"`
	Made    map[string]bool `json:"made,omitempty"`
	// Judge lists the unknown writes and deletes the user may now judge.
	Judge    map[string]bool `json:"judge,omitempty"`
	Undo     *flowUndoAsk    `json:"undo,omitempty"`
	Answered *flowUndoAnswer `json:"answered,omitempty"`
}

func readFlowBook(steps []flowRunStep) (book flowBook) {
	for _, row := range steps {
		if row.Group == flowGroupFinish {
			_ = json.Unmarshal(row.Output, &book)
		}
	}
	return book
}

func (t *flowTx) setBook(book flowBook) {
	if row := t.row(flowGroupFinish, ""); row != nil {
		row.Output, _ = json.Marshal(book)
	}
}

func flowCleaning(state string) bool {
	return state == wire.FlowRunFinishing || state == wire.FlowRunCleanupFailed
}

type flowCleanStep struct {
	group string
	step  wire.FlowStep
}

// flowCleanSteps is what a run with this outcome cleans up, in order.
func flowCleanSteps(def wire.FlowDefinition, outcome string) (list []flowCleanStep) {
	if outcome == wire.FlowRunUndone {
		for _, step := range def.Undo {
			list = append(list, flowCleanStep{wire.FlowGroupUndo, step})
		}
	}
	for _, step := range def.Always {
		list = append(list, flowCleanStep{wire.FlowGroupAlways, step})
	}
	return list
}

// flowTouched reports whether anything left that may need cleaning up.
func flowTouched(def wire.FlowDefinition, steps []flowRunStep) bool {
	redone := readFlowBook(steps).Redone
	return slices.ContainsFunc(def.Steps, func(step wire.FlowStep) bool {
		if step.Kind != wire.FlowStepTool && step.Kind != wire.FlowStepEntry {
			return false
		}
		row := flowRowOf(steps, wire.FlowGroupSteps, step.ID)
		return redone[step.ID] || row.State != wire.FlowStepPending && row.State != wire.FlowStepSkipped
	})
}

func flowRowOf(steps []flowRunStep, group, id string) flowRunStep {
	for _, row := range steps {
		if row.Group == group && row.StepID == id {
			return row
		}
	}
	return flowRunStep{}
}

// flowStepValues are the values a step takes from the run.
func flowStepValues(step wire.FlowStep) (values []json.RawMessage) {
	switch {
	case step.Tool != nil:
		values = append(values, step.Tool.Args)
	case step.Entry != nil:
		values = append(values, step.Entry.Args)
	}
	check := step.Check
	if step.Hold != nil {
		check = step.Hold.While
	}
	if check != nil {
		values = append(values, check.Equals)
		if check.Tool != nil {
			values = append(values, check.Tool.Args)
		}
	}
	return values
}

// flowRefs lists the steps whose results this one reads.
func flowRefs(step wire.FlowStep) (ids []string) {
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			if from, ok := value["$from"].(string); ok {
				id, _, _ := strings.Cut(from, ".")
				ids = append(ids, id)
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	for _, raw := range flowStepValues(step) {
		if value, err := flowDecode(raw); err == nil {
			walk(value)
		}
	}
	return ids
}

func flowResolvable(step wire.FlowStep, inputs map[string]string, steps []flowRunStep) bool {
	for _, raw := range flowStepValues(step) {
		if len(raw) == 0 {
			continue
		}
		value, err := flowDecode(raw)
		if err == nil {
			// The release time is filled when the call leaves: it is never missing here.
			_, err = flowResolve(value, inputs, steps, "at send")
		}
		if err != nil {
			return false
		}
	}
	return true
}

// flowOpenServer is a cost step whose server has not been accounted for.
type flowOpenServer struct {
	id      string
	callID  string
	located bool // the result names what was made
	unknown bool
	gone    int64 // from when the vendor has released it
}

// flowCreates reads the resource kinds the tool of a call declares. It reports
// false when the plugin can no longer be read.
func (a *App) flowCreates(ctx context.Context, callID string) ([]string, bool) {
	call, err := a.opsCalls().get(ctx, callID)
	if err != nil {
		return nil, false
	}
	svc, err := a.mcp.store.getService(ctx, call.ServiceID)
	if err != nil || svc.AddonInstallID == "" {
		return nil, false
	}
	install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
	if err != nil {
		return nil, false
	}
	manifest, err := install.manifest()
	if err != nil {
		return nil, false
	}
	return manifest.Tools[call.Tool].Creates, true
}

// flowOpenServers lists the cost steps that may have left a server nobody has
// found: an unknown result, or a success naming nothing of a declared kind. One
// whose every delete step is done, or confirmed absent, is not listed.
func (a *App) flowOpenServers(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep, book flowBook) ([]flowOpenServer, error) {
	var open []flowOpenServer
	for _, step := range frozen.Definition.Steps {
		row := flowRowOf(steps, wire.FlowGroupSteps, step.ID)
		if step.Kind != wire.FlowStepTool || row.CallID == "" || slices.Contains(book.Absent, step.ID) {
			continue
		}
		result, err := a.readFlowCall(ctx, row.CallID)
		if err != nil {
			return nil, err
		}
		if result.risk != "cost" || result.status != "unknown" && result.status != "succeeded" {
			continue
		}
		kinds, readable := a.flowCreates(ctx, row.CallID)
		var created []flowCreated
		_ = json.Unmarshal(result.created, &created)
		located := readable && len(kinds) == 0 || !readable && len(created) > 0 ||
			slices.ContainsFunc(created, func(c flowCreated) bool { return slices.Contains(kinds, c.Kind) })
		if _, released := flowReleased(frozen.Definition, run.Outcome, steps, step.ID); released || result.status == "succeeded" && located {
			continue
		}
		releaseAt := row.NextCheckAt // what the request asked for, or earlier if read back so
		if releaseAt == 0 {
			releaseAt = max(run.ReleaseAt, run.DeadlineAt)
		}
		open = append(open, flowOpenServer{id: step.ID, callID: row.CallID, located: located,
			unknown: result.status == "unknown", gone: releaseAt + flowGoneGrace.Milliseconds()})
	}
	return open, nil
}

// flowReleased reports whether the delete steps that read a step are all done,
// and when the last of them was.
func flowReleased(def wire.FlowDefinition, outcome string, steps []flowRunStep, id string) (at int64, released bool) {
	for _, clean := range flowCleanSteps(def, outcome) {
		if clean.step.Tool == nil || clean.step.Tool.Deletes == nil || !slices.Contains(flowRefs(clean.step), id) {
			continue
		}
		row := flowRowOf(steps, clean.group, clean.step.ID)
		if row.State != wire.FlowStepDone {
			return 0, false
		}
		at, released = max(at, row.FinishedAt), true
	}
	return at, released
}

// probeFlowServer asks the plugin, by the call's own tag, whether what the call
// made is there. It reports answered false when the vendor could not be read.
func (a *App) probeFlowServer(ctx context.Context, callID string) (answered, present bool) {
	call, err := a.opsCalls().get(ctx, callID)
	if err != nil {
		return false, false
	}
	svc, err := a.mcp.store.getService(ctx, call.ServiceID)
	if err != nil || svc.AddonInstallID == "" {
		return false, false
	}
	install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
	if err != nil {
		return false, false
	}
	// Asked as unknown even after a success: a plugin reads the vendor only then.
	asked := call
	asked.Status, asked.AddonVersion = "unknown", install.Version
	reply, ok := a.askAddonReconcile(ctx, svc, install, asked)
	if !ok {
		return false, false
	}
	var made struct {
		Created []flowCreated `json:"created"`
	}
	_ = json.Unmarshal(reply.Result, &made)
	a.settleFlowReconcile(ctx, callID, reply.Status, reply.Result, reply.NotCreated)
	present = reply.Status == "succeeded" || len(made.Created) > 0
	// Only a plugin that says it looked and made nothing counts as "no server".
	return present || reply.Status == "unknown" && reply.NotCreated, present
}

// cleanPass is one look at a finishing run.
type cleanPass struct {
	a      *App
	ctx    context.Context
	run    flowRun
	frozen flowFrozen
	steps  []flowRunStep
	book   flowBook
	epoch  int64
	now    int64
}

// move changes the run while it is still being cleaned up.
func (p *cleanPass) move(change func(t *flowTx, book *flowBook) error) (flowWait, error) {
	err := p.a.moveFlow(p.ctx, p.run.ID, p.epoch, func(t *flowTx) error {
		if !flowCleaning(t.run.State) {
			return nil
		}
		book := readFlowBook(t.steps)
		if err := change(t, &book); err != nil {
			return err
		}
		t.setBook(book)
		return nil
	})
	return flowWait{again: true}, err
}

// moveRow changes one step's row if it is still as this pass saw it.
func (p *cleanPass) moveRow(seen flowRunStep, change func(t *flowTx, row *flowRunStep, book *flowBook) error) (flowWait, error) {
	return p.move(func(t *flowTx, book *flowBook) error {
		row := t.row(seen.Group, seen.StepID)
		if row == nil || row.State != seen.State || row.Attempt != seen.Attempt {
			return nil
		}
		return change(t, row, book)
	})
}

func (p *cleanPass) until(wake int64) flowWait { return flowWait{wake: wake, rev: p.run.Rev} }

func (p *cleanPass) tick() flowWait { return p.until(p.now + flowTick.Milliseconds()) }

func (a *App) driveFinishing(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep, epoch, now int64) (flowWait, error) {
	p := &cleanPass{a: a, ctx: ctx, run: run, frozen: frozen, steps: steps, book: readFlowBook(steps), epoch: epoch, now: now}
	if run.State == wire.FlowRunCleanupFailed && p.book.RetryAt != 0 && p.book.RetryAt <= now {
		return p.move(func(t *flowTx, book *flowBook) error {
			t.retryCleanup(book, true)
			book.Rounds++
			return nil
		})
	}
	stuck, wait, err := p.inFlight()
	if err != nil || wait != nil {
		return flowResult(wait), err
	}
	if !flowTouched(frozen.Definition, steps) {
		return p.move(func(t *flowTx, _ *flowBook) error { return t.settle() })
	}
	open, err := a.flowOpenServers(ctx, run, frozen, steps, p.book)
	if err != nil {
		return flowWait{}, err
	}
	if wait, err := p.probe(open); err != nil || wait != nil {
		return flowResult(wait), err
	}
	return p.walk(open, stuck)
}

func flowResult(wait *flowWait) flowWait {
	if wait == nil {
		return flowWait{}
	}
	return *wait
}

// inFlight records what came back of what had left. It returns a wait while
// something is still out, and stuck for a script that did not report in time.
func (p *cleanPass) inFlight() (stuck bool, wait *flowWait, err error) {
	waiting := false
	for _, step := range p.frozen.Definition.Steps {
		row := flowRowOf(p.steps, wire.FlowGroupSteps, step.ID)
		if row.State != wire.FlowStepRunning && row.State != wire.FlowStepUnknown {
			continue
		}
		var next flowWait
		switch {
		case step.Kind == wire.FlowStepTool && row.CallID != "":
			result, err := p.a.readFlowCall(p.ctx, row.CallID)
			if err != nil {
				return false, nil, err
			}
			switch {
			case result.status == "running":
				waiting = true
				continue
			case result.status == "confirmed" || result.status == "awaiting_confirmation":
				next, err = p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
					if _, err := t.voidCall(step, row.CallID, p.run.Code); err != nil {
						return err
					}
					row.State, row.FinishedAt = wire.FlowStepSkipped, t.now
					return nil
				})
				return false, &next, err
			case row.State == wire.FlowStepUnknown && result.status == "unknown":
				continue
			}
			next, err = p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error { return t.advance(step, row, result) })
			return false, &next, err
		case step.Kind == wire.FlowStepEntry && row.State == wire.FlowStepRunning:
			if flowMark(row).Missing {
				next, err = p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
					row.State, row.Code = wire.FlowStepUnknown, wire.FlowReasonNeedsPerson
					t.log(row.StepID, "unknown")
					return nil
				})
				return false, &next, err
			}
			job, err := flowJobFor(p.run, p.frozen, p.steps, step, row)
			if err != nil {
				return false, nil, err
			}
			p.a.cancelFlowJob(job) // repeated each round until the computer reports
			if p.now < p.book.Since+flowWaitForScript.Milliseconds() {
				waiting = true
			} else {
				stuck = true
			}
		}
	}
	if waiting {
		next := p.tick()
		return stuck, &next, nil
	}
	return stuck, nil, nil
}

// probe asks after one open server that is due: each minute until the vendor has
// released it, every five after. Only then does an empty answer count.
func (p *cleanPass) probe(open []flowOpenServer) (*flowWait, error) {
	for _, server := range open {
		every := flowProbeEvery
		if p.now >= server.gone {
			every = flowProbeLate
		}
		last := p.book.Probed[server.id]
		if last != 0 && p.now < last+every.Milliseconds() && (p.now < server.gone || last >= server.gone) {
			continue
		}
		answered, present := p.a.probeFlowServer(p.ctx, server.callID)
		next, err := p.move(func(t *flowTx, book *flowBook) error {
			if book.Probed == nil {
				book.Probed, book.Seen = map[string]int64{}, map[string]bool{}
			}
			book.Probed[server.id] = t.now
			delete(book.Seen, server.id)
			if !answered {
				return nil
			}
			if book.Seen == nil {
				book.Seen = map[string]bool{}
			}
			book.Seen[server.id] = present
			if !present && t.now >= server.gone {
				book.Absent = append(book.Absent, server.id)
				t.log(server.id, "server_absent")
			}
			return nil
		})
		return &next, err
	}
	return nil, nil
}

// openCode is why a run that still looks for a server has not ended.
func (p *cleanPass) openCode(open []flowOpenServer) string {
	code := wire.FlowReasonResultUnknown
	for _, server := range open {
		if p.now < server.gone || p.book.Probed[server.id] < server.gone {
			continue
		}
		if _, answered := p.book.Seen[server.id]; !answered {
			return wire.FlowReasonVendorUnreachable
		}
		code = wire.FlowReasonReleaseOverdue
	}
	return code
}

// deferred reports whether a cleanup step has to wait for a server to be found.
func (p *cleanPass) deferred(step wire.FlowStep, open []flowOpenServer) bool {
	refs := flowRefs(step)
	if len(refs) == 0 {
		return len(open) != 0 && step.Tool != nil && step.Tool.Deletes != nil
	}
	return slices.ContainsFunc(open, func(server flowOpenServer) bool {
		return slices.Contains(refs, server.id) &&
			(!server.located || !server.unknown || !flowResolvable(step, p.frozen.Plan.Inputs, p.steps))
	})
}

// madeNothing reports whether a step this one reads is known to have left
// nothing behind, so there is nothing for this one to clean.
func (p *cleanPass) madeNothing(step wire.FlowStep) bool {
	return slices.ContainsFunc(flowRefs(step), func(id string) bool {
		row := flowRowOf(p.steps, wire.FlowGroupSteps, id)
		var created []flowCreated
		_ = json.Unmarshal(row.Created, &created)
		return slices.Contains(p.book.Absent, id) || row.State == wire.FlowStepPending || row.State == wire.FlowStepSkipped ||
			row.State == wire.FlowStepFailed && len(created) == 0
	})
}

// walk moves the first cleanup step that can move, and when none can, says where
// the run stands.
func (p *cleanPass) walk(open []flowOpenServer, stuck bool) (flowWait, error) {
	list := flowCleanSteps(p.frozen.Definition, p.run.Outcome)
	failed, pending := stuck, false
	wake := p.now + flowParkedEvery.Milliseconds()
	for i, clean := range list {
		row := flowRowOf(p.steps, clean.group, clean.step.ID)
		switch row.State {
		case wire.FlowStepFailed, wire.FlowStepUnknown:
			failed = true
		case wire.FlowStepPending:
			switch {
			case p.madeNothing(clean.step):
				return p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
					row.State, row.FinishedAt = wire.FlowStepSkipped, t.now
					return nil
				})
			case p.deferred(clean.step, open):
				pending = true
			default:
				return p.start(clean, row)
			}
		case wire.FlowStepRunning:
			var before flowCleanStep
			if i > 0 && list[i-1].group == clean.group {
				before = list[i-1]
			}
			wait, parked, err := p.running(clean, before, row)
			if err != nil || !parked {
				return wait, err
			}
			// A computer that is offline leaves the script's cleanup unfinished.
			failed = failed || clean.step.Kind == wire.FlowStepEntry
			pending = true
			wake = min(wake, wait.wake)
		}
	}
	return p.land(open, failed, pending, stuck, wake)
}

// land settles the run, or records why it cannot yet.
func (p *cleanPass) land(open []flowOpenServer, failed, pending, stuck bool, wake int64) (flowWait, error) {
	if !failed && !pending && len(open) == 0 {
		return p.move(func(t *flowTx, _ *flowBook) error { return t.settle() })
	}
	state, code, retryAt := p.run.State, p.book.Reason, p.book.RetryAt
	ids := []string{}
	for _, server := range open {
		ids = append(ids, server.id)
		every := flowProbeEvery
		if p.now >= server.gone {
			every = flowProbeLate
		} else {
			wake = min(wake, server.gone)
		}
		wake = min(wake, p.book.Probed[server.id]+every.Milliseconds())
	}
	switch {
	case failed:
		state = wire.FlowRunCleanupFailed
		if retryAt == 0 && p.book.Rounds < flowRetryRounds {
			retryAt = p.now + flowRetryEvery.Milliseconds()
		}
	case !pending:
		state = wire.FlowRunFinishing
	}
	if len(open) != 0 {
		code = p.openCode(open)
	}
	if state != p.run.State || code != p.run.Code || retryAt != p.book.RetryAt || !slices.Equal(ids, p.book.Open) {
		return p.move(func(t *flowTx, book *flowBook) error {
			if t.run.State != state {
				t.log("", state)
			}
			t.run.State, t.run.Code, book.RetryAt, book.Open = state, code, retryAt, ids
			return nil
		})
	}
	if retryAt != 0 {
		wake = min(wake, retryAt)
	}
	if stuck {
		wake = min(wake, p.now+flowJobEvery.Milliseconds())
	}
	return p.until(max(wake, p.now+flowTick.Milliseconds())), nil
}

// start begins a cleanup step. A step that cannot start has failed; the others go on.
func (p *cleanPass) start(clean flowCleanStep, row flowRunStep) (flowWait, error) {
	step := clean.step
	switch step.Kind {
	case wire.FlowStepTool:
		var call opsCall
		code := wire.FlowReasonDependencyBlocked
		if tools := p.a.flow.tools; tools != nil {
			var err error
			if call, code, err = tools.call(p.ctx, p.run, p.frozen, step, p.steps); err != nil {
				p.a.warnFlow("A cleanup call could not be made", p.run.ID, err, zap.String("step", step.ID))
				code = wire.FlowReasonStepFailed
			}
		}
		return p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
			if code != "" {
				row.Attempt++
				return t.failStep(step, row, code)
			}
			return t.insertCall(call, step, row)
		})
	case wire.FlowStepCheck, wire.FlowStepEntry:
		return p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
			row.State, row.StartedAt, row.NextCheckAt, row.Output = wire.FlowStepRunning, t.now, 0, nil
			row.Attempt++
			switch {
			case step.Kind == wire.FlowStepEntry:
				row.JobID = flows.JobID(flows.StepKey(t.run.ID, row.Group, row.StepID, row.Attempt))
			case step.Check != nil:
				row.NextCheckAt = t.now + flowEvery(step.Check.EverySec)
			}
			t.log(row.StepID, "running")
			return nil
		})
	}
	return p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
		row.State, row.FinishedAt = wire.FlowStepSkipped, t.now
		return nil
	})
}

// running moves a cleanup step that has started. parked means it waits for
// someone else and the steps after it go ahead.
func (p *cleanPass) running(clean, before flowCleanStep, row flowRunStep) (wait flowWait, parked bool, err error) {
	switch clean.step.Kind {
	case wire.FlowStepTool:
		return p.runningTool(clean.step, row)
	case wire.FlowStepEntry:
		return p.runningEntry(clean.step, row)
	}
	return p.runningCheck(clean.step, before, row)
}

func (p *cleanPass) runningTool(step wire.FlowStep, row flowRunStep) (flowWait, bool, error) {
	result, err := p.a.readFlowCall(p.ctx, row.CallID)
	if err != nil {
		return p.tick(), false, err
	}
	fail := func(code string) (flowWait, bool, error) {
		wait, err := p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
			if _, err := t.voidCall(step, row.CallID, code); err != nil {
				return err
			}
			return t.failStep(step, row, code)
		})
		return wait, false, err
	}
	switch tools := p.a.flow.tools; {
	case result.status == "running":
		return p.tick(), false, nil
	case result.status == "awaiting_confirmation":
		// An unanswered card must not hold the run for ever. One put up after the
		// limit still gets a while to be answered.
		due := p.book.Since + flowParkedEvery.Milliseconds()
		if p.run.ReleaseAt != 0 {
			due = p.run.ReleaseAt + flowGoneGrace.Milliseconds()
		}
		if p.now >= max(due, row.StartedAt+flowGoneGrace.Milliseconds()) {
			return fail(wire.FlowReasonStepTimedOut)
		}
		return p.until(p.now + flowTick.Milliseconds()), true, nil
	case result.status != "confirmed":
		wait, err := p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error { return t.advance(step, row, result) })
		return wait, false, err
	case tools == nil:
		return fail(wire.FlowReasonDependencyBlocked)
	default:
		// Certainly not sent: take it over and check it again before sending.
		if _, err := p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error { return t.takeCall(row.CallID) }); err != nil {
			return p.tick(), false, err
		}
		send, code, err := tools.prepare(p.ctx, p.run, p.frozen, step, row.CallID)
		if err != nil {
			p.a.warnFlow("A cleanup call could not be checked", p.run.ID, err, zap.String("call", row.CallID))
			code = wire.FlowReasonStepFailed
		}
		if code != "" {
			return fail(code)
		}
		sent, err := p.a.sendFlowCall(p.ctx, p.run.ID, row.CallID, p.epoch, send)
		if err != nil || !sent {
			return p.tick(), false, err
		}
		return flowWait{again: true}, false, nil
	}
}

func (p *cleanPass) runningEntry(step wire.FlowStep, row flowRunStep) (flowWait, bool, error) {
	if flowMark(row).Missing {
		wait, err := p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
			row.State, row.Code = wire.FlowStepUnknown, wire.FlowReasonNeedsPerson
			t.log(row.StepID, "unknown")
			return nil
		})
		return wait, false, err
	}
	job, err := flowJobFor(p.run, p.frozen, p.steps, step, row)
	code := wire.FlowReasonStepFailed
	busyRetry := flowMark(row).BusyRetry
	if err == nil {
		offline := flowMark(row).Dispatched && !p.a.hub.DaemonOnline(job.Entry.Machine)
		if p.now < row.NextCheckAt {
			return p.until(row.NextCheckAt), offline, nil
		}
		if code, err = p.a.dispatchFlowJob(p.ctx, job); err != nil {
			return p.tick(), false, err
		}
	}
	wait, err := p.moveRow(row, func(t *flowTx, row *flowRunStep, _ *flowBook) error {
		if code != "" && !flowMark(*row).Dispatched {
			return t.failStep(step, row, code)
		}
		if flowMark(*row).BusyRetry == busyRetry {
			row.NextCheckAt = t.now + flowJobEvery.Milliseconds()
		}
		return nil
	})
	return wait, false, err
}

// runningCheck reads until the value is as expected. When what it reads is
// wrong and the step before it is a write, that write is made again, twice at
// most: it may have been overtaken by one sent before the run stopped. While the step before it
// has no result, because it waits for a confirmation or has not started, the
// check only keeps reading: it neither fails nor makes that step again, and it
// lets the steps after it go on.
func (p *cleanPass) runningCheck(step wire.FlowStep, before flowCleanStep, row flowRunStep) (flowWait, bool, error) {
	if step.Check == nil {
		return flowWait{}, false, errors.New("check step without a check")
	}
	moved := func(change func(*flowTx, *flowRunStep, *flowBook) error) (flowWait, bool, error) {
		wait, err := p.moveRow(row, change)
		return wait, false, err
	}
	fail := func(code string) (flowWait, bool, error) {
		return moved(func(t *flowTx, row *flowRunStep, _ *flowBook) error { return t.failStep(step, row, code) })
	}
	var write flowRunStep
	if before.step.ID != "" {
		write = flowRowOf(p.steps, before.group, before.step.ID)
	}
	open := write.State == wire.FlowStepPending || write.State == wire.FlowStepRunning
	deadline := row.StartedAt + int64(step.TimeoutSec)*1000
	if !open && p.now >= deadline {
		return fail(wire.FlowReasonCheckMismatch)
	}
	if p.now < row.NextCheckAt {
		if !open {
			return p.until(min(row.NextCheckAt, deadline)), false, nil
		}
		return p.until(row.NextCheckAt), true, nil
	}
	reading, readErr := p.a.runFlowCheck(p.ctx, p.run, p.frozen, *step.Check, p.steps)
	risk := ""
	if before.step.Kind == wire.FlowStepTool && write.CallID != "" {
		result, err := p.a.readFlowCall(p.ctx, write.CallID)
		if err != nil {
			return flowWait{}, false, err
		}
		risk = result.risk
	}
	later := func(t *flowTx, row *flowRunStep, _ *flowBook) error {
		if open {
			row.StartedAt = t.now // its time runs from when there is something to check
		}
		row.NextCheckAt = t.now + flowEvery(step.Check.EverySec)
		return nil
	}
	switch {
	case readErr != nil:
	case reading.met:
		return moved(func(t *flowTx, row *flowRunStep, _ *flowBook) error {
			t.doneStep(row, "")
			// What the check sees proves the write before it, whatever its reply
			// said. What spends, deletes or runs is decided by its own result.
			if prior := t.row(before.group, before.step.ID); risk == "write" &&
				(prior.State == wire.FlowStepFailed || prior.State == wire.FlowStepUnknown) {
				t.doneStep(prior, "")
			}
			return nil
		})
	case open:
		return moved(later)
	case reading.code != "":
		return fail(reading.code)
	case risk == "write" && write.Code != wire.FlowReasonStepTimedOut && p.book.Redo[step.ID] < flowCheckRedos:
		return moved(func(t *flowTx, row *flowRunStep, book *flowBook) error {
			if book.Redo == nil {
				book.Redo = map[string]int{}
			}
			book.Redo[step.ID]++
			prior := t.row(write.Group, write.StepID)
			prior.State, prior.Code, prior.CallID, prior.FinishedAt = wire.FlowStepPending, "", "", 0
			row.State, row.NextCheckAt = wire.FlowStepPending, 0
			t.log(write.StepID, "again")
			return nil
		})
	case reading.failed != "" || risk == "write":
		return fail(wire.FlowReasonCheckMismatch)
	}
	return moved(later)
}

// retryCleanup puts back the cleanup steps that did not succeed.
func (t *flowTx) retryCleanup(book *flowBook, unprompted bool) {
	for _, clean := range flowCleanSteps(t.frozen.Definition, t.run.Outcome) {
		row := t.row(clean.group, clean.step.ID)
		if row == nil || row.State != wire.FlowStepFailed && row.State != wire.FlowStepUnknown {
			continue
		}
		// An unknown result of a step that spends is never made again.
		if row.State == wire.FlowStepUnknown && clean.step.Tool != nil && clean.step.Tool.Cap != nil {
			continue
		}
		// A card nobody answered is not put up again unprompted, unless there is
		// nothing left for the step to do.
		if unprompted && clean.step.Kind == wire.FlowStepTool && row.Code == wire.FlowReasonStepTimedOut &&
			!slices.ContainsFunc(flowRefs(clean.step), func(id string) bool { return slices.Contains(book.Absent, id) }) {
			continue
		}
		row.State, row.Code, row.CallID, row.JobID, row.Output, row.NextCheckAt, row.FinishedAt = wire.FlowStepPending, "", "", "", nil, 0, 0
	}
	book.RetryAt, book.Redo = 0, nil
	t.log("", "retry")
}

// settle lands a finishing run on its outcome. Cards of its cleanup are taken back.
func (t *flowTx) settle() error {
	for _, clean := range flowCleanSteps(t.frozen.Definition, t.run.Outcome) {
		row := t.row(clean.group, clean.step.ID)
		if row == nil || row.State != wire.FlowStepPending && row.State != wire.FlowStepRunning {
			continue
		}
		if row.CallID != "" {
			if _, err := t.voidCall(clean.step, row.CallID, t.run.Outcome); err != nil {
				return err
			}
		}
		row.State, row.FinishedAt = wire.FlowStepSkipped, t.now
	}
	t.run.State, t.run.Code, t.run.FinishedAt = t.run.Outcome, readFlowBook(t.steps).Reason, t.now
	t.log("", t.run.Outcome)
	return nil
}

// handled takes the user's word that what did not clean up has been dealt with.
func (t *flowTx) handled() error {
	groups := []flowCleanStep{}
	for _, step := range t.frozen.Definition.Steps {
		groups = append(groups, flowCleanStep{wire.FlowGroupSteps, step})
	}
	for _, clean := range append(groups, flowCleanSteps(t.frozen.Definition, t.run.Outcome)...) {
		row := t.row(clean.group, clean.step.ID)
		if row == nil {
			continue
		}
		open := row.State == wire.FlowStepRunning && clean.step.Kind == wire.FlowStepEntry
		if clean.group != wire.FlowGroupSteps {
			open = open || row.State == wire.FlowStepFailed || row.State == wire.FlowStepUnknown
		}
		if open {
			row.State, row.Code, row.FinishedAt = wire.FlowStepSkipped, flowHandled, t.now
		}
	}
	return t.settle()
}

// checkReleaseTime holds a new server to the release time asked for, which
// row.NextCheckAt carries. A time that cannot be read, or a later one, ends the
// run at once; an earlier one brings the deadline forward.
func (t *flowTx) checkReleaseTime(row *flowRunStep, output json.RawMessage) error {
	var read struct {
		ReleaseAt string `json:"releaseAt"`
	}
	_ = json.Unmarshal(output, &read)
	at, err := time.Parse(time.RFC3339, read.ReleaseAt)
	if err != nil {
		at, err = time.Parse("2006-01-02T15:04Z07:00", read.ReleaseAt)
	}
	switch got := at.UnixMilli(); {
	case err != nil || got > row.NextCheckAt+flowReleaseSlack.Milliseconds():
		return t.finish(wire.FlowRunFailed, wire.FlowReasonCheckMismatch)
	case got < row.NextCheckAt:
		row.NextCheckAt, t.run.ReleaseAt = got, got
		t.run.DeadlineAt = min(t.run.DeadlineAt, got-flowReleaseMargin.Milliseconds())
	}
	return nil
}
