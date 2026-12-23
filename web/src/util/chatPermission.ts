// 对话的权限怎么叫、现在是哪一档、有哪些可换：盾牌、浮层、侧栏「审批方式」与申请卡都从这里取，叫法只有一套。
import { interpolate, locale } from '../i18n'
import { chatPermissionMessages } from '../i18n/chatPermission'
import type { PermissionNeed } from '../api/permissionSwitch'
import type { AgentCaps, DecisionView } from '../wire/events'
import type { SessionPermissionRequest } from '../wire/permission'
import type { Machine, Session } from '../wire/view'
import { defaultPermissionLabel, machinePermissionModes, permissionModeLabel, withKeyNote } from './agentPermissions'

type PermissionSession = Pick<Session, 'agent' | 'runtimeOptions' | 'permissionControl'>
type PermissionMachine = Pick<Machine, 'agents' | 'agentPermissions'>

export interface PermissionOption {
  mode: string
  label: string
  desc: string
}

const words = () => chatPermissionMessages[locale.value]
const capsOf = (s: Pick<Session, 'agent'>, m: PermissionMachine | undefined): AgentCaps | undefined => m?.agents.find((a) => a.name === s.agent)?.caps
const lookup = (table: Readonly<Record<string, string>>, key: string | undefined) => (key && Object.prototype.hasOwnProperty.call(table, key) ? table[key]! : '')

export function permissionLabel(s: Pick<Session, 'agent'>, m: PermissionMachine | undefined, mode: string): string {
  if (mode === 'custom') return words().custom
  const caps = capsOf(s, m)
  return mode === 'default' ? defaultPermissionLabel(caps) : permissionModeLabel(caps, mode)
}

function permissionDesc(caps: AgentCaps | undefined, mode: string): string {
  return lookup(words().desc, mode === 'default' ? 'default' : caps?.permissionModeInfo?.find((i) => i.mode === mode)?.kind)
}

/** 批准过的档；旧服务端不给时由启动记录推：来由是出厂 / 智能体默认 / 退回的算「默认」。都没有 = 读不到。 */
function approvedMode(s: PermissionSession): string {
  if (s.permissionControl) return s.permissionControl.approved
  const source = s.runtimeOptions?.permissionSource
  return source && source !== 'machine' ? 'default' : s.runtimeOptions?.permission ?? ''
}

/** 现在是哪一档。跟得上实际变化才当作现在的档；跟不上就是开始时的设置（atStart）。读不到 → null。 */
export function sessionPermission(s: PermissionSession, m: PermissionMachine | undefined): { mode: string; label: string; atStart: boolean } | null {
  const approved = approvedMode(s)
  if (!approved) return null
  const o = s.runtimeOptions
  const live = o?.permissionTracked && s.permissionControl?.last?.state !== 'unconfirmed' ? o.permissionLive : undefined
  const mode = live && live !== o?.permission ? live : approved
  return { mode, label: permissionLabel(s, m, mode), atStart: !live }
}

/** 能换成的档。同一档的几种写法（类别与原名都相同）只列一个，当前档在其中时留当前那个。没有可选档 → 空。 */
export function switchablePermissions(s: Pick<Session, 'agent'>, m: PermissionMachine | undefined, current: string): PermissionOption[] {
  const agent = m?.agents.find((a) => a.name === s.agent)
  const caps = agent?.caps
  if (!agent || !caps?.permissionModes) return []
  const same = (mode: string) => {
    const i = caps.permissionModeInfo?.find((x) => x.mode === mode)
    return i?.kind ? `${i.kind}:${i.native ?? ''}` : mode
  }
  const seen = new Set(caps.permissionModes.includes(current) ? [same(current)] : [])
  const modes = caps.permissionModes.filter((mode) => mode === current || (!seen.has(same(mode)) && !!seen.add(same(mode))))
  const listed = machinePermissionModes([{ ...agent, caps: { ...caps, permissionModes: modes } }], s.agent) ?? []
  return withKeyNote(listed, caps, m?.agentPermissions?.[s.agent]).map((o) => ({ mode: o.value, label: o.label, desc: permissionDesc(caps, o.value) }))
}

/** 换不了 / 没换成的原因；认不得的码回空串，不把码给人看。 */
export function permissionReasonText(code: string | undefined, agent: string): string {
  return interpolate(lookup(words().reasons, code), { agent })
}

/** 一条要确认的后果；认不得的回空串。 */
export function permissionNeedText(need: PermissionNeed, agent: string): string {
  const w = words()
  const text = lookup({ interrupt: w.confirmNow, background: w.confirmShells, queued: w.confirmQueued }, need.kind)
  return interpolate(text, { agent, n: String(need.count ?? 1) })
}

/** 智能体申请换权限的卡（kind=permission_switch）：内容写在卡的 context 里，答复要带回 snapshot。 */
interface PermissionSwitchAsk extends Pick<SessionPermissionRequest, 'from' | 'mode' | 'when'> {
  needs?: PermissionNeed[] | null
  reason?: string
  snapshot: string
}
export function permissionAskOf(d: Partial<DecisionView>): PermissionSwitchAsk | null {
  if (d.kind !== 'permission_switch' || !d.sessionId || !d.context) return null
  try {
    const ask = JSON.parse(d.context) as Partial<PermissionSwitchAsk> | null
    return ask?.from && ask.mode && ask.when && ask.snapshot ? (ask as PermissionSwitchAsk) : null
  } catch {
    return null
  }
}
export function permissionAskLines(ask: PermissionSwitchAsk, s: Pick<Session, 'agent' | 'permissionControl'>, m: PermissionMachine | undefined, agent: string): string[] {
  const w = words().card
  const desc = permissionDesc(capsOf(s, m), ask.mode)
  return [
    interpolate(w.now, { mode: permissionLabel(s, m, ask.from) }),
    desc && interpolate(w.wider, { desc }),
    ask.reason?.trim() && interpolate(w.reason, { reason: ask.reason.trim() }),
    ask.when === 'now' ? w.whenNow : w.when,
    ...(ask.needs ?? []).map((n) => permissionNeedText(n, agent)),
    s.permissionControl?.ownTimers && words().ownTimers,
  ].filter((x): x is string => !!x)
}
