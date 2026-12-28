package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

const (
	flowRunsJob    = "flow.runs"
	flowTick       = 5 * time.Second
	flowConcurrent = 8
	flowSendWindow = 60 * time.Second
	flowClaimRetry = time.Minute
)

func init() {
	registerLoop("fl", "runFlowExecutor", loopPhase("main.sweepOpsCalls"), func(ctx context.Context, a *App) { a.runFlowExecutor(ctx) })
}

// flowTools is what tool steps need from the plugins: the call a step would make,
// the checks before it is sent, and read-only tools for checks. Without it a run
// stops at such a step and nothing is called.
type flowTools interface {
	// call resolves a step to the operation it would record. A code pauses the run.
	call(ctx context.Context, run flowRun, frozen flowFrozen, step wire.FlowStep, steps []flowRunStep) (opsCall, string, error)
	// prepare previews and checks an unsent call. A code voids it and pauses the run.
	prepare(ctx context.Context, run flowRun, frozen flowFrozen, step wire.FlowStep, callID string) (flowSend, string, error)
	// read runs a read-only tool for a check or a hold.
	read(ctx context.Context, run flowRun, frozen flowFrozen, tool wire.FlowTool, steps []flowRunStep) (json.RawMessage, string, error)
}

// flowSend is a checked call, ready to leave.
type flowSend struct {
	previewHash string
	preview     json.RawMessage
	argsCT      []byte
	// risk and version are the tool's as checked, written with the send.
	risk, version string
	releaseAt     int64 // when the vendor releases what this call creates
	// send sends the request and records its result. It needs no lease.
	send func(ctx context.Context, sentAtMs int64) error
	// ask, when set, means the step needs its own consent: nothing is sent.
	ask *flowAsk
}

type flowState struct {
	once     sync.Once
	store    flowStore
	owner    string // this process, as a lease holder
	clock    func() time.Time
	client   *http.Client
	tools    flowTools
	planner  func(ctx context.Context, owner string, in wire.RunInput) (flowFrozen, error)
	mu       sync.Mutex
	driving  map[string]flowDriving
	wg       sync.WaitGroup
	news     flowNews
	prunedAt int64
}

type flowDriving struct {
	epoch  int64
	cancel context.CancelFunc
}

func (a *App) flowStore() flowStore {
	a.flow.once.Do(func() {
		if db := a.sqlDB(); db != nil {
			a.flow.store = mysqlFlowStore{db: db, app: a}
		} else {
			a.flow.store = newMemFlowStore()
		}
		a.flow.store = flowPublishing{flowStore: a.flow.store, app: a}
		a.flow.owner, a.flow.driving, a.flow.client = uuid.NewString(), map[string]flowDriving{}, newFlowCheckClient()
	})
	return a.flow.store
}

func (a *App) flowNow() int64 {
	if a.flow.clock != nil {
		return a.flow.clock().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func flowMoment(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func (a *App) runFlowExecutor(ctx context.Context) {
	if a.cfg.opsOff || a.cfg.mcpServicesOff {
		return
	}
	a.startSAJobs(ctx, flowRunsJob)
}

func (a *App) flowRunsReady(ctx context.Context) (bool, error) {
	store, now := a.flowStore(), a.flowNow()
	a.flow.mu.Lock()
	busy := len(a.flow.driving) != 0 || now-a.flow.prunedAt >= time.Hour.Milliseconds()
	a.flow.mu.Unlock()
	if busy {
		return true, nil
	}
	ids, err := store.due(ctx, now, 1)
	return len(ids) != 0, err
}

func (a *App) warnFlow(message, runID string, err error, fields ...zap.Field) {
	a.log.Warn(message, append(fields, zap.String("run", runID), zap.String("error", redact.String(err.Error())))...)
}

// tickFlows renews the leases held here, then claims and drives what is due.
func (a *App) tickFlows(ctx context.Context) {
	store, now := a.flowStore(), a.flowNow()
	a.flow.mu.Lock()
	held := make(map[string]flowDriving, len(a.flow.driving))
	for id, drive := range a.flow.driving {
		held[id] = drive
	}
	prune := now-a.flow.prunedAt >= time.Hour.Milliseconds()
	if prune {
		a.flow.prunedAt = now
	}
	a.flow.mu.Unlock()
	for id, drive := range held {
		if err := a.renewFlowLease(ctx, id, drive.epoch); errors.Is(err, errFlowLost) {
			drive.cancel()
		}
	}
	if prune {
		if err := store.prune(ctx, now); err != nil {
			a.log.Warn("Old flow runs could not be removed", zap.Error(err))
		}
	}
	if len(held) >= flowConcurrent {
		return
	}
	ids, err := store.due(ctx, now, flowConcurrent-len(held))
	if err != nil {
		a.log.Warn("Due flow runs could not be listed", zap.Error(err))
		return
	}
	for _, id := range ids {
		if _, driving := held[id]; driving {
			continue
		}
		epoch, err := a.claimFlow(ctx, id)
		if errors.Is(err, errFlowNotDue) {
			continue
		}
		if err != nil {
			a.warnFlow("A flow run could not be claimed", id, err)
			if err := store.postpone(ctx, id, now, now+flowClaimRetry.Milliseconds()); err != nil {
				a.warnFlow("A flow run could not be put off", id, err)
			}
			continue
		}
		a.startDrive(id, epoch)
	}
}

func (a *App) startDrive(runID string, epoch int64) {
	ctx, cancel := context.WithCancel(a.backgroundParent())
	a.flow.mu.Lock()
	a.flow.driving[runID] = flowDriving{epoch: epoch, cancel: cancel}
	a.flow.mu.Unlock()
	a.flow.wg.Go(func() {
		defer func() {
			cancel()
			a.flow.mu.Lock()
			if a.flow.driving[runID].epoch == epoch {
				delete(a.flow.driving, runID)
			}
			a.flow.mu.Unlock()
		}()
		a.driveFlow(ctx, runID, epoch)
	})
}

var (
	errFlowNotDue = errors.New("flow run is not due")
	errFlowLost   = errors.New("flow run lease lost")
)

// claimFlow takes a due run under a new epoch. Whoever held it before can no
// longer move it or send for it.
func (a *App) claimFlow(ctx context.Context, runID string) (int64, error) {
	var epoch int64
	now := a.flowNow()
	err := a.flowStore().update(ctx, runID, now, func(t *flowTx) error {
		if !flowDue(t.run, now) {
			return errFlowNotDue
		}
		t.run.LeaseOwner, t.run.LeaseUntil = a.flow.owner, now+flowLeaseTTL.Milliseconds()
		t.run.LeaseEpoch++
		epoch = t.run.LeaseEpoch
		return nil
	})
	return epoch, err
}

func (a *App) renewFlowLease(ctx context.Context, runID string, epoch int64) error {
	now := a.flowNow()
	return a.moveFlow(ctx, runID, epoch, func(t *flowTx) error {
		if t.run.LeaseOwner == a.flow.owner {
			t.run.LeaseUntil = now + flowLeaseTTL.Milliseconds()
		}
		return nil
	})
}

// moveFlow changes a run for the holder of the given epoch only.
func (a *App) moveFlow(ctx context.Context, runID string, epoch int64, change func(*flowTx) error) error {
	return a.flowStore().update(ctx, runID, a.flowNow(), func(t *flowTx) error {
		if t.run.LeaseEpoch != epoch {
			return errFlowLost
		}
		return change(t)
	})
}

type flowStepChange func(t *flowTx, step wire.FlowStep, row *flowRunStep) error

// moveStep applies change only while the run is running and its current step is
// still the one the executor looked at.
func (a *App) moveStep(ctx context.Context, runID string, epoch int64, seen flowRunStep, change flowStepChange) (flowWait, error) {
	return a.changeStep(ctx, runID, epoch, seen, false, change)
}

// settleStep records what a step's call came to. A paused run takes that too:
// only starting and sending need it to be running.
func (a *App) settleStep(ctx context.Context, runID string, epoch int64, seen flowRunStep, result flowCallResult) (flowWait, error) {
	return a.changeStep(ctx, runID, epoch, seen, true, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
		return t.advance(step, row, result)
	})
}

func (a *App) changeStep(ctx context.Context, runID string, epoch int64, seen flowRunStep, paused bool, change flowStepChange) (flowWait, error) {
	err := a.moveFlow(ctx, runID, epoch, func(t *flowTx) error {
		step, row, ok := flowCurrentStep(t.frozen.Definition, t.steps)
		live := t.run.State == wire.FlowRunRunning || paused && t.run.State == wire.FlowRunPaused
		if !ok || !live || row.StepID != seen.StepID || row.State != seen.State || row.Attempt != seen.Attempt {
			return nil
		}
		return change(t, step, t.row(row.Group, row.StepID))
	})
	return flowWait{again: true}, err
}

// flowWait says whether to look again now and, if not, when. rev is what the
// decision to wait was based on.
type flowWait struct {
	again     bool
	wake, rev int64
}

// driveFlow moves a leased run until it has to wait, then lets the lease go with
// the time to come back.
func (a *App) driveFlow(ctx context.Context, runID string, epoch int64) {
	var wait flowWait
	for range 64 {
		var err error
		wait, err = a.stepFlow(ctx, runID, epoch)
		if errors.Is(err, errFlowLost) || ctx.Err() != nil {
			return
		}
		if err != nil {
			a.warnFlow("A flow run could not be moved", runID, err)
			wait = flowWait{wake: a.flowNow() + flowTick.Milliseconds(), rev: -1}
		}
		if !wait.again {
			break
		}
	}
	now := a.flowNow()
	var leaseUntil int64
	err := a.moveFlow(context.WithoutCancel(ctx), runID, epoch, func(t *flowTx) error {
		// A request waiting for the user is looked at again when it runs out.
		if ask := readFlowBook(t.steps).Undo; ask != nil {
			wait.wake = min(wait.wake, ask.Until)
		}
		// A short retry decided while this run was being driven must not stay
		// behind the longer wait this pass computed.
		wait.wake = flowWakeForSteps(t.steps, wait.wake)
		t.run.LeaseOwner, t.run.LeaseUntil = "", wait.wake
		// A change made while this one was deciding to wait is looked at now.
		if wait.rev >= 0 && t.run.Rev != wait.rev {
			t.run.LeaseUntil = now
		}
		leaseUntil = t.run.LeaseUntil
		return nil
	})
	if err != nil && !errors.Is(err, errFlowLost) {
		a.warnFlow("A flow run lease could not be released", runID, err)
	}
	if err == nil && flowWakeSoon(now, leaseUntil) {
		a.wakeSAAt(flowRunsJob, flowMoment(leaseUntil))
	}
}

func flowWakeSoon(now, wake int64) bool {
	return wake > now && wake-now < flowTick.Milliseconds()
}

func flowWakeForSteps(steps []flowRunStep, wake int64) int64 {
	if wake <= 0 {
		return wake
	}
	for _, row := range steps {
		if row.State != wire.FlowStepPending && row.State != wire.FlowStepRunning || row.NextCheckAt <= 0 {
			continue
		}
		if row.NextCheckAt < wake {
			wake = row.NextCheckAt
		}
	}
	return wake
}

func (a *App) stepFlow(ctx context.Context, runID string, epoch int64) (flowWait, error) {
	run, steps, err := a.flowStore().get(ctx, "", runID)
	if err != nil {
		return flowWait{}, err
	}
	if run.LeaseEpoch != epoch {
		return flowWait{}, errFlowLost
	}
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return flowWait{}, err
	}
	now := a.flowNow()
	idle := func(wake int64) (flowWait, error) { return flowWait{wake: wake, rev: run.Rev}, nil }
	if ask := readFlowBook(steps).Undo; ask != nil && now >= ask.Until {
		return flowWait{again: true}, a.moveFlow(ctx, runID, epoch, (*flowTx).expireUndo)
	}
	switch run.State {
	case wire.FlowRunAwaitingApproval:
		if expires := run.CreatedAt + flowApprovalTTL.Milliseconds(); now < expires {
			return idle(expires)
		}
		return flowWait{again: true}, a.moveFlow(ctx, runID, epoch, func(t *flowTx) error {
			if t.run.State == wire.FlowRunAwaitingApproval {
				t.endNow(wire.FlowRunExpired)
			}
			return nil
		})
	case wire.FlowRunPaused:
		if step, row, ok := flowCurrentStep(frozen.Definition, steps); ok && step.Kind == wire.FlowStepConfirm && row.State == wire.FlowStepRunning {
			if until := readFlowConfirm(row).Until; now >= until {
				return flowWait{again: true}, a.moveFlow(ctx, runID, epoch, (*flowTx).expireConfirm)
			} else if run.PauseDeadlineAt > now {
				return idle(min(until, run.PauseDeadlineAt))
			}
		}
		if run.PauseDeadlineAt <= now {
			return flowWait{again: true}, a.moveFlow(ctx, runID, epoch, func(t *flowTx) error {
				if t.run.State != wire.FlowRunPaused || t.run.PauseDeadlineAt > now {
					return nil
				}
				outcome := wire.FlowRunFailed
				if t.run.Code == wire.FlowReasonByUser || t.run.Code == wire.FlowReasonByAgent {
					outcome = wire.FlowRunStopped
				}
				return t.finish(outcome, t.run.Code)
			})
		}
		// A sent call may have come back, or an unknown result been found out.
		step, row, ok := flowCurrentStep(frozen.Definition, steps)
		if ok && step.Kind == wire.FlowStepEntry && row.State == wire.FlowStepRunning {
			if mark := flowMark(row); mark.Dispatched || mark.Missing {
				return a.driveEntry(ctx, run, frozen, steps, step, row, epoch, run.PauseDeadlineAt)
			}
		}
		if !ok || row.CallID == "" || row.State != wire.FlowStepRunning && row.State != wire.FlowStepUnknown {
			return idle(run.PauseDeadlineAt)
		}
		result, err := a.readFlowCall(ctx, row.CallID)
		soon := flowWait{wake: min(run.PauseDeadlineAt, now+flowTick.Milliseconds()), rev: run.Rev}
		switch {
		case err != nil:
			return soon, err
		case result.status == "confirmed" || result.status == "awaiting_confirmation":
			return idle(run.PauseDeadlineAt) // not sent: there is nothing to wait for
		case result.status == "running":
			return soon, nil
		case result.status == "unknown" && row.State == wire.FlowStepUnknown:
			// Something since seen to have been made is written on the step.
			if flowMade(result.created) && !flowMade(row.Created) {
				return a.settleStep(ctx, runID, epoch, row, result)
			}
			return soon, a.reconcileStopped(ctx, runID, epoch, frozen, steps, step, row, now)
		}
		return a.settleStep(ctx, runID, epoch, row, result)
	case wire.FlowRunRunning:
		return a.driveRunning(ctx, run, frozen, steps, epoch, now)
	case wire.FlowRunFinishing, wire.FlowRunCleanupFailed:
		return a.driveFinishing(ctx, run, frozen, steps, epoch, now)
	}
	return idle(0)
}

func (a *App) driveRunning(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep, epoch, now int64) (flowWait, error) {
	step, row, ok := flowCurrentStep(frozen.Definition, steps)
	if !ok || run.DeadlineAt != 0 && run.DeadlineAt <= now {
		return flowWait{again: true}, a.moveFlow(ctx, run.ID, epoch, (*flowTx).conclude)
	}
	pause := func(code string) (flowWait, error) {
		return a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, _ wire.FlowStep, _ *flowRunStep) error {
			t.pause(code)
			return nil
		})
	}
	switch {
	case row.State == wire.FlowStepFailed:
		return pause(wire.FlowReasonStepFailed)
	case row.State == wire.FlowStepUnknown:
		return pause(wire.FlowReasonResultUnknown)
	}
	switch step.Kind {
	case wire.FlowStepTool:
		return a.driveTool(ctx, run, frozen, steps, step, row, epoch)
	case wire.FlowStepCheck:
		return a.driveCheck(ctx, run, frozen, steps, step, row, epoch)
	case wire.FlowStepHold:
		return a.driveHold(ctx, run, frozen, steps, step, row, epoch)
	case wire.FlowStepConfirm:
		return a.driveConfirm(ctx, run, frozen, step, row, epoch)
	case wire.FlowStepEntry:
		return a.driveEntry(ctx, run, frozen, steps, step, row, epoch, run.DeadlineAt)
	}
	return pause(wire.FlowReasonDependencyBlocked)
}

// holdCall takes back an unsent call and pauses the run at its step.
func (t *flowTx) holdCall(step wire.FlowStep, row *flowRunStep, code string) error {
	voided, err := t.voidCall(step, row.CallID, code)
	if err != nil || !voided {
		return err
	}
	row.State, row.CallID, row.StartedAt = wire.FlowStepPending, "", 0
	t.pause(code)
	return nil
}

func (a *App) driveTool(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep,
	step wire.FlowStep, row flowRunStep, epoch int64) (flowWait, error) {
	tools := a.flow.tools
	if row.State == wire.FlowStepPending {
		var call opsCall
		code := wire.FlowReasonDependencyBlocked
		if tools != nil && a.sqlDB() != nil {
			var err error
			if call, code, err = tools.call(ctx, run, frozen, step, steps); err != nil {
				return flowWait{}, err
			}
		}
		return a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
			if code != "" {
				t.pause(code)
				return nil
			}
			return t.insertCall(call, step, row)
		})
	}
	wait := flowWait{wake: a.flowNow() + flowTick.Milliseconds(), rev: run.Rev}
	result, err := a.readFlowCall(ctx, row.CallID)
	switch {
	case err != nil:
		return wait, err
	case result.status == "running" || result.status == "awaiting_confirmation":
		return wait, nil
	case result.status != "confirmed":
		return a.settleStep(ctx, run.ID, epoch, row, result)
	case tools == nil:
		return a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
			return t.holdCall(step, row, wire.FlowReasonDependencyBlocked)
		})
	}
	// Certainly not sent: take it over and check it again before sending.
	if _, err := a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
		return t.takeCall(row.CallID)
	}); err != nil {
		return wait, err
	}
	send, code, err := tools.prepare(ctx, run, frozen, step, row.CallID)
	if err != nil {
		return wait, err
	}
	if code != "" {
		return a.moveStep(ctx, run.ID, epoch, row, func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
			return t.holdCall(step, row, code)
		})
	}
	sent, err := a.sendFlowCall(ctx, run.ID, row.CallID, epoch, send)
	if err != nil || !sent {
		return wait, err
	}
	return flowWait{again: true}, nil
}

// sendFlowCall sends a checked call, if it may still leave. It reports true when
// the request came back with a result recorded.
func (a *App) sendFlowCall(ctx context.Context, runID, callID string, epoch int64, send flowSend) (bool, error) {
	sentAt, ok, err := a.markFlowSent(ctx, runID, callID, epoch, send)
	if err != nil || !ok {
		return false, err
	}
	// The window runs from the recorded moment: a process that stalled past it
	// sends nothing. Losing the lease does not cut a request that has left.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowSendWindow-time.Duration(a.flowNow()-sentAt)*time.Millisecond)
	defer cancel()
	if err := send.send(sendCtx, sentAt); err != nil {
		a.warnFlow("A flow call did not return a result", runID, err, zap.String("call", callID))
		return false, nil
	}
	return true, nil
}
