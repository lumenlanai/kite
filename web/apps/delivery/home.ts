// 首页的结论：总体怎么样、有什么要用户管、四个入口各说哪一个数字。全部由版本数据现算。
import accept from './icons/accept.svg'
import develop from './icons/develop.svg'
import done from './icons/done.svg'
import good from './icons/good.svg'
import idle from './icons/idle.svg'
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

export type Mood = 'good' | 'mine' | 'stuck' | 'idle' | 'lost' | 'done'
export const MOOD: Record<Mood, string> = { good, mine, stuck, idle, lost: lostIcon, done }
export const STAGE: Record<Stage['key'], string> = { plan, develop, accept, release }
export type Entry = 'sessions' | 'reqs' | 'output' | 'accept'
export const ENTRY: Record<Entry, string> = { sessions, reqs, output, accept }
export const ENTRIES: Entry[] = ['sessions', 'reqs', 'output', 'accept']

export interface HomeTodo extends Waiting { second?: DeliveryAct }
export interface Home {
  mood: Mood
  phase: Phase
  title: string
  sub: string
  /** 有人在干活：图形持续有动感 */
  busy: boolean
  /** 当前这一段做到多少 */
  figure?: { a: number; b: number; label: string }
  stages: Stage[]
  todos: HomeTodo[]
  entries: Record<Entry, string>
}

const ROLE = ['plan', 'dev', 'accept', 'accept'] as const
export function homeOf(v: DeliveryVersion): Home {
  const m = moveOf(v)
  const here = byRole(v, ROLE[m.phase])
  const busy = !v.releasedAt && count(here, 'running') > 0
  const stalled = v.releasedAt || v.superseded ? [] : here.filter((s) => s.state === 'stalled')
  const gone = m.act === 'retry' || (v.step === 'develop' && lost(v, 'kite'))
  const ready = v.step === 'passed' || v.step === 'releasable'
  const waitsForCandidate = v.step === 'develop' && !!total(v) && met(v) === total(v)

  // 要我管的：本来就等我的，加上停下来的；没有人在往下做时，下一步也得我来推
  const step: HomeTodo = { id: `step/${v.step}`, title: m.text, from: '', label: t(actLabel(m.act)), act: m.act, second: m.second }
  let todos: HomeTodo[] = waitingOf(v).map((x) => (x.id === 'step' ? step : x))
  if (v.superseded) todos = []
  else if (gone) todos = [{ ...step, title: '', label: t('delivery.act.retry'), act: 'retry' }]
  else {
    if (!m.mine && v.step !== 'done' && !waitsForCandidate && (STEPS[v.step].stuck || (!busy && !stalled.length && !todos.length))) todos = [step, ...todos]
    todos = [...stalled.map((s) => ({ id: s.id, sessionId: s.id, title: t('delivery.home.stalled', { title: lt(s.title) }), from: `${s.agent} · ${lt(s.machine)}`, minutes: s.minutes, label: t('delivery.act.openSession') })), ...todos]
  }

  const nobody = (v.step === 'develop' || v.step === 'plan') && !busy && !waitsForCandidate
  const mood: Mood = gone ? 'lost' : STEPS[v.step].stuck || stalled.length ? 'stuck' : v.step === 'done' ? 'done' : nobody && !count(here, 'waiting') ? 'idle' : todos.length ? 'mine' : 'good'
  const source = m.act === 'retry' ? (lost(v, 'robin') ? 'robin' : 'flicker') : 'kite'
  const title = mood === 'lost' ? t('delivery.cant', { source: t(`delivery.source.${source}`) })
    : v.releasedAt ? t('delivery.home.done')
    : ready ? t('delivery.home.ready')
    : mood === 'mine' ? t(todos.length > 1 ? 'delivery.home.mine' : 'delivery.home.mineOne', { n: todos.length })
    : mood === 'idle' ? t(v.step === 'plan' ? 'delivery.home.none' : 'delivery.home.idle')
    : t(`delivery.home.${mood}`)
  const today = v.daily?.[v.daily.length - 1] ?? 0
  const sub = v.superseded ? t('delivery.head.superseded')
    : v.releasedAt ? t('delivery.head.released', { at: lt(v.releasedAt) })
    : m.phase > 1 && v.candidate ? t('delivery.head.candidate', { c: v.candidate, at: lt(v.candidateAt) })
    : waitsForCandidate ? t('delivery.head.noCandidate')
    : v.step === 'develop' && v.daily && !lost(v, 'robin') ? (today ? t('delivery.home.today', { n: today }) : t('delivery.home.todayNone'))
    : ''

  const judged = v.items.some((i) => ['passed', 'failed', 'unknown'].includes(i.status))
  const handed = v.items.filter((i) => !['missing', 'todo'].includes(i.status)).length
  const failed = v.items.filter((i) => i.status === 'failed').length
  const unknown = v.items.filter((i) => i.status === 'unknown').length
  const figure = mood === 'lost' || v.noRecord ? undefined
    : m.phase === 1 && total(v) ? { a: met(v), b: total(v), label: t('delivery.home.of.develop') }
    : m.phase > 1 && judged ? { a: passed(v), b: v.items.length, label: t('delivery.home.of.passed') }
    : m.phase === 2 && handed ? { a: handed, b: v.items.length, label: t('delivery.home.of.submitted') }
    : undefined

  const run = v.sessions.filter((s) => s.state === 'running').length
  const left = total(v) - met(v)
  const github = !lost(v, 'github') && !v.noRepo
  const packs = v.candidate && github ? v.packages.length : 0
  const no = t('delivery.entry.lost')
  return {
    mood, phase: m.phase, title, sub, busy, figure, stages: stagesOf(v), todos,
    entries: {
      sessions: lost(v, 'kite') ? no : run ? t(run > 1 ? 'delivery.entry.running' : 'delivery.entry.runningOne', { n: run }) : t('delivery.entry.nobody'),
      reqs: lost(v, 'robin') ? no : !v.requirements.length ? t('delivery.entry.noReqs') : left ? t('delivery.entry.left', { n: left }) : t('delivery.entry.allMet'),
      output: lost(v, 'github') ? no : packs ? t('delivery.entry.packages', { n: packs }) : github && v.pulls.length ? t(v.pulls.length > 1 ? 'delivery.entry.pulls' : 'delivery.entry.pullsOne', { n: v.pulls.length }) : v.files.length ? t('delivery.made.files', { n: v.files.length }) : t('delivery.entry.noOutput'),
      accept: lost(v, 'flicker') ? no : v.noRecord ? t('delivery.entry.noRecord') : failed ? t('delivery.entry.failed', { n: failed }) : unknown ? t('delivery.entry.unknown', { n: unknown }) : judged ? t('delivery.entry.passed') : handed ? t('delivery.entry.submitted', { a: handed, b: v.items.length }) : t('delivery.entry.notYet'),
    },
  }
}

export const calm = () => typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches

/** 从入口那一块展开到整个内容区；返回时收回去。 */
export function unfold(root: HTMLElement, from: DOMRect, to: DOMRect) {
  if (calm() || document.hidden) return
  const el = document.createElement('div')
  el.className = 'delivery-ghost'
  root.append(el)
  const box = (r: DOMRect) => ({ left: `${r.left}px`, top: `${r.top}px`, width: `${r.width}px`, height: `${Math.min(r.height, innerHeight - r.top)}px` })
  const end = () => el.remove()
  el.animate([{ ...box(from), opacity: 1 }, { ...box(to), opacity: 1, offset: 0.72 }, { ...box(to), opacity: 0 }], { duration: 420, easing: 'cubic-bezier(.3, .7, .2, 1)', fill: 'both' }).finished.then(end, end)
}
