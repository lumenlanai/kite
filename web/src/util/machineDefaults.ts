// 机器的「默认」设置（名称之外的两项）的候选与来源说明：设备页右栏与机器设置弹框共用同一口径。
import type { Machine } from '../wire/view'

// 默认智能体只能从「允许且已装」里选；允许集为空 = 不限。
export function defaultAgentChoices(m: Machine): string[] {
  const allowed = m.allowedAgents ?? []
  const rows = m.supportedAgents ?? []
  const names = rows.length ? rows.filter((a) => a.installed).map((a) => a.name) : m.agents.map((a) => a.name)
  return names.filter((n) => !allowed.length || allowed.includes(n))
}

// 机器自己上报的目录：用户设过值时由 relay 单独下发；没设过时生效值就是它。
export function reportedFolder(m: Machine): string {
  return m.reportedWorkspace || (m.workspaceSource === 'custom' ? '' : m.workspace ?? '')
}

// 「基本设置」三项（名称 / 默认工作目录 / 默认智能体）的现值与提交：设备页单项弹框与机器设置弹框同一份口径。
// 名称去首尾空白、空 = 显示主机名；目录与智能体空 = 跟随机器。较现值没变就不请求（避免无谓审计）。
export type BasicsField = 'name' | 'folder' | 'agent'
export function basicsValue(m: Machine, field: BasicsField): string {
  if (field === 'name') return m.displayName ?? ''
  if (field === 'folder') return m.defaultWorkspace ?? ''
  return m.defaultAgent ?? ''
}
export function basicsChanged(m: Machine, field: BasicsField, next: string): boolean {
  return (field === 'name' ? next.trim() : next) !== basicsValue(m, field)
}
interface BasicsActions {
  rename(m: Machine, name: string): Promise<void>
  setDefaultWorkspace(m: Machine, dir: string): Promise<void>
  setDefaultAgent(m: Machine, agent: string): Promise<void>
}
export async function commitBasics(actions: BasicsActions, m: Machine, field: BasicsField, next: string): Promise<void> {
  if (!basicsChanged(m, field, next)) return
  if (field === 'name') await actions.rename(m, next.trim())
  else if (field === 'folder') await actions.setDefaultWorkspace(m, next)
  else await actions.setDefaultAgent(m, next)
}
