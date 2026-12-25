package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/wire"
)

// The snapshot is immutable after publication. Each reader sees the service,
// tickets, frames, deadlines and readiness from one installation.
type containerRuntimeState struct {
	service *containerService
	tickets *containerTicketService
	frames  *containerFrameExchange
	control *containerRuntime
	ready   bool
}

func (a *App) loadContainerState() containerRuntimeState {
	if state := a.containerState.Load(); state != nil {
		return *state
	}
	return containerRuntimeState{}
}

func (a *App) ConfiguredContainerProvider() containerprovider.Provider {
	return a.configuredProvider
}

func (a *App) InstallWorkspaceRuntime(db *sql.DB, provider containerprovider.Provider, config ext.TeamWorkspaceRuntime) {
	control := newContainerRuntime()
	service := &containerService{
		retries: control, store: &containerStore{db: db}, provider: provider, providerName: "docker",
		policy: &containerPolicy{}, root: a.backgroundParent, async: true,
		teamGatewayReady: config.GatewayReady, admit: config.Admission, bootstrap: a.containerBootstrap,
		place: config.Place, image: config.Image, charge: config.Charge, beforeStop: config.BeforeStop,
		holdLost: config.HoldLost,
		save: func(_ context.Context, v ext.ContainerRecord) (ext.ContainerSnapshot, error) {
			return ext.ContainerSnapshot{Seq: v.SavedSeq + 1, AtMS: v.UpdatedAtMS}, nil
		},
		export: func(context.Context, ext.ContainerRecord) (string, error) {
			return "", errors.New(ext.FeatureUnavailable)
		},
		parkMachine: a.parkContainerMachine,
		locale:      func(owner string) agenttext.Locale { return agenttext.Locale(config.Locale(owner)) },
		log:         a.log, created: a.containerInstanceCreated, publish: a.broadcastContainerState, restore: config.Restore,
	}
	tickets := &containerTicketService{
		store: service.store, containers: service, teamIssuer: config.ModelIssuer, teamWorkspaceDevice: config.WorkspaceDevice,
		log: a.log, peer: a.containerPeer,
		send: func(_ context.Context, owner, machine string, generation uint64, frame wire.Frame) bool {
			if peer, ok := a.Containers().ContainerPeer(machine, owner); !ok || peer.AdmissionGen() != generation {
				return false
			}
			_, err := a.Web().SendToDaemonCheckedGen(machine, frame, generation)
			return err == nil
		},
	}
	a.containerState.Store(&containerRuntimeState{
		service: service,
		tickets: tickets,
		frames:  &containerFrameExchange{},
		control: control,
		ready:   provider != nil,
	})
}
