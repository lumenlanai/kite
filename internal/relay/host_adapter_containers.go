package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/wire"
)

type hostContainers struct{ a *App }

func (h hostContainers) MountInstallCodeRoutes(r ext.Router, web *gin.RouterGroup) {
	mountInstallCodeRoutes(r, web, h.a)
}

func (hostContainers) SpecFor(agent string) (ext.AgentContainerSpec, bool) {
	spec, ok := specFor(agent)
	return ext.AgentContainerSpec{Agent: spec.Agent, Spec: spec.Spec, ByokKeyAgent: spec.ByokKeyAgent}, ok
}

func (hostContainers) ChannelAllowed(spec ext.AgentContainerSpec, channel string) bool {
	return channelAllowed(agentContainerSpec{Agent: spec.Agent}, channel)
}

func (hostContainers) ContainerNext(record ext.ContainerRecord, event string, now int64, policy ext.ContainerPolicy, refusalCode string) (ext.ContainerRecord, error) {
	return containerNext(record, event, now, containerPolicy(policy), refusalCode)
}

func (h hostContainers) SelfCheck(ctx context.Context) error {
	if storage := h.a.containerStorage; storage != nil {
		return storage.selfCheck(ctx)
	}
	return errors.New("feature_unavailable")
}

func (h hostContainers) ServerInventory() ext.ServerInventory { return h.a.serverInventory }

func (h hostContainers) InstallServerInventory(inventory ext.ServerInventory) {
	h.a.serverInventory = inventory
}

func (h hostContainers) ContainerPeer(machine, owner string) (ext.WebConn, bool) {
	peer, ok := h.a.containerPeer(machine, owner)
	if peer == nil {
		return nil, ok
	}
	return peer, ok
}

func (h hostContainers) ExchangeContainerFrame(ctx context.Context, record ext.ContainerRecord, id string, expect ext.ContainerFrameExpectation, frame wire.Frame) (wire.Frame, error) {
	wait := &containerFrameWait{kind: expect.Kind, op: expect.Op, run: expect.Run, seq: expect.Seq}
	return h.a.exchangeContainerFrame(ctx, record, id, wait, frame)
}

func (h hostContainers) FailContainerStartup(ctx context.Context, record ext.ContainerRecord) {
	h.a.failContainerStartup(ctx, h.a.loadContainerState(), record)
}

func (h hostContainers) FinishHostedContainerEvent(ctx context.Context, record ext.ContainerRecord, event string) {
	h.a.finishHostedContainerEvent(ctx, record, event)
}

func (h hostContainers) SendRunIO(ctx context.Context, record ext.ContainerRecord, request wire.ContainerRunIORequest) (wire.ContainerRunIOResult, error) {
	return h.a.sendRunIO(ctx, record, request)
}

func (h hostContainers) ContainerPlatformRejected() bool {
	return h.a.containerPlatformRejected.Load()
}

func (h hostContainers) SetContainerPlatformRejected(rejected bool) {
	h.a.containerPlatformRejected.Store(rejected)
}

func (h hostContainers) InstallContainerProduct(product ext.ContainerProduct) {
	h.a.containerProduct = product
}

func (h hostContainers) InstallHostedLifecycle(lifecycle ext.HostedContainerLifecycle) {
	h.a.hostedLifecycle = lifecycle
}

func (h hostContainers) ContainerPlatformEnabled() func(context.Context) (bool, error) {
	return h.a.containerPlatformEnabled
}

func (h hostContainers) ContainerPlatformAvailable(ctx context.Context) (bool, error) {
	return h.a.ContainerPlatformAvailable(ctx)
}

func (h hostContainers) WithPlacementTx(ctx context.Context, fn func(ext.ContainerPlacementTx) error) error {
	db := h.a.sqlDB()
	containers := h.a.Operations()
	if db == nil || containers == nil || containers.store == nil {
		return errors.New("feature_unavailable")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackServerTx(tx)
	if err := fn(hostContainerPlacementTx{tx: tx, store: containers.store}); err != nil {
		return err
	}
	return tx.Commit()
}

type hostContainerPlacementTx struct {
	tx    *sql.Tx
	store *containerStore
}

func (h hostContainerPlacementTx) InsertContainer(ctx context.Context, record ext.ContainerRecord) error {
	return h.store.insert(ctx, h.tx, record)
}

func (h hostContainerPlacementTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return h.tx.ExecContext(ctx, query, args...)
}

func (h hostContainers) WriteInstallScript(w io.Writer, params ext.InstallParams, windows bool) error {
	if windows {
		return h.a.executeInstall(w, installPS1Tmpl, params)
	}
	return h.a.executeInstall(w, installSHTmpl, params)
}

func (hostContainers) WriteInvalidInstallScript(w io.Writer, windows bool, reason ext.InvalidInstallReason) error {
	var message string
	switch reason {
	case ext.InvalidInstallRateLimited:
		message = agenttext.T(agenttext.ZH, "install.code_rate_limited", nil)
	case ext.InvalidInstallClosed:
		message = agenttext.T(agenttext.ZH, "install.member_devices_closed", nil)
	default:
		message = agenttext.T(agenttext.ZH, "install.code_expired", nil)
	}
	return writeInstallStop(w, windows, message)
}

// writeInstallStop 写一份只说明原因、以非零退出的安装脚本。
func writeInstallStop(w io.Writer, windows bool, message string) error {
	if windows {
		_, err := fmt.Fprintf(w, `& { Write-Host "✗ %s" -ForegroundColor Red
    if (%s) { exit 1 }
    $global:LASTEXITCODE = 1 }
`, message, ext.InstallPowerShellNonInteractive)
		return err
	}
	_, err := fmt.Fprintf(w, "#!/bin/sh\nprintf '\\033[31m✗\\033[0m %%s\\n' '%s' >&2\nexit 1\n", strings.ReplaceAll(message, "'", `'"'"'`))
	return err
}

type hostManagedKeys struct{ *agentKeyService }

func (h hostManagedKeys) Answer(owner string) ext.AgentKeyAnswer {
	return h.answer(owner)
}

func (h hostContainers) ManagedKeys() ext.ContainerManagedKeys {
	if h.a.agentKeys == nil {
		return nil
	}
	return hostManagedKeys{h.a.agentKeys}
}

func (h hostContainers) ProviderReady() bool {
	containers := h.a.Operations()
	if containers == nil || containers.provider == nil {
		return false
	}
	if gate, ok := containers.provider.(containerprovider.Readiness); ok {
		return gate.Ready()
	}
	return true
}

func (h hostContainers) ContainerReady() bool {
	return h.a.loadContainerState().ready
}

func (h hostContainers) TeamWorkspaceReady() bool {
	containerState := h.a.loadContainerState()
	return h.a.cfg.DSHContainersEnabled && containerState.service != nil && containerState.ready
}

func (h hostContainers) WorkspacesEnabled() bool { return h.a.cfg.DSHContainersEnabled }

func (h hostContainers) ParkContainerMachine(ctx context.Context, record ext.ContainerRecord, reason string) error {
	return h.a.parkContainerMachine(ctx, record, reason)
}

func (h hostContainers) RetireContainerMachine(ctx context.Context, record ext.ContainerRecord) error {
	return h.a.retireContainerMachine(ctx, record)
}

func (h hostContainers) ContainerSessions() ext.ContainerSessions {
	return h.a.containerSessions
}

func (h hostContainers) InstallCodeEnabled() func() bool {
	return h.a.installCodeEnabled
}

func (h hostContainers) InstallEnvironment() map[string]string {
	return h.a.installEnvironment
}

func (h hostContainers) ByokReady(ctx context.Context, owner, keyAgent string) bool {
	return h.a.byokReady(ctx, owner, keyAgent)
}

func (h hostContainers) CloseMachineDebugTunnels(machineID, reason string) {
	h.a.closeMachineDebugTunnels(machineID, reason)
}

func (h hostContainers) ContainerPowerAvailable() bool {
	return h.a.containerPowerAvailable()
}

func (h hostContainers) ContainersAvailable() bool {
	return h.a.containersAvailable()
}

func (h hostContainers) InstallBaseURL(c *gin.Context) string {
	return h.a.installBaseURL(c)
}

func (h hostContainers) NoteContainerDaemonOnline(parent context.Context, owner, machine string) {
	h.a.noteContainerDaemonOnline(parent, owner, machine)
}

func (h hostContainers) SaveContainerBackground(owner, id, event string) {
	h.a.saveContainerBackground(h.a.loadContainerState(), owner, id, event)
}

func (h hostContainers) WriteSharesSB(ctx context.Context, fn func(context.Context) error) error {
	return h.a.WriteSharesSB(ctx, fn)
}

func (a *App) ServerProvisioningConfig() ext.ServerProvisioningConfig {
	cfg := a.cfg
	if cfg == nil {
		return ext.ServerProvisioningConfig{}
	}
	return ext.ServerProvisioningConfig{
		Enabled: cfg.CloudServersEnabled, InstallBaseURL: cfg.InstallBaseURL, SSHEgressCIDRs: cfg.SSHEgressCIDRs,
	}
}

func (h hostContainers) ContainerAgentName(vendor string) string {
	return containerAgentName(vendor)
}

func (h hostContainers) ContainerInactive(v ext.ContainerRecord) bool {
	return containerInactive(v)
}

func (h hostContainers) ContainerSessionHTTPError(c *gin.Context, err error) {
	containerSessionHTTPError(c, err)
}

func (h hostContainers) ContainerSnapshotKey(v ext.ContainerRecord, seq int64) string {
	return containerSnapshotKey(v, seq)
}

func (h hostContainers) SnapshotReady() bool {
	return h.a.snapshotReady()
}

func (h hostContainers) RemoveSnapshot(ctx context.Context, record ext.ContainerRecord) error {
	return h.a.removeSnapshot(ctx, record)
}

func (h hostContainers) BroadcastContainerState(record ext.ContainerRecord) {
	h.a.broadcastContainerState(record)
}

func (h hostContainers) ContainerWireState(v ext.ContainerRecord, blocks int) wire.ContainerState {
	return containerWireState(v, blocks)
}

func (h hostContainers) DaemonWSFromBase(base string) string {
	return daemonWSFromBase(base)
}

func (h hostContainers) ValidSessionFileScope(s string) bool {
	return validSessionFileScope(s)
}

func (h hostContainers) WorkspaceBaseName(ws string) string {
	return workspaceBaseName(ws)
}

func (h hostContainers) WriteContainerHTTPError(c *gin.Context, status int, code string, err error) {
	writeContainerHTTPError(c, status, code, err)
}

func (h hostContainers) InstallScriptParams(c *gin.Context) ext.InstallParams {
	return h.a.installScriptParams(c)
}
