// 机器操作 composable：封装重命名 / 改可驱动 agent scope / 轮换 token / 永久移除，
// 供机器右键菜单（MachineTree）使用——把原 FleetView 右侧机器工具栏的动作集中到此，
// 避免逻辑散落（二次确认 / 弹窗交互由调用方持有，本 composable 只做核心动作 + 错误透出）。

import { useFleetStore } from '../stores/fleet'
import { useContainersStore } from '../stores/containers'
import { useWebCapsStore } from '../stores/webCaps'
import { containerErrorText, renameContainer } from '../api/containers'
import {
  saveCustomAgent,
  removeCustomAgent,
  renameMachine,
  updateMachineAgents,
  updateMachineWorkspaces,
  updateMachineDefaultAgent,
  updateMachineDefaultWorkspace,
  updateMachineAgentOrder,
  updateMachineAgentPermissions,
  revokeMachine,
  removeMachine,
  rescanAgents,
  requestAgentInstall,
} from '../api/machine'
import type { Machine } from '../wire/view'
import type { CustomAgentDraft, RemovedMachine } from '../api/machine'

export function useMachineActions() {
  const fleet = useFleetStore()

  // 重命名：PATCH 成功后乐观改 fleet.machines 里该机的 displayName（即时反馈；snapshot 推回为权威）。
  // 注意改的是 fleet.machines 源对象，不是 filteredMachines（有 vendor 筛选时它返回的是副本）。
  async function rename(machine: Machine, displayName: string): Promise<void> {
    // 云电脑的名字以容器为准：改名走 PATCH /containers/:id（重名回 container_name_taken），relay 同步它的显示名。
    if (machine.containerId && useWebCapsStore().containerPower) {
      try {
        useContainersStore().apply(await renameContainer(machine.containerId, displayName))
      } catch (e) {
        throw new Error(containerErrorText(e))
      }
    } else {
      await renameMachine(machine.id, displayName)
    }
    const src = fleet.machines.find((x) => x.id === machine.id)
    if (src) src.displayName = displayName
  }

  // 改 scope：全勾 = 不限（提交空数组）。可见 agents 由 relay 重过滤后经 snapshot 推回，不本地乐观改。
  async function setScope(machine: Machine, agents: string[]): Promise<void> {
    await updateMachineAgents(machine.id, agents)
  }

  // 改工作区前缀 scope（接入后按机器设置工作区，OS 感知 + 终端联动）。
  // 空数组 = 不限目录。新态由 relay 经 snapshot 推回 machine.workspaces，本地乐观改以即时反馈。
  async function setWorkspaces(machine: Machine, workspaces: string[]): Promise<void> {
    await updateMachineWorkspaces(machine.id, workspaces)
    const src = fleet.machines.find((x) => x.id === machine.id)
    if (src) src.workspaces = workspaces.length ? [...workspaces] : undefined
  }

  // 改默认 agent（[B9 真机验反馈]）：委派 / 起会话未指定 agent 时的回落。'' = 清空默认。
  // 新态由 relay 经 snapshot 推回 machine.defaultAgent，本地乐观改以即时反馈。
  async function setDefaultAgent(machine: Machine, defaultAgent: string): Promise<void> {
    await updateMachineDefaultAgent(machine.id, defaultAgent)
    const src = fleet.machines.find((x) => x.id === machine.id)
    if (src) src.defaultAgent = defaultAgent || undefined
  }

  // 改默认工作目录：'' = 沿用机器自带。relay 校验必须落在可访问目录内；成功后本地同步生效值与来源，
  // 权威态随机群快照推回。失败抛出，本地不动。
  async function setDefaultWorkspace(machine: Machine, dir: string): Promise<void> {
    await updateMachineDefaultWorkspace(machine.id, dir)
    const src = fleet.machines.find((x) => x.id === machine.id)
    if (!src) return
    const reported = src.reportedWorkspace || (src.workspaceSource === 'custom' ? '' : src.workspace) || ''
    src.defaultWorkspace = dir || undefined
    src.defaultWorkspaceStale = false
    if (dir) {
      src.reportedWorkspace = reported || undefined
      src.workspace = dir
      src.workspaceSource = 'custom'
    } else {
      src.workspace = reported || undefined
      src.reportedWorkspace = undefined
      src.workspaceSource = 'machine'
    }
  }

  // agent 展示顺序：relay scope JSON 权威持久化，跨设备随 fleet 快照恢复。
  // 先乐观更新保证拖拽即时；请求失败恢复原顺序并把错误交给 UI。
  async function setAgentOrder(machine: Machine, agentOrder: string[]): Promise<void> {
    const src = fleet.machines.find((x) => x.id === machine.id)
    const previous = src?.agentOrder ? [...src.agentOrder] : undefined
    if (src) src.agentOrder = [...agentOrder]
    try {
      await updateMachineAgentOrder(machine.id, agentOrder)
    } catch (error) {
      if (src) src.agentOrder = previous
      throw error
    }
  }

  // 改「各 agent 默认权限档」（agent 实例名 → 档位串）：起会话按选中 agent 带默认档。
  // {} = 清空全部定制。新态由 relay 经 snapshot 推回 machine.agentPermissions，本地乐观改以即时反馈。
  async function setAgentPermissions(machine: Machine, agentPermissions: Record<string, string>): Promise<void> {
    await updateMachineAgentPermissions(machine.id, agentPermissions)
    const src = fleet.machines.find((x) => x.id === machine.id)
    if (src) src.agentPermissions = Object.keys(agentPermissions).length ? { ...agentPermissions } : undefined
  }

  // 轮换 token：吊销当前 token，daemon 自动重新设备授权恢复在线（不删机器）。
  async function rotate(machine: Machine): Promise<void> {
    await revokeMachine(machine.id)
  }

  // 永久移除：吊销 token + 删机器记录，daemon 收信号停服不复活。返回本机卸载引导命令。
  // purgeArchives：默认 false = 保留历史归档；确认框勾选「同时清除归档」→ true。
  async function remove(
    machine: Machine,
    purgeArchives = false,
  ): Promise<RemovedMachine> {
    return await removeMachine(machine.id, purgeArchives)
  }

  // 远程重探 agent：装完新 agent 不必去客户机重启 daemon——触发 daemon
  // 运行中重探。新能力集由 relay 经 snapshot 推回刷新，不本地乐观改（避免与权威态漂移）。
  async function rescan(machine: Machine): Promise<void> {
    await rescanAgents(machine.id)
  }

  // 请云鸢在这台电脑上装一家由云鸢代装的智能体：进度（正在安装 / 没装成 / 已装）随机群快照推回，不本地乐观改。
  async function installAgent(machine: Machine, agent: string): Promise<void> {
    await requestAgentInstall(machine.id, agent)
  }

  // 自定义智能体：保存 / 删除都只发请求；结果随机群快照里的 AgentInfo 回来，不本地乐观改。
  async function saveCustom(machine: Machine, draft: CustomAgentDraft): Promise<string> {
    return saveCustomAgent(machine.id, draft)
  }
  async function removeCustom(machine: Machine, id: string): Promise<void> {
    await removeCustomAgent(machine.id, id)
  }

  return { saveCustom, removeCustom, rename, setScope, setWorkspaces, setDefaultAgent, setDefaultWorkspace, setAgentOrder, setAgentPermissions, rotate, remove, rescan, installAgent }
}
