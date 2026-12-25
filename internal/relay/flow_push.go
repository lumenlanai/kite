package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// flowPublishing tells the owner that a run changed, once the change is
// committed. Every change of a run goes through create or update.
type flowPublishing struct {
	flowStore
	app *App
}

func (s flowPublishing) create(ctx context.Context, run flowRun, steps []flowRunStep, events []wire.FlowEvent, before, after func(*sql.Tx) error) error {
	err := s.flowStore.create(ctx, run, steps, events, before, after)
	if err == nil {
		s.app.announceFlowRun(run.ID, run.Owner)
	}
	return err
}

func (s flowPublishing) update(ctx context.Context, runID string, now int64, change func(*flowTx) error) error {
	var seen *flowTx
	var rev int64
	var ended bool
	err := s.flowStore.update(ctx, runID, now, func(t *flowTx) error {
		seen, rev, ended = t, t.run.Rev, flowRunEnded(t.run.State)
		return change(t)
	})
	if err == nil && seen.run.Rev != rev {
		// Every way a run ends goes through here, once.
		if !ended && flowRunEnded(seen.run.State) {
			s.app.auditFlowRun("flow.run_ended", wire.OpsActor{}, seen.run, seen.frozen)
		}
		s.app.announceFlowRun(runID, seen.run.Owner)
	}
	return err
}

// Telling the owner costs reads that a write must not wait for. Changed runs
// queue up for a few senders; a run is queued once however often it changes, and
// only one sender has it at a time.
const (
	flowNewsSenders = 4
	flowNewsTries   = 3
	flowNewsBackoff = 200 * time.Millisecond
	flowNewsTimeout = 3 * time.Second
)

type flowNews struct {
	mu      sync.Mutex
	runs    map[string]*flowNewsRun // queued or being sent
	queue   []string
	senders int
}

type flowNewsRun struct {
	owner string
	again bool // changed since its sender took it
}

func (a *App) announceFlowRun(runID, owner string) {
	if a.hub == nil {
		return
	}
	n := &a.flow.news
	n.mu.Lock()
	defer n.mu.Unlock()
	if run, known := n.runs[runID]; known {
		run.again = true
		return
	}
	if n.runs == nil {
		n.runs = map[string]*flowNewsRun{}
	}
	n.runs[runID] = &flowNewsRun{owner: owner}
	n.queue = append(n.queue, runID)
	if n.senders < flowNewsSenders {
		n.senders++
		a.flow.wg.Go(func() { a.sendFlowNews(a.backgroundParent()) })
	}
}

// sendFlowNews drains the queue and ends; ctx ends it early.
func (a *App) sendFlowNews(ctx context.Context) {
	n := &a.flow.news
	n.mu.Lock()
	defer n.mu.Unlock()
	for len(n.queue) != 0 && ctx.Err() == nil {
		id := n.queue[0]
		n.queue = n.queue[1:]
		run := n.runs[id]
		run.again = false
		n.mu.Unlock()
		a.publishFlowRun(ctx, id, run.owner)
		n.mu.Lock()
		if run.again {
			n.queue = append(n.queue, id)
		} else {
			delete(n.runs, id)
		}
	}
	n.senders--
}

// publishFlowRun sends flow.run to the run's owner. It reads the committed run,
// so the signal never runs ahead of what a fetch returns. When it cannot be read
// in full, the owner's pages are told to fetch again instead.
func (a *App) publishFlowRun(ctx context.Context, runID, owner string) {
	mine := func(c *wsConn) bool { return c.actor == owner && (c.userWeb || c.decisionApp) }
	listening := false
	for _, c := range a.hub.snapshotWebs() {
		listening = listening || mine(c)
	}
	if !listening {
		return
	}
	var event wire.FlowRunEvent
	err := schedule.Retry(ctx, "flow.run.news", schedule.RetryPolicy{MaxAttempts: flowNewsTries, InitialInterval: flowNewsBackoff, Multiplier: 2},
		func(ctx context.Context) (bool, error) {
			attempt, cancel := context.WithTimeout(ctx, flowNewsTimeout)
			defer cancel()
			var err error
			event, err = a.flowRunEvent(attempt, runID)
			return true, err
		})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		a.warnFlow("A flow run change could not be announced", runID, err)
		event = wire.FlowRunEvent{Missed: true}
	}
	if frame, err := wire.NewFrame(wire.TypeFlowRun, event); err == nil {
		a.hub.BroadcastFilteredConn(frame, mine)
	}
}

func (a *App) flowRunEvent(ctx context.Context, runID string) (wire.FlowRunEvent, error) {
	var none wire.FlowRunEvent
	run, steps, err := a.flowStore().get(ctx, "", runID)
	if err != nil {
		return none, err
	}
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return none, err
	}
	event := wire.FlowRunEvent{RunID: run.ID, Rev: run.Rev, State: run.State}
	if step, _, ok := flowStandsAt(flowSnapshot{run: run, frozen: frozen, steps: steps}); ok {
		event.StepID = step.ID
	}
	event.Installs, err = a.flowRunInstalls(ctx, run.Owner, frozen.App)
	return event, err
}

// flowRunInstalls lists the member's installed applications that may see a run
// of this application, by the same rule reading it follows. An application that
// is not available to the member is left out; a read that fails is an error.
func (a *App) flowRunInstalls(ctx context.Context, owner, app string) ([]string, error) {
	if a.addons.db == nil || a.mcp == nil {
		return nil, nil
	}
	policy, err := a.mcpScopeFor(ctx, owner)
	if err != nil {
		return nil, err
	}
	scopes := [][2]string{{"user", owner}}
	if policy.Active {
		scopes = append(scopes, [2]string{"team", policy.TeamID}, [2]string{"org", "org"})
	}
	var out []string
	for _, scope := range scopes {
		installs, err := a.addons.listScope(ctx, wire.MCPSource(scope[0]), scope[1])
		if err != nil {
			return nil, err
		}
		for _, install := range installs {
			manifest, err := install.manifest()
			if err != nil || manifest.App == nil {
				continue
			}
			service, err := a.mcp.store.serviceForAddon(ctx, install.ID)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !mcpServiceVisible(service, owner, policy) {
				continue
			}
			sees := install.Name == app
			if err == nil && !sees {
				sees, err = a.appPermissionAllowed(ctx, owner, install.ID, "flow_runs")
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if sees {
				out = append(out, install.ID)
			}
		}
	}
	return out, nil
}
