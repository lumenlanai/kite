package relay

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type mcpEgressActorKey struct{}

type mcpEgressActor struct{ member, use string }

func withMCPEgressActor(ctx context.Context, member, use string) context.Context {
	return context.WithValue(ctx, mcpEgressActorKey{}, mcpEgressActor{member, use})
}

func mcpEgressContext(ctx context.Context) (member, use string) {
	a, _ := ctx.Value(mcpEgressActorKey{}).(mcpEgressActor)
	return a.member, a.use
}

func (a *App) mcpMachineEgressEnabled() bool {
	if !a.mcpEnabled() || a.teamPolicy().TeamTunnelDisabled() {
		return false
	}
	return a.cfg.mcpMachineEgress == "on" || a.cfg.mcpMachineEgress == "" && !a.hasTeamPolicy()
}

func (a *App) machineEgressState(s mcpService) (state, name string, err error) {
	if s.EgressMachineID == "" {
		return "", "", nil
	}
	machine := s.EgressMachineID
	if !a.mcpMachineEgressEnabled() {
		return "deployment_off", a.machineDisplayName(machine), nil
	}
	owned, err := a.ownsMachineStrictChecked(s.ScopeID, machine)
	if err != nil {
		return "", "", err
	}
	registered, found := a.registry.Get(machine)
	if !owned || !found || registered.Retired || s.Scope != "user" || a.teamPolicy().TeamWorkspaceMachine(machine) {
		return "removed", "", nil
	}
	name = a.machineDisplayName(machine)
	if a.shares != nil && strings.HasPrefix(s.Endpoint, "http://") &&
		len(a.shares.ActiveGrantsForMachine(machine)) > 0 {
		return "shared", name, nil
	}
	online, capable := a.hub.DaemonEgressState(machine)
	switch {
	case !online:
		return "offline", name, nil
	case !capable:
		return "outdated", name, nil
	default:
		return "online", name, nil
	}
}

func (a *App) checkMCPEgress(ctx context.Context, s mcpService, choosing bool) error {
	if s.EgressMachineID == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state, name, err := a.machineEgressState(s)
	if err != nil {
		return err
	}
	if state == "online" {
		return nil
	}
	if choosing {
		switch state {
		case "removed":
			return mcpFailure("mcp_machine_not_owned", "egressMachineId")
		case "shared":
			return mcpFailure("mcp_machine_shared_plaintext", "endpoint")
		}
	}
	return mcpError{code: "mcp_machine_unavailable", field: "egressMachineId", machineState: state, machineName: name}
}

func (a *App) mcpEgressMachineGone(machineID string) {
	if a.tunnelStreams != nil {
		a.tunnelStreams.Close(wire.MCPEgressTunnelPrefix+machineID, wire.TunnelCloseGone)
	}
	if a.mcp != nil {
		a.mcp.upstream.outbound.dropMachine(machineID)
	}
}

func (s mcpService) egressAuditPoint() string {
	if s.EgressMachineID != "" {
		return s.EgressMachineID
	}
	return "relay"
}

func (a *App) auditMCPEgress(e mcpEgress, u *url.URL, status int, code string, start time.Time) {
	if a.audit == nil {
		return
	}
	detail, _ := json.Marshal(map[string]any{
		"purpose": e.use, "egress": e.service.egressAuditPoint(), "host": u.Hostname(),
		"status": status, "code": code, "elapsedMs": time.Since(start).Milliseconds(),
	})
	result := "ok"
	if code != "" || status >= 300 {
		result = "failed"
	}
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "mcp.egress", Actor: e.member, Target: e.service.ID, Result: result, Detail: string(detail)})
}
