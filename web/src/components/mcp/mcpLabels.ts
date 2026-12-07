// MCP 服务与 Skill 面板共用的小件：服务行的状态收敛（rowState）、来源标签、工具状态。
import { t, type MessageKey } from '../../i18n'
import type { MCPServiceView, MCPToolMine, SkillView } from '../../api/mcpServices'
import type { MCPSource } from '../../wire/events'

/** 名单折叠：不超过 3 人全列；更多时列前 2 人再加「等 N 人」。 */
export function foldNames(names: string[], sep: string): string {
  if (names.length <= 3) return names.join(sep)
  return t('mcpc.fold.members', { names: names.slice(0, 2).join(sep), n: names.length, rest: names.length - 2 })
}

export type Tone = 'ok' | 'warn' | 'bad' | 'mute'

export const SOURCE_KEY: Record<MCPSource, MessageKey> = { org: 'mcp.src.org', team: 'mcp.src.team', user: 'mcp.src.user' }

export const TOOL_MINE_KEY: Record<MCPToolMine | 'unknown', MessageKey> = {
  usable: 'mcp.tool.usable',
  needs_binding: 'mcp.tool.needs_binding',
  needs_grant: 'mcp.tool.needs_grant',
  granted: 'mcp.tool.granted',
  grant_revoked: 'mcp.tool.grant_revoked',
  unknown: 'mcp.tool.unknown',
}

export const toolTone = (mine: MCPToolMine | 'unknown'): Tone => (mine === 'usable' || mine === 'granted' ? 'ok' : mine === 'unknown' || mine === 'grant_revoked' ? 'bad' : 'warn')

export const layerKey = (by: 'org' | 'team'): MessageKey => (by === 'org' ? 'mcp.layer.org' : 'mcp.layer.team')

export const SKILL_PILL: Record<SkillView['effect'], { key: MessageKey; tone: Tone }> = {
  active: { key: 'skl.st.active', tone: 'ok' },
  disabled: { key: 'skl.st.disabled', tone: 'mute' },
  team_off: { key: 'skl.st.team_off', tone: 'mute' },
  shadowed: { key: 'skl.st.shadowed', tone: 'mute' },
}

/** 把毫秒时间戳写成人看的一句（撤销时间）。 */
export const timeText = (ms?: number) => (ms ? new Date(ms).toLocaleString() : '')

/**
 * 一行服务在成员眼里的样子（MCS-UX）：服务端的访问状态、设置未完成、出站电脑状态，收敛成三类——
 * act 需要你处理（行内有一个主动作，或副行告诉你该做什么）、ok 可以使用、off 用不了（原因在副行，你这里没有可做的）。
 * 判定按下面的顺序取第一个命中的；副行只说这一条原因。
 */
export type RowClass = 'act' | 'ok' | 'off'
export type RowAction = 'bind' | 'settings'
export interface RowState {
  cls: RowClass
  /** 行内主动作：bind = 「绑定账号」（打开绑定弹框）；settings = 「修改设置」（打开编辑弹框）。 */
  action?: RowAction
  why?: { key: MessageKey; params?: Record<string, string | number> }
  /** 副行里说到的时间（毫秒），悬停时给完整时间。 */
  at?: number
  /** 「修改设置」是因为哪件事：打开弹框时聚焦到那一项，并在它的说明位写出原因。 */
  focus?: SettingsFocus
}
export type SettingsFocus = 'secret' | 'hosts' | 'egress'
/** 这台电脑出了问题时，先说电脑：确认地址、绑定账号都要经过它，电脑不行做了也是白做。 */
const EGRESS_FIX = new Set(['removed', 'deployment_off', 'shared'])
const EGRESS_WAIT = new Set(['offline', 'outdated'])
const CLOSED_TOOL = new Set(['needs_grant', 'grant_revoked'])
const NEEDS_BINDING = new Set(['unbound', 'pending', 'expired'])
export function rowState(s: MCPServiceView, ago: (ms?: number) => string): RowState {
  const machine = s.egress?.machineName ?? ''
  const eg = s.egress?.state
  if (s.access === 'shadowed') return { cls: 'off', why: { key: 'mcp.sub.shadowed', params: { layer: s.shadowedBy ?? 'org' } } }
  if (s.access === 'revoked') return { cls: 'off', why: { key: 'mcp.why.revoked', params: { ago: ago(s.revokedAt) } }, at: s.revokedAt }
  // 停用：本人登记的写「你已停用」；组织 / 团队的一律写「管理员已停用」，管理员本人看到也是这句（「⋯」里有「启用」）。
  if (s.state === 'disabled' || s.access === 'disabled') return { cls: 'off', why: { key: s.source === 'user' ? 'mcp.why.offMine' : 'mcp.why.offAdmin' } }
  if (s.setup === 'client_secret_required') return s.manageable ? { cls: 'act', action: 'settings', focus: 'secret', why: { key: 'mcp.why.secret' } } : { cls: 'off', why: { key: 'mcp.why.secretAdmin' } }
  if (eg && EGRESS_FIX.has(eg)) return { cls: 'act', action: s.manageable ? 'settings' : undefined, focus: 'egress', why: { key: `mcp.why.egress.${eg}` as MessageKey, params: { machine } } }
  if (eg && EGRESS_WAIT.has(eg)) return { cls: 'act', why: { key: `mcp.why.egress.${eg}` as MessageKey, params: { machine } } }
  if (s.setup === 'egress_hosts_required') return { cls: 'act', action: s.manageable ? 'settings' : undefined, focus: 'hosts', why: { key: 'mcp.why.hosts', params: { machine } } }
  if (s.setup === 'catalog_needs_binding' && NEEDS_BINDING.has(s.access)) return { cls: 'act', action: 'bind', why: { key: 'mcp.why.catalog' } }
  if (s.access === 'unbound') return { cls: 'act', action: 'bind', why: { key: 'mcp.why.unbound' } }
  if (s.access === 'pending') return { cls: 'act', action: 'bind', why: { key: 'mcp.why.pending' } }
  if (s.access === 'expired') return { cls: 'act', action: 'bind', why: { key: 'mcp.why.expired' } }
  // 已绑定但工具列表还没读到（绑定后自动读取失败）：能管的人在「⋯」里刷新，别人只能等。
  if (s.setup === 'catalog_needs_binding') return s.manageable ? { cls: 'act', why: { key: 'mcp.why.catalogRefresh' } } : { cls: 'off', why: { key: 'mcp.why.catalogWait' } }
  // 工具一个都没对你开放（都要另行授权或授权已撤销）：智能体一个也调不了，不算「可以使用」。
  if (s.tools.length && s.tools.every((x) => CLOSED_TOOL.has(x.mine))) return { cls: 'off', why: { key: 'mcp.why.noTools' } }
  if (eg === 'online') return { cls: 'ok', why: { key: 'mcp.why.egress.online', params: { machine } } }
  return { cls: 'ok' }
}
export const ROW_CLASS_ORDER: RowClass[] = ['act', 'ok', 'off']
const SOURCE_ORDER: Record<MCPSource, number> = { user: 0, team: 1, org: 2 }
/** 组内顺序：我登记的 → 团队 → 组织，同来源按显示名。 */
export const bySourceThenName = (a: MCPServiceView, b: MCPServiceView) => SOURCE_ORDER[a.source] - SOURCE_ORDER[b.source] || a.displayName.localeCompare(b.displayName)
