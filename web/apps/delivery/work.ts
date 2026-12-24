// 从一个版本的数据里现算出界面要说的话：四段完成多少、一条要求现在怎样、有什么要用户处理。不存任何结论。
import { lt, t } from './i18n'
import { PHASES, STEPS, actLabel, type Phase } from './steps'
import type { DeliveryAct, DeliveryRequirement, DeliverySession, DeliveryVersion, Source } from './types'

/** 完全读不到（没有旧内容可看）。 */
export const lost = (v: DeliveryVersion, s: Source) => v.failed?.[s] === true
/** 仍在显示的旧内容是什么时候的。 */
export const staleAt = (v: DeliveryVersion, s: Source) => { const x = v.failed?.[s]; return x && x !== true ? lt(x) : '' }

export const byRole = (v: DeliveryVersion, role: DeliverySession['role']) => (lost(v, 'kite') ? [] : v.sessions.filter((s) => s.role === role))
const ORDER: Record<DeliverySession['state'], number> = { waiting: 0, running: 1, stalled: 2, offline: 3, idle: 4, ended: 5, unavailable: 6 }
export const ordered = (list: DeliverySession[]) => [...list].sort((a, b) => ORDER[a.state] - ORDER[b.state])
export const count = (list: DeliverySession[], state: DeliverySession['state']) => list.filter((s) => s.state === state).length

export type RequirementStatus = 'met' | 'handed' | 'waiting' | 'working' | 'paused' | 'unmatched' | 'none' | 'unknown'
export const doing = (v: DeliveryVersion, id: string) => ordered(byRole(v, 'dev').filter((s) => s.covers.includes(id)))
export function statusOf(v: DeliveryVersion, r: DeliveryRequirement): RequirementStatus {
  if (r.met) return 'met'
  if (r.handoff) return 'handed'
  if (lost(v, 'kite')) return 'unknown'
  const s = doing(v, r.id)
  if (count(s, 'waiting')) return 'waiting'
  if (count(s, 'running')) return 'working'
  if (s.length) return 'paused'
  // 有对话在这一版上，却没有一个写明在做这条：不知道就说不知道，不说成没人做
  return byRole(v, 'dev').length ? 'unmatched' : 'none'
}
export const reqTone = { met: 'ok', handed: 'neutral', waiting: 'warn', working: 'info', paused: 'neutral', unmatched: 'neutral', none: 'neutral', unknown: 'neutral' } as const
export const sessionTone = { waiting: 'warn', running: 'info', stalled: 'bad', offline: 'neutral', idle: 'neutral', ended: 'neutral', unavailable: 'neutral' } as const
export const itemTone = { todo: 'neutral', missing: 'neutral', submitted: 'info', passed: 'ok', failed: 'bad', unknown: 'warn' } as const
export const roundTone = { passed: 'ok', failed: 'bad', unknown: 'warn', open: 'info', released: 'ok' } as const
export const pullTone = { draft: 'neutral', open: 'info', merged: 'ok', closed: 'neutral' } as const
export const stateText = (s: DeliverySession) => t(s.state === 'waiting' && s.reason ? `delivery.wait.${s.reason}` : `delivery.session.${s.state}`)
export const lastLine = (s: DeliverySession) => lt(s.lines?.[s.lines.length - 1]?.text)
export const ago = (m: number) => (m < 60 ? t('delivery.minutes', { n: m }) : t('delivery.hours', { n: Math.floor(m / 60) }))

/** 一条要求产出了什么，压成一句。 */
export function madeText(v: DeliveryVersion, id: string): string {
  const pulls = lost(v, 'github') || v.noRepo ? 0 : v.pulls.filter((p) => p.covers.includes(id)).length
  const files = v.files.filter((f) => f.covers.includes(id)).length
  return pulls ? t(pulls > 1 ? 'delivery.made.pulls' : 'delivery.made.pull', { n: pulls }) : files ? t(files > 1 ? 'delivery.made.files' : 'delivery.made.file', { n: files }) : ''
}

export const total = (v: DeliveryVersion) => v.requirements.filter((r) => !r.handoff).length
export const met = (v: DeliveryVersion) => v.requirements.filter((r) => r.met && !r.handoff).length
export const passed = (v: DeliveryVersion) => v.items.filter((i) => i.status === 'passed').length
const handedIn = (v: DeliveryVersion) => v.items.filter((i) => i.status !== 'missing' && i.status !== 'todo').length

export interface Stage { key: (typeof PHASES)[number]; mark: 'todo' | 'now' | 'done' | 'stuck' | 'lost'; text: string; /** 0–1 */ fill: number }
export function stagesOf(v: DeliveryVersion): Stage[] {
  const s = STEPS[v.step]
  const stuck = s.stuck || (v.step === 'develop' && byRole(v, 'dev').some((x) => x.state === 'stalled'))
  const judged = v.items.some((i) => i.status === 'passed' || i.status === 'failed' || i.status === 'unknown')
  const share = (a: number, b: number) => (b ? a / b : 0)
  const accepted = judged ? passed(v) : handedIn(v)
  return PHASES.map((key, i): Stage => {
    let mark: Stage['mark'] = i < s.phase ? 'done' : i === s.phase ? (v.step === 'done' ? 'done' : stuck ? 'stuck' : 'now') : 'todo'
    let text = ''
    let fill = mark === 'done' ? 1 : 0
    if (key === 'plan' && v.requirements.length) text = t('delivery.count', { n: v.requirements.length })
    if (key === 'develop' && v.requirements.length && i <= s.phase) { text = `${met(v)}/${total(v)}`; fill = share(met(v), total(v)) }
    if (key === 'accept' && accepted && i <= s.phase) { text = `${accepted}/${v.items.length}`; fill = share(accepted, v.items.length) }
    if (key === 'accept' && v.noRecord) { mark = 'todo'; fill = 0 }
    if (key === 'release' && v.releasedAt) { text = lt(v.releasedAt); fill = 1 }
    if ((key === 'plan' || key === 'develop') && lost(v, 'robin')) return { key, mark: 'lost', text: '', fill: 0 }
    if (key === 'accept' && lost(v, 'flicker')) return { key, mark: 'lost', text: '', fill: 0 }
    return { key, mark, text, fill }
  })
}

/** 步骤那句话和它的按钮。必需的来源读不到时不猜下一步。 */
export interface Move { text: string; act: DeliveryAct; second?: DeliveryAct; mine: boolean; phase: Phase }
export function moveOf(v: DeliveryVersion): Move {
  const s = STEPS[v.step]
  const gone = (['robin', 'flicker'] as const).find((x) => lost(v, x))
  if (gone) return { text: t('delivery.step.unreachable', { source: t(`delivery.source.${gone}`) }), act: 'retry', mine: false, phase: s.phase }
  const base = { act: s.act, second: s.second, mine: !!s.mine, phase: s.phase }
  if (v.step === 'develop') {
    const left = total(v) - met(v)
    const n = count(byRole(v, 'dev'), 'running')
    if (!left) return { ...base, text: t('delivery.step.met'), act: 'openSession' }
    if (lost(v, 'kite')) return { ...base, text: t('delivery.step.left', { m: left }) }
    return { ...base, text: n ? t(n > 1 ? 'delivery.step.working' : 'delivery.step.workingOne', { n, m: left }) : t('delivery.step.idle', { m: left }) }
  }
  if (v.step === 'plan' && byRole(v, 'plan').some((x) => x.state === 'running')) return { ...base, text: t('delivery.step.plan'), act: 'openSession' }
  const text = t(`delivery.step.${v.step}`, { n: v.n ?? 0, name: v.target ?? '' })
  return { ...base, text: v.noRecord ? `${text}${t('delivery.stop')}${t('delivery.noRecord')}` : text }
}

/** 要用户处理的：当前步骤在前，其余按等得久的在前。 */
export interface Waiting { id: string; title: string; from: string; minutes?: number; label: string; act?: DeliveryAct; sessionId?: string }
export function waitingOf(v: DeliveryVersion): Waiting[] {
  const m = moveOf(v)
  const step: Waiting[] = m.mine && !v.superseded ? [{ id: 'step', title: m.text, from: '', label: t(actLabel(m.act)), act: m.act }] : []
  if (lost(v, 'kite')) return step
  const asks = v.sessions.filter((s) => s.state === 'waiting').map((s) => ({ id: s.id, sessionId: s.id, title: t(`delivery.asks.${s.reason ?? 'answer'}`, { title: lt(s.title) }), from: `${s.agent} · ${lt(s.machine)}`, minutes: s.minutes, label: t('delivery.handle') }))
  const todos = v.todos.map((x) => ({ id: x.id, title: lt(x.title), from: lt(x.from), minutes: x.minutes, label: t('delivery.handle') }))
  return [...step, ...[...asks, ...todos].sort((a, b) => b.minutes - a.minutes)]
}
