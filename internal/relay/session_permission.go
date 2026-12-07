package relay

import (
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// permissionModeFromScope is the single relay-side projection from the authoritative machine scope
// to session.start. Web terminals, action leads and action workers must not each encode their own
// policy. forceAttended is a monotonic narrowing for an observe/takeover or externally delegated
// session; machine defaults can never use it to widen a delegated short-lived credential.
func permissionModeFromScope(
	scope MachineScope,
	agent string,
	forceAttended bool,
) wire.PermissionMode {
	if forceAttended {
		return wire.PermissionModeAttended
	}
	spec, ok := wire.VendorSpecByName(agent)
	if !ok {
		return ""
	}
	mode := strings.TrimSpace(scope.AgentPermissions[spec.Name])
	if mode == "" {
		return ""
	}
	return wire.PermissionMode(mode)
}

func dshDispatchPermissionMode(mode wire.PermissionMode, agent string, auto bool) wire.PermissionMode {
	if auto && wire.VendorOf(agent) == "deepseek-harness" {
		return "fullAccess"
	}
	return mode
}
