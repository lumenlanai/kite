package relay

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) RegisterBillingEnrollment(firstEnroll func(context.Context, string), jobs ...schedule.Job) {
	a.firstEnrollHook = firstEnroll
	a.AddPluginJobsSB(jobs...)
}

func (a *App) InstallContainerStartup(provider containerprovider.Provider, startup ext.ContainerStartup) {
	control := newContainerRuntime()
	control.forgetActivity = startup.ForgetActivity
	a.containerStorage = &containerStorageService{producer: startup.Workspace, signer: startup.Signer, endpoint: startup.SignerEndpoint, snapshot: a.SendSnapshotOp, pause: startup.SavePause, log: a.log, warn: func() { a.log.Warn("container storage registration unavailable; new containers disabled") }}
	service := &containerService{log: a.log, retries: control, store: &containerStore{db: startup.DB}, provider: provider, root: a.backgroundParent, async: true, platformEnabled: a.ContainerPlatformAvailable, byokReady: a.byokReady, image: a.ContainerImageRef, bootstrap: a.containerBootstrap, admit: startup.Admit, charge: startup.Charge, save: a.containerStorage.save, afterSave: a.containerStorage.deletePrevious, export: a.containerStorage.export, releaseSnapshot: a.containerStorage.remove, retireMachine: a.retireContainerMachine, parkMachine: a.parkContainerMachine, locale: a.accountAgentLocale, created: a.containerInstanceCreated, publish: a.broadcastContainerState, notify: a.NotifyContainerArchive}
	tickets := &containerTicketService{store: service.store, flags: containerPlatformEnabledFunc(startup.PlatformEnabled), containers: service, issuer: startup.IssueTickets, log: a.log, peer: a.containerPeer, send: func(ctx context.Context, owner, machine string, generation uint64, frame wire.Frame) bool {
		if peer, ok := a.containerPeer(machine, owner); !ok || peer.admissionGen != generation {
			return false
		}
		_, err := a.hub.sendToDaemonCheckedGen(machine, frame, generation)
		return err == nil
	}, rejected: func() {
		a.Containers().SetContainerPlatformRejected(true)
		a.log.Warn("container model token unavailable; platform channel disabled until restart")
	}, switchOff: a.containerPlatformTurnOff}
	state := &containerRuntimeState{service: service, tickets: tickets, frames: &containerFrameExchange{}, control: control}
	a.containerState.Store(state)
	if startup.ConfigureRuns != nil {
		startup.ConfigureRuns()
	}
	a.containerPlatformEnabled = a.ContainerPlatformAvailable
	if startup.Ready {
		readyState := *state
		readyState.ready = true
		a.containerState.CompareAndSwap(state, &readyState)
	}
	ctx, cancel := context.WithTimeout(schedule.WithSource(context.Background(), "ca1.container.storage.check"), 10*time.Second)
	defer cancel()
	_ = a.containerStorage.selfCheck(ctx)
}

type containerPlatformEnabledFunc func(context.Context) (bool, error)

func (f containerPlatformEnabledFunc) platformEnabled(ctx context.Context) (bool, error) {
	return f(ctx)
}

func (a *App) SendSnapshotOp(ctx context.Context, v containerRecord, request wire.ContainerSnapshotRequest) (wire.ContainerSnapshotResult, error) {
	request.ReqID = uuid.NewString()
	request.ContainerID = v.ID
	frame, err := wire.NewFrame(wire.TypeContainerSnapshotRequest, request)
	if err != nil {
		return wire.ContainerSnapshotResult{}, err
	}
	result, err := a.exchangeContainerFrame(ctx, v, request.ReqID, &containerFrameWait{kind: wire.TypeContainerSnapshotResult, op: request.Op, seq: request.Seq}, frame)
	if err != nil {
		return wire.ContainerSnapshotResult{}, err
	}
	var value wire.ContainerSnapshotResult
	if result.Decode(&value) != nil || value.Status != "ok" {
		return value, errors.New(ext.ContainerSaveFailed)
	}
	return value, nil
}

func (a *App) ContainerImageRef(agent string) string {
	if a.containerProduct.Image == nil {
		return ""
	}
	return a.containerProduct.Image(agent)
}

func (a *App) NotifyContainerArchive(ctx context.Context, v containerRecord, event string) error {
	return a.containerProduct.NotifyArchive(ctx, v.Owner, v.ID, v.Name, v.ArchiveDeadlineMS, event)
}

func (a *App) containerPlatformTurnOff(ids []string) {
	containerState := a.loadContainerState()
	if containerState.control == nil {
		return
	}
	for _, id := range ids {
		containerState.control.requestStop(id)
		ctx, cancel := context.WithTimeout(a.backgroundParent(), 5*time.Second)
		v, err := containerState.service.store.getByID(ctx, id)
		cancel()
		if err == nil && v.Purpose == "interactive" && v.State == "idle" {
			go a.saveContainerBackground(containerState, v.Owner, id, "stop")
		}
	}
}

func (a *App) ContainerPlatformAvailable(ctx context.Context) (bool, error) {
	if a.containerPlatformRejected.Load() || a.cfg.ContainerAIBaseURL == "" || a.accountInternal == nil {
		return false, nil
	}
	if a.containerRuntimeProvider == nil {
		return false, nil
	}
	return a.containerRuntimeProvider.PlatformEnabled(ctx)
}
