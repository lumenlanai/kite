package wire

// 对话中途换模型时，relay 与 daemon 依赖同一份按模型划分的能力信息。
//
// 只登记核实过的模型；没登记的模型不等于「没有这个限制」，只是还没有证据——
// 此时 relay 不提前写提醒，daemon 照样按屏幕给出结果（approvalDowngraded 等）。
// 新增一项必须附真机记录，宁缺不编。

// ModelWithoutEffort 报告这个模型在选择器里没有思考深度可调（`Effort not supported for …`）。
// 核实：claude 2.1.310，Haiku 4.5（E1、C3）。
func ModelWithoutEffort(vendor, model string) bool {
	switch VendorOf(vendor) {
	case "claude-code":
		return model == "claude-haiku-4-5"
	}
	return false
}

// ModelWithoutAutoPermission 报告这个模型不支持权限档「自动」：换过去后底栏落成手动，每一步会先问用户。
// 核实：claude 2.1.310，`claude --permission-mode auto --model claude-haiku-4-5` 照常起来，底栏
// `manual mode on`，静默落成手动（C4）；会话里切到它时底栏是 `auto mode unavailable for this model`（E1）。
func ModelWithoutAutoPermission(vendor, model string) bool {
	switch VendorOf(vendor) {
	case "claude-code":
		return model == "claude-haiku-4-5"
	}
	return false
}

// CapOpenCodeSwitchModel 表示 daemon 可经 OpenCode 2.x 插件桥在对话中切换模型。
// 只对 OpenCode 生效；旧 daemon 不声明，relay 据此对这台机器的 OpenCode 对话不开放换模型。
const CapOpenCodeSwitchModel = "opencode.switch-model.v1"

// SwitchSupportedVendor 报告这一家在会话里的 `/model` 选择器操作已经真机核实过（核实表）。
// 没核实的家（copilot 等）不开放换模型：入口只读，MCP 回 switch_unsupported。OpenCode 2.x 不走选择器，
// 由 CapOpenCodeSwitchModel 单独开放。
// ACP 会话按 CapACPSessionSwitch 和会话自报的可选值判断。
func SwitchSupportedVendor(vendor string) bool {
	switch VendorOf(vendor) {
	case "claude-code", "codex":
		return true
	}
	return false
}

// ACPSwitchVerifiedVendor reports whether mid-conversation ACP switching is verified for this vendor.
// New vendors need a record from a real device.
func ACPSwitchVerifiedVendor(vendor string) bool {
	switch VendorOf(vendor) {
	case "antigravity", "grok", "deepseek-harness":
		return true
	}
	return false
}
