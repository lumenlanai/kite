// 机器级「各智能体默认权限档」的可选项：档位集合只读电脑上报的 caps.permissionModes（与启动时用的是同一张表），
// 网页不再另存一份名单。文案按「智能体 + 档位」查已有的文案键，查不到就原样显示档位名；
// 每家首项恒为「默认」（不入库，沿用该家出厂的档）。未知档位服务端会明确拒绝，不静默回落。

import { t, type MessageKey } from '../i18n'
import type { AgentCaps } from '../wire/events'
import type { AgentInfo } from '../wire/view'

interface AgentPermissionMode {
  value: string // 档位串（随 session.start.permissionMode 下发；'default' = 原生默认不入库）
  /** 已有文案；没有登记的档位显示档位原名。 */
  label: string
}

// 'allow-all-tools' / 'accept_edits' → 'allowAllTools' / 'acceptEdits'（文案键里的写法）。
const camel = (mode: string) => mode.replace(/[-_]+([a-zA-Z0-9])/g, (_, c: string) => c.toUpperCase())

function modeOf(agent: string, value: string): AgentPermissionMode {
  const key = `fleet.scope.perm.${agent}.${camel(value)}` as MessageKey
  const text = t(key)
  return { value, label: text !== key ? text : value }
}

/** 某智能体某档位的本语言叫法；没有登记的档位显示档位原名。 */
export function permissionModeLabel(agent: string, value: string): string {
  return modeOf(agent, value).label
}

// agentPermissionModes 取某智能体可选的权限档；没有权限开关的（caps 里没有档位）/ 电脑没报 caps → undefined。
function agentPermissionModes(agent: string, caps: Pick<AgentCaps, 'permissionModes'> | null | undefined): AgentPermissionMode[] | undefined {
  // 电脑上报的档位里含 default：首项恒为「默认」，列表里不再重复它；除 default 外没有别的档 = 没有权限开关。
  const modes = (caps?.permissionModes ?? []).filter((m) => m !== 'default')
  if (!modes.length) return undefined
  return [{ value: 'default', label: t('agentPerm.default') }, ...modes.map((m) => modeOf(agent, m))]
}

// 这台电脑上某个智能体的可选档位（读它上报的那一行）。
export function machinePermissionModes(agents: readonly AgentInfo[] | undefined, agent: string): AgentPermissionMode[] | undefined {
  return agentPermissionModes(agent, agents?.find((a) => a.name === agent)?.caps)
}

// normalizeAgentPermissionMode：未配置、存的是 default、或存的档位已不在可选项里（旧配置）→ 'default'。
export function normalizeAgentPermissionMode(stored: string | undefined, modes?: readonly AgentPermissionMode[]): string {
  if (!stored || stored === 'default') return 'default'
  return modes && !modes.some((m) => m.value === stored) ? 'default' : stored
}

// isAgentPermissionMode：(mode) 是否在这家上报的档位内（起会话取值前的防御校验，daemon 白名单仍是权威）。
export function isAgentPermissionMode(mode: string, modes: readonly AgentPermissionMode[] | undefined): boolean {
  return mode !== 'default' && !!modes?.some((m) => m.value === mode)
}
