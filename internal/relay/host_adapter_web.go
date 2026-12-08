package relay

import (
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (h hostWeb) AttachClock() time.Time { return h.a.attaches.now() }

func (h hostWeb) NewAttachID() string { return h.a.attaches.newAttachID() }

func (h hostWeb) PruneExpiredAttachments() []ext.AttachSession { return h.a.attaches.pruneExpired() }

func (h hostWeb) SettleAttachDelegation(owner, origin, target string) {
	h.a.crossAuthz.SettlePendingOnRoute(owner, origin, target)
	h.a.wakeParkedRoute(owner, origin, target)
}

func (h hostWeb) OpenAttach(session ext.AttachSession) ext.AttachSession {
	return h.a.attaches.open(session)
}

func (h hostWeb) GetAttach(attachID string) (ext.AttachSession, bool) {
	return h.a.attaches.get(attachID)
}

func (h hostWeb) BindAttachMirror(attachID, sessionID string) (ext.AttachSession, bool) {
	return h.a.attaches.bindMirror(attachID, sessionID)
}

func (h hostWeb) SetAttachInputOwner(attachID, owner string) (ext.AttachSession, bool) {
	return h.a.attaches.setInputOwner(attachID, owner)
}

func (h hostWeb) TakeAttachRequest(id, status string, once bool) (ext.AttachRequestPending, bool) {
	request, ok := h.a.attaches.takeRequestAs(id, status, once)
	return ext.AttachRequestPending(request), ok
}

func (h hostWeb) CloseAttach(attachID string) (ext.AttachSession, bool) {
	return h.a.attaches.close(attachID)
}

func (h hostWeb) ListVisibleAttachments(actor string) []ext.AttachSession {
	return h.a.attaches.listAllVisible(actor, h.a)
}

func (h hostWeb) ListOwnedAttachments(owner string) []ext.AttachSession {
	return h.a.attaches.list(owner)
}

func (h hostWeb) AttachRequestStatus(owner, id string) (ext.AttachRequestLifecycle, bool) {
	return h.a.attaches.requestStatus(owner, id)
}

func (h hostWeb) AddRequest(request ext.AttachRequestPending) (ext.AttachRequestPending, bool) {
	pending, created := h.a.attaches.addRequest(AttachRequestPending(request))
	return ext.AttachRequestPending(pending), created
}

func (h hostWeb) ListRequests(owner string) []ext.AttachRequestPending {
	pending := h.a.attaches.listRequests(owner)
	if pending == nil {
		return nil
	}
	requests := make([]ext.AttachRequestPending, len(pending))
	for i, request := range pending {
		requests[i] = ext.AttachRequestPending(request)
	}
	return requests
}

func (hostWeb) AttachReqSummary(request ext.AttachRequestPending) string {
	return attachReqSummary(AttachRequestPending(request))
}

func (hostWeb) AttachReqToWire(request ext.AttachRequestPending) wire.AttachPendingReq {
	return attachReqToWire(AttachRequestPending(request))
}

func (h hostWeb) SendToDaemonCheckedGen(machineID string, frame wire.Frame, generation uint64) (uint64, error) {
	return h.a.hub.sendToDaemonCheckedGen(machineID, frame, generation)
}

func (h hostWeb) GetMachine(id string) (ext.Machine, bool) {
	machine, ok := h.a.registry.Get(id)
	return publicMachine(machine), ok
}

func (h hostWeb) ListMachines() []ext.Machine {
	machines := h.a.registry.List()
	result := make([]ext.Machine, len(machines))
	for i, machine := range machines {
		result[i] = publicMachine(machine)
	}
	return result
}

func publicMachine(machine Machine) ext.Machine {
	return ext.Machine{ID: machine.ID, DisplayName: machine.DisplayName, Hostname: machine.Hostname,
		OS: machine.OS, DeviceKind: machine.DeviceKind, ContainerID: machine.ContainerID, DaemonBuildRef: machine.DaemonBuildRef,
		Online: machine.Online, Retired: machine.Retired, LastSeen: machine.LastSeen,
		Agents: publicMachineAgents(machine.Agents), ReportedAgents: publicMachineAgents(machine.ReportedAgents)}
}

func publicMachineAgents(source []AgentInfo) []ext.AgentInfo {
	if source == nil {
		return nil
	}
	agents := make([]ext.AgentInfo, len(source))
	for i, agent := range source {
		facts := agent.RuntimeKey
		agents[i] = ext.AgentInfo{
			Name: agent.Name, Vendor: agent.Vendor, Version: agent.Version, Installed: agent.Installed,
			AccountStatus: agent.AccountStatus, Features: maps.Clone(agent.Features),
			InstallState: agent.InstallState, InstallSource: agent.InstallSource,
			RuntimeGuardUnavailable: facts != nil && !facts.Inject && facts.MachineReason == wire.AgentRuntimeKeyGuardUnavailable,
		}
		if agent.Caps != nil {
			caps := *agent.Caps
			caps.PermissionModes = slices.Clone(caps.PermissionModes)
			agents[i].Caps = &caps
		}
	}
	return agents
}

func (h hostWeb) OfflineSinceOf(id string) time.Time {
	return h.a.registry.OfflineSinceOf(id)
}

func (h hostWeb) Remove(id string) bool {
	return h.a.registry.Remove(id)
}

func (h hostWeb) Disconnect(id string) {
	h.a.registry.Disconnect(id)
}

func (h hostWeb) SetCloudServerProjection(machineID, serverID, clearIf string) bool {
	return h.a.registry.setCloudServerProjection(machineID, serverID, clearIf)
}

func (h hostWeb) SetContainerMachineState(machineID, containerID, name, power, channel string) bool {
	return h.a.registry.setContainerMachineState(machineID, containerID, name, power, channel)
}

func (h hostWeb) BroadcastFiltered(f wire.Frame, allow func(ext.WebConn) bool) {
	if h.a.hub != nil {
		h.a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool { return allow(c) })
	}
}

func (h hostWeb) SnapshotWebs() []ext.WebConn {
	if h.a.hub == nil {
		return nil
	}
	current := h.a.hub.snapshotWebs()
	connections := make([]ext.WebConn, 0, len(current))
	for _, conn := range current {
		connections = append(connections, conn)
	}
	return connections
}

func (h hostWeb) Webs() map[ext.WebConn]struct{} {
	current := h.SnapshotWebs()
	connections := make(map[ext.WebConn]struct{}, len(current))
	for _, conn := range current {
		connections[conn] = struct{}{}
	}
	return connections
}

func (c *wsConn) AdmissionGen() uint64 { return c.admissionGen }

func (c *wsConn) DecisionApp() bool { return c.decisionApp }

func (c *wsConn) DecisionKinds() bool { return c.decisionKinds }

func (c *wsConn) Deliver(f wire.Frame) { c.deliver(f) }

func (c *wsConn) EnqueueNotificationHint(f wire.Frame) bool { return c.enqueueNotificationHint(f) }

func (c *wsConn) TerminalQueueDepth() (int, int) { return len(c.ptyOut), cap(c.ptyOut) }

func (h hostWeb) CheckWebOrigin(r *http.Request) bool {
	return h.a.checkWebOrigin(r)
}

func (h hostWeb) Cors() gin.HandlerFunc {
	return h.a.cors()
}

func (h hostWeb) GetAudit(c *gin.Context) {
	h.a.getAudit(c)
}

func (h hostWeb) Readyz(c *gin.Context) {
	h.a.readyz(c)
}

func (h hostWeb) ResolveWebActor(c *gin.Context) (string, error) {
	return h.a.resolveWebActor(c)
}

func (h hostWeb) WebAuth() gin.HandlerFunc {
	return h.a.webAuth()
}

func (h hostWeb) DaemonSupportsSecretDelivery(machine string) bool {
	return h.a.hub != nil && h.a.hub.DaemonSupportsSecretDelivery(machine)
}

func (h hostWeb) DaemonSupportsSecretEligible(machine string) bool {
	return h.a.hub != nil && h.a.hub.DaemonSupportsSecretEligible(machine)
}

func (h hostWeb) DaemonSupportsSessionResumeMode(machine string) bool {
	conn, ok := h.a.hub.DaemonConn(machine)
	return ok && conn.sessionResumeModeCap
}

func (h hostWeb) SendToDaemon(machine string, frame wire.Frame) bool {
	return h.a.hub != nil && h.a.hub.SendToDaemon(machine, frame)
}

func (h hostWeb) GetNeutralSubscription(c *gin.Context) { h.a.getNeutralSubscription(c) }

func (h hostWeb) BearerToken(r *http.Request) string {
	return bearerToken(r)
}

func (h hostWeb) BindTeamJSON(c *gin.Context, dst any) bool {
	return bindTeamJSON(c, dst)
}

func (h hostWeb) ReclaimAttach(att ext.AttachSession, killMirror bool, reason string) string {
	return h.a.reclaimAttach(att, killMirror, reason)
}

func (h hostWeb) TeardownAttach(att ext.AttachSession, reason string) string {
	return h.a.teardownAttach(att, reason)
}

func (a *App) teardownAttach(att ext.AttachSession, reason string) string {
	a.Web().CloseAttach(att.ID)
	return a.Web().ReclaimAttach(att, true, reason)
}

func (h hostWeb) ResolveWebIdentityWithToken(c *gin.Context, token string) (ext.Principal, error) {
	return h.a.resolveWebIdentityWithToken(c, token)
}

func (h hostWeb) TeamAuthError(c *gin.Context, status int, code string) {
	teamAuthError(c, status, code)
}

func (h hostWeb) ValidAttachKind(k string) bool {
	return validAttachKind(k)
}

func (h hostWeb) ValidAttachMode(m string) bool {
	return validAttachMode(m)
}

func (h hostWeb) WebActor(c *gin.Context) string {
	return webActor(c)
}

func (h hostWeb) WebBearerToken(c *gin.Context) string {
	return webBearerToken(c)
}
