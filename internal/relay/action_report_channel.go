package relay

import (
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 「这个智能体交不交得回工作报告」的派发门。
//
// 🔴 此前的判据是「它是不是一次性任务形态」。那条判据只拦住了一家，却把另外几家
// **同样交不回结果**的 CLI 一并放过：工单派过去，agent 认真跑完，然后什么都不交回来，
// 工单永远停在「在跑」。每一层看起来都正常，最难查的一类故障。
//
// 现在的判据是**这台机器上这一家有没有把提交报告的工具面装上**——这件事只有 daemon 知道
// （它取决于该 CLI 有没有一条不污染用户全局配置的注入契约，那是本机事实），所以由 daemon 自报，
// relay 只做转达。

// targetCanReportWork 是这条判据的唯一实现，派发门与调度决议共用一份，防两处口径漂移。
//
// 读不到上报（旧版本 daemon、机器离线）时**回落到原先的形态判据**，不因为读不到就一律拒——
// 一律拒会让所有还没升级的机器上的行动全部停摆。
//
// machineACP：这台机器声明了能以 ACP 承载 DSH（agent.dsh.acp.v1）。DSH 在这样的机器上不再是一次性形态，
// 未声明时先拒绝，不允许 ready 上报绕过；声明后仍按工作报告通道判据裁决。
func targetCanReportWork(channel, agent string, machineACP bool) bool {
	if isDSHVendor(agent) && !machineACP {
		return false
	}
	switch channel {
	case wire.ReportChannelReady:
		return true
	case wire.ReportChannelUnavailable:
		return false
	}
	return !vendorOneShot(agent, machineACP)
}

// workReportChannelError 在目标交不回工作报告时返回拒绝理由，否则返回 nil。
func (a *App) workReportChannelError(machineID, agent string) error {
	if isDSHVendor(agent) && (a.hub == nil || !a.hub.DaemonOnline(machineID)) {
		return actionError("machine_offline", "目标机器当前不在线")
	}
	machineACP := a.machineDeclaresDSHACP(machineID)
	if targetCanReportWork(a.reportedChannelFor(machineID, agent), agent, machineACP) {
		return nil
	}
	// DSH 派成员是 ACP 才有的功能：机器没声明时给出「需要先更新」，而不是笼统的「交不回结果」。
	if isDSHVendor(agent) && a.vendorOneShotOn(machineID, agent) {
		return actionError(wire.DSHUpdateRequired, dshUpdateRequiredMessage)
	}
	return actionError("agent_cannot_take_work_order", agentCannotTakeWorkOrderMessage(agent))
}

// reportedChannelFor 取某机某 agent 自报的通道状态；读不到返回空串。
func (a *App) reportedChannelFor(machineID, agent string) string {
	if a.registry == nil || machineID == "" || agent == "" {
		return ""
	}
	machine, found := a.registry.Get(machineID)
	if !found {
		return ""
	}
	wanted := wire.VendorOf(agent)
	for _, reported := range machine.ReportedAgents {
		if reported.Name != agent && wire.VendorOf(reported.Vendor) != wanted {
			continue
		}
		if reported.ReportChannel != "" {
			return reported.ReportChannel
		}
	}
	return ""
}

// agentCannotTakeWorkOrderMessage 是那句会原样回到领队与网页的话。
//
// 文案只说用户能感知的事实与出路：这个智能体在这台机器上交不回结果、请改派。
// 不解释注入契约、不出现内部字段——用户拿那些做不了任何事。
func agentCannotTakeWorkOrderMessage(agent string) string {
	display := agent
	if spec, known := wire.VendorSpecByName(agent); known {
		display = spec.Display
	}
	return "「" + display + "」在这台机器上不会交回结果，不能承接会话里的工单。" +
		"请把这条工单改派给别的智能体。"
}

// ── 能不能当领队 ────────────────────────────────────────────────────────────
//
// 🔴 判据同理从「形态」换成「本机事实」：领队是一次性**只读**调用，能不能这么调，
// 取决于这家 CLI 有没有一条已核实的只读放行写法。没有就只能拒——
// 不给放行策略就跑是最不该有的那种结果：各家默认行为天差地别，有的自动拒绝所有权限请求、
// 有的停在审批上等一个永远不会来的人。
//
// 旧判据（一次性形态）只拦住了一家，却放过了矩阵里只有「文档核实」等级、
// 没有已核实权限档写法的那家：选它当领队保存得进去，然后每一次唤起都失败。

// headlessTargetCapable 回答**本机事实**：这台机器上这一家能不能做一次性只读调用。
//
// 读不到上报（旧版本 daemon、机器离线）时回落到「它是不是一次性形态」，
// 不因为读不到就一律拒。
//
// 这一条与「当不当得了领队」**必须分开**，而它们曾经是同一个函数。
//
// 无人值守执行体（unattendedTargetCapable）走的正是这条一次性通道，判据就是本机事实；
// 领队在它之上**还要**交得回一份形状合法的计划。把形状那一条塞进这里，
// opencode 就会连执行体都当不了——而它是本版刚补上 `--model` 与事件流、
// 生产上正在用的执行体。一条判据服务两个角色时，多加的那个条件会顺着共用悄悄传染过去。
//
// machineACP 同 targetCanReportWork：只有执行体这条路传机器能力；领队的门一律传 false（DSH 在领队这条 headless 路上仍是一次性的）。
func headlessTargetCapable(capability, agent string, machineACP bool) bool {
	switch capability {
	case wire.LeadCapableYes:
		return true
	case wire.LeadCapableNo:
		return false
	}
	return !vendorOneShot(agent, machineACP)
}

// leadTargetCapable 是「能不能当领队」的唯一实现，设置面与起行动那道门共用一份。
//
// 两个条件**并列**，缺一不可：
//
//	形状事实：这家 CLI 交不交得回那个 JSON——与哪台机器无关；
//	本机事实：这台机器上调不调得起来——由 daemon 上报。
//
// 🔴 形状这一条排在**最前**，daemon 报什么都不放行。并进一个 switch 的话，
// 上报为 yes 时它就永远不会被问到——本版正撞在这上面：opencode 有已核实的只读档，
// daemon 因此报 yes，于是 agentCanHoldLeadPlanShape 一次都没被执行，
// 起行动那道门照旧放行，而用户在生产上正是从「换个方式办」换过去的。
func leadTargetCapable(capability, agent string, caps *wire.AgentCaps) bool {
	if !agentCanHoldLeadPlanShape(agent, caps) {
		return false
	}
	return headlessTargetCapable(capability, agent, false)
}

// leadCapabilityError 在这台机器上这一家当不了领队时返回拒绝理由，否则返回 nil。
func (a *App) leadCapabilityError(machineID, agent string) error {
	caps := a.reportedDispatchCaps(machineID, agent)
	if !leadAgentCannotOrchestrate(agent, caps) && leadTargetCapable(a.reportedLeadCapabilityFor(machineID, agent), agent, caps) {
		return nil
	}
	display := agent
	if spec, known := wire.VendorSpecByName(agent); known {
		display = spec.Display
	}
	return actionError(
		profileReasonLeadAgentCannotOrchestrate,
		agenttext.T(agenttext.ZH, "d1.legacy.host_incapable", agenttext.P{"agent": display}),
	)
}

func (a *App) reportedLeadCapabilityFor(machineID, agent string) string {
	if a.registry == nil || machineID == "" || agent == "" {
		return ""
	}
	machine, found := a.registry.Get(machineID)
	if !found {
		return ""
	}
	wanted := wire.VendorOf(agent)
	for _, reported := range machine.ReportedAgents {
		if reported.Name != agent && wire.VendorOf(reported.Vendor) != wanted {
			continue
		}
		if reported.LeadCapable != "" {
			return reported.LeadCapable
		}
	}
	return ""
}
