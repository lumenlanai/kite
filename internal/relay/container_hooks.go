package relay

import (
	"context"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) containersAvailable() bool {
	return a.containerTargets != nil && a.containerTargets.ContainersAvailable()
}

func (a *App) containerPowerAvailable() bool {
	return a.containersAvailable() && !a.cfg.ContainerPowerDisabled
}

func (a *App) containerStartTargetForMachine(ctx context.Context, owner, machine string) (string, error) {
	if machine == "" || !a.containerPowerAvailable() {
		return "", nil
	}
	return a.containerTargets.ContainerStartTarget(ctx, owner, machine)
}

func (a *App) containerEgressIP(ip string) bool {
	containers := a.Operations()
	if containers == nil {
		return false
	}
	provider, ok := containers.provider.(interface{ EgressIP(string) bool })
	return ok && provider.EgressIP(ip)
}

type workspaceStartNotes interface {
	RememberTeamStartNote(owner, container, request string, fallback *wire.TierFallback)
	TakeTeamStartNote(machine, request string) *wire.TierFallback
}

func (a *App) takeTeamStartNote(machine, request string) *wire.TierFallback {
	if notes, ok := a.containerTargets.(workspaceStartNotes); ok {
		return notes.TakeTeamStartNote(machine, request)
	}
	return nil
}

func (a *App) byokReady(ctx context.Context, owner, keyAgent string) bool {
	return a.containerProduct.BYOKReady != nil && a.containerProduct.BYOKReady(ctx, owner, keyAgent)
}

func (a *App) hostedAvailable() bool {
	return a.hostedLifecycle.Available != nil && a.hostedLifecycle.Available()
}

func (a *App) recoverHostedRuns(ctx context.Context) error {
	if a.hostedLifecycle.Recover == nil {
		return nil
	}
	return a.hostedLifecycle.Recover(ctx)
}

func (a *App) onRunStarted(ctx context.Context, machine string, event wire.ContainerRunStarted) {
	if a.hostedLifecycle.RunStarted != nil {
		a.hostedLifecycle.RunStarted(ctx, machine, event)
	}
}

func (a *App) onHostedResponse(ctx context.Context, machine string, response wire.RemoteAgentResponse) bool {
	if a.hostedLifecycle.HandleResponse == nil {
		return strings.HasPrefix(response.ReqID, "hosted:")
	}
	return a.hostedLifecycle.HandleResponse(ctx, machine, response)
}

func (a *App) finishHostedRun(ctx context.Context, owner, runID, state, code string) error {
	if a.hostedLifecycle.Finish == nil {
		return errors.New(ext.FeatureUnavailable)
	}
	return a.hostedLifecycle.Finish(ctx, owner, runID, state, code)
}

func (a *App) interruptHostedRun(owner, containerID, runID string) {
	if a.hostedLifecycle.Interrupt != nil {
		a.hostedLifecycle.Interrupt(owner, containerID, runID)
	}
}

func (a *App) finishHostedContainerEvent(ctx context.Context, v containerRecord, event string) {
	if a.hostedLifecycle.FinishEvent != nil {
		a.hostedLifecycle.FinishEvent(ctx, v.ID, event)
	}
}

func (a *App) startHostedContainer(ctx context.Context, v containerRecord) {
	a.hostedLifecycle.Start(ctx, v.Owner, v.ID, v.MachineID.String, v.Agent, func(ctx context.Context, req wire.ContainerRunIORequest) error {
		_, err := a.sendRunIO(ctx, v, req)
		return err
	})
}

func (a *App) containerSessionActionOwner(s Session) (string, error) {
	if a.containerSessions == nil {
		return sessionActionOwner(s, a.Machines().Owner, a.Machines().VisibleTo)
	}
	return a.containerSessions.ContainerSessionActionOwner(s.MachineID, s.StartedBy)
}

func (a *App) prepareWebContainerStart(actor, srcIP, ua string, origin *wsConn, cmd *webSessionStart) (bool, error) {
	if a.containerSessions == nil {
		return false, nil
	}
	return a.containerSessions.PrepareWebContainerStart(actor, srcIP, ua, cmd, func(frame wire.Frame) {
		a.handleWebCommandCtx(actor, srcIP, ua, origin, frame, true)
	})
}

func (v sessionToolArgs) containerStart() ext.ContainerStart {
	return ext.ContainerStart{
		ContainerID:  v.ContainerID,
		MachineID:    v.MachineID,
		Agent:        v.Agent,
		Workspace:    v.Workspace,
		Tier:         v.Tier,
		Model:        v.Model,
		Effort:       v.Effort,
		TierFallback: v.tierFallback,
	}
}

func (v *sessionToolArgs) applyContainerStart(s ext.ContainerStart) {
	v.ContainerID = s.ContainerID
	v.MachineID = s.MachineID
	v.Agent = s.Agent
	v.Workspace = s.Workspace
	v.Tier = s.Tier
	v.Model = s.Model
	v.Effort = s.Effort
	v.tierFallback = s.TierFallback
}

func (a *App) prepareAgentContainerStart(ctx context.Context, c agentCredential, p *sessionToolArgs) error {
	if a.containerSessions == nil {
		if p.ContainerID != "" {
			return errors.New(ext.FeatureUnavailable)
		}
		return nil
	}
	start := p.containerStart()
	err := a.containerSessions.PrepareAgentContainerStart(ctx, ext.AgentCaller(c), &start)
	p.applyContainerStart(start)
	return err
}

func (a *App) resolveContainerMachineStart(ctx context.Context, owner string, p *sessionToolArgs) (context.Context, error) {
	if a.containerSessions == nil {
		return ctx, nil
	}
	start := p.containerStart()
	ctx, err := a.containerSessions.ResolveContainerMachineStart(ctx, owner, &start)
	p.applyContainerStart(start)
	return ctx, err
}

func (a *App) containerToolStart(ctx context.Context, owner string, p sessionToolArgs) (sessionToolArgs, bool, error) {
	if a.containerSessions == nil {
		if p.ContainerID != "" {
			return p, false, errors.New(ext.FeatureUnavailable)
		}
		return p, false, nil
	}
	original := p
	start, pending, err := a.containerSessions.ContainerToolStart(ctx, owner, p.Key, p.containerStart(), func(runCtx context.Context, resolved ext.ContainerStart) error {
		next := original
		next.applyContainerStart(resolved)
		_, err := a.executeSessionToolWrite(runCtx, owner, sessiontools.Start, next)
		return err
	})
	p.applyContainerStart(start)
	return p, pending, err
}
