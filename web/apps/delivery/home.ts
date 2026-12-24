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
import { lt, t } from './i18n'
import { STEPS, actLabel, type Phase } from './steps'
import type { DeliveryAct, DeliveryVersion } from './types'
import { byRole, count, lost, met, moveOf, passed, stagesOf, total, waitingOf, type Stage, type Waiting } from './work'

export type Mood = 'good' | 'mine' | 'stuck' | 'lost' | 'done'
export const MOOD: Record<Mood, string> = { good, mine, stuck, lost: lostIcon, done }
export const STAGE: Record<Stage['key'], string> = { plan, develop, accept, release }
export type Entry = 'sessions' | 'reqs' | 'output' | 'accept'
export const ENTRY: Record<Entry, string> = { sessions, reqs, output, accept }
export const ENTRIES: Entry[] = ['sessions', 'reqs', 'output', 'accept']

export interface HomeTodo extends Waiting { second?: DeliveryAct; /** 去第二层看，而不是打开原处 */ go?: Entry }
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
  entries: Record<Entry, string>
}

const ROLE = ['plan', 'dev', 'accept', 'accept'] as const
export function homeOf(v: DeliveryVersion): Home {
  const m = moveOf(v)
  const here = byRole(v, ROLE[m.phase])
  const running = count(here, 'running')
  const busy = !v.releasedAt && running > 0
  const over = v.step === 'done' || !!v.superseded
  const blind = lost(v, 'kite')
  const gone = m.act === 'retry'

  // 总体取第一个命中的：读不到、等你、已发布、卡住、顺利。验收不通过、下不了结论、提交不一致算卡住，不因没人在跑改说成等你。
  const step: HomeTodo = { id: `step/${v.step}`, title: m.text, from: '', label: t(actLabel(m.act)), act: m.act, second: m.second }
  const stopped = over ? 0 : count(here, 'stalled')
  const offline = over ? 0 : count(here, 'offline')
  const reason = stopped ? t(stopped > 1 ? 'delivery.home.stopped' : 'delivery.home.stoppedOne', { n: stopped }) : offline ? t(offline > 1 ? 'delivery.home.offline' : 'delivery.home.offlineOne', { n: offline }) : ''
  const held = !!STEPS[v.step].stuck
  const mine: HomeTodo[] = v.superseded || gone ? [] : waitingOf(v).map((x) => (x.id === 'step' ? step : x))
  const nobody = !blind && !gone && !over && !held && !m.mine && !running && !reason && !mine.length
  const mood: Mood = gone || (blind && !m.mine && !over && !held) ? 'lost' : mine.length || nobody ? 'mine' : over ? 'done' : held || reason ? 'stuck' : 'good'
  const todos: HomeTodo[] = mood === 'lost' ? [{ ...step, title: '', label: t('delivery.act.retry'), act: 'retry', second: undefined }]
    : nobody ? [step]
    : mood === 'stuck' ? [held ? step : { id: 'stopped', title: reason, from: '', label: t('delivery.home.progress'), go: 'sessions' }]
    : mine

  const today = v.daily?.[v.daily.length - 1] ?? 0
  const sub = mood === 'lost' ? ''
    : mood === 'good' ? m.text
    : v.superseded ? t('delivery.head.superseded')
    : v.noRecord ? t('delivery.noRecord')
    : v.releasedAt ? t('delivery.head.released', { at: lt(v.releasedAt) })
    : m.phase > 1 && v.candidate ? t('delivery.head.candidate', { c: v.candidate, at: lt(v.candidateAt) })
    : v.step === 'develop' && v.daily ? (today ? t('delivery.home.today', { n: today }) : t('delivery.home.todayNone'))
    : ''

  const judged = v.items.some((i) => ['passed', 'failed', 'unknown'].includes(i.status))
  const handed = v.items.filter((i) => !['missing', 'todo'].includes(i.status)).length
  const figure = gone || v.noRecord ? undefined
    : m.phase === 1 && total(v) ? { a: met(v), b: total(v), label: t('delivery.home.of.develop') }
    : m.phase > 1 && judged ? { a: passed(v), b: v.items.length, label: t('delivery.home.of.passed') }
    : m.phase === 2 && handed ? { a: handed, b: v.items.length, label: t('delivery.home.of.submitted') }
    : undefined
  return {
    mood, phase: m.phase, title: gone ? t('delivery.cant', { source: t(`delivery.source.${lost(v, 'robin') ? 'robin' : 'flicker'}`) }) : mood === 'lost' ? m.text : t(`delivery.home.${mood}`), sub, busy, figure, stages: stagesOf(v), todos,
    look: mood === 'good' ? { label: t('delivery.home.progress') } : mood === 'done' ? { label: t('delivery.act.viewRelease'), act: 'viewRelease' } : undefined,
    entries: {
      sessions: blind || !v.sessions.length ? '—' : `${v.sessions.filter((s) => s.state === 'running').length}`,
      reqs: lost(v, 'robin') || !total(v) ? '—' : `${met(v)}/${total(v)}`,
      output: v.releasedAt ? v.version : v.candidate ?? '—',
      accept: lost(v, 'flicker') || v.noRecord || !handed ? '—' : `${judged ? passed(v) : handed}/${v.items.length}`,
    },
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
