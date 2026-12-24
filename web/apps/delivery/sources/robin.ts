// 知更：里程碑、要求、要修的条目。
import type { LocalText } from '../../../src/wire/events'
import { versionIn, week } from '../texts'
import type { DeliveryFix, DeliveryMilestone, DeliveryRequirement } from '../types'
import { pages, read, type Caller } from './kite'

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
export async function repaired(app: Caller, projectId: string, roundId: string): Promise<boolean> {
  return (await read<{ items: RawMilestone[] }>(app, 'robin_list_milestones', { projectId, view: 'summary', query: roundId, limit: 5 })).items.some((m) => m.status !== 'abandoned')
}

export interface Project { value: string; label: string; repo?: string }
export async function projects(app: Caller): Promise<Project[]> {
  const raw = await pages((offset, limit) => read<{ items: { project: { id: string; name: string; repo?: { owner?: string; name?: string } } }[] }>(app, 'robin_list_projects', { offset, limit }).then((r) => r.items), 16, 256)
  return raw.map(({ project: p }) => ({ value: p.id, label: p.name, repo: p.repo?.owner && p.repo.name ? `${p.repo.owner}/${p.repo.name}` : undefined }))
}
