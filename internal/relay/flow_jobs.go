package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// flowJobStep is the step that sent a job to a computer, as the confirmation of
// its run froze it. Entry.Args are already resolved to literals.
type flowJobStep struct {
	RunID, Group, StepID string
	Attempt              int
	Owner                string
	Entry                wire.FlowEntry
	TimeoutSec           int
	Open                 bool // the step is still waiting for this job
}

// flowJobResult is what a finished (or refused) job means for its step.
type flowJobResult struct {
	State     string // a wire.FlowStep* state
	Code      string // why, unless done; needs_person pauses the run whatever onFail says
	Retryable bool   // the script reported that it was rate limited
	ExitCode  *int
	Tail      string // end of the output, redacted
}

// flowJobStore is what computer jobs need from the run store.
type flowJobStore interface {
	FlowJobStep(ctx context.Context, jobID string) (flowJobStep, bool, error)
	// SettleFlowJob writes the result only while that attempt is still open.
	SettleFlowJob(ctx context.Context, step flowJobStep, result flowJobResult) error
}

func (s flowJobStep) jobID() string {
	return flows.JobID(flows.StepKey(s.RunID, s.Group, s.StepID, s.Attempt))
}

// jobStart builds the frame from the frozen step. The script arguments may only
// name the values listed here: what runs is never taken from them.
func (s flowJobStep) jobStart() (wire.JobStart, bool) {
	var args struct {
		Version        string `json:"version"`
		RC             string `json:"rc"`
		To             string `json:"to"`
		Stage          string `json:"stage"`
		ObserveMinutes int    `json:"observeMinutes"`
	}
	if len(s.Entry.Args) > 0 {
		dec := json.NewDecoder(bytes.NewReader(s.Entry.Args))
		dec.DisallowUnknownFields()
		if dec.Decode(&args) != nil {
			return wire.JobStart{}, false
		}
	}
	req := wire.JobStart{
		JobID: s.jobID(), Entry: s.Entry.Entry, Mode: s.Entry.Mode,
		ScriptSHA256: s.Entry.Script.SHA256, SourceCommit: s.Entry.Script.Commit,
		Version: args.Version, RC: args.RC, To: args.To, Stage: args.Stage,
		ObserveMinutes: args.ObserveMinutes, TimeoutSeconds: s.TimeoutSec,
	}
	code, _ := wire.ValidateJobStart(req)
	return req, code == ""
}

// dispatchFlowJob sends a step's job and returns why it could not, or "". The
// computer runs a job id once and answers a repeat with its current status, so
// the executor also calls this to fetch a result it may have missed.
func (a *App) dispatchFlowJob(step flowJobStep) string {
	req, ok := step.jobStart()
	if !ok {
		return wire.FlowReasonStepFailed
	}
	machine := step.Entry.Machine
	if !a.ownsMachine(step.Owner, machine) {
		return wire.FlowReasonDependencyBlocked
	}
	if !a.hub.DaemonOnline(machine) {
		return wire.FlowReasonMachineOffline
	}
	// Only a Linux computer with a registered script reports this.
	if !a.hub.DaemonSupportsReleaseJob(machine) {
		return wire.FlowReasonDependencyBlocked
	}
	frame, err := wire.NewFrame(wire.TypeJobStart, req)
	if err != nil {
		return wire.FlowReasonStepFailed
	}
	if !a.hub.SendToDaemon(machine, frame) {
		return wire.FlowReasonMachineOffline
	}
	return ""
}

// routeJobStatus hands a job status to whoever sent the job.
func (a *App) routeJobStatus(machineID string, f wire.Frame) {
	var st wire.JobStatus
	if f.Decode(&st) != nil {
		return
	}
	if strings.HasPrefix(st.JobID, flows.JobPrefix) {
		a.onFlowJobStatus(machineID, st)
		return
	}
	// compat: T-36. Every other job belongs to the receiver registered through RegisterReleaseJobStatus.
	if a.onMachineJobStatus != nil {
		a.onMachineJobStatus(machineID, st)
	}
}

// onFlowJobStatus settles the step that is waiting for this job. A report from
// another computer, or for an attempt that is no longer open, changes nothing.
func (a *App) onFlowJobStatus(machineID string, st wire.JobStatus) {
	if a.flowJobs == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	step, found, err := a.flowJobs.FlowJobStep(ctx, st.JobID)
	if err != nil {
		a.log.Warn("flow job status: read step", zap.String("jobId", st.JobID), zap.Error(err))
		return
	}
	if !found || !step.Open || step.Entry.Machine != machineID || step.jobID() != st.JobID {
		return
	}
	result, settled := flowJobOutcome(step, st)
	if !settled {
		return
	}
	result.Tail = flowJobTail(st.StdoutTail)
	if err := a.flowJobs.SettleFlowJob(ctx, step, result); err != nil {
		a.log.Warn("flow job status: settle step", zap.String("jobId", st.JobID), zap.Error(err))
	}
}

// flowJobOutcome turns a job status into a step result. It reports false while
// there is nothing to write yet.
func flowJobOutcome(step flowJobStep, st wire.JobStatus) (flowJobResult, bool) {
	r := flowJobResult{State: wire.FlowStepFailed, Code: wire.FlowReasonStepFailed, ExitCode: st.ExitCode}
	req, ok := step.jobStart()
	if !ok {
		return r, false
	}
	// The computer checked the commit and digest before starting. What it says it
	// ran must still be what the step asked for.
	if (st.Entry != "" && st.Entry != req.Entry) || (st.Mode != "" && st.Mode != req.Mode) ||
		(st.Version != "" && st.Version != req.Version) ||
		(st.CheckoutSync != nil && st.CheckoutSync.ToCommit != req.SourceCommit) {
		r.State, r.Code = wire.FlowStepUnknown, wire.FlowReasonScriptMismatch
		return r, true
	}
	switch st.State {
	case wire.JobStateSucceeded:
		r.State, r.Code = wire.FlowStepDone, ""
	case wire.JobStateFailed:
		// Script exit codes: 1 rolled itself back, 3 a condition was not met,
		// 4 rate limited; 2 and everything else need a person.
		switch {
		case st.ExitCode != nil && (*st.ExitCode == 1 || *st.ExitCode == 3):
		case st.ExitCode != nil && *st.ExitCode == 4:
			r.Retryable = true
		default:
			r.Code = wire.FlowReasonNeedsPerson
		}
	case wire.JobStateTimedOut:
		r.Code = wire.FlowReasonStepTimedOut
	case wire.JobStateLost, wire.JobStateCancelled:
		// It stopped half way: what it changed is not known.
		r.State, r.Code = wire.FlowStepUnknown, wire.FlowReasonNeedsPerson
	case wire.JobStateRejected:
		// Nothing ran.
		switch st.RejectCode {
		case wire.JobRejectBusy, wire.JobRejectStartFailed:
			return r, false // passing: the next dispatch asks again
		case wire.JobRejectUnsupported, wire.JobRejectUnknownEntry, wire.JobRejectScriptMissing:
			r.Code = wire.FlowReasonDependencyBlocked
		case wire.JobRejectBadRequest:
		default:
			r.Code = wire.FlowReasonScriptMismatch
		}
	default:
		return r, false
	}
	return r, true
}

// flowJobTail redacts the output again on this side and keeps its end.
func flowJobTail(out string) string {
	b := redact.Terminal([]byte(out))
	if len(b) > wire.JobTailMaxBytes {
		b = b[len(b)-wire.JobTailMaxBytes:]
		for len(b) > 0 && !utf8.RuneStart(b[0]) {
			b = b[1:]
		}
	}
	return strings.ToValidUTF8(string(b), "")
}
