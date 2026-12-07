package relay

import "github.com/lumenlanai/kite/wire"

// workspacePolicyFromScope converts relay's effective MachineScope into the exact policy sent to
// daemon. A nil AllowedRoots is reserved for a truly unrestricted scope. Any malformed restricted
// root produces a non-nil empty slice (deny-all) and valid=false; callers must reject the action.
func workspacePolicyFromScope(scope MachineScope) (policy *wire.WorkspacePolicy, valid bool) {
	policy = &wire.WorkspacePolicy{}
	if len(scope.Workspaces) == 0 {
		return policy, true
	}
	policy.AllowedRoots = make([]string, 0, len(scope.Workspaces))
	seen := make(map[string]struct{}, len(scope.Workspaces))
	for _, raw := range scope.Workspaces {
		root, ok := cleanPortableWorkspacePath(raw)
		if !ok {
			return &wire.WorkspacePolicy{AllowedRoots: []string{}}, false
		}
		if _, exists := seen[root]; exists {
			continue
		}
		seen[root] = struct{}{}
		policy.AllowedRoots = append(policy.AllowedRoots, root)
	}
	if len(policy.AllowedRoots) == 0 {
		return &wire.WorkspacePolicy{AllowedRoots: []string{}}, false
	}
	return policy, true
}

// daemonCanEnforceWorkspacePolicy is the old-daemon compatibility boundary. Unrestricted scopes
// do not need a containment decision, so they remain compatible. Restricted scopes are dispatched
// only to a daemon that explicitly negotiated workspace-jail.v1; otherwise relay fails closed.
func (a *App) daemonCanEnforceWorkspacePolicy(machineID string, policy *wire.WorkspacePolicy) bool {
	if policy == nil {
		return false
	}
	return policy.AllowedRoots == nil || a.hub.DaemonSupportsWorkspaceJail(machineID)
}

// effectiveWorkspacePolicy is the single projection used immediately before downlink routing.
// ok=false covers inactive/malformed scope and old daemons that cannot enforce a restricted jail.
func (a *App) effectiveWorkspacePolicy(actor, machineID string) (MachineScope, *wire.WorkspacePolicy, bool, error) {
	scope, active, err := a.effectiveScope(actor, machineID)
	if err != nil || !active {
		return MachineScope{}, nil, false, err
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(machineID, policy) {
		return scope, policy, false, nil
	}
	return scope, policy, true, nil
}

func (a *App) sessionWorkspacePolicy(actor string, sess Session) (*wire.WorkspacePolicy, bool, error) {
	scope, policy, ok, err := a.effectiveWorkspacePolicy(actor, sess.MachineID)
	if err != nil || !ok {
		return policy, false, err
	}
	if len(scope.Workspaces) > 0 && !scope.AllowsWorkspace(sess.Workspace) {
		return policy, false, nil
	}
	scopeKey := sess.Agent
	if sess.Kind == wire.SessionKindShell {
		scopeKey = wire.SessionKindShell
	}
	return policy, scope.AllowsAgent(scopeKey), nil
}
