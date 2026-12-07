// 「默认审批」摘要计数。
//
// 这一项与设置页其它 tab 不同：它的数完全由已在手的机群快照算出来，**不需要任何请求**。
// 所以它不该跟着别的 tab 一起懒加载——那样只会让用户少看到一条本来免费且准确的信息
// （「全部默认」/「3 项已调整」降级成一句静态说明），换不来任何请求节省。
//
// 抽到这里是为了让侧栏摘要与面板内部用同一份口径：面板挂载与否，数都一样。

import { machinePermissionModes, normalizeAgentPermissionMode } from './agentPermissions'
import type { Machine } from '../wire/view'

// installedApprovalAgents 取该机可参与审批档设置的 agent：优先用 supportedAgents 的已装集合，
// 老 daemon 未上报该字段时退回 agents。
export function installedApprovalAgents(machine: Machine): string[] {
  return machine.supportedAgents?.length
    ? machine.supportedAgents.filter((agent) => agent.installed).map((agent) => agent.name)
    : machine.agents.filter((agent) => agent.installed !== false).map((agent) => agent.name)
}

// countCustomApprovalModes 数「明确改掉出厂默认的格子」——选「默认」不算定制。
// 分享来的机器不归你设，不计入。
export function countCustomApprovalModes(machines: Machine[]): number {
  return machines
    .filter((machine) => machine.owned !== false)
    .reduce(
      (sum, machine) =>
        sum +
        installedApprovalAgents(machine).filter(
          (agent) => normalizeAgentPermissionMode(machine.agentPermissions?.[agent], machinePermissionModes(machine.agents, agent)) !== 'default',
        ).length,
      0,
    )
}
