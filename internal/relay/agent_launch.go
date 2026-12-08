package relay

import (
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// checkAgentLaunch applies the same capability gate to standalone starts and
// dispatch. Callers still enforce their existing user, workspace and quota gates.
func (a *App) checkAgentLaunch(actor, machineID, agent string, dispatch, byAgent bool) string {
	id, custom := strings.CutPrefix(strings.TrimSpace(agent), "custom:")
	if custom && dispatch {
		return "agent_not_dispatchable"
	}
	if !custom {
		if dispatch && a.registry != nil {
			if info, ok := a.reportedAgentInfo(machineID, agent); ok && info.Caps != nil && !info.Caps.Dispatchable {
				return "agent_not_dispatchable"
			}
		}
		return ""
	}
	machine, err := a.customAgentMachine(actor, machineID, auditOrigin{Via: "source=agent_launch"})
	if err != nil {
		return err.Error()
	}
	if byAgent {
		scope, active, err := a.effectiveScope(actor, machineID)
		if err != nil || !active {
			return "request_unavailable"
		}
		if !scope.AgentShellAllowed() {
			a.audit.Log(AuditEntry{Kind: AuditShellOpen, Actor: actor, MachineID: machineID, Target: "custom_agent",
				Result: "denied", Detail: "agent_shell_not_allowed"})
			return "agent_shell_not_allowed"
		}
	}
	if !wire.ValidCustomAgentID(id) {
		return "custom_agent_invalid"
	}
	for _, info := range machine.ReportedAgents {
		if info.Name != agent || info.Tier != "custom" || info.Custom == nil {
			continue
		}
		if !info.Installed {
			return "custom_agent_bin_not_found"
		}
		return ""
	}
	return "custom_agent_invalid"
}
