// 机器级「各智能体默认权限档」的可选项：档位集合与每一档的含义都只读电脑上报的能力（permissionModes / permissionModeInfo），
// 网页不再另存一份名单。每一档叫什么：先按后台给的类别查已有文案，没有类别就用这一家自己的叫法，再没有才显示档位原名；
// 每家首项恒为「默认」（不入库，沿用该家出厂的档）。未知档位服务端会明确拒绝，不静默回落。

import { t, type MessageKey } from '../i18n'
import type { AgentCaps, PermissionModeInfo } from '../wire/events'
import type { AgentInfo } from '../wire/view'
import { permKindText } from './agentCodeText'

interface AgentPermissionMode {
  value: string // 档位串（随 session.start.permissionMode 下发；'default' = 原生默认不入库）
  /** 本语言的叫法。 */
  label: string
}

type PermissionCaps = Pick<AgentCaps, 'permissionModes' | 'autoApproval' | 'permissionModeInfo'>

/** 一档的叫法：后台给的类别有文案就用文案；没有类别用这一家自己的叫法；都没有显示档位原名。 */
export function permissionModeText(info: PermissionModeInfo | undefined, mode: string): string {
  return permKindText(info?.kind) ?? (info?.native?.trim() || mode)
}

function modeOf(caps: Pick<AgentCaps, 'permissionModeInfo'> | null | undefined, value: string): AgentPermissionMode {
  return { value, label: permissionModeText(caps?.permissionModeInfo?.find((i) => i.mode === value), value) }
}

/** 某档位的本语言叫法；后台没有给这一档的说明就显示档位原名。 */
export function permissionModeLabel(caps: Pick<AgentCaps, 'permissionModeInfo'> | null | undefined, value: string): string {
  return modeOf(caps, value).label
}

// 「默认」项的写法：按这台电脑上报的该智能体「默认是否免逐条批准」说清楚默认到底是什么；没报就是原来的「默认」。
const DEFAULT_LABEL: Record<NonNullable<AgentCaps['autoApproval']>, MessageKey> = {
  auto: 'agentPerm.defaultAuto',
  allow_all: 'agentPerm.defaultAllowAll',
  native: 'agentPerm.defaultNative',
  ask: 'agentPerm.defaultAsk',
}

// agentPermissionModes 取某智能体可选的权限档；没有权限开关的（caps 里没有档位）/ 电脑没报 caps → undefined。
function agentPermissionModes(caps: PermissionCaps | null | undefined): AgentPermissionMode[] | undefined {
  // 电脑上报的档位里含 default：首项恒为「默认」，列表里不再重复它；除 default 外没有别的档 = 没有权限开关。
  const modes = (caps?.permissionModes ?? []).filter((m) => m !== 'default')
  if (!modes.length) return undefined
  const auto = caps?.autoApproval
  const listed = modes.map((m) => modeOf(caps, m))
  // 两档同名（例如两种「逐条确认」的写法）：后面那档带上它自己的叫法，让下拉里分得出来。
  const seen = new Set<string>()
  const named = listed.map((m) => {
    const label = seen.has(m.label) ? `${m.label} · ${caps?.permissionModeInfo?.find((i) => i.mode === m.value)?.native?.trim() || m.value}` : m.label
    seen.add(m.label)
    return { ...m, label }
  })
  return [{ value: 'default', label: t(auto ? DEFAULT_LABEL[auto] : 'agentPerm.default') }, ...named]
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
export function sessionPermissionLabel(permission: string | undefined, caps: Pick<AgentCaps, 'autoApproval' | 'nativeNoPrompt' | 'permissionModeInfo'> | null | undefined): string {
  if (!permission) return ''
  if (permission !== 'default') return permissionModeLabel(caps, permission)
  if (caps?.nativeNoPrompt) return t('perm.actual.agentDefaultNative')
  const auto = caps?.autoApproval
  return auto === 'auto' || auto === 'allow_all' || auto === 'ask' ? t('perm.actual.agentDefaultAsk') : t('perm.actual.agentDefault')
}

// 这台电脑上某个智能体的可选档位（读它上报的那一行）。
export function machinePermissionModes(agents: readonly AgentInfo[] | undefined, agent: string): AgentPermissionMode[] | undefined {
  return agentPermissionModes(agents?.find((a) => a.name === agent)?.caps)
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
