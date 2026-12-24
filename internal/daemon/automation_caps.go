package daemon

import "github.com/lumenlanai/kite/wire"

const headlessPermissionAutomation = "automation"

// headlessPermissionAutomationWrite 是「能改文件、运行命令」的自动化档。只给用各家将要用的参数
// 真机跑通过「建、改、删且全程不询问」的家登记；没登记的家这一档直接拒绝。
const headlessPermissionAutomationWrite = string(wire.PermissionModeAutomationWrite)

func isAutomationPermission(mode wire.PermissionMode) bool {
	return mode == headlessPermissionAutomation || mode == wire.PermissionModeAutomationWrite
}

// automationProcessEnv 去掉自动运行不该拿到的凭据：封闭的只看档连 git 令牌一起去掉；
// 能运行命令的档拿不到电脑端自己的连接令牌。
func automationProcessEnv(env []string, sealed bool, mode wire.PermissionMode) []string {
	switch {
	case sealed:
		return envWithout(env, "KITE_DAEMON_TOKEN", "GH_TOKEN", "GITHUB_TOKEN")
	case mode == wire.PermissionModeAutomationWrite:
		return envWithout(env, "KITE_DAEMON_TOKEN")
	}
	return env
}

// automationCapForMode 按权限档取这一家的自动化能力；这一档做不了时为 nil。
func automationCapForMode(vendor string, mode wire.PermissionMode) *wire.AgentAutomationCap {
	if mode == wire.PermissionModeAutomationWrite {
		return automationWriteCapFor(vendor).Cap
	}
	return automationCapsFor(vendor)
}

// automationWriteCapFor 说明这家能不能当「能改文件」的自动化用；不能的给原因码。
func automationWriteCapFor(vendor string) *wire.AgentAutomationWriteCap {
	vendor = wire.VendorOf(vendor)
	out := &wire.AgentAutomationWriteCap{}
	if automationCapsFor(vendor) == nil {
		out.ReadOnlyReason = wire.BotAgentNoReadOnly
	}
	spec := agentRows[vendor].headless
	if spec == nil || spec.oneShot == nil || len(spec.permissions[headlessPermissionAutomationWrite].args) == 0 {
		out.Reason = wire.BotAgentNoUnattendedWrite
		return out
	}
	out.Cap = &wire.AgentAutomationCap{Carrier: "oneshot", Files: wire.BotFilesWrite, Tools: wire.HeadlessToolsSupported(vendor),
		Cost: headlessReportsCost(vendor), Model: wire.HeadlessModelSupported(vendor), Effort: wire.HeadlessModelSupported(vendor)}
	return out
}

// automationACPVerified 只收真机核过代答拒写与工具调用的 ACP 家；核过一家加一家。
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

func headlessReportsCost(vendor string) bool {
	spec := agentRows[wire.VendorOf(vendor)].headless
	return spec != nil && spec.reportsCostUSD
}

func automationCapsFor(vendor string) *wire.AgentAutomationCap {
	vendor = wire.VendorOf(vendor)
	row := agentRows[vendor]
	tools := wire.HeadlessToolsSupported(vendor)
	_, oneShot := automationPermission(vendor)
	if tools && oneShot {
		return &wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly", Tools: true,
			Cost: headlessReportsCost(vendor), Model: wire.HeadlessModelSupported(vendor), Effort: wire.HeadlessModelSupported(vendor)}
	}
	if row.acp != nil && automationACPVerified[vendor] {
		return &wire.AgentAutomationCap{Carrier: "acp", Files: "readOnly", Tools: row.acp.ownMCPCall != nil, Model: true,
			Resume: row.acp.resume != acpResumeNone}
	}
	if oneShot {
		return &wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly", Cost: headlessReportsCost(vendor),
			Model: wire.HeadlessModelSupported(vendor), Effort: wire.HeadlessModelSupported(vendor)}
	}
	return nil
}
