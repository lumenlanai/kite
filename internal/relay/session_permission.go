package relay

import (
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

type permissionAuthority uint8

const (
	authorityGranteeWeb permissionAuthority = iota
	authorityOwnerWeb
	authorityAgent
)

func requestedPermissionMode(scope MachineScope, caps *wire.AgentCaps, agent string, requested wire.PermissionMode, authority permissionAuthority) (wire.PermissionMode, string) {
	machineDefault := permissionModeFromScope(scope, agent, false)
	if requested == wire.PermissionModeAttended {
		return requested, ""
	}
	if requested == "" || authority == authorityGranteeWeb {
		return machineDefault, ""
	}
	mode := string(requested)
	vendor := wire.VendorOf(agent)
	if (!slices.Contains(wire.PermissionModeVocabulary(vendor), mode) && !slices.Contains(wire.PermissionModeUniversal, mode)) ||
		caps == nil || !slices.Contains(caps.PermissionModes, mode) {
		return "", "permission_mode_invalid"
	}
	if authority == authorityOwnerWeb || requested == machineDefault {
		return requested, ""
	}
	ref := string(machineDefault)
	if ref == "" || ref == "default" {
		switch vendor {
		case "claude-code", "codex", "deepseek-harness":
			ref = "auto"
		case "antigravity", "grok":
			ref = "default"
		}
	}
	if slices.Contains(caps.SecretModes, mode) && wire.PermissionModeNoWider(vendor, mode, ref) {
		return requested, ""
	}
	return "", "permission_mode_not_allowed"
}

func permissionModeReceivesSecrets(caps *wire.AgentCaps, mode wire.PermissionMode) bool {
	if mode == "" {
		mode = "default"
	}
	return caps != nil && slices.Contains(caps.SecretModes, string(mode))
}

func (a *App) putSessionPermissionReceipt(out map[string]any, machine, agent string, mode wire.PermissionMode) {
	out["permissionMode"] = mode
	out["canReceiveSecrets"] = permissionModeReceivesSecrets(a.reportedDispatchCaps(machine, agent), mode)
}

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
