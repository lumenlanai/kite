package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const maxActionStarts = 2048
const actionStartTimeout = 75 * time.Second

type actionStartPending struct {
	owner       string
	machineID   string
	projectID   string
	workOrderID string
	attempt     uint32
	claimID     string
	leaseOwner  string
	sessionID   string
	role        wire.ActionRole
	createdAt   time.Time
}

type actionStartRouter struct {
	mu sync.Mutex
	m  map[string]actionStartPending
}

func newActionStartRouter() *actionStartRouter {
	return &actionStartRouter{m: make(map[string]actionStartPending)}
}

func (r *actionStartRouter) record(requestID string, pending actionStartPending) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if requestID == "" || len(r.m) >= maxActionStarts {
		return false
	}
	if _, exists := r.m[requestID]; exists {
		return false
	}
	r.m[requestID] = pending
	return true
}

func (r *actionStartRouter) take(requestID string) (actionStartPending, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending, found := r.m[requestID]
	if found {
		delete(r.m, requestID)
	}
	return pending, found
}

func (r *actionStartRouter) complete(
	requestID string,
	event wire.SessionStarted,
) (actionStartPending, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending, found := r.m[requestID]
	if !found ||
		pending.machineID != event.MachineID ||
		pending.projectID != event.ActionProjectID ||
		pending.workOrderID != event.ActionWorkOrderID ||
		pending.attempt != event.ActionAttempt ||
		pending.role != event.ActionRole ||
		pending.sessionID != event.SessionID {
		return actionStartPending{}, false
	}
	delete(r.m, requestID)
	return pending, true
}

func (r *actionStartRouter) validate(requestID string, event wire.SessionStarted) (bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending, found := r.m[requestID]
	if !found {
		return false, false
	}
	return true,
		pending.machineID == event.MachineID &&
			pending.projectID == event.ActionProjectID &&
			pending.workOrderID == event.ActionWorkOrderID &&
			pending.attempt == event.ActionAttempt &&
			pending.role == event.ActionRole &&
			pending.sessionID == event.SessionID
}

func (r *actionStartRouter) hasWorkOrder(workOrderID string, attempt uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, pending := range r.m {
		if pending.workOrderID == workOrderID && pending.attempt == attempt {
			return true
		}
	}
	return false
}

func (r *actionStartRouter) takeWorkOrder(
	workOrderID string,
	attempt uint32,
) (actionStartPending, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for requestID, pending := range r.m {
		if pending.workOrderID == workOrderID && pending.attempt == attempt {
			delete(r.m, requestID)
			return pending, true
		}
	}
	return actionStartPending{}, false
}

func (r *actionStartRouter) takeExpired(
	now time.Time,
	maxItems int,
) []actionStartPending {
	r.mu.Lock()
	defer r.mu.Unlock()
	if maxItems <= 0 {
		maxItems = 128
	}
	out := make([]actionStartPending, 0)
	for requestID, pending := range r.m {
		if len(out) >= maxItems {
			break
		}
		if pending.createdAt.IsZero() ||
			now.Sub(pending.createdAt) < actionStartTimeout {
			continue
		}
		delete(r.m, requestID)
		out = append(out, pending)
	}
	return out
}

func (a *App) failActionStart(pending actionStartPending) {
	if a.actionRuntime == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if pending.role == wire.ActionRoleOrchestrator {
		project, found, err := a.actionRuntime.GetProject(ctx, pending.owner, pending.projectID)
		if err == nil && found && project.State == ActionProjectRunning {
			// A lead that never reached session.started cannot be resumed: the web
			// "continue" action only changes project state and does not spawn a new
			// authoritative session. Record the launch as an honest terminal failure so
			// the user can delete it instead of being left with a resumable-looking zombie.
			project.State = ActionProjectFailed
			_, _ = a.actionRuntime.UpdateProject(ctx, project)
		}
		return
	}
	_, _ = a.actionRuntime.ReleaseClaim(
		ctx, pending.owner, pending.claimID, pending.attempt, pending.leaseOwner,
	)
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, pending.owner, pending.workOrderID)
	if err == nil && found && order.State == WorkOrderDispatching && order.Attempt == pending.attempt {
		_, _ = a.actionRuntime.RequeueWorkOrder(ctx, pending.owner, order.ID, order.Revision, time.Now().UTC())
	}
}

func (a *App) failAcceptedActionSession(
	requestID string,
	pending actionStartPending,
) {
	a.killActionSession(pending.machineID, pending.sessionID)
	if pending.role == wire.ActionRoleOrchestrator {
		a.failActionStart(pending)
		return
	}
	if a.actionRuntime == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	order, found, err := a.actionRuntime.GetWorkOrder(
		ctx, pending.owner, pending.workOrderID,
	)
	if err == nil && found &&
		order.State == WorkOrderRunning &&
		order.Attempt == pending.attempt {
		_, event, created, markErr := a.actionRuntime.MarkWorkOrderNeedsReview(
			ctx,
			WorkOrderReviewMark{
				Owner: pending.owner, ProjectID: order.ProjectID,
				WorkOrderID: order.ID, Attempt: order.Attempt,
				SessionID: order.SessionID, Reason: "session_persistence_failed",
				IdempotencyKey: "session-persistence:" + pending.sessionID +
					":" + uint32String(pending.attempt),
				Now: time.Now().UTC(),
			},
		)
		if markErr == nil && created {
			a.notifyActionInbox(event)
		}
	}
	// The child PTY was accepted by daemon even though relay could not durably
	// publish its session. Keep the claim quarantined until a terminal error,
	// a rejected replay, or the bounded start timeout; releasing immediately
	// could let a replacement overlap while session.kill is still in flight.
	if a.actionStarts == nil || !a.actionStarts.record(requestID, pending) {
		_, _ = a.actionRuntime.ReleaseClaim(
			ctx, pending.owner, pending.claimID, pending.attempt, pending.leaseOwner,
		)
	}
}
