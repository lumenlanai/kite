package relay

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type jobStepFixture struct {
	step    flowJobStep
	settled []flowJobResult
	missing int
}

func (f *jobStepFixture) MarkFlowJobDispatched(context.Context, flowJobStep) error {
	f.step.Dispatched = true
	return nil
}

func (f *jobStepFixture) FlowJobMissing(context.Context, flowJobStep) error {
	f.missing++
	return nil
}

func (f *jobStepFixture) FlowJobStep(_ context.Context, id string) (flowJobStep, bool, error) {
	return f.step, id == f.step.jobID(), nil
}

func (f *jobStepFixture) SettleFlowJob(_ context.Context, _ flowJobStep, r flowJobResult) error {
	f.settled = append(f.settled, r)
	return nil
}

func (f *jobStepFixture) RetryFlowJob(context.Context, flowJobStep) (time.Duration, error) {
	return 0, nil
}

// job.status 按任务号分发：flow_ 归运行步骤，其余照旧归原接收者。
func testJobStatusReceivers(t *testing.T) {
	app := newTestApp()
	var others []string
	app.RegisterReleaseJobStatus(func(_ string, st wire.JobStatus) { others = append(others, st.JobID) })
	store := &jobStepFixture{step: flowJobStep{RunID: "run", Group: "steps", StepID: "build", Attempt: 1, Owner: "userA", Open: true,
		Entry: wire.FlowEntry{Machine: "m-1", Entry: "kite", Mode: wire.JobModeDeploy, Args: []byte(`{"version":"v1.2.3"}`),
			Script: wire.FlowScript{Commit: strings.Repeat("a", 40), SHA256: strings.Repeat("b", 64)}}}}
	app.flowJobs = store
	conn := fakeDaemonConn()
	conn.releaseJobCap = true
	app.hub.addDaemonHeld("m-1", conn)
	code, err := app.dispatchFlowJob(t.Context(), store.step)
	if code != "" || err != nil || len(conn.send) != 1 || !store.step.Dispatched {
		t.Fatalf("dispatch = %q %v, frames = %d", code, err, len(conn.send))
	}
	// 能力没了：派过的改发查询，取消照发。
	conn.releaseJobCap = false
	code, err = app.dispatchFlowJob(t.Context(), store.step)
	if code != "" || err != nil || app.cancelFlowJob(store.step) != "" || len(conn.send) != 3 {
		t.Fatalf("redispatch = %q %v, frames = %d", code, err, len(conn.send))
	}
	report := func(machine string, st wire.JobStatus) {
		app.handleDaemonFrame(machine, mustFrame(t, wire.TypeJobStatus, st))
	}
	id, one, two := store.step.jobID(), 1, 2
	report("m-1", wire.JobStatus{JobID: "rj_other", State: wire.JobStateSucceeded})
	report("m-2", wire.JobStatus{JobID: id, State: wire.JobStateSucceeded})
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateRunning})
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateUnknown})
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateRejected, RejectCode: wire.JobRejectBusy})
	if len(store.settled) != 0 || store.missing != 1 || !slices.Equal(others, []string{"rj_other"}) {
		t.Fatalf("settled = %+v, others = %v", store.settled, others)
	}
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateFailed, ExitCode: &two, StdoutTail: "token=ghp_" + strings.Repeat("A1b2", 9)})
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateFailed, ExitCode: &one})
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateRejected, RejectCode: wire.JobRejectDigest})
	report("m-1", wire.JobStatus{JobID: id, State: wire.JobStateSucceeded, CheckoutSync: &wire.JobCheckoutSync{ToCommit: strings.Repeat("c", 40)}})
	var codes []string
	for _, r := range store.settled {
		codes = append(codes, r.State+":"+r.Code)
	}
	want := []string{"failed:needs_person", "failed:step_failed", "failed:script_mismatch", "unknown:script_mismatch"}
	if !slices.Equal(codes, want) || strings.Contains(store.settled[0].Tail, "A1b2A1b2") {
		t.Fatalf("results = %v, tail = %q", codes, store.settled[0].Tail)
	}
}
