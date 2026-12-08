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
  if (text !== key) return { value, label: text }
  // 「逐条确认」各家同一句：不为每个智能体各登记一份。
  return { value, label: value === 'attended' ? t('fleet.scope.perm.attended') : value }
}

/** 某智能体某档位的本语言叫法；没有登记的档位显示档位原名。 */
export function permissionModeLabel(agent: string, value: string): string {
  return modeOf(agent, value).label
}

// 「默认」项的写法：按这台电脑上报的该智能体「默认是否免逐条批准」说清楚默认到底是什么；没报就是原来的「默认」。
const DEFAULT_LABEL: Record<NonNullable<AgentCaps['autoApproval']>, MessageKey> = {
  auto: 'agentPerm.defaultAuto',
  allow_all: 'agentPerm.defaultAllowAll',
  native: 'agentPerm.defaultNative',
  ask: 'agentPerm.defaultAsk',
}

// agentPermissionModes 取某智能体可选的权限档；没有权限开关的（caps 里没有档位）/ 电脑没报 caps → undefined。
function agentPermissionModes(agent: string, caps: Pick<AgentCaps, 'permissionModes' | 'autoApproval'> | null | undefined): AgentPermissionMode[] | undefined {
  // 电脑上报的档位里含 default：首项恒为「默认」，列表里不再重复它；除 default 外没有别的档 = 没有权限开关。
  const modes = (caps?.permissionModes ?? []).filter((m) => m !== 'default')
  if (!modes.length) return undefined
  const auto = caps?.autoApproval
  return [{ value: 'default', label: t(auto ? DEFAULT_LABEL[auto] : 'agentPerm.default') }, ...modes.map((m) => modeOf(agent, m))]
}

/** 没有可选档位的智能体，下拉里那一条禁用项的说法：本来就不逐条问 / 只能逐条确认 / 没有可配置的档。 */
export function noModeLabel(autoApproval: AgentCaps['autoApproval'], unsupportedKey: MessageKey): string {
  if (autoApproval === 'native') return t('settings.approval.native')
  if (autoApproval === 'ask') return t('settings.approval.askOnly')
  return t(unsupportedKey)
}

/** 这台电脑上报的某智能体「默认是否免逐条批准」。 */
export function machineAutoApproval(agents: readonly AgentInfo[] | undefined, agent: string): AgentCaps['autoApproval'] {
  return agents?.find((a) => a.name === agent)?.caps?.autoApproval
}

/**
 * 对话里「审批方式」一行的说法。permission 缺省（旧对话、没报）→ 空串，调用方不渲染。
 * 具体档 → 该档的标签；default（智能体自己的默认档）→ 看这个智能体本来的默认是不是逐条问。
 */
export function sessionPermissionLabel(agent: string, permission: string | undefined, caps: Pick<AgentCaps, 'autoApproval' | 'nativeNoPrompt'> | null | undefined): string {
  if (!permission) return ''
  if (permission !== 'default') return permissionModeLabel(agent, permission)
  if (caps?.nativeNoPrompt) return t('perm.actual.agentDefaultNative')
  const auto = caps?.autoApproval
  return auto === 'auto' || auto === 'allow_all' || auto === 'ask' ? t('perm.actual.agentDefaultAsk') : t('perm.actual.agentDefault')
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
