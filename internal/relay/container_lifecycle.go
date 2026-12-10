package relay

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) noteContainerDaemonOnline(parent context.Context, owner, machine string) {
	containerState := a.loadContainerState()
	if containerState.service == nil || containerState.control == nil {
		return
	}
	peer, ok := a.containerPeer(machine, owner)
	if !ok || peer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 12*time.Minute)
	defer cancel()
	v, err := containerState.service.store.forMachine(ctx, machine)
	if err != nil || v.Owner != owner {
		return
	}
	containerState.control.mu.Lock()
	created := containerState.control.created[v.ID]
	containerState.control.machines[machine] = v.ID
	containerState.control.mu.Unlock()
	if v.Channel == "team" && !peer.teamChannelCap {
		if v.State == "starting" && !created {
			return
		}
		unlock, err := containerState.control.onlineLocks.LockCtx(ctx, v.ID)
		if err == nil {
			defer unlock()
			a.failContainerStartupWithEvent(ctx, containerState, v, "daemon_outdated")
		}
		return
	}
	if v.State == "running" || v.State == "idle" {
		if ext.UsesManagedGateway(v.Channel) {
			if err := containerState.tickets.startRefresh(a.backgroundParent(), owner, v.ID); err != nil {
				var failure containerTicketFailure
				reason := "unavailable"
				if errors.As(err, &failure) {
					reason = string(failure)
				}
				a.log.Warn("container model ticket refresh pending", zap.String("container", v.ID), zap.String("reason", reason))
			}
		}
		return
	}
	if v.State != "starting" || !created {
		return
	}
	unlock, err := containerState.control.onlineLocks.LockCtx(ctx, v.ID)
	if err != nil {
		return
	}
	defer unlock()
	v, err = containerState.service.store.get(ctx, owner, v.ID)
	if err != nil || v.State != "starting" {
		return
	}
	if v.Purpose == "run" {
		a.startHostedContainer(ctx, v)
		return
	}
	// 团队版的工作空间文件在容器创建之前已经恢复（containerService.restore），这里只剩非团队版的存档恢复。
	if v.Channel != "team" {
		err = a.containerStorage.restore(ctx, v)
	}
	if err == nil && ext.UsesManagedGateway(v.Channel) {
		err = containerState.tickets.startRefresh(a.backgroundParent(), owner, v.ID)
	}
	if err != nil {
		a.failContainerStartup(ctx, containerState, v)
		return
	}
	containerState.control.mu.Lock()
	containerState.control.ready[v.ID] = true
	pending := containerState.control.pending[v.ID]
	containerState.control.mu.Unlock()
	if pending != nil && !pending.powerResume {
		go func() {
			runCtx, runCancel := context.WithTimeout(a.backgroundParent(), 30*time.Second)
			defer runCancel()
			if err := pending.run(runCtx); err != nil {
				a.log.Warn("container pending conversation could not start")
				containerState.control.restorePendingStart(v.ID, pending.request, nil)
				a.observeContainerSessions(machine)
			}
		}()
	} else {
		if containerState.service.charge != nil {
			if err := containerState.service.charge(ctx, v); err != nil {
				var refusal *ext.ContainerRefusal
				if errors.As(err, &refusal) {
					if failed, transitionErr := containerState.service.transitionWithCode(ctx, owner, v.ID, "usage_refused", refusal.Code); transitionErr == nil {
						_, _ = containerState.service.releaseInstance(ctx, failed)
					}
				} else {
					a.failContainerStartup(ctx, containerState, v)
				}
				return
			}
		}
		if _, err := containerState.service.transition(ctx, owner, v.ID, "ready_idle"); err != nil {
			return
		}
		containerState.control.mu.Lock()
		stop := containerState.control.stopAfter[v.ID]
		containerState.control.mu.Unlock()
		if stop {
			go a.saveContainerBackground(containerState, v.Owner, v.ID, "stop")
		} else if pending != nil {
			go func() {
				runCtx, runCancel := context.WithTimeout(a.backgroundParent(), 30*time.Second)
				defer runCancel()
				defer containerState.control.restorePendingStart(v.ID, pending.request, nil)
				if err := pending.run(runCtx); err != nil {
					a.log.Warn("container pending resume did not dispatch", zap.String("container", v.ID))
				}
			}()
		}
	}
}
func (a *App) failContainerStartup(ctx context.Context, containerState containerRuntimeState, v containerRecord) {
	a.failContainerStartupWithEvent(ctx, containerState, v, "start_failed")
}

func (a *App) failContainerStartupWithEvent(ctx context.Context, containerState containerRuntimeState, v containerRecord, event string) {
	if containerState.tickets != nil {
		containerState.tickets.stopRefresh(v.ID)
	}
	failed, err := containerState.service.transition(ctx, v.Owner, v.ID, event)
	if err == nil {
		a.endContainerStartSessions(failed)
		if _, err = containerState.service.releaseInstance(ctx, failed); err != nil {
			a.log.Warn("container startup resource cleanup pending", append([]zap.Field{zap.String("container", v.ID)}, containerState.service.errorFields(err)...)...)
		}
	}
}
func (a *App) noteContainerDisconnected(machine string) {
	control := a.Timers()
	if control == nil {
		return
	}
	control.mu.Lock()
	id := control.machines[machine]
	control.mu.Unlock()
	if id != "" {
		control.push(containerDeadline{at: time.Now().Add(2 * time.Minute).UnixMilli(), id: id, kind: "lost"})
	}
}
func (a *App) observeContainerSessions(machine string) {
	containerState := a.loadContainerState()
	if containerState.control == nil || containerState.service == nil {
		return
	}
	r := containerState.control
	r.mu.Lock()
	id := r.machines[machine]
	r.mu.Unlock()
	if id == "" {
		return
	}
	sessions := a.sessions.ListByMachine(machine)
	active := false
	for _, session := range sessions {
		if !session.Running {
			continue
		}
		if session.Phase == wire.PhaseTurnRunning || session.Phase == wire.PhasePreparing {
			active = true
		}
		if session.StartRequestID != "" {
			r.restorePendingStart(id, session.StartRequestID, nil)
		}
	}
	r.mu.Lock()
	previous, known := r.active[id]
	pending := r.pending[id] != nil
	stop := r.stopAfter[id]
	r.active[id] = active
	r.mu.Unlock()
	if pending || known && previous == active {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.backgroundParent(), 30*time.Second)
		defer cancel()
		unlock, err := containerState.service.locks.LockCtx(ctx, id)
		if err != nil {
			return
		}
		defer unlock()
		v, err := containerState.service.store.getByID(ctx, id)
		if err != nil || v.Purpose != "interactive" {
			return
		}
		if v.State != "running" && v.State != "idle" {
			return
		}
		// Frames can race while waiting for the lifecycle lock. Recompute live
		// session facts here instead of applying an older frame's snapshot.
		active = false
		for _, session := range a.sessions.ListByMachine(machine) {
			if session.Running {
				if session.Phase == wire.PhaseTurnRunning || session.Phase == wire.PhasePreparing {
					active = true
				}
			}
		}
		r.mu.Lock()
		stop = r.stopAfter[id]
		pending = r.pending[id] != nil
		r.mu.Unlock()
		if pending {
			return
		}
		if !active && stop {
			a.beginContainerSave(ctx, containerState, v, "stop")
			return
		}
		if !active && v.Channel == "byok" {
			spec, _ := specFor(v.Agent)
			if !a.byokReady(ctx, v.Owner, spec.ByokKeyAgent) {
				a.beginContainerSave(ctx, containerState, v, "key_revoked")
				return
			}
		}
		if active && v.State == "idle" || !active && v.State == "running" {
			_, _ = containerState.service.onTurnState(ctx, v.Owner, v.ID, active)
		}
	}()
}
func (a *App) containerAgentAdmission(ctx context.Context, machine, vendor string) (bool, error) {
	if a.registry == nil {
		return false, nil
	}
	m, ok := a.registry.Get(machine)
	if !ok || m.ContainerID == "" {
		return false, nil
	}
	containerState := a.loadContainerState()
	if containerState.service == nil {
		return true, errors.New("feature_unavailable")
	}
	v, err := containerState.service.store.getByID(ctx, m.ContainerID)
	if err != nil || !v.MachineID.Valid || v.MachineID.String != machine || v.Agent != wire.VendorOf(vendor) {
		return true, errors.New("not_found")
	}
	if v.State != "running" && v.State != "idle" {
		containerState.control.mu.Lock()
		ready := containerState.control.ready[v.ID]
		containerState.control.mu.Unlock()
		if v.State != "starting" || !ready {
			return true, errors.New(ext.ContainerNotStopped)
		}
	}
	return true, containerState.service.channelReady(ctx, v)
}

func (a *App) beginContainerSave(ctx context.Context, containerState containerRuntimeState, v containerRecord, event string) {
	if _, err := containerState.service.transition(ctx, v.Owner, v.ID, event); err == nil {
		go a.saveContainerBackground(containerState, v.Owner, v.ID, "")
	}
}

// chargeIdleContainer applies the start charge of an idle container and starts its
// turn. A conversation started with a message can begin its first turn before
// this runs, and observeContainerSessions then moves the container to running;
// both hold the container lock, so the charge applies once and the session stays.
func (containers *containerService) chargeIdleContainer(ctx context.Context, v containerRecord) (containerRecord, error) {
	unlock, err := containers.locks.LockCtx(ctx, v.ID)
	if err != nil {
		return v, err
	}
	defer unlock()
	current, err := containers.store.getByID(ctx, v.ID)
	if err != nil {
		return v, err
	}
	if current.State != "idle" && current.State != "running" {
		return current, errors.New("invalid_state")
	}
	// Each edition hangs its own start charge on containers.charge (cloud bills a
	// block, team records the start); a nil hook means nothing to charge.
	if containers.charge != nil {
		if err := containers.charge(ctx, v); err != nil {
			return current, err
		}
	}
	if current.State == "running" {
		return current, nil
	}
	return containers.onTurnState(ctx, current.Owner, current.ID, true)
}

func (a *App) onContainerConversationStarted(ctx context.Context, machine string, event wire.SessionStarted) {
	containerState := a.loadContainerState()
	if containerState.service == nil || containerState.control == nil {
		return
	}
	session, ok := a.sessions.Get(event.SessionID)
	if !ok || !session.Running || session.MachineID != machine || session.Phase == wire.PhasePreparing || event.RunID != "" && session.RunID != event.RunID {
		return
	}
	projected, ok := a.registry.Get(machine)
	if !ok || projected.ContainerID == "" {
		return
	}
	unlock, err := containerState.control.onlineLocks.LockCtx(ctx, projected.ContainerID)
	if err != nil {
		return
	}
	defer unlock()
	v, err := containerState.service.store.forMachine(ctx, machine)
	if err != nil || v.Purpose != "interactive" {
		return
	}
	if _, ok := a.containerPeer(machine, v.Owner); !ok {
		return
	}
	containerState.control.mu.Lock()
	ready := containerState.control.ready[v.ID]
	startedActivity := a.containerRuntimeProvider != nil && a.containerRuntimeProvider.Started(v.ID)
	containerState.control.mu.Unlock()
	if v.State != "starting" && (v.State != "idle" || startedActivity) {
		return
	}
	if !ready && v.State == "starting" {
		return
	}
	var started containerRecord
	if v.State == "starting" {
		started, err = containerState.service.online(ctx, v.Owner, v.ID, machine)
	} else {
		started, err = containerState.service.chargeIdleContainer(ctx, v)
	}
	if err != nil {
		a.log.Warn("relay: 团队空间对话起始计费失败，结束该对话", zap.String("session", event.SessionID), zap.String("container", v.ID), zap.Error(err))
		a.killDaemonSession(machine, event.SessionID)
		var refusal *ext.ContainerRefusal
		if errors.As(err, &refusal) {
			failed, transitionErr := containerState.service.transitionWithCode(ctx, v.Owner, v.ID, "usage_refused", refusal.Code)
			if transitionErr == nil {
				_, _ = containerState.service.releaseInstance(ctx, failed)
			}
		} else {
			a.failContainerStartup(ctx, containerState, v)
		}
		return
	}
	containerState.control.mu.Lock()
	stop := containerState.control.stopAfter[v.ID]
	containerState.control.mu.Unlock()
	if stop {
		go a.saveContainerBackground(containerState, started.Owner, started.ID, "stop")
	}
}

func (a *App) onContainerConversationReady(ctx context.Context, machine string, event wire.SessionReady) {
	if a.Timers() == nil {
		return
	}
	session, ok := a.sessions.Get(event.SessionID)
	if !ok || !session.Running || session.MachineID != machine || session.Phase == wire.PhasePreparing ||
		event.RunID != "" && session.RunID != event.RunID ||
		event.RequestID != "" && event.RequestID != session.StartRequestID && event.RequestID != session.PendingResumeRequestID {
		return
	}
	a.onContainerConversationStarted(ctx, machine, wire.SessionStarted{SessionID: session.ID, RequestID: session.StartRequestID, RunID: session.RunID, Agent: session.Agent, Workspace: session.Workspace})
}
