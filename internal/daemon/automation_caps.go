package daemon

import "github.com/lumenlanai/kite/wire"

const headlessPermissionAutomation = "automation"

// Add a vendor after the ACP permission and tool checks specified for v0.48.
var automationACPVerified = map[string]bool{}

func automationPermission(vendor string) (headlessPermissionForm, bool) {
	spec := agentRows[wire.VendorOf(vendor)].headless
	if spec == nil || spec.oneShot == nil {
		return headlessPermissionForm{}, false
	}
	if form, ok := spec.permissions[headlessPermissionAutomation]; ok && len(form.args)+len(form.env) != 0 {
		return form, true
	}
	form, ok := spec.permissions[headlessPermissionReadOnly]
	return form, ok && !spec.readOnlyBestEffort && len(form.args)+len(form.env) != 0
}

func automationCapsFor(vendor string) *wire.AgentAutomationCap {
	vendor = wire.VendorOf(vendor)
	row := agentRows[vendor]
	tools := wire.HeadlessToolsSupported(vendor)
	_, oneShot := automationPermission(vendor)
	if tools && oneShot {
		return &wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly", Tools: true,
			Cost: vendor == "claude-code", Model: wire.HeadlessModelSupported(vendor), Effort: wire.HeadlessModelSupported(vendor)}
	}
	if row.acp != nil && automationACPVerified[vendor] {
		return &wire.AgentAutomationCap{Carrier: "acp", Files: "readOnly", Tools: row.acp.ownMCPCall != nil, Model: true,
			Resume: row.acp.resume != acpResumeNone}
	}
	if oneShot {
		return &wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly",
			Model: wire.HeadlessModelSupported(vendor), Effort: wire.HeadlessModelSupported(vendor)}
	}
	return nil
}
