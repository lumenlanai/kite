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
		ref = wire.PermissionModeDefaultReference(vendor)
	}
	if slices.Contains(caps.SecretModes, mode) && wire.PermissionModeNoWider(vendor, mode, ref) {
		return requested, ""
	}
	return "", "permission_mode_not_allowed"
}

// webPermissionMode 定「机主网页登录」以外的网页连接（委托票、被授权人）新开对话用哪一档：照所选的档启动，或给出拒绝码。
// scope 是这次起会话生效的范围；ownerScope 是机主对这台电脑的设置。所选的档要同时不宽于：生效范围的默认档（没设时取
// 这一家的参照档）和机主设的默认档。比较不出宽窄的按不允许处理。没带档位时用生效范围的默认档。
func webPermissionMode(scope, ownerScope MachineScope, caps *wire.AgentCaps, agent string, requested wire.PermissionMode) (wire.PermissionMode, string) {
	machineDefault := permissionModeFromScope(scope, agent, false)
	if requested == "" {
		return machineDefault, ""
	}
	ownerDefault := permissionModeFromScope(ownerScope, agent, false)
	if ownerDefault == permissionModeDefault {
		ownerDefault = ""
	}
	machineUnset := machineDefault == "" || machineDefault == permissionModeDefault
	// 选了原生默认、电脑也没设默认档：照原样下发。空值在电脑端是「没选」，会另取出厂档。
	if requested == permissionModeDefault && ownerDefault == "" && machineUnset {
		return requested, ""
	}
	mode, vendor := string(requested), wire.VendorOf(agent)
	if requested != wire.PermissionModeAttended && requested != permissionModeDefault &&
		(!slices.Contains(wire.PermissionModeVocabulary(vendor), mode) || caps == nil || !slices.Contains(caps.PermissionModes, mode)) {
		return "", "permission_mode_invalid"
	}
	// 生效范围的默认档始终是一条上限：它与机主设置分两次读，不能假定两者一致。
	limit := machineDefault
	if machineUnset {
		limit = wire.PermissionMode(wire.PermissionModeDefaultReference(vendor))
	}
	limits := []wire.PermissionMode{limit}
	if ownerDefault != "" {
		limits = append(limits, ownerDefault)
	}
	// attended 在高低表里没有位置时，只在默认档明显不比它严（放宽类、或同为逐条确认）时放行。
	// OpenCode 的 ask 与它是同一套启动配置，判断时同样看待，下发的仍是所选的档。
	judged := wire.PermissionModeAsAttended(vendor, requested)
	if _, ranked := wire.PermissionModeRank(vendor, string(judged)); judged == wire.PermissionModeAttended && !ranked {
		for _, limit := range limits {
			limit = wire.PermissionModeAsAttended(vendor, limit)
			if limit != "" && limit != permissionModeDefault && limit != wire.PermissionModeAttended &&
				!slices.Contains(wire.PermissionModeRelaxing, string(limit)) {
				return "", "permission_mode_not_allowed"
			}
		}
		return requested, ""
	}
	for _, limit := range limits {
		if requested != limit && !wire.PermissionModeNoWider(vendor, mode, string(wire.PermissionModeAsAttended(vendor, limit))) {
			return "", "permission_mode_not_allowed"
		}
	}
	return requested, ""
}

// webStartPermissionMode 定网页通道新开对话用的档。终端没有审批方式，沿用电脑设置。
func (a *App) webStartPermissionMode(actor string, origin *wsConn, scope MachineScope, cmd wire.SessionStart, isShell bool) (wire.PermissionMode, string) {
	caps := a.reportedDispatchCaps(cmd.MachineID, cmd.Agent)
	if isShell {
		return requestedPermissionMode(scope, caps, cmd.Agent, cmd.PermissionMode, authorityGranteeWeb)
	}
	if origin != nil && origin.userWeb {
		if owns, err := a.ownsMachineStrictChecked(actor, cmd.MachineID); err == nil && owns {
			return requestedPermissionMode(scope, caps, cmd.Agent, cmd.PermissionMode, authorityOwnerWeb)
		}
	}
	var ownerScope MachineScope
	if cmd.PermissionMode != "" {
		configured, ok, err := lookupMachineScope(a.authn, cmd.MachineID)
		if err != nil || !ok {
			return "", "permission_mode_not_allowed"
		}
		ownerScope = configured
	}
	return webPermissionMode(scope, ownerScope, caps, cmd.Agent, cmd.PermissionMode)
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
