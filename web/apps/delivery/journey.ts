// 历程：把一份里程碑清单排成「主版本，后面跟着它的修复版」。位置只由版本号决定，日期晚到时谁也不挪动。
import { homeOf } from './home'
import { locale, lt, t } from './i18n'
import type { DeliveryMilestone, DeliveryProduct } from './types'
import { begun, met, stateOf, total } from './work'

export interface Stop {
  /** 写进地址的编号：平时就是版本号，放弃的可能和别的版本重号，用它自己的编号 */
  id: string
  version: string
  name: string
  /** 名称里第一个停顿之前的部分，放在窄的地方 */
  short: string
  goal: string
  state: DeliveryMilestone['status']
  date?: string
  /** 比上一个主版本晚发布几天；两版的发布日期缺一个就没有 */
  days?: number
  met?: number
  total?: number
  handed: number
  /** 当前版本所在的这一版（可能是修复版） */
  now: boolean
  fixes: Stop[]
  /** 正在做的：四段各做到多少，和首页的环一样 */
  ring?: { fills: number[]; phase: number; mood: string }
}

const parts = (v: string) => (v.match(/\d+/g) ?? []).map(Number)
export function compare(a: string, b: string) {
  const x = parts(a), y = parts(b)
  for (let i = 0; i < 3; i++) if ((x[i] ?? 0) !== (y[i] ?? 0)) return (x[i] ?? 0) - (y[i] ?? 0)
  return 0
}
const line = (v: string) => parts(v).slice(0, 2).join('.')
/** 名称前面常常重复写着版本号，去掉。 */
const plain = (name: string) => name.replace(/^v?\d+(\.\d+)*\s*[·:：\-—]?\s*/i, '').trim()
const clip = (name: string) => name.split(/[：:，,；;。]/)[0].trim()
const sentence = (goal: string) => goal.replace(/^[①-⑳]\s*/, '').split(/[。；\n]|\. /)[0].trim()

function stop(m: DeliveryMilestone): Stop {
  const name = plain(lt(m.name))
  return { id: m.status === 'abandoned' ? m.id : m.version, version: m.version, name, short: clip(name), goal: sentence(lt(m.goal)), state: begun(m.status, m.met), date: m.releasedAt, met: m.met, total: m.total === undefined ? undefined : m.total - (m.handedOff ?? 0), handed: m.handedOff ?? 0, now: false, fixes: [] }
}
const day = (s: string) => { const [y, m, d] = s.split('-').map(Number); return new Date(y, m - 1, d) }

/** 从旧到新排好的主版本。放弃的默认不在里面。 */
export function stopsOf(p: DeliveryProduct, dropped = false): Stop[] {
  const all = p.journey.items.map(stop)
  const live = p.versions[0]
  for (const v of p.versions) {
    if (v.step === 'setup' || (v.step === 'plan' && !v.requirements.length) || all.some((s) => s.state !== 'abandoned' && s.version === v.version)) continue
    all.push(stop({ id: v.version, version: v.version, status: stateOf(v), met: v.requirements.filter((r) => r.met && !r.handoff).length, total: v.requirements.length, handedOff: v.requirements.filter((r) => r.handoff).length }))
  }
  const mine = all.find((s) => s.state !== 'abandoned' && s.version === live.version)
  if (mine && !live.loading) {
    const h = homeOf(live)
    mine.state = stateOf(live)
    mine.met = met(live)
    mine.total = total(live)
    mine.handed = live.requirements.length - total(live)
    mine.ring = { fills: h.stages.map((s) => s.fill), phase: h.phase, mood: h.mood }
  }
  // 当前版本是主版本就标主版本，是修复版就标那一个修复版；不能把整条线的头标成当前。
  for (const s of all) s.now = s === mine
  const lines = new Map<string, Stop[]>()
  for (const s of all.filter((x) => x.state !== 'abandoned')) lines.set(line(s.version), [...(lines.get(line(s.version)) ?? []), s])
  const mains = [...lines.values()].map((group) => {
    const [head, ...fixes] = group.sort((a, b) => compare(a.version, b.version))
    head.fixes = fixes
    return head
  }).sort((a, b) => compare(a.version, b.version))
  mains.forEach((s, i) => {
    const last = mains[i - 1]?.date
    const days = s.date && last ? Math.round((+day(s.date) - +day(last)) / 864e5) : -1
    if (days >= 0) s.days = days
  })
  // 放弃的排在同号的前面：先放弃，才有后来的那一版
  return dropped ? [...all.filter((x) => x.state === 'abandoned'), ...mains].sort((a, b) => compare(a.version, b.version)) : mains
}
export const find = (stops: Stop[], id?: string) => {
  for (const s of stops) {
    if (id === undefined ? s.now : s.id === id) return { main: s, one: s }
    const f = s.fixes.find((x) => (id === undefined ? x.now : x.id === id))
    if (f) return { main: s, one: f }
  }
  return undefined
}

const MONTHS = 'Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec'.split(' ')
export function when(date: string, how: 'full' | 'day' | 'month' | 'short') {
  const [y, m, d] = date.split('-').map(Number)
  if (locale.value === 'en') return how === 'month' ? MONTHS[m - 1] : how === 'day' ? `${MONTHS[m - 1]} ${d}` : `${MONTHS[m - 1]} ${d}, ${y}`
  if (how === 'short') return `${y}.${m}.${d}`
  return how === 'month' ? `${m} 月` : how === 'day' ? `${m} 月 ${d} 日` : `${y} 年 ${m} 月 ${d} 日`
}
/** 读屏念的一整句：版本、状态、日期、名称。 */
export const spoken = (s: Stop) => [s.version, t(`delivery.journey.${s.state}`), s.date && when(s.date, 'full'), s.name].filter(Boolean).join(locale.value === 'en' ? ', ' : '，')

/** 每一站算在哪个月：没有日期的跟着前一站，不另写日期；排在当前版本之后、一直到最后的计划才算「接下来」，夹在中间的不把一个月切成两段。 */
export const monthsOf = (stops: Stop[]) => {
  let m = stops.find((s) => s.date)?.date?.slice(0, 7) ?? ''
  const current = (s: Stop) => s.now || s.fixes.some((f) => f.now)
  const now = stops.findIndex(current), next = (i: number) => i > now && stops.slice(i).every((s) => s.state === 'planned')
  return stops.map((s, i) => (next(i) ? 'next' : current(s) && !s.date ? 'now' : (m = s.date?.slice(0, 7) ?? m)))
}
/** 相邻、同一个键的合成一段。 */
export function spans<T extends string>(keys: T[]) {
  const out: { key: T; from: number; to: number }[] = []
  keys.forEach((key, i) => { const last = out[out.length - 1]; if (last?.key === key) last.to = i; else out.push({ key, from: i, to: i }) })
  return out
}
