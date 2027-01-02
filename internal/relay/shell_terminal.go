package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

// The relay owns terminal target identity. Daemon input cannot identify a session
// as a hosted terminal or as another session's delegated terminal.
func (a *App) setDeviceTerminalTarget(event *wire.SessionStarted) {
	event.ServerID, event.Target, event.Operator = "", nil, ""
	if event.Kind == wire.SessionKindShell {
		name := orDefault(a.machineNameOnly(event.MachineID), event.MachineID)
		event.Target = &wire.TerminalTarget{Kind: "device", Name: name}
	}
}

func (a *App) startShellGate(actor, srcIP, ua string, cmd wire.SessionStart) (MachineScope, *wire.WorkspacePolicy, string, string) {
	machine := cmd.MachineID
	if a.denyDemoWS(actor, machine, "", "shell.open") {
		return MachineScope{}, nil, "demo_denied", ""
	}
	if machine == "" || !a.ownsMachine(actor, machine) {
		a.denyCrossTenant(actor, machine, "", "shell.open")
		return MachineScope{}, nil, "not_found", ""
	}
	owner, err := a.ownsMachineStrictChecked(actor, machine)
	if err != nil {
		return MachineScope{}, nil, "machine_scope_unavailable", agenttext.T(agenttext.ZH, "relay.shell.scope_unavailable", nil)
	}
	if !owner || isDevEscapeActor(actor) {
		a.audit.Log(AuditEntry{Kind: AuditShellOpen, MachineID: machine, Actor: actor, Result: "denied", Detail: "shell_owner_only"})
		return MachineScope{}, nil, "shell_owner_only", agenttext.T(agenttext.ZH, "relay.shell.owner_only", nil)
	}
	if code, message := a.sessionStartDenial(actor, machine); code != "" {
		return MachineScope{}, nil, code, message
	}
	if !a.opPassword.Require(actor) {
		a.audit.Log(AuditEntry{Kind: AuditAuthStepUp, MachineID: machine, Actor: actor, SourceIP: srcIP, UA: ua,
			Result: "denied", Target: cmd.Workspace, Detail: "op_password_required: shell.open"})
		return MachineScope{}, nil, "op_password_required", agenttext.T(agenttext.ZH, "relay.shell.op_password_required", nil)
	}
	if !a.hub.DaemonOnline(machine) {
		a.log.Warn(agenttext.T(agenttext.ZH, "relay.shell.offline_log", nil), zap.String("machine", machine))
		return MachineScope{}, nil, "machine_offline", agenttext.T(agenttext.ZH, "relay.shell.machine_offline", nil)
	}
	if m, ok := a.registry.Get(machine); ok && m.ShellEnabled != nil && !*m.ShellEnabled {
		return MachineScope{}, nil, "shell_disabled", agenttext.T(agenttext.ZH, "relay.shell.disabled", nil)
	}
	if cmd.ShellProfile != "" && !a.hub.DaemonSupportsShellProfiles(machine) {
		return MachineScope{}, nil, "shell_profile_upgrade_required", agenttext.T(agenttext.ZH, "relay.shell.profile_upgrade", nil)
	}
	scope, ok, err := a.effectiveScope(actor, machine)
	if err != nil || !ok {
		a.log.Warn(agenttext.T(agenttext.ZH, "relay.shell.scope_failed_log", nil), zap.String("machine", machine), zap.Error(err))
		return MachineScope{}, nil, "machine_scope_unavailable", agenttext.T(agenttext.ZH, "relay.shell.scope_unavailable", nil)
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(machine, policy) {
		return MachineScope{}, nil, "workspace_jail_required", agenttext.T(agenttext.ZH, "relay.shell.workspace_upgrade", nil)
	}
	if !scope.AllowsWorkspace(cmd.Workspace) {
		return MachineScope{}, nil, "workspace_not_granted", agenttext.T(agenttext.ZH, "relay.shell.workspace_not_granted", nil) + cmd.Workspace
	}
	return scope, policy, "", ""
}

func (a *App) notifyDeviceShellStart(machine, requestID, sessionID, code string) {
	if a.deviceShellStarts != nil && strings.HasPrefix(requestID, "mcp_shell_") {
		a.deviceShellStarts.deliver(machine, wire.SessionError{RequestID: requestID, SessionID: sessionID, Code: code})
	}
}

func (a *App) openDeviceShell(ctx context.Context, caller agentCredential, raw json.RawMessage) (any, error) {
	var args struct {
		Machine  string `json:"machine"`
		ServerID string `json:"serverId"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil {
		return nil, errors.New("invalid_arguments")
	}
	ref, serverID := strings.TrimSpace(args.Machine), strings.TrimSpace(args.ServerID)
	if (ref == "") == (serverID == "") {
		return nil, errors.New("invalid_arguments")
	}
	if serverID != "" {
		if len(serverID) > 191 || len(caller.Machines) != 0 || caller.MachineMode == machineModeExhausted {
			return nil, errors.New("not_found")
		}
		name, found, err := a.visibleOpsServerName(ctx, caller.Owner, serverID)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("not_found")
		}
		// kind lets the page open a server whose row it has not read, by the same
		// test the terminal itself is opened with.
		kind := "host"
		if sshServerID(serverID) {
			kind = string(wire.SessionKindSSH)
		}
		link := "/ops?terminal=open&server=" + url.QueryEscape(serverID) + "&kind=" + kind
		return map[string]string{"url": link, "serverId": serverID, "name": name}, nil
	}
	auditOrigin := workbenchOrigin(ctx, caller.ID)
	machine, _ := a.resolveTargetAlias(caller.Owner, ref)
	if _, ok := a.registry.Get(machine); !ok {
		machine = ""
		for _, m := range a.registry.List() {
			if strings.EqualFold(a.machineNameOnly(m.ID), ref) && a.agentMachineAllowed(caller, m.ID) {
				if machine != "" {
					return nil, errors.New("invalid_arguments")
				}
				machine = m.ID
			}
		}
	}
	if isDevEscapeActor(caller.Owner) || machine == "" || caller.MachineMode == machineModeExhausted || !a.agentMachineAllowed(caller, machine) {
		return nil, errors.New("not_found")
	}
	_, finish, err := a.webOpGate().Admit(ctx, caller.Owner)
	if err != nil {
		return nil, err
	}
	defer finish()
	cmd := wire.SessionStart{
		MachineID: machine, RequestID: "mcp_shell_" + uuid.NewString(), Kind: wire.SessionKindShell,
		Workspace: a.withDefaultWorkspace(machine, ""), StartedBy: caller.Owner,
	}
	scope, policy, code, _ := a.startShellGate(caller.Owner, auditOrigin.IP, auditOrigin.UA, cmd)
	if code == "op_password_required" {
		return nil, hintedError{code: code, hint: strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/devices"}
	}
	if code != "" {
		if hint := shellDenialMessage(code, agenttext.ZH); hint != "" {
			return nil, hintedError{code: code, hint: hint}
		}
		return nil, errors.New(code)
	}
	cmd.PermissionMode = permissionModeFromScope(scope, cmd.Agent, false)
	cmd.WorkspacePolicy = policy
	if provider, ok := installedOperation[ext.SessionAppProvider](a.plugins); ok {
		cmd.AppMCP, cmd.AppEnv, cmd.AppMCPUnavailable = provider.SessionApps(ctx, caller.Owner, wire.SessionKindShell)
	}
	frame, err := wire.NewFrame(wire.TypeSessionStart, cmd)
	if err != nil {
		return nil, errors.New("start_encode_failed")
	}
	if ok, code, _ := a.takeSessionStartSlot(caller.Owner); !ok {
		return nil, errors.New(code)
	}
	wait, registered := a.deviceShellStarts.register(cmd.RequestID, machine)
	if !registered {
		a.refundSessionStartSlot(caller.Owner)
		return nil, errors.New("request_unavailable")
	}
	defer a.deviceShellStarts.cancel(cmd.RequestID)
	route := a.routeSessionStart(machine, frame)
	if !route.Routed {
		a.refundSessionStartSlot(caller.Owner)
		if route.UpgradeDraining {
			return nil, errors.New("machine_upgrading")
		}
		return nil, errors.New(orDefault(route.KindCode, "route_unavailable"))
	}
	a.audit.Log(auditOrigin.entry(AuditEntry{Kind: AuditShellOpen, MachineID: machine, Actor: caller.Owner,
		Target: cmd.Workspace, Result: "dispatched", Detail: "shell @ " + cmd.Workspace}))
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case result := <-wait:
		if result.Code != "" {
			return nil, errors.New(result.Code)
		}
		session, ok := a.sessions.Get(result.SessionID)
		if !ok || session.StartedBy != caller.Owner || session.MachineID != machine || session.Target == nil {
			return nil, errors.New("dispatch_unconfirmed")
		}
		name := session.Target.Name
		return map[string]any{
			"sessionId": result.SessionID, "machineId": machine, "machineName": name,
			"url": strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/actions?session=" + url.QueryEscape(result.SessionID),
		}, nil
	case <-ctx.Done():
		return nil, errors.New("dispatch_unconfirmed")
	}
}

func shellDenialMessage(code string, locale agenttext.Locale) string {
	switch code {
	case "shell_owner_only":
		return agenttext.T(locale, "relay.shell.owner_only", nil)
	case "shell_disabled":
		return agenttext.T(locale, "relay.shell.disabled", nil)
	case "agent_shell_not_allowed":
		return agenttext.T(locale, "relay.shell.agent_not_allowed", nil)
	default:
		return ""
	}
}
