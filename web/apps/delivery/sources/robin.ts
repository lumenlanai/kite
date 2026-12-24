// 里程碑、要求、要修的条目。
import type { LocalText } from '../../../src/wire/events'
import { t, type MessageKey } from '../i18n'
import { versionIn, week } from '../texts'
import type { DeliveryFix, DeliveryMilestone, DeliveryRequirement } from '../types'
import { pages, read, Unsaved, write, type Caller } from './kite'

const text = (s = ''): LocalText => ({ zh: s, en: s })

export interface Milestone {
  id: string; version: string; name: LocalText; status: DeliveryMilestone['status']
  /** 还没做完、也没放弃 */
  open: boolean
  met: number; total: number; handedOff: number
}
interface RawMilestone { id: string; name: string; status: 'planned' | 'active' | 'suspended' | 'closed' | 'abandoned'; criteria?: { total: number; met: number; handedOff: number } }
const STATUS = { planned: 'planned', active: 'active', suspended: 'planned', closed: 'released', abandoned: 'abandoned' } as const
const RANK = { active: 0, planned: 1, suspended: 1, closed: 2, abandoned: 3 }

/** 全部里程碑；名称开头没有版本号的不算一版，同一版本号有几条时取还在做的那条。 */
export async function milestones(app: Caller, projectId: string): Promise<Milestone[]> {
  const raw = await pages((offset, limit) => read<{ items: RawMilestone[] }>(app, 'robin_list_milestones', { projectId, view: 'summary', offset, limit }).then((r) => r.items), 32, 1024)
  const seen = new Set<string>()
  return [...raw].sort((a, b) => RANK[a.status] - RANK[b.status]).flatMap((m) => {
    const version = versionIn(m.name, true)
    if (!version || (m.status !== 'abandoned' && seen.has(version))) return []
    if (m.status !== 'abandoned') seen.add(version)
    const c = m.criteria ?? { total: 0, met: 0, handedOff: 0 }
    return [{ id: m.id, version, name: text(m.name), status: STATUS[m.status], open: m.status !== 'closed' && m.status !== 'abandoned', ...c }]
  })
}

export interface MilestoneDetail { requirements: DeliveryRequirement[]; daily: number[]; goal?: LocalText; /** 转到的里程碑编号，按要求编号记 */ handoffs: Record<string, string> }
interface RawDetail { goal?: string; closeCriteria?: { code: string; text: string; met: boolean; evidenceRef?: string; confirmedAt?: string; handoff?: { toMilestoneId: string } }[] }
export async function milestone(app: Caller, projectId: string, milestoneId: string, at: (iso: string) => LocalText): Promise<MilestoneDetail> {
  const m = await read<RawDetail>(app, 'robin_get_milestone', { projectId, milestoneId })
  const list = m.closeCriteria ?? []
  return {
    requirements: list.map((c) => ({ id: c.code, text: text(c.text), met: c.met && !c.handoff, handoff: c.handoff && text(), at: c.confirmedAt ? at(c.confirmedAt) : undefined, evidence: c.evidenceRef || undefined })),
    handoffs: Object.fromEntries(list.flatMap((c) => (c.handoff ? [[c.code, c.handoff.toMilestoneId]] : []))),
    daily: week(list.flatMap((c) => (c.met && c.confirmedAt ? [c.confirmedAt] : []))),
    goal: goalOf(m.goal),
  }
}
/** 目标只取第一句；太长，或带着编号、路径、链接的，是写给内部看的，不给。 */
export function goalOf(goal = ''): LocalText | undefined {
  const first = goal.trim().split(/[。；\n]|\. /)[0].trim()
  const inner = /https?:|[\w.-]+\/[\w.-]+|`|#\d|\b[A-Z]{1,8}-?\d+\b|\b(?:tk|mls|prj|run)[-_]\w+|[①-⑳]/
  return first && [...first].length <= 80 && !inner.test(first) ? text(first) : undefined
}

/** 从验收结果记过来的条目；ref 是记的时候写下的来处。 */
export interface Recorded { ref: string; fix: DeliveryFix }
interface RawPlanItem { id: string; title: string; detail?: string; status: string; acceptance?: { text: string }[]; origin?: { kind?: string; ref?: string } }
export async function recorded(app: Caller, projectId: string, milestoneId: string): Promise<Recorded[]> {
  const raw = await pages((offset, limit) => read<{ items: RawPlanItem[] }>(app, 'robin_list_plan_items', { projectId, milestoneId, offset, limit }).then((r) => r.items), 16, 256)
  return raw.filter((x) => x.origin?.kind === 'xunzhi' && x.status !== 'dropped').map((x) => ({
    ref: x.origin!.ref ?? '',
    fix: { id: x.id, title: text(x.title), done: text(x.acceptance?.map((a) => a.text).join('\n') || x.detail), redline: false, status: x.status === 'done' ? 'fixed' : 'recorded' },
  }))
}
/** 已经为这一轮建过修复里程碑没有：目标里写着这一轮的链接。 */
export async function repaired(app: Caller, projectId: string, roundId: string): Promise<string> {
  const m = (await read<{ items: RawMilestone[] }>(app, 'robin_list_milestones', { projectId, view: 'summary', query: roundId, limit: 5 })).items.find((x) => x.status !== 'abandoned')
  return m ? versionIn(m.name, true) || m.name : ''
}
/** 这条来处说的是不是这一轮的这一条：轮次和条目编号都要在。 */
export const cites = (ref: string, roundId: string, itemId: string) => ref.includes(roundId) && ref.split(/[^\w.-]+/).includes(itemId)

// ── 把没通过的条目记过来 ──
// 知更不会替我们认出重复的，所以写之前先查，没收到回应也再查一次。
export interface Fix { id: string; /** 没通过的那一条原文 */ title: string; /** 怎样算修好 */ text: string }
export interface From { id: string; page: string; version: string }
/** 记到了哪里；没记上的写明原因，知道是哪一条就记在那一条上。 */
export interface Kept { name: string; why?: MessageKey; items?: Record<string, MessageKey> }
const LIMIT = 32
const cut = (s: string, n: number) => ([...s].length > n ? `${[...s].slice(0, n - 1).join('')}…` : s)
/** 下一个没有被占用的修复版本号。 */
export function nextPatch(version: string, taken: string[]): string {
  let next = version
  do next = next.replace(/\d+$/, (x) => String(+x + 1)); while (taken.includes(next))
  return next
}
const live = async (app: Caller, projectId: string) => (await milestones(app, projectId)).filter((m) => m.status !== 'abandoned')

/** 已经发布：建一条计划中的修复里程碑，同一轮只建一条。 */
export async function draftRepair(app: Caller, projectId: string, from: From, fixes: Fix[], released: string[]): Promise<Kept> {
  for (let tries = 0; ; tries++) {
    const had = await repaired(app, projectId, from.id)
    if (had) return { name: had }
    const all = await live(app, projectId), taken = [...all.map((m) => m.version), ...released], name = nextPatch(from.version, taken)
    const parent = all.find((m) => m.version === from.version.replace(/\d+$/, '0'))
    if (!parent) return { name, why: 'delivery.err.parent' }
    if (fixes.length > LIMIT) return { name, why: 'delivery.err.tooMany' }
    const goal = [t('delivery.fixes.goal', { version: from.version, url: from.page }), ...fixes.map((f) => `- ${cut(f.title, 100)}`)].join('\n')
    try {
      await write(app, 'robin_draft_milestone', { projectId, parentMilestoneId: parent.id, name: t('delivery.fixes.name', { name, version: from.version }), goal, closeCriteria: fixes.map((f, i) => ({ code: `C${i + 1}`, text: f.text })) })
      return { name }
    } catch (e) {
      const made = await repaired(app, projectId, from.id)
      if (made) return { name: made }
      if (!(e instanceof Unsaved)) throw e
      // 刚好被别人占了这个版本号：换下一个
      if (tries < 2 && e.code === 'invalid_params' && (await live(app, projectId)).some((m) => m.version === name)) continue
      if (!e.content) return { name, why: e.text }
      return fixes.length === 1 ? { name, items: { [fixes[0].id]: e.text } } : { name, why: e.code === 'invalid_params' ? 'delivery.err.oneRefused' : 'delivery.err.oneHuman' }
    }
  }
}
/** 还没发布：在当前里程碑下各记一条，已经记过的跳过。 */
export async function draftFixes(app: Caller, projectId: string, from: From, fixes: Fix[]): Promise<Kept> {
  const m = (await live(app, projectId)).find((x) => x.version === from.version), kept: Kept = { name: from.version }
  if (!m) return { ...kept, why: 'delivery.err.noMilestone' }
  if (!m.open) return { ...kept, why: 'delivery.err.closed' }
  const has = async (id: string) => (await recorded(app, projectId, m.id)).some((x) => cites(x.ref, from.id, id))
  const known = await recorded(app, projectId, m.id), items: Record<string, MessageKey> = {}
  for (const f of fixes) {
    if (known.some((x) => cites(x.ref, from.id, f.id))) continue
    try {
      await write(app, 'robin_draft_plan_item', { projectId, milestoneId: m.id, title: cut(f.title, 200), acceptance: [{ code: 'AC-1', text: f.text }], origin: { kind: 'xunzhi', ref: `${from.page} ${f.id}` } })
    } catch (e) {
      if (await has(f.id)) continue
      if (!(e instanceof Unsaved)) throw e
      // 这一条要改写法，不耽误别的；其他原因再往下写也是一样
      if (!e.content) return { ...kept, why: e.text, items }
      items[f.id] = e.text
    }
  }
  return Object.keys(items).length ? { ...kept, items } : kept
}

export interface Project { value: string; label: string; repo?: string }
export async function projects(app: Caller): Promise<Project[]> {
  const raw = await pages((offset, limit) => read<{ items: { project: { id: string; name: string; repo?: { owner?: string; name?: string } } }[] }>(app, 'robin_list_projects', { offset, limit }).then((r) => r.items), 16, 256)
  return raw.map(({ project: p }) => ({ value: p.id, label: p.name, repo: p.repo?.owner && p.repo.name ? `${p.repo.owner}/${p.repo.name}` : undefined }))
}
