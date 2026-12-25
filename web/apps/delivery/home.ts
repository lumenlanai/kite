// 首页的结论：总体怎么样、有什么要用户管、四个入口各说哪一个数字。全部由版本数据现算。
import accept from './icons/accept.svg'
import develop from './icons/develop.svg'
import done from './icons/done.svg'
import good from './icons/good.svg'
import lostIcon from './icons/lost.svg'
import mine from './icons/mine.svg'
import output from './icons/output.svg'
import plan from './icons/plan.svg'
import release from './icons/release.svg'
import reqs from './icons/reqs.svg'
import sessions from './icons/sessions.svg'
import stuck from './icons/alert.svg'
import road from './icons/journey.svg'
import { lt, t } from './i18n'
import { STEPS, actLabel, type Phase } from './steps'
import type { DeliveryAct, DeliveryVersion, Page, Place } from './types'
import { blind, byRole, current, handedIn, ended, lost, many, met, moveOf, passed, stagesOf, stateName, total, waitingOf, type Stage, type Waiting } from './work'

/** plain：看不到对话，判断不了总体，只说步骤那句话 */
export type Mood = 'good' | 'mine' | 'stuck' | 'lost' | 'done' | 'plain'
export const STAGE: Record<Stage['key'], string> = { plan, develop, accept, release }
const ORDER = [plan, develop, accept, release]
const MOOD: Record<Exclude<Mood, 'plain'>, string> = { good, mine, stuck, lost: lostIcon, done }
export const moodIcon = (h: { mood: Mood; phase: number }) => (h.mood === 'plain' ? ORDER[h.phase] : MOOD[h.mood])
export const ENTRY: Record<Place, string> = { sessions, reqs, output, accept, journey: road }
export const ENTRIES: Page[] = ['sessions', 'reqs', 'output', 'accept']
export const pageName = (e: Page) => t(e === 'sessions' ? 'delivery.entry.sessions' : `delivery.tab.${e === 'accept' ? 'items' : e}`)

export interface HomeTodo extends Waiting { second?: DeliveryAct; /** 去里层看，而不是打开原处 */ go?: { page: Page; id?: string } }
export interface Home {
  mood: Mood
  phase: Phase
  /** 总体的一个词；判断不了时是那句话本身 */
  title: string
  sub: string
  /** 有人在干活：图形持续有动感 */
  busy: boolean
  /** 当前这一段做到多少 */
  figure?: { a: number; b: number; label: string }
  stages: Stage[]
  todos: HomeTodo[]
  /** 没有要管的事时，那个轻的按钮 */
  look?: { label: string; act?: DeliveryAct }
  entries: Record<Page, string>
}

const ROLE = ['plan', 'dev', 'accept', 'accept'] as const
/** 四个入口各说一个环上和那句话里没有的数。 */
function entriesOf(v: DeliveryVersion): Record<Page, string> {
  const running = v.tally?.running ?? v.sessions.filter((s) => s.state === 'running').length
  const left = total(v) - met(v)
  const red = current(v).filter((i) => i.redline)
  const bad = red.filter((i) => i.status === 'failed').length
  return {
    sessions: blind(v) || !(v.linked ?? v.sessions.length) ? '—' : running ? t('delivery.center.running', { n: running }) : t('delivery.center.idle'),
    reqs: lost(v, 'robin') || !total(v) ? '—' : left ? t('delivery.entry.left', { n: left }) : t('delivery.entry.allMet'),
    output: !v.candidate && !v.releasedAt ? '—' : v.noRepo || lost(v, 'github') ? v.candidate ?? '—' : v.packages.length ? t('delivery.entry.packs', { n: v.packages.length }) : v.releasedAt ? v.version : v.candidate ?? '—',
    accept: lost(v, 'flicker') || v.noRecord || !v.items.length ? '—'
      : !red.length ? t('delivery.entry.items', { n: current(v).length })
      : bad ? t('delivery.entry.redBad', { n: bad })
      : red.every((i) => i.status === 'passed') ? t('delivery.entry.redOk') : t('delivery.entry.red', { n: red.length }),
  }
}
export function homeOf(v: DeliveryVersion): Home {
  const m = moveOf(v)
  // 不是正在看的产品：只说有几件事要处理
  if (v.glance && !v.loading) {
    const todos = waitingOf({ ...v, step: 'develop' })
    return { mood: todos.length ? 'mine' : 'plain', phase: 1, title: todos.length ? t('delivery.home.mine') : '', sub: '', busy: false, todos, stages: [], entries: { sessions: '', reqs: '', output: '', accept: '' } }
  }
  // 还没读到：只有骨架，不出现任何数字
  if (v.loading) return { mood: 'plain', phase: 0, title: '', sub: '', busy: false, todos: [], stages: stagesOf(v).map((s) => ({ ...s, mark: 'todo', text: '', fill: 0 })), entries: { sessions: '', reqs: '', output: '', accept: '' } }
  const role = ROLE[m.phase], here = byRole(v, role)
  const running = many(v, role, 'running')
  const busy = !ended(v) && running > 0
  const over = v.step === 'done' || !!v.superseded
  const gone = m.act === 'retry'

  // 总体取第一个命中的：读不到、等你、已发布、卡住、顺利。验收不通过、下不了结论、提交不一致算卡住，不因没人在跑改说成等你。
  const step: HomeTodo = { id: `step/${v.step}`, title: m.text, from: '', label: v.nowhere ? undefined : t(actLabel(m.act)), act: m.act, second: m.second }
  const n = (state: 'stalled' | 'offline') => (over ? 0 : many(v, role, state))
  const blocked = over || blind(v) ? 0 : v.tally?.blocked ?? 0
  const [stopped, away] = [n('stalled'), n('offline')]
  const off = here.filter((s) => s.state === (stopped ? 'stalled' : 'offline'))
  const reason = stopped ? t(stopped > 1 ? 'delivery.home.stopped' : 'delivery.home.stoppedOne', { n: stopped })
    : blocked ? t(blocked > 1 ? 'delivery.home.blocked' : 'delivery.home.blockedOne', { n: blocked })
    : away ? t(away > 1 ? 'delivery.home.offline' : 'delivery.home.offlineOne', { n: away }) : ''
  const one = reason && (stopped || !blocked) && off.length === 1 ? off[0] : undefined
  const held = !!STEPS[v.step].stuck
  const mine: HomeTodo[] = v.superseded || gone ? [] : waitingOf(v).map((x) => (x.id === 'step' ? step : x))
  const unsure = blind(v) && !m.mine && !over && !held
  const nobody = !blind(v) && !gone && !over && !held && !m.mine && !running && !reason && !mine.length
  const mood: Mood = gone ? 'lost' : mine.length || nobody ? 'mine' : over ? (ended(v) ? 'done' : 'plain') : held || reason ? 'stuck' : unsure ? 'plain' : 'good'
  const todos: HomeTodo[] = gone || (unsure && lost(v, 'kite')) ? [{ ...step, title: '', label: t('delivery.act.retry'), act: 'retry', second: undefined }]
    : nobody ? [step]
    : mood === 'stuck' ? [held ? step : { id: 'stopped', title: reason, from: one ? lt(one.title) : '', label: t('delivery.home.progress'), go: { page: 'sessions', id: one?.id } }]
    : mine

  const today = v.daily?.[v.daily.length - 1] ?? 0
  const sub = mood === 'lost' || (mood === 'plain' && !v.superseded) ? ''
    : v.superseded ? t('delivery.head.superseded')
    : v.noRecord ? t('delivery.noRecord')
    : v.step === 'develop' && v.daily ? (today ? t('delivery.home.today', { n: today }) : t('delivery.home.todayNone'))
    : mood === 'good' ? (v.step === 'plan' ? t('delivery.stage.writing') : m.text)
    : ''

  const judged = current(v).some((i) => ['passed', 'failed', 'unknown'].includes(i.status))
  const figure = gone || v.noRecord ? undefined
    : m.phase === 1 && total(v) ? { a: met(v), b: total(v), label: t('delivery.home.of.develop') }
    : m.phase > 1 && judged ? { a: passed(v), b: current(v).length, label: t('delivery.home.of.passed') }
    : m.phase === 2 && handedIn(v) ? { a: handedIn(v), b: current(v).length, label: t('delivery.home.of.submitted') }
    : undefined
  return {
    mood, phase: m.phase, sub, busy, figure, stages: stagesOf(v), todos, entries: entriesOf(v),
    title: gone ? t('delivery.cant', { source: t(`delivery.source.${(['robin', 'flicker'] as const).find((x) => lost(v, x)) ?? 'github'}`) }) : over && mood !== 'mine' ? stateName(v) : mood === 'plain' ? m.text : t(`delivery.home.${mood as 'good'}`),
    look: mood === 'good' || (mood === 'plain' && !todos.length) ? { label: t('delivery.home.progress') } : mood === 'done' ? { label: t('delivery.act.viewRelease'), act: 'viewRelease' } : undefined,
  }
}

export const calm = () => typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches

/** 换层之前给首页留个影，展开时垫在下面，免得里层先闪出来。 */
export function still(home: HTMLElement | null | undefined) {
  if (!home || calm() || document.hidden) return
  const r = home.getBoundingClientRect()
  const el = home.cloneNode(true) as HTMLElement
  el.setAttribute('aria-hidden', 'true')
  el.inert = true
  el.classList.add('delivery-still')
  Object.assign(el.style, { left: `${r.left}px`, top: `${r.top}px`, width: `${r.width}px`, height: `${r.height}px` })
  return el
}
/** 从入口那一块展开到整个内容区；返回时收回去。 */
export function unfold(root: HTMLElement, from: DOMRect, to: DOMRect, under?: HTMLElement) {
  if (calm() || document.hidden) return
  const el = document.createElement('div')
  el.className = 'delivery-ghost'
  root.append(...(under ? [under, el] : [el]))
  const box = (r: DOMRect) => ({ left: `${r.left}px`, top: `${r.top}px`, width: `${r.width}px`, height: `${Math.min(r.height, innerHeight - r.top)}px` })
  const end = () => { el.remove(); under?.remove() }
  const easing = 'cubic-bezier(.3, .7, .2, 1)'
  el.animate([box(from), box(to)], { duration: 260, easing, fill: 'both' }).finished.then(() => {
    under?.remove()
    return el.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 160, easing: 'ease-out', fill: 'both' }).finished
  }).then(end, end)
}
