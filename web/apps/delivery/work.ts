// 从一个版本的数据里现算出界面要说的话：四段完成多少、一条要求现在怎样、有什么要用户处理。不存任何结论。
import { lt, t } from './i18n'
import { PHASES, STEPS, actLabel, type Phase } from './steps'
import { versionIn } from './texts'
import type { DeliveryAct, DeliveryMilestone, DeliveryRequirement, DeliverySession, DeliveryVersion, Source } from './types'

/** 完全读不到（没有旧内容可看）。 */
export const lost = (v: DeliveryVersion, s: Source) => v.failed?.[s] === true
/** 仍在显示的旧内容是什么时候的。 */
export const staleAt = (v: DeliveryVersion, s: Source) => { const x = v.failed?.[s]; return x && x !== true ? lt(x) : '' }

/** 看不到对话：读不到，或用户没有允许。 */
export const blind = (v: DeliveryVersion) => lost(v, 'kite') || !!v.denied?.sessions
export const byRole = (v: DeliveryVersion, role: DeliverySession['role']) => (blind(v) ? [] : v.sessions.filter((s) => s.role === role))
const ORDER: Record<DeliverySession['state'], number> = { waiting: 0, running: 1, stalled: 2, offline: 3, idle: 4, ended: 5, unavailable: 6 }
export const ordered = (list: DeliverySession[]) => [...list].sort((a, b) => ORDER[a.state] - ORDER[b.state])
/** 某个状态的对话有几个：有总数时用总数，没有才数名单。 */
export const many = (v: DeliveryVersion, role: DeliverySession['role'], state: 'running' | 'waiting' | 'stalled' | 'offline') => (blind(v) ? 0 : v.tally ? v.tally[state] : count(byRole(v, role), state))
/** 这一版现在的状态，首页、历程和发布那一段都用它：有发布记录才是「已发布」，其余照里程碑写。 */
export const stateOf = (v: DeliveryVersion): DeliveryMilestone['status'] => (v.releasedAt ? 'released' : begun(v.state ?? 'active', v.requirements.filter((r) => r.met && !r.handoff).length))
/** 里程碑还写着没开始，要求却已经有达成的：那就是在做了。 */
export const begun = (status: DeliveryMilestone['status'], met = 0): DeliveryMilestone['status'] => (status === 'planned' && met > 0 ? 'active' : status)
/** 发布了，或里程碑已经收尾 */
export const ended = (v: DeliveryVersion) => ['released', 'closed'].includes(stateOf(v))
export const stateName = (v: DeliveryVersion) => t(`delivery.journey.${stateOf(v)}`)
export const releasedText = (v: DeliveryVersion) => (lt(v.releasedAt) ? t('delivery.head.released', { at: lt(v.releasedAt) }) : stateName(v))
/** 它最近说的一句；内容要打开才能看的照实说，还没去读就空着。 */
export const saidBy = (s: DeliverySession) => (s.state === 'unavailable' ? '' : lt(s.said) || lt(s.lines?.[s.lines.length - 1]?.text) || (s.lines === undefined ? '' : t(s.lines ? 'delivery.out.none' : 'delivery.out.unreadable')))
export const count = (list: DeliverySession[], state: DeliverySession['state']) => list.filter((s) => s.state === state).length

/** 一个编号说的是哪条要求：先找相等的；没有就找「编号 + 点号」开头的，几条都对得上时取最长的。 */
function requirementOf(v: DeliveryVersion, ref: string): string | undefined {
  const ids = v.requirements.map((r) => r.id)
  return ids.find((id) => id === ref) ?? ids.filter((id) => ref.startsWith(`${id}.`)).sort((a, b) => b.length - a.length)[0]
}
export const covers = (v: DeliveryVersion, refs: string[], id: string) => refs.some((ref) => requirementOf(v, ref) === id)
/** 有开发对话没写明在做哪条，或写的编号这一版里没有 */
export const unmatched = (v: DeliveryVersion) => byRole(v, 'dev').some((s) => !s.covers.some((ref) => requirementOf(v, ref)))

export type RequirementStatus = 'met' | 'handed' | 'waiting' | 'working' | 'paused' | 'unmatched' | 'none' | 'unknown'
export const doing = (v: DeliveryVersion, id: string) => ordered(byRole(v, 'dev').filter((s) => covers(v, s.covers, id)))
export function statusOf(v: DeliveryVersion, r: DeliveryRequirement): RequirementStatus {
  if (r.met) return 'met'
  if (r.handoff) return 'handed'
  if (blind(v)) return 'unknown'
  const s = doing(v, r.id)
  if (count(s, 'waiting')) return 'waiting'
  if (count(s, 'running')) return 'working'
  if (s.length || v.dispatched?.some((ref) => covers(v, [ref], r.id))) return 'paused'
  // 有对话没写明在做哪条：可能就是它，不知道就说不知道，不说成没人做
  return unmatched(v) ? 'unmatched' : 'none'
}
export const reqTone = { met: 'ok', handed: 'neutral', waiting: 'warn', working: 'info', paused: 'neutral', unmatched: 'neutral', none: 'neutral', unknown: 'neutral' } as const
export const sessionTone = { waiting: 'warn', running: 'info', stalled: 'bad', offline: 'neutral', idle: 'neutral', ended: 'neutral', unavailable: 'neutral' } as const
export const itemTone = { todo: 'neutral', missing: 'neutral', submitted: 'info', passed: 'ok', failed: 'bad', unknown: 'warn' } as const
export const roundTone = { passed: 'ok', failed: 'bad', unknown: 'warn', open: 'info', released: 'ok' } as const
export const pullTone = { draft: 'neutral', open: 'info', merged: 'ok', closed: 'neutral' } as const
export const stateText = (s: DeliverySession) => t(s.state === 'waiting' && s.reason ? `delivery.wait.${s.reason}` : `delivery.session.${s.state}`)
export const ago = (m: number) => (m < 60 ? t('delivery.minutes', { n: m }) : t('delivery.hours', { n: Math.floor(m / 60) }))

/** 一条要求产出了什么，压成一句。 */
export function madeText(v: DeliveryVersion, id: string): string {
  const pulls = lost(v, 'github') || v.noRepo ? 0 : v.pulls.filter((p) => covers(v, p.covers, id)).length
  const files = v.denied?.files || lost(v, 'kite') ? 0 : v.files.filter((f) => covers(v, f.covers, id)).length
  return pulls ? t(pulls > 1 ? 'delivery.made.pulls' : 'delivery.made.pull', { n: pulls }) : files ? t(files > 1 ? 'delivery.made.files' : 'delivery.made.file', { n: files }) : ''
}

export const total = (v: DeliveryVersion) => v.requirements.filter((r) => !r.handoff).length
export const met = (v: DeliveryVersion) => v.requirements.filter((r) => r.met && !r.handoff).length
/** 现在这份方案里的条目；旧方案留下的不计数。 */
export const current = (v: DeliveryVersion) => v.items.filter((i) => !i.earlier)
export const passed = (v: DeliveryVersion) => current(v).filter((i) => i.status === 'passed').length
export const handedIn = (v: DeliveryVersion) => current(v).filter((i) => i.status !== 'missing' && i.status !== 'todo').length

export interface Stage { key: (typeof PHASES)[number]; mark: 'todo' | 'now' | 'wait' | 'done' | 'stuck' | 'lost'; text: string; /** 0–1 */ fill: number }
/** 四段各自一个状态、一句短话，取第一个命中的。 */
export function stagesOf(v: DeliveryVersion): Stage[] {
  const n = (s: DeliveryVersion['items'][number]['status']) => current(v).filter((i) => i.status === s).length
  const todo = (text = t('delivery.stage.todo')) => ({ mark: 'todo' as const, text, fill: 0 })
  const gone = { mark: 'lost' as const, text: t('delivery.stage.lost'), fill: 0 }
  const plan = () => {
    if (lost(v, 'robin')) return gone
    if (total(v)) return { mark: 'done' as const, text: t('delivery.stage.reqs', { n: total(v) }), fill: 1 }
    if (many(v, 'plan', 'running')) return { mark: 'now' as const, text: t('delivery.stage.writing'), fill: 0 }
    return { mark: 'wait' as const, text: t('delivery.stage.noReqs'), fill: 0 }
  }
  const develop = () => {
    if (lost(v, 'robin')) return gone
    const [a, b] = [met(v), total(v)]
    const text = `${a}/${b}`
    if (b && a === b) return { mark: 'done' as const, text, fill: 1 }
    const stopped = many(v, 'dev', 'stalled')
    if (stopped) return { mark: 'stuck' as const, text: t('delivery.stage.stopped', { n: stopped }), fill: a / b }
    return a || (b && ended(v)) || many(v, 'dev', 'running') ? { mark: 'now' as const, text, fill: a / b } : todo()
  }
  const accept = () => {
    if (lost(v, 'flicker')) return gone
    if (v.noRecord || !current(v).length) return todo()
    const all = current(v).length
    if (v.step === 'confirm') return { mark: 'wait' as const, text: t('delivery.stage.confirm'), fill: 0 }
    if (v.step === 'review') return { mark: 'wait' as const, text: t('delivery.stage.review'), fill: 1 }
    if (n('unknown')) return { mark: 'stuck' as const, text: t('delivery.stage.undecided'), fill: passed(v) / all }
    if (n('failed')) return { mark: STEPS[v.step].phase === 3 ? ('done' as const) : ('stuck' as const), text: t(STEPS[v.step].phase === 3 ? 'delivery.stage.failedOk' : 'delivery.stage.failed', { n: n('failed') }), fill: STEPS[v.step].phase === 3 ? 1 : passed(v) / all }
    if (n('passed') === all) return { mark: 'done' as const, text: t('delivery.stage.passed', { n: all }), fill: 1 }
    const handed = handedIn(v)
    return handed ? { mark: 'now' as const, text: `${handed}/${all}`, fill: handed / all } : todo()
  }
  const release = () => {
    if (lost(v, 'github') && !v.candidate) return gone
    if (v.step === 'mismatch') return { mark: 'stuck' as const, text: t('delivery.stage.mismatch'), fill: 0 }
    if (v.releasedAt) return { mark: 'done' as const, text: releasedText(v), fill: 1 }
    if (ended(v)) return todo(t('delivery.stage.noRelease'))
    if (v.step === 'passed' || v.step === 'releasable') return { mark: 'wait' as const, text: t('delivery.stage.ready'), fill: 0 }
    return todo(v.candidate ? t('delivery.stage.candidate', { name: v.candidate }) : undefined)
  }
  return [{ key: 'plan', ...plan() }, { key: 'develop', ...develop() }, { key: 'accept', ...accept() }, { key: 'release', ...release() }]
}

/** 一轮验收叫什么：候选名里已经有版本号，就不再写一遍。 */
export const roundName = (r: { version: string; candidate: string }) => (r.candidate && versionIn(r.candidate) === r.version ? r.candidate : [r.version, r.candidate].filter(Boolean).join(' '))

/** 步骤那句话和它的按钮。必需的来源读不到时不猜下一步。 */
export interface Move { text: string; act: DeliveryAct; second?: DeliveryAct; mine: boolean; phase: Phase }
export function moveOf(v: DeliveryVersion): Move {
  const s = STEPS[v.step]
  // 代码仓读不到、又不知道有没有候选，也判断不了
  const gone = v.step === 'setup' ? undefined : (['robin', 'flicker'] as const).find((x) => lost(v, x)) ?? (lost(v, 'github') && !v.candidate && !ended(v) ? 'github' as const : undefined)
  if (gone) return { text: t('delivery.step.unreachable', { source: t(`delivery.source.${gone}`) }), act: 'retry', mine: false, phase: s.phase }
  const base = { act: s.act, second: s.second, mine: !!s.mine, phase: s.phase }
  if (v.step === 'develop') {
    const left = total(v) - met(v)
    const n = many(v, 'dev', 'running')
    if (!left) return { ...base, text: t('delivery.step.met'), act: 'openSession' }
    if (blind(v)) return { ...base, text: t('delivery.step.left', { m: left }) }
    return { ...base, text: n ? t(n > 1 ? 'delivery.step.working' : 'delivery.step.workingOne', { n, m: left }) : t('delivery.step.idle', { m: left }) }
  }
  if (v.step === 'plan') return { ...base, text: t(v.hasMilestone && !v.requirements.length ? 'delivery.step.unwritten' : 'delivery.step.plan'), act: many(v, 'plan', 'running') ? 'openSession' : s.act }
  const text = v.step === 'done' ? stateName(v) : t(v.step === 'reflow' && !v.releasedAt ? 'delivery.step.reflowClosed' : `delivery.step.${v.step}`, { n: v.n ?? 0, name: v.target ?? '' })
  return { ...base, text: v.noRecord ? `${text}${t('delivery.stop')}${t('delivery.noRecord')}` : text }
}

/** 要用户处理的：当前步骤在前，其余按等得久的在前。 */
export interface Waiting { id: string; title: string; from: string; minutes?: number; /** 没有地方可去的不给 */ label?: string; act?: DeliveryAct; sessionId?: string }
export function waitingOf(v: DeliveryVersion): Waiting[] {
  const m = moveOf(v)
  const step: Waiting[] = m.mine && !v.superseded ? [{ id: 'step', title: m.text, from: '', label: v.nowhere ? undefined : t(actLabel(m.act)), act: m.act }] : []
  if (blind(v)) return step
  // 有总数时，停下来等人的对话已经在待办里
  const asks = v.tally ? [] : v.sessions.filter((s) => s.state === 'waiting').map((s) => ({ id: s.id, sessionId: s.id, title: t(`delivery.asks.${s.reason ?? 'answer'}`, { title: lt(s.title) }), from: `${s.agent} · ${lt(s.machine)}`, minutes: s.minutes, label: t('delivery.handle') }))
  const todos = v.todos.map((x) => ({ id: x.id, title: lt(x.title), from: lt(x.from), minutes: x.minutes, label: x.at && t('delivery.handle') }))
  return [...step, ...[...asks, ...todos].sort((a, b) => b.minutes - a.minutes)]
}
