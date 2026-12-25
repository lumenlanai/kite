package relay

import (
	"context"
	"encoding/json"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// flowPublishing tells the owner that a run changed, once the change is
// committed. Every change of a run goes through create or update.
type flowPublishing struct {
	flowStore
	app *App
}

func (s flowPublishing) create(ctx context.Context, run flowRun, steps []flowRunStep, events []wire.FlowEvent) error {
	err := s.flowStore.create(ctx, run, steps, events)
	if err == nil {
		s.app.publishFlowRun(ctx, run.ID)
	}
	return err
}

func (s flowPublishing) update(ctx context.Context, runID string, now int64, change func(*flowTx) error) error {
	var seen *flowTx
	var rev int64
	err := s.flowStore.update(ctx, runID, now, func(t *flowTx) error {
		seen, rev = t, t.run.Rev
		return change(t)
	})
	if err == nil && seen.run.Rev != rev {
		s.app.publishFlowRun(ctx, runID)
	}
	return err
}

// publishFlowRun sends flow.run to the run's owner. It reads the committed run,
// so the signal never runs ahead of what a fetch returns.
func (a *App) publishFlowRun(ctx context.Context, runID string) {
	if a.hub == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	run, steps, err := a.flowStore().get(ctx, "", runID)
	var frozen flowFrozen
	if err == nil {
		err = json.Unmarshal([]byte(run.Plan), &frozen)
	}
	if err != nil {
		a.warnFlow("A flow run change could not be announced", runID, err)
		return
	}
	mine := func(c *wsConn) bool { return c.actor == run.Owner && (c.userWeb || c.decisionApp) }
	event := wire.FlowRunEvent{RunID: run.ID, Rev: run.Rev, State: run.State}
	if step, _, ok := flowCurrentStep(frozen.Definition, steps); ok {
		event.StepID = step.ID
	}
	listening := false
	for _, c := range a.hub.snapshotWebs() {
		listening = listening || mine(c)
	}
	if !listening {
		return
	}
	event.Installs = a.flowRunInstalls(ctx, run.Owner, frozen.App)
	if frame, err := wire.NewFrame(wire.TypeFlowRun, event); err == nil {
		a.hub.BroadcastFilteredConn(frame, mine)
	}
}

// flowRunInstalls lists the member's installed applications that may see a run
// of this application, by the same rule reading it follows. Trouble leaves an
// application out: it reads the run when it is next opened.
func (a *App) flowRunInstalls(ctx context.Context, owner, app string) []string {
	if a.addons.db == nil || a.mcp == nil {
		return nil
	}
	policy, err := a.mcpScopeFor(ctx, owner)
	if err != nil {
		a.log.Warn("Applications watching a flow run could not be listed", zap.Error(err))
		return nil
	}
	scopes := [][2]string{{"user", owner}}
	if policy.Active {
		scopes = append(scopes, [2]string{"team", policy.TeamID}, [2]string{"org", "org"})
	}
	var out []string
	for _, scope := range scopes {
		installs, err := a.addons.listScope(ctx, wire.MCPSource(scope[0]), scope[1])
		if err != nil {
			a.log.Warn("Applications watching a flow run could not be listed", zap.Error(err))
			continue
		}
		for _, install := range installs {
			_, _, manifest, err := a.appInstallFor(ctx, owner, install.ID)
			if err != nil || manifest.App == nil {
				continue
			}
			sees := install.Name == app
			if !sees {
				sees, err = a.appPermissionAllowed(ctx, owner, install.ID, "flow_runs")
			}
			if err == nil && sees {
				out = append(out, install.ID)
			}
		}
	}
	return out
}
