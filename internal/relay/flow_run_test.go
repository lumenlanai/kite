package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// flowTestTools stands in for the plugins. A step named in holdPrepare or
// holdSend stops there until released, one value on release for each.
type flowTestTools struct {
	app                   *App
	sends                 *atomic.Int32
	holdPrepare, holdSend string
	lost                  string // the step whose reply never comes back
	held, release         chan struct{}
	reading               atomic.Value // string: what a read-only tool returns
}

func newFlowTestTools(app *App, sends *atomic.Int32) *flowTestTools {
	tools := &flowTestTools{app: app, sends: sends, held: make(chan struct{}, 1), release: make(chan struct{})}
	app.flow.tools = tools
	return tools
}

func (f *flowTestTools) wait(ctx context.Context) {
	f.held <- struct{}{}
	select {
	case <-f.release:
	case <-ctx.Done():
	}
}

func (f *flowTestTools) call(_ context.Context, run flowRun, _ flowFrozen, step wire.FlowStep, _ []flowRunStep) (opsCall, string, error) {
	call := opsCall{Scope: "user", ScopeID: run.Owner, ServiceID: "svc-flow", Tool: step.ID, Risk: "cost", ArgsSHA: opsDigest([]byte(step.ID))}
	return call, "", nil
}

func (f *flowTestTools) prepare(ctx context.Context, _ flowRun, _ flowFrozen, step wire.FlowStep, callID string) (flowSend, string, error) {
	if f.holdPrepare == step.ID {
		f.wait(ctx)
	}
	return flowSend{send: func(ctx context.Context, _ int64) error {
		f.sends.Add(1)
		if f.holdSend == step.ID {
			f.wait(ctx)
		}
		if f.lost == step.ID {
			return context.DeadlineExceeded
		}
		return f.record(context.WithoutCancel(ctx), callID, step.ID)
	}}, "", nil
}

func (f *flowTestTools) record(ctx context.Context, callID, stepID string) error {
	store := f.app.opsCalls()
	call, err := store.get(ctx, callID)
	if err != nil {
		return err
	}
	call.Status, call.FinishedAt, call.Code = "succeeded", mcpNow(), map[string]string{"two": flowOutputTooLarge}[stepID]
	return store.receipt(ctx, call, "running")
}

func flowTestRow(steps []flowRunStep, id string) flowRunStep {
	return steps[slices.IndexFunc(steps, func(row flowRunStep) bool { return row.StepID == id })]
}

func (f *flowTestTools) read(context.Context, flowRun, flowFrozen, wire.FlowTool, []flowRunStep) (json.RawMessage, string, error) {
	text, _ := f.reading.Load().(string)
	return json.RawMessage(text), "", nil
}

func flowTestDefinition(product string, steps ...wire.FlowStep) wire.FlowDefinition {
	return wire.FlowDefinition{Schema: 1, Product: wire.FlowProduct{ID: product, Name: product}, Kind: wire.FlowKindRelease,
		Limits: wire.FlowLimits{Minutes: 60}, Steps: steps}
}

func flowTestToolStep(id string) wire.FlowStep {
	return wire.FlowStep{ID: id, Kind: wire.FlowStepTool, TimeoutSec: 60, Tool: &wire.FlowTool{Cap: &wire.Money{AmountMinor: 100, Currency: "CNY"}}}
}

// flowTestPlanner freezes the definition registered under the flow's id.
func flowTestPlanner(app *App, defs map[string]wire.FlowDefinition) {
	app.flow.planner = func(_ context.Context, _ string, in wire.RunInput) (flowFrozen, error) {
		return flowFrozen{App: "release", Definition: defs[in.FlowID], Plan: wire.FlowPlan{PlanDigest: "digest-" + in.FlowID,
			FlowID: in.FlowID, Version: 1, Inputs: in.Inputs, Cap: wire.FlowCap{Total: wire.Money{AmountMinor: 200, Currency: "CNY"}}}}, nil
	}
}

type flowTestClock struct{ ms atomic.Int64 }

func (c *flowTestClock) use(apps ...*App) {
	c.ms.Store(time.Now().UnixMilli())
	for _, app := range apps {
		app.flow.clock = func() time.Time { return time.UnixMilli(c.ms.Load()) }
	}
}

func (c *flowTestClock) pass(d time.Duration) { c.ms.Add(d.Milliseconds()) }

func flowTickOnce(t *testing.T, app *App) {
	t.Helper()
	app.tickFlows(t.Context())
	app.flow.wg.Wait()
}

func flowTestRequest(flow string) wire.RequestRun {
	return wire.RequestRun{FlowID: flow, Inputs: map[string]string{}, PlanDigest: "digest-" + flow, IdempotencyKey: "key-" + flow}
}

func flowTestRead(t *testing.T, app *App, id string) (flowRun, []flowRunStep) {
	t.Helper()
	run, steps, err := app.flowStore().get(t.Context(), "user-alice", id)
	mcpCheck.NoError(t, err)
	return run, steps
}

func flowTestApprove(t *testing.T, app *App, flow string) string {
	t.Helper()
	run, err := app.flowRequest(t.Context(), flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, flowTestRequest(flow))
	mcpCheck.NoError(t, err)
	_, err = app.decideFlowRun(t.Context(), "user-alice", run.RunID, "digest-"+flow, true)
	mcpCheck.NoError(t, err)
	return run.RunID
}

// flowTestCalls lists the state of the run's operation calls, oldest first.
func flowTestCalls(t *testing.T, app *App, steps []flowRunStep, ids ...string) (states []string) {
	t.Helper()
	for _, id := range ids {
		for _, row := range steps {
			if row.StepID != id || row.CallID == "" {
				continue
			}
			result, err := app.readFlowCall(t.Context(), row.CallID)
			mcpCheck.NoError(t, err)
			states = append(states, result.status)
		}
	}
	return states
}

func flowTakeoverCases(t *testing.T) {
	old, _, _ := setupMCP(t)
	next := NewAppWithDeps(old.cfg, old.log, AppDeps{DB: old.db.(*MySQLStore), SecretBox: old.box})
	mcpCheck.NoError(t, old.flowStore().purgeOwner(t.Context(), "user-alice"))
	t.Cleanup(func() { mcpCheck.NoError(t, old.flowStore().purgeOwner(context.Background(), "user-alice")) })
	clock := &flowTestClock{}
	clock.use(old, next)
	var sends atomic.Int32
	stalled, taking := newFlowTestTools(old, &sends), newFlowTestTools(next, &sends)
	stalled.holdPrepare, taking.holdPrepare, taking.holdSend = "one", "one", "two"
	flowTestPlanner(old, map[string]wire.FlowDefinition{"takeover": flowTestDefinition("takeover", flowTestToolStep("one"), flowTestToolStep("two"))})
	id := flowTestApprove(t, old, "takeover")

	// The first process records the call and stalls before sending it.
	old.tickFlows(t.Context())
	<-stalled.held
	run, steps := flowTestRead(t, old, id)
	mcpCheck.Equal(t, int64(100), run.ReservedMinor)
	mcpCheck.Equal(t, []string{"confirmed"}, flowTestCalls(t, old, steps, "one"))
	// While its lease holds, nobody else moves the run.
	flowTickOnce(t, next)
	mcpCheck.Equal(t, int32(0), sends.Load())

	// Once it lapses the next process takes the confirmed call over.
	clock.pass(flowLeaseTTL + time.Second)
	next.tickFlows(t.Context())
	<-taking.held
	// The first process wakes while the call is still unsent and cannot send it.
	stalled.release <- struct{}{}
	old.flow.wg.Wait()
	mcpCheck.Equal(t, int32(0), sends.Load())
	taking.release <- struct{}{}
	<-taking.held
	mcpCheck.Equal(t, int32(2), sends.Load())

	// A call that has left is only read by whoever takes over.
	clock.pass(flowLeaseTTL + time.Second)
	flowTickOnce(t, old)
	_, steps = flowTestRead(t, old, id)
	mcpCheck.Equal(t, []string{"succeeded", "running"}, flowTestCalls(t, old, steps, "one", "two"))
	// The late process still records what really happened, and moves nothing.
	taking.release <- struct{}{}
	next.flow.wg.Wait()
	clock.pass(2 * flowTick)
	flowTickOnce(t, old)
	run, steps = flowTestRead(t, old, id)
	mcpCheck.Equal(t, int32(2), sends.Load())
	mcpCheck.Equal(t, []string{"succeeded", "succeeded"}, flowTestCalls(t, old, steps, "one", "two"))
	mcpCheck.Equal(t, wire.FlowRunPaused, run.State)
	mcpCheck.Equal(t, wire.FlowReasonStepFailed, run.Code)
	mcpCheck.Equal(t, int64(200), run.ReservedMinor)
}

func flowSlotCases(t *testing.T) {
	app, router, _ := setupMCP(t)
	mcpCheck.NoError(t, app.flowStore().purgeOwner(t.Context(), "user-alice"))
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	clock := &flowTestClock{}
	clock.use(app)
	defs := map[string]wire.FlowDefinition{}
	for _, name := range []string{"slot", "stop", "expire"} {
		defs[name] = flowTestDefinition(name, flowTestToolStep("one"))
	}
	flowTestPlanner(app, defs)
	web := relaytestHTTP(router, "alice")
	post := func(path string, body any, status int) (run wire.FlowRun, refused wire.FlowErrorResponse) {
		t.Helper()
		reply := web.Request(http.MethodPost, path, body)
		mcpCheck.Equal(t, status, reply.Code, reply.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &run))
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &refused))
		return run, refused
	}
	first, _ := post("/v1/flow-runs", flowTestRequest("slot"), http.StatusOK)
	same, _ := post("/v1/flow-runs", flowTestRequest("slot"), http.StatusOK)
	mcpCheck.Equal(t, first.RunID, same.RunID)
	changed := flowTestRequest("slot")
	changed.Inputs = map[string]string{"version": "2"}
	_, refused := post("/v1/flow-runs", changed, http.StatusConflict)
	mcpCheck.Equal(t, "idempotency_conflict", refused.Code)
	other := flowTestRequest("slot")
	other.IdempotencyKey = "another"
	_, refused = post("/v1/flow-runs", other, http.StatusConflict)
	mcpCheck.Equal(t, wire.FlowErrRunActive, refused.Code)
	mcpCheck.Equal(t, first.RunID, refused.Run.RunID)

	// Without the plugins the step stops in the open and nothing is recorded.
	_, err := app.decideFlowRun(t.Context(), "user-alice", first.RunID, "digest-slot", true)
	mcpCheck.NoError(t, err)
	flowTickOnce(t, app)
	run, steps := flowTestRead(t, app, first.RunID)
	mcpCheck.Equal(t, wire.FlowRunPaused, run.State)
	mcpCheck.Equal(t, wire.FlowReasonDependencyBlocked, run.Code)
	mcpCheck.Equal(t, 0, len(flowTestCalls(t, app, steps, "one")))
	_, refused = post("/v1/flow-runs/"+run.ID+"/control", wire.FlowControl{Action: wire.FlowActionResume, ExpectedRev: run.Rev - 1}, http.StatusConflict)
	mcpCheck.Equal(t, wire.FlowErrRevConflict, refused.Code)
	// A pause ends with the run's deadline; with nothing sent there is nothing to
	// clean up and the slot is free.
	clock.pass(time.Hour + time.Second)
	flowTickOnce(t, app)
	run, _ = flowTestRead(t, app, first.RunID)
	mcpCheck.Equal(t, wire.FlowRunFailed, run.State)
	mcpCheck.NotEqual(t, int64(0), run.FinishedAt)
	post("/v1/flow-runs", other, http.StatusOK)

	// Stopping before the request leaves voids the call and frees the money.
	var sends atomic.Int32
	tools := newFlowTestTools(app, &sends)
	tools.holdPrepare = "one"
	id := flowTestApprove(t, app, "stop")
	app.tickFlows(t.Context())
	<-tools.held
	run, _ = flowTestRead(t, app, id)
	stopped, _ := post("/v1/flow-runs/"+id+"/control", wire.FlowControl{Action: wire.FlowActionStop, ExpectedRev: run.Rev}, http.StatusOK)
	mcpCheck.Equal(t, wire.FlowRunStopped, stopped.Outcome)
	close(tools.release)
	app.flow.wg.Wait()
	run, steps = flowTestRead(t, app, id)
	mcpCheck.Equal(t, int32(0), sends.Load())
	mcpCheck.Equal(t, []string{"stale"}, flowTestCalls(t, app, steps, "one"))
	mcpCheck.Equal(t, int64(0), run.ReservedMinor)

	// The user's pause is theirs to lift; a reply that comes in meanwhile is
	// recorded and nothing more is sent.
	defs["pause"] = flowTestDefinition("pause", flowTestToolStep("one"), flowTestToolStep("two"))
	tools.holdPrepare, tools.lost = "", "one"
	id = flowTestApprove(t, app, "pause")
	flowTickOnce(t, app)
	run, steps = flowTestRead(t, app, id)
	paused, _ := post("/v1/flow-runs/"+id+"/control", wire.FlowControl{Action: wire.FlowActionPause, ExpectedRev: run.Rev}, http.StatusOK)
	_, err = app.flowControl(t.Context(), flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, id, wire.FlowActionResume, paused.Rev)
	mcpCheck.Equal(t, wire.FlowErrUserOnly, err.Error())
	flowTickOnce(t, app)
	mcpCheck.NoError(t, tools.record(t.Context(), flowTestRow(steps, "one").CallID, "one"))
	clock.pass(2 * flowTick)
	flowTickOnce(t, app)
	run, steps = flowTestRead(t, app, id)
	mcpCheck.Equal(t, []string{wire.FlowRunPaused, wire.FlowStepDone, wire.FlowStepPending},
		[]string{run.State, flowTestRow(steps, "one").State, flowTestRow(steps, "two").State})
	mcpCheck.Equal(t, int32(1), sends.Load())

	// An unanswered request expires after a day and frees its slot.
	waiting, _ := post("/v1/flow-runs", flowTestRequest("expire"), http.StatusOK)
	cardStatus := func(id string) string {
		t.Helper()
		card, found, err := app.decisions.GetDecision(t.Context(), "user-alice", id)
		mcpCheck.True(t, err == nil && found, id, err)
		return card.Status
	}
	// A restart brings questions back to their conversations and leaves this be.
	app.restorePendingDecisions(t.Context())
	asked := flowTestCard(t, app, waiting.RunID, wire.FlowCardRun).ID
	mcpCheck.Equal(t, decisionPending, cardStatus(asked))
	clock.pass(flowApprovalTTL)
	flowTickOnce(t, app)
	run, _ = flowTestRead(t, app, waiting.RunID)
	mcpCheck.Equal(t, wire.FlowRunExpired, run.State)
	mcpCheck.Equal(t, decisionExpired, cardStatus(asked))
	later := flowTestRequest("expire")
	later.IdempotencyKey = "later"
	post("/v1/flow-runs", later, http.StatusOK)

	// A confirm step waits for its own card, and only that moves it.
	confirm := wire.FlowStep{ID: "sure", Label: wire.LocalText{ZH: "核对", EN: "Check"}, Kind: wire.FlowStepConfirm, TimeoutSec: 600}
	held := func(name string) (flowRun, AgentDecision, string) {
		t.Helper()
		defs[name] = flowTestDefinition(name, confirm, flowTestToolStep("after"))
		id := flowTestApprove(t, app, name)
		flowTickOnce(t, app)
		run, _ := flowTestRead(t, app, id)
		mcpCheck.Equal(t, []string{wire.FlowRunPaused, wire.FlowReasonNeedsPerson}, []string{run.State, run.Code})
		card := flowTestCard(t, app, id, wire.FlowCardConfirm)
		mcpCheck.Equal(t, decisionPending, card.Status)
		var body wire.FlowConfirmCard
		mcpCheck.NoError(t, json.Unmarshal([]byte(card.Context), &body))
		return run, card, body.PlanDigest
	}
	run, card, digest := held("goes")
	_, err = app.flowControl(t.Context(), flows.Caller{Kind: flows.CallerWeb, Owner: "user-alice"}, run.ID, wire.FlowActionResume, run.Rev)
	mcpCheck.Contains(t, fmt.Sprint(err), wire.FlowErrActionNotAllowed) // only the card goes past a confirm step
	mcpCheck.False(t, app.resolveSessionReview("user-alice", mustFrame(t, wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: card.ID, Answer: "confirm"}), "web"))
	post("/v1/flow-runs/"+run.ID+"/decide", wire.FlowDecision{PlanDigest: digest, Approve: true}, http.StatusOK)
	post("/v1/flow-runs/"+run.ID+"/decide", wire.FlowDecision{PlanDigest: digest, Approve: true}, http.StatusOK)
	_, steps = flowTestRead(t, app, run.ID)
	mcpCheck.Equal(t, []string{wire.FlowStepDone, decisionAnswered}, []string{flowTestRow(steps, "sure").State, cardStatus(card.ID)})

	run, card, digest = held("refused")
	stopped, _ = post("/v1/flow-runs/"+run.ID+"/decide", wire.FlowDecision{PlanDigest: digest}, http.StatusOK)
	mcpCheck.Equal(t, []string{wire.FlowRunStopped, decisionAnswered}, []string{stopped.Outcome, cardStatus(card.ID)})

	run, card, _ = held("late")
	clock.pass(601 * time.Second)
	flowTickOnce(t, app)
	run, _ = flowTestRead(t, app, run.ID)
	mcpCheck.Equal(t, []string{wire.FlowReasonStepTimedOut, decisionExpired}, []string{run.Code, cardStatus(card.ID)})

	run, card, _ = held("ended")
	post("/v1/flow-runs/"+run.ID+"/control", wire.FlowControl{Action: wire.FlowActionStop, ExpectedRev: run.Rev}, http.StatusOK)
	mcpCheck.Equal(t, decisionWithdrawn, cardStatus(card.ID))
}

type raceFlowJobs struct {
	flowRunJobs
	app    *App
	reject bool
}

func (r *raceFlowJobs) MarkFlowJobDispatched(ctx context.Context, job flowJobStep) error {
	if err := r.flowRunJobs.MarkFlowJobDispatched(ctx, job); err != nil {
		return err
	}
	if r.reject {
		r.reject = false
		r.app.onFlowJobStatus(job.Entry.Machine, wire.JobStatus{JobID: job.jobID(), State: wire.JobStateRejected, RejectCode: wire.JobRejectBusy})
	}
	return nil
}

func flowWaitingStepCases(t *testing.T) {
	app := newTestApp()
	clock := &flowTestClock{}
	clock.use(app)
	tools := newFlowTestTools(app, new(atomic.Int32))
	ready := wire.FlowCheck{Tool: &wire.FlowTool{}, Path: "state.name", Equals: json.RawMessage(`"up"`), EverySec: 20}
	env := flowTestDefinition("env", wire.FlowStep{ID: "open", Kind: wire.FlowStepHold, TimeoutSec: 7200, Hold: &wire.FlowHold{MaxMinutes: 360}})
	env.Kind = wire.FlowKindEnvironment
	defs := map[string]wire.FlowDefinition{"env": env, "wait": flowTestDefinition("wait",
		wire.FlowStep{ID: "ready", Kind: wire.FlowStepCheck, TimeoutSec: 600, Check: &ready},
		wire.FlowStep{ID: "open", Kind: wire.FlowStepHold, TimeoutSec: 600, Hold: &wire.FlowHold{MaxMinutes: 10, While: &ready}})}
	flowTestPlanner(app, defs)
	id := flowTestApprove(t, app, "wait")
	states := func(reading string) []flowRunStep {
		t.Helper()
		tools.reading.Store(`{"state":{"name":"` + reading + `"}}`)
		flowTickOnce(t, app)
		clock.pass(21 * time.Second)
		_, steps := flowTestRead(t, app, id)
		return steps
	}
	mcpCheck.Equal(t, wire.FlowStepRunning, flowTestRow(states("starting"), "ready").State)
	// Looking again and finding nothing new is not a new revision.
	before, _ := flowTestRead(t, app, id)
	states("starting")
	after, _ := flowTestRead(t, app, id)
	mcpCheck.Equal(t, before.Rev, after.Rev)
	mcpCheck.Equal(t, wire.FlowStepDone, flowTestRow(states("up"), "ready").State)
	// Two misses keep the hold; the third in a row ends it.
	states("gone")
	mcpCheck.Equal(t, wire.FlowStepRunning, flowTestRow(states("gone"), "open").State)
	held := flowTestRow(states("gone"), "open")
	mcpCheck.Equal(t, wire.FlowStepDone, held.State)
	mcpCheck.Equal(t, wire.FlowReasonResourceLost, held.Code)

	// Open until the run's deadline is how an environment ends, not a failure.
	id = flowTestApprove(t, app, "env")
	flowTickOnce(t, app)
	clock.pass(time.Hour)
	flowTickOnce(t, app)
	run, steps := flowTestRead(t, app, id)
	mcpCheck.Equal(t, []string{wire.FlowRunSucceeded, "", wire.FlowStepDone}, []string{run.Outcome, run.Code, flowTestRow(steps, "open").State})

	// A script is sent, asked after until it settles, paused or not, and a
	// result that arrives during a pause moves nothing on.
	daemon := seedOwnedMachine(app, "user-alice", "m-flow", "")
	daemon.releaseJobCap = true
	defs["script"] = flowTestDefinition("script", wire.FlowStep{ID: "build", Kind: wire.FlowStepEntry, TimeoutSec: 600,
		Entry: &wire.FlowEntry{Machine: "m-flow", Entry: "kite", Mode: wire.JobModeDeploy, Args: []byte(`{"version":{"$join":["v1",".2.3"]}}`),
			Script: wire.FlowScript{Commit: strings.Repeat("a", 40), SHA256: strings.Repeat("b", 64)}}},
		wire.FlowStep{ID: "after", Kind: wire.FlowStepConfirm, TimeoutSec: 60})
	id = flowTestApprove(t, app, "script")
	var start wire.JobStart
	sent := func() int {
		t.Helper()
		drain(daemon)
		clock.pass(flowJobEvery)
		flowTickOnce(t, app)
		frames := collectDaemonFrames(daemon)
		for _, frame := range frames {
			mcpCheck.NoError(t, frame.Decode(&start))
		}
		return len(frames)
	}
	mcpCheck.Equal(t, 1, sent())
	mcpCheck.Equal(t, "v1.2.3", start.Version)
	run, _ = flowTestRead(t, app, id)
	_, err := app.flowControl(t.Context(), flowWebCaller("user-alice"), id, wire.FlowActionPause, run.Rev)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, 1, sent())
	app.handleDaemonFrame("m-flow", mustFrame(t, wire.TypeJobStatus, wire.JobStatus{JobID: start.JobID, State: wire.JobStateSucceeded}))
	mcpCheck.Equal(t, 0, sent())
	run, steps = flowTestRead(t, app, id)
	mcpCheck.Equal(t, []string{wire.FlowRunPaused, wire.FlowStepDone, wire.FlowStepPending},
		[]string{run.State, flowTestRow(steps, "build").State, flowTestRow(steps, "after").State})

	// Stopping tells a running script to stop and waits for its report.
	defs["cancel"] = flowTestDefinition("cancel", defs["script"].Steps[0])
	id = flowTestApprove(t, app, "cancel")
	mcpCheck.Equal(t, 1, sent())
	run, _ = flowTestRead(t, app, id)
	_, err = app.flowControl(t.Context(), flowWebCaller("user-alice"), id, wire.FlowActionStop, run.Rev)
	mcpCheck.NoError(t, err)
	drain(daemon)
	flowTickOnce(t, app)
	var cancelled wire.JobCancel
	frames := collectDaemonFrames(daemon)
	mcpCheck.Equal(t, wire.TypeJobCancel, frames[0].Type)
	mcpCheck.NoError(t, frames[0].Decode(&cancelled))
	app.handleDaemonFrame("m-flow", mustFrame(t, wire.TypeJobStatus, wire.JobStatus{JobID: cancelled.JobID, State: wire.JobStateCancelled}))
	flowTickOnce(t, app)
	run, _ = flowTestRead(t, app, id)
	mcpCheck.Equal(t, wire.FlowRunStopped, run.State)

	// A rate limited script is made again on its own, out of the same retries an
	// agent has. A late report of an earlier attempt counts for nothing.
	limited := defs["script"].Steps[0]
	limited.Retry = 1
	defs["limited"] = flowTestDefinition("limited", limited)
	id = flowTestApprove(t, app, "limited")
	report := func(job, state string, exit int) {
		t.Helper()
		app.handleDaemonFrame("m-flow", mustFrame(t, wire.TypeJobStatus, wire.JobStatus{JobID: job, State: state, ExitCode: &exit}))
	}
	round := func() (string, flowRunStep) {
		t.Helper()
		mcpCheck.Equal(t, 1, sent())
		_, steps := flowTestRead(t, app, id)
		return start.JobID, flowTestRow(steps, "build")
	}
	// A step that fails under the user's own pause leaves it theirs.
	paused, _ := round()
	web := func(action string) {
		t.Helper()
		run, _ := flowTestRead(t, app, id)
		_, err := app.flowControl(t.Context(), flowWebCaller("user-alice"), id, action, run.Rev)
		mcpCheck.NoError(t, err)
	}
	web(wire.FlowActionPause)
	report(paused, wire.JobStateFailed, 1)
	run, _ = flowTestRead(t, app, id)
	mcpCheck.Equal(t, wire.FlowReasonByUser, run.Code)
	_, err = app.flowControl(t.Context(), flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, id, wire.FlowActionRetry, run.Rev)
	mcpCheck.Equal(t, wire.FlowErrUserOnly, fmt.Sprint(err))
	web(wire.FlowActionRetry)
	first, _ := round()
	report(first, wire.JobStateFailed, 4)
	clock.pass(flowJobEvery)
	second, _ := round()
	report(first, wire.JobStateSucceeded, 0)
	_, row := round()
	mcpCheck.Equal(t, []any{wire.FlowStepRunning, 3}, []any{row.State, row.Attempt})
	mcpCheck.NotEqual(t, first, second)
	report(second, wire.JobStateFailed, 4)
	run, _ = flowTestRead(t, app, id)
	mcpCheck.Equal(t, wire.FlowRunPaused, run.State)
	_, err = app.flowControl(t.Context(), flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, id, wire.FlowActionRetry, run.Rev)
	mcpCheck.Equal(t, wire.FlowErrUserOnly, err.Error())

	// A busy or not-started refusal is retried after a short backoff; a failed
	// script with no output still logs its exit code.
	defs["busy"] = flowTestDefinition("busy", defs["script"].Steps[0])
	id = flowTestApprove(t, app, "busy")
	mcpCheck.Equal(t, 1, sent())
	reject := func(code string) {
		app.handleDaemonFrame("m-flow", mustFrame(t, wire.TypeJobStatus, wire.JobStatus{JobID: start.JobID, State: wire.JobStateRejected, RejectCode: code}))
	}
	nextCheck := func() int64 {
		_, steps := flowTestRead(t, app, id)
		return flowTestRow(steps, "build").NextCheckAt
	}
	reject(wire.JobRejectBusy)
	mcpCheck.Equal(t, clock.ms.Load()+int64(time.Second/time.Millisecond), nextCheck())
	web(wire.FlowActionPause)
	clock.pass(time.Second)
	flowTickOnce(t, app)
	mcpCheck.Len(t, collectDaemonFrames(daemon), 0)
	run, _ = flowTestRead(t, app, id)
	_, err = app.flowControl(t.Context(), flowWebCaller("user-alice"), id, wire.FlowActionResume, run.Rev)
	mcpCheck.NoError(t, err)
	flowTickOnce(t, app)
	frames = collectDaemonFrames(daemon)
	mcpCheck.Len(t, frames, 1)
	mcpCheck.Equal(t, wire.TypeJobStart, frames[0].Type)
	reject(wire.JobRejectStartFailed)
	mcpCheck.Equal(t, clock.ms.Load()+int64(2*time.Second/time.Millisecond), nextCheck())
	clock.pass(time.Second)
	flowTickOnce(t, app)
	mcpCheck.Len(t, collectDaemonFrames(daemon), 0)
	clock.pass(time.Second)
	flowTickOnce(t, app)
	frames = collectDaemonFrames(daemon)
	mcpCheck.Len(t, frames, 1)
	mcpCheck.Equal(t, wire.TypeJobStart, frames[0].Type)
	report(start.JobID, wire.JobStateSucceeded, 0)
	_, steps = flowTestRead(t, app, id)
	mcpCheck.Equal(t, wire.FlowStepDone, flowTestRow(steps, "build").State)

	defs["exit"] = flowTestDefinition("exit", defs["script"].Steps[0])
	id = flowTestApprove(t, app, "exit")
	mcpCheck.Equal(t, 1, sent())
	report(start.JobID, wire.JobStateFailed, 2)
	_, steps = flowTestRead(t, app, id)
	row = flowTestRow(steps, "build")
	mcpCheck.Equal(t, []any{wire.FlowStepFailed, wire.FlowReasonNeedsPerson}, []any{row.State, row.Code})
	page, err := app.flowReadEvents(t.Context(), flowWebCaller("user-alice"), id, flowEventQuery{stepID: "build"})
	mcpCheck.NoError(t, err)
	found := false
	for _, event := range page.Events {
		if event.Level == flowLogExit && event.Text == "2" {
			found = true
		}
	}
	mcpCheck.True(t, found, "exit code event missing: %+v", page.Events)

	// A refusal that arrives while the first send is finishing keeps its short
	// backoff; a waiting step's next check shortens the released lease.
	defs["race"] = flowTestDefinition("race", defs["script"].Steps[0])
	id = flowTestApprove(t, app, "race")
	app.flowJobs = &raceFlowJobs{flowRunJobs: flowRunJobs{app}, app: app, reject: true}
	mcpCheck.Equal(t, 1, sent())
	app.flowJobs = flowRunJobs{app}
	_, steps = flowTestRead(t, app, id)
	row = flowTestRow(steps, "build")
	mcpCheck.Equal(t, clock.ms.Load()+int64(time.Second/time.Millisecond), row.NextCheckAt)
	mcpCheck.Equal(t, 1, flowMark(row).BusyRetry)
	if got := flowWakeForSteps([]flowRunStep{{State: wire.FlowStepRunning, NextCheckAt: 1000}, {State: wire.FlowStepDone, NextCheckAt: 100}}, 30000); got != 1000 {
		t.Fatalf("waiting step next check did not shorten lease: %d", got)
	}
	if !flowWakeSoon(1000, 1000+int64(time.Second/time.Millisecond)) || flowWakeSoon(1000, 1000+flowTick.Milliseconds()) {
		t.Fatal("short future wake was not detected")
	}

	// A check address that is not public is never dialled.
	var reached atomic.Int32
	private := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(private.Close)
	_, err = app.readFlowURL(t.Context(), private.URL)
	mcpCheck.ErrorIs(t, err, errFlowCheckAddress)
	_, err = app.flow.client.Get(private.URL) // as when a name resolves there
	mcpCheck.ErrorIs(t, err, errFlowCheckAddress)
	mcpCheck.Equal(t, int32(0), reached.Load())
}

// flowTestCard finds a run's card the way a page does: by what it says it is
// about.
func flowTestCard(t *testing.T, app *App, runID, action string) (found AgentDecision) {
	t.Helper()
	cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", false, 200)
	mcpCheck.NoError(t, err)
	for _, card := range cards {
		var body struct{ Action, RunID string }
		if json.Unmarshal([]byte(card.Context), &body) == nil && body.Action == action && body.RunID == runID {
			return card
		}
	}
	t.Fatalf("run %s has no %s card", runID, action)
	return found
}

func flowReadCases(t *testing.T) {
	app, router, _ := setupMCP(t)
	mcpCheck.NoError(t, app.flowStore().purgeOwner(t.Context(), "user-alice"))
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	first := flowTestToolStep("one")
	first.Tool.Plugin = "ghost-plugin" // nobody knows its name
	flowTestPlanner(app, map[string]wire.FlowDefinition{"read": flowTestDefinition("read", first, flowTestToolStep("two"))})
	install := func(name string) string {
		origin := serveAddonFixture(t, app, "1.0.0", `,"description":{"en":"Runs","zh":"运行"}`, nil, addonFixtureOptions{name: name, prefix: name,
			protocol: "1.4", servers: `{}`, tools: `{}`, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html>")},
			app: `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main",
				"uses":["kite:kite_get_plugin"],"permissions":["flow_runs"]}`, assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# Runs")}})
		return installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, name)).InstallID
	}
	own, other := install("release"), install("watcher")
	otherApp := flows.Caller{Kind: flows.CallerApp, Owner: "user-alice", InstallID: other}
	// Another application's request leaves nothing behind.
	_, err := app.flowRequest(t.Context(), otherApp, flowTestRequest("read"))
	mcpCheck.Equal(t, wire.FlowErrNotFound, err.Error())
	_, err = app.flowStore().byKey(t.Context(), "user-alice", "key-read")
	mcpCheck.ErrorIs(t, err, errFlowMissing)
	mine, theirs := fakeWebConn("user-alice", false), fakeWebConn("user-bob", false)
	mine.userWeb, theirs.userWeb = true, true
	app.hub.addWeb(mine)
	app.hub.addWeb(theirs)
	told := func() (last wire.FlowRunEvent) {
		app.flow.wg.Wait()
		for _, frame := range collectDaemonFrames(mine) {
			if frame.Type == wire.TypeFlowRun {
				var event wire.FlowRunEvent
				mcpCheck.NoError(t, frame.Decode(&event))
				last = event
			}
		}
		return last
	}
	id := flowTestApprove(t, app, "read")
	flowTickOnce(t, app) // no plugins: the run pauses at its first step
	run, _ := flowTestRead(t, app, id)
	event := told()
	mcpCheck.Equal(t, []any{id, run.Rev, wire.FlowRunPaused, "one"}, []any{event.RunID, event.Rev, event.State, event.StepID})
	mcpCheck.Equal(t, []string{own}, event.Installs)
	// A card changing refreshes every account's own fleet; nothing else reaches them.
	for _, frame := range collectDaemonFrames(theirs) {
		mcpCheck.Equal(t, wire.TypeFleetSnapshot, frame.Type)
	}

	web := relaytestHTTP(router, "alice")
	list := web.Request(http.MethodGet, "/v1/flow-runs?active=true&productId=read", nil).Body.String()
	mcpCheck.True(t, strings.Contains(list, `"index":1,"total":2`) && strings.Contains(list, `"by":{"kind":"agent"`), list)
	mcpCheck.True(t, strings.Contains(list, id) && !strings.Contains(list, `"steps"`) && !strings.Contains(list, `"plan"`), list)
	one := web.Request(http.MethodGet, "/v1/flow-runs/"+id, nil).Body.String()
	mcpCheck.True(t, strings.Contains(one, `"en":"The service isn’t available right now"`) && !strings.Contains(one, `"plan"`), one)
	mcpCheck.Contains(t, web.Request(http.MethodGet, "/v1/flow-runs/"+id+"?plan=1", nil).Body.String(), `"planDigest"`)
	mcpCheck.Equal(t, http.StatusNotFound, relaytestHTTP(router, "bob").Request(http.MethodGet, "/v1/flow-runs/"+id, nil).Code)

	ownApp := flows.Caller{Kind: flows.CallerApp, Owner: "user-alice", InstallID: own}
	view, err := app.flowReadRun(t.Context(), ownApp, id, false)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []string{wire.FlowActionResume, wire.FlowActionStop}, view.Actions)
	_, err = app.flowReadRun(t.Context(), otherApp, id, false)
	mcpCheck.Equal(t, wire.FlowErrNotFound, err.Error())
	mcpCheck.NoError(t, app.setAppPermissions(t.Context(), "user-alice", other, map[string]string{"flow_runs": "allow"}))
	view, err = app.flowReadRun(t.Context(), otherApp, id, false)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []string{}, view.Actions)
	_, err = app.flowControl(t.Context(), otherApp, id, wire.FlowActionStop, run.Rev)
	mcpCheck.Equal(t, wire.FlowErrNotFound, err.Error())
	// The user's own pause offers an agent no way to lift it.
	paused, err := app.flowControl(t.Context(), flowWebCaller("user-alice"), id, wire.FlowActionResume, run.Rev)
	mcpCheck.NoError(t, err)
	paused, err = app.flowControl(t.Context(), flowWebCaller("user-alice"), id, wire.FlowActionPause, paused.Rev)
	mcpCheck.NoError(t, err)
	view, err = app.flowReadRun(t.Context(), flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, id, false)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []string{wire.FlowActionStop}, view.Actions)
	mcpCheck.False(t, view.NeedsUser)
	mcpCheck.ElementsMatch(t, []string{own, other}, told().Installs)

	// Who may see it cannot be read: the page is told to fetch again, nothing else.
	rename := func(from, to string) {
		_, err := app.addons.db.ExecContext(context.Background(), "RENAME TABLE "+from+" TO "+to)
		mcpCheck.NoError(t, err)
	}
	rename("addon_installs", "addon_installs_flow_fixture")
	restore := sync.OnceFunc(func() { rename("addon_installs_flow_fixture", "addon_installs") })
	t.Cleanup(restore)
	mcpCheck.NoError(t, app.flowStore().update(t.Context(), id, app.flowNow(), func(flow *flowTx) error {
		flow.log("two", "unheard")
		return nil
	}))
	mcpCheck.Equal(t, wire.FlowRunEvent{Missed: true}, told())
	restore()

	// One step's lines, the last of them first, then back and forward again.
	read := func(query string) (page wire.FlowEventPage, seqs []int64) {
		reply := web.Request(http.MethodGet, "/v1/flow-runs/"+id+"/events?stepId=one&limit=1"+query, nil)
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &page))
		for _, line := range page.Events {
			seqs = append(seqs, line.Seq)
		}
		return page, seqs
	}
	mcpCheck.NoError(t, app.flowStore().update(t.Context(), id, app.flowNow(), func(flow *flowTx) error {
		flow.log("one", "first")
		flow.log("two", "elsewhere")
		flow.log("one", "second")
		return nil
	}))
	last, tail := read("")
	mcpCheck.Equal(t, []any{"second", true}, []any{last.Events[0].Text, last.More})
	earlier, _ := read("&before=" + strconv.FormatInt(tail[0], 10))
	mcpCheck.Equal(t, []any{"first", false}, []any{earlier.Events[0].Text, earlier.More})
	next, _ := read("&after=" + strconv.FormatInt(earlier.Events[0].Seq, 10))
	mcpCheck.Equal(t, []any{"second", false, last.Next}, []any{next.Events[0].Text, next.More, next.Next})
}
