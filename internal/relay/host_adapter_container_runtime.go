package relay

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) containerBootstrap(ctx context.Context, v containerRecord) (map[string]string, error) {
	if a.installCodes == nil {
		return nil, errors.New("feature_unavailable")
	}
	origin := a.cfg.InstallBaseURL
	if v.Channel == "team" {
		if a.cfg.deployment == nil {
			return nil, errors.New("feature_unavailable")
		}
		origin = a.cfg.deployment.WorkspaceOrigin()
	}
	base, err := url.Parse(strings.TrimRight(origin, "/"))
	if err != nil || base.Host == "" || base.Scheme != "https" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("feature_unavailable")
	}
	base.Scheme = "wss"
	base.Path = strings.TrimRight(base.Path, "/") + "/v1/daemon/connect"
	issued, err := a.installCodes.store.Issue(ctx, uuid.NewString(), v.Owner, v.ID, "enroll")
	if err != nil {
		return nil, err
	}
	env := map[string]string{"KITE_CONTAINER_ENROLL_CODE": issued.Code, "KITE_DAEMON_RELAY_URL": base.String(), "KITE_DAEMON_CONTAINER": "1", "KITE_DAEMON_CONTAINER_ID": v.ID, "KITE_DAEMON_CONTAINER_PURPOSE": v.Purpose, "KITE_DAEMON_CONTAINER_CHANNEL": v.Channel, "KITE_DAEMON_AGENTS": v.Agent, "KITE_DAEMON_WORKSPACE": "/workspace"}
	if v.Channel == "team" {
		a.cfg.deployment.WorkspaceEnvironment(env, a.cfg.DaemonReleaseBase)
	}
	return env, nil
}

func (a *App) containerInstanceCreated(v containerRecord) {
	control := a.Timers()
	if control == nil {
		return
	}
	control.mu.Lock()
	control.created[v.ID] = true
	control.mu.Unlock()
	a.broadcastContainerState(v)
	if v.MachineID.Valid && a.hub.DaemonOnline(v.MachineID.String) {
		go a.noteContainerDaemonOnline(a.backgroundParent(), v.Owner, v.MachineID.String)
	}
}

func newContainerRuntime() *containerRuntime {
	return &containerRuntime{memberReleases: map[string]*ext.ContainerMemberStart{}, pending: map[string]*containerPendingSession{}, stopAfter: map[string]bool{}, machines: map[string]string{}, active: map[string]bool{}, created: map[string]bool{}, finishing: map[string]bool{}, ready: map[string]bool{}, releases: map[string]containerRelease{}}
}

// A fresh instance gets a new token when it enrolls. Revocation preserves the
// owner binding and machine settings while ensuring the old instance cannot reconnect.
func (a *App) parkContainerMachine(ctx context.Context, v ext.ContainerRecord, code string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.Purpose == "run" && a.containerRuns != nil {
		defer a.containerRuns.Wake(v.Owner)
	}
	if tickets := a.Tickets(); tickets != nil {
		tickets.stopRefresh(v.ID)
	}
	if !v.MachineID.Valid {
		return nil
	}
	machine := v.MachineID.String
	a.identityMu.Lock()
	defer a.identityMu.Unlock()
	unlock := a.lockMachineLifecycle(machine)
	defer unlock()
	owner, owned, err := lookupMachineOwner(a.authn, machine)
	if err != nil {
		return err
	}
	if owned && owner != v.Owner {
		return errors.New("not_owner")
	}
	if _, err := revokeMachineTokens(a.authn, machine); err != nil {
		return err
	}
	a.hub.CloseDaemon(machine)
	a.registry.Disconnect(machine)
	if v.Channel == "team" && a.cfg.TunnelMode == "port" {
		a.closeMachineDebugTunnels(machine, "machine_stopped")
	}
	for _, session := range a.sessions.ListByMachine(machine) {
		if session.EndedAt != nil {
			continue
		}
		unlockSession := a.lockSessionLifecycle(session.ID)
		_, _, err := a.sessions.DoneDurable(session.ID, code, false)
		if err == nil {
			err = a.publishCurrentPhase(session.ID)
		}
		unlockSession()
		if err != nil {
			return err
		}
	}
	a.broadcastFleet()
	return nil
}

func (a *App) retireContainerMachine(ctx context.Context, v containerRecord) error {
	if v.Purpose == "run" && a.containerRuns != nil {
		defer a.containerRuns.Wake(v.Owner)
	}
	if tickets := a.Tickets(); tickets != nil {
		tickets.stopRefresh(v.ID)
	}
	if !v.MachineID.Valid || v.MachineID.String == "" {
		return nil
	}
	_, err := a.removeOfflineMachine(ctx, machineRemovalRequest{Owner: v.Owner, MachineID: v.MachineID.String, Presence: presenceAllowOnline, ContainerRetirement: true})
	if err != nil {
		_, bound, lookupErr := lookupMachineOwner(a.authn, v.MachineID.String)
		if lookupErr != nil || bound {
			return err
		}
	}
	return nil
}

func (a *App) broadcastContainerState(v ext.ContainerRecord) {
	a.announceAppEvent(v.Owner, "container", v.ID)
	control := a.Timers()
	if control == nil {
		return
	}
	if containerInactive(v) {
		control.mu.Lock()
		pending := control.pending[v.ID]
		control.mu.Unlock()
		if pending != nil {
			a.containerSessions.QueueContainerMemberRelease(pending.member)
		}
	}
	control.record(v)
	if v.MachineID.Valid && v.Purpose == "interactive" && v.State != "released" && a.registry != nil {
		if a.registry.setContainerMachineState(v.MachineID.String, v.ID, v.Name, v.PowerState(), v.Channel) {
			a.broadcastFleet()
		}
	}
	state := containerWireState(v, 0)
	if a.containerRuntimeProvider != nil {
		state = a.containerRuntimeProvider.ProjectState(v)
	}
	if v.Channel == "team" {
		ctx, cancel := context.WithTimeout(a.backgroundParent(), 2*time.Second)
		state.Disk = a.teamPolicy().TeamWorkspaceDisk(ctx, v.ID)
		cancel()
	}
	frame, err := wire.NewFrame(wire.TypeContainerState, state)
	if err == nil {
		a.hub.BroadcastFiltered(frame, func(owner string) bool { return owner == v.Owner })
	}
}
