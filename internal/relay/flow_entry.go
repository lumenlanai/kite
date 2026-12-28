package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// A script step keeps one job id per attempt. The computer runs an id once and
// answers a repeat with its status, so sending again is also how a result that
// never arrived is fetched.

const (
	flowJobEvery  = 30 * time.Second
	flowJobRetry  = time.Second // first wait after a busy or not-started refusal
	flowLogOutput = "output"
	flowLogExit   = "exit" // text is the script's nonzero exit code
)

var errFlowStepMoved = errors.New("flow step is no longer waiting to be sent")

// flowEntryMark is what an open or ended script step remembers, in its row's Output.
type flowEntryMark struct {
	Dispatched bool `json:"dispatched,omitempty"` // the computer may have the job
	Missing    bool `json:"missing,omitempty"`    // it says it has no such job
	Retryable  bool `json:"retryable,omitempty"`  // the script reported being rate limited
	BusyRetry  int  `json:"busyRetry,omitempty"`  // consecutive busy or not-started refusals
}

func flowMark(row flowRunStep) (mark flowEntryMark) {
	_ = json.Unmarshal(row.Output, &mark)
	return mark
}

func (m flowEntryMark) encode() json.RawMessage {
	out, _ := json.Marshal(m)
	return out
}

func flowGroupStep(def wire.FlowDefinition, group, stepID string) (wire.FlowStep, bool) {
	list := def.Steps
	switch group {
	case wire.FlowGroupUndo:
		list = def.Undo
	case wire.FlowGroupAlways:
		list = def.Always
	}
	i := slices.IndexFunc(list, func(step wire.FlowStep) bool { return step.ID == stepID })
	if i < 0 {
		return wire.FlowStep{}, false
	}
	return list[i], true
}

// flowJobFor is the job of a step's present attempt, its arguments resolved.
func flowJobFor(run flowRun, frozen flowFrozen, steps []flowRunStep, step wire.FlowStep, row flowRunStep) (flowJobStep, error) {
	job := flowJobStep{RunID: run.ID, Group: row.Group, StepID: row.StepID, Attempt: row.Attempt, Owner: run.Owner,
		TimeoutSec: step.TimeoutSec, Open: row.State == wire.FlowStepRunning, Dispatched: flowMark(row).Dispatched}
	if step.Entry == nil {
		return job, errors.New("script step without a script")
	}
	job.Entry = *step.Entry
	if len(job.Entry.Args) == 0 {
		return job, nil
	}
	args, err := flowDecode(job.Entry.Args)
	if err != nil {
		return job, err
	}
	if args, err = flowResolve(args, frozen.Plan.Inputs, steps, ""); err != nil {
		return job, err
	}
	job.Entry.Args, err = json.Marshal(args)
	return job, err
}

// driveEntry starts a script step and keeps asking after it. A paused run asks
// only after what was already sent. until is when the run itself must be looked at.
func (a *App) driveEntry(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep,
	step wire.FlowStep, row flowRunStep, epoch, until int64) (flowWait, error) {
	if row.State == wire.FlowStepPending {
		if at := row.NextCheckAt; at > a.flowNow() { // a retry waits a little
			return flowWait{wake: min(at, max(until, a.flowNow())), rev: run.Rev}, nil
		}
		return a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
			row.State, row.StartedAt, row.NextCheckAt, row.Output = wire.FlowStepRunning, t.now, 0, nil
			row.Attempt++
			row.JobID = flows.JobID(flows.StepKey(t.run.ID, row.Group, row.StepID, row.Attempt))
			t.log(row.StepID, "running")
			return nil
		})
	}
	if flowMark(row).Missing {
		// It may have run: what it changed is not known.
		return a.changeStep(ctx, run.ID, epoch, row, true, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
			row.State, row.Code = wire.FlowStepUnknown, wire.FlowReasonNeedsPerson
			t.log(row.StepID, "unknown")
			t.halt(wire.FlowReasonNeedsPerson)
			return nil
		})
	}
	wake := func(at int64) flowWait {
		if until != 0 {
			at = min(at, until)
		}
		return flowWait{wake: at, rev: run.Rev}
	}
	now := a.flowNow()
	if now < row.NextCheckAt {
		return wake(row.NextCheckAt), nil
	}
	code := wire.FlowReasonStepFailed
	busyRetry := flowMark(row).BusyRetry
	if job, err := flowJobFor(run, frozen, steps, step, row); err == nil {
		if code, err = a.dispatchFlowJob(ctx, job); err != nil {
			return wake(now + flowTick.Milliseconds()), err
		}
	}
	return a.changeStep(ctx, run.ID, epoch, row, true, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
		// Never sent: stop here. Once sent it is waited for, whatever today's trouble.
		if code != "" && !flowMark(*row).Dispatched {
			switch {
			case t.run.State != wire.FlowRunRunning:
				return nil
			case code == wire.FlowReasonStepFailed:
				return t.failStep(step, row, code)
			}
			row.State, row.JobID = wire.FlowStepPending, ""
			t.pause(code)
			return nil
		}
		if flowMark(*row).BusyRetry == busyRetry {
			row.NextCheckAt = t.now + flowJobEvery.Milliseconds()
		}
		return nil
	})
}

// flowRunJobs is the run store as computer jobs see it.
type flowRunJobs struct{ a *App }

func (j flowRunJobs) FlowJobStep(ctx context.Context, jobID string) (flowJobStep, bool, error) {
	store := j.a.flowStore()
	runID, err := store.jobRun(ctx, jobID)
	if errors.Is(err, errFlowMissing) {
		return flowJobStep{}, false, nil
	}
	if err != nil {
		return flowJobStep{}, false, err
	}
	run, steps, err := store.get(ctx, "", runID)
	if err != nil {
		return flowJobStep{}, false, err
	}
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return flowJobStep{}, false, err
	}
	for _, row := range steps {
		if step, ok := flowGroupStep(frozen.Definition, row.Group, row.StepID); ok && row.JobID == jobID {
			job, err := flowJobFor(run, frozen, steps, step, row)
			return job, err == nil, err
		}
	}
	return flowJobStep{}, false, nil
}

// whileOpen changes the run only while that attempt is still unsettled.
func (j flowRunJobs) whileOpen(ctx context.Context, job flowJobStep, change flowStepChange) error {
	return j.a.flowStore().update(ctx, job.RunID, j.a.flowNow(), func(t *flowTx) error {
		row := t.row(job.Group, job.StepID)
		step, ok := flowGroupStep(t.frozen.Definition, job.Group, job.StepID)
		if !ok || row == nil || row.Attempt != job.Attempt || row.State != wire.FlowStepRunning {
			return nil
		}
		return change(t, step, row)
	})
}

// MarkFlowJobDispatched takes the run's lock, as stopping does, so a first send
// either comes before the stop or does not happen.
func (j flowRunJobs) MarkFlowJobDispatched(ctx context.Context, job flowJobStep) error {
	marked := false
	err := j.whileOpen(ctx, job, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
		// Stopping forbids a first send of the run's own steps, not of its cleanup.
		if t.run.State != wire.FlowRunRunning && (!flowCleaning(t.run.State) || row.Group == wire.FlowGroupSteps) {
			return nil
		}
		mark := flowMark(*row)
		mark.Dispatched, marked = true, true
		row.Output = mark.encode()
		return nil
	})
	if err == nil && !marked {
		err = errFlowStepMoved
	}
	return err
}

func (j flowRunJobs) FlowJobMissing(ctx context.Context, job flowJobStep) error {
	return j.whileOpen(ctx, job, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
		mark := flowMark(*row)
		mark.Missing = true
		row.Output = mark.encode()
		t.lookAtOnce()
		return nil
	})
}

// RetryFlowJob makes a refused attempt due again soon. The wait doubles up to
// the ordinary check interval so a computer that stays busy is not hammered.
func (j flowRunJobs) RetryFlowJob(ctx context.Context, job flowJobStep) (delay time.Duration, err error) {
	err = j.whileOpen(ctx, job, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
		mark := flowMark(*row)
		mark.Dispatched = false
		mark.BusyRetry++
		delay = flowJobRetryDelay(mark.BusyRetry)
		row.Output = mark.encode()
		row.NextCheckAt = t.now + delay.Milliseconds()
		t.lookAtOnce()
		return nil
	})
	return delay, err
}

func flowJobRetryDelay(attempt int) time.Duration {
	delay := flowJobRetry
	for i := 1; i < attempt && delay < flowJobEvery; i++ {
		delay *= 2
	}
	return min(delay, flowJobEvery)
}

// flowOutputEnd keeps the end of a script's output, where it says what happened.
func flowOutputEnd(text string) string {
	if len(text) > flowLogLineBytes {
		text = text[len(text)-flowLogLineBytes:]
		for len(text) > 0 && !utf8.RuneStart(text[0]) {
			text = text[1:]
		}
	}
	return strings.ToValidUTF8(text, "")
}

func (j flowRunJobs) SettleFlowJob(ctx context.Context, job flowJobStep, result flowJobResult) error {
	err := j.whileOpen(ctx, job, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
		t.lookAtOnce()
		if result.Tail != "" {
			t.events = append(t.events, wire.FlowEvent{StepID: row.StepID, Level: flowLogOutput, Text: flowOutputEnd(result.Tail)})
		}
		if result.ExitCode != nil && *result.ExitCode != 0 {
			t.events = append(t.events, wire.FlowEvent{StepID: row.StepID, Level: flowLogExit, Text: strconv.Itoa(*result.ExitCode)})
		}
		row.Output = nil
		switch {
		case result.State == wire.FlowStepDone:
			t.doneStep(row, "")
		case result.State == wire.FlowStepUnknown:
			row.State, row.Code = wire.FlowStepUnknown, result.Code
			t.log(row.StepID, "unknown")
			t.halt(result.Code)
		case result.Code == wire.FlowReasonNeedsPerson:
			// Whatever the step asks for on failure, a person looks first.
			row.State, row.Code, row.FinishedAt = wire.FlowStepFailed, result.Code, t.now
			t.log(row.StepID, "failed:"+result.Code)
			t.halt(result.Code)
		default:
			if result.Retryable {
				row.Output = flowEntryMark{Retryable: true}.encode()
			}
			if result.Retryable && t.autoRetry(step, row) {
				return nil
			}
			return t.failStep(step, row, result.Code)
		}
		return nil
	})
	if err == nil {
		j.a.kickSA(flowRunsJob)
	}
	return err
}
