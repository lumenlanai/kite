// 巡枝：方案、验收轮次与结果。它只给得出项目里最新那一版的情况。
import type { Facts, Round } from '../facts'
import { versionIn } from '../texts'
import type { DeliveryItem, ItemStatus } from '../types'
import { read, type Caller } from './kite'

const SITE = 'https://flickerapp.lumenlan.com'
export const roundPage = (project: string, id: string) => `${SITE}/projects/${encodeURIComponent(project)}/runs/${encodeURIComponent(id)}`
export const versionPage = (project: string, id: string) => `${SITE}/projects/${encodeURIComponent(project)}/milestones/${encodeURIComponent(id)}`

export interface Acceptance { /** 在验的是哪一版；还没有就是空的 */ version: string; page: string; plan: Facts['plan']; /** 读方案全文时用 */ ask?: { planId?: string; versionId?: string }; round?: string }
interface RawPlan { planId?: string; versionId?: string; state: string; digest: string }
interface RawBriefing {
  milestone?: string; version?: string; round?: RawRound; plans?: { draft?: RawPlan | null; effective?: RawPlan | null }
  latestConfirmation?: { state: string; digest: string } | null
}
export async function acceptance(app: Caller, project: string): Promise<Acceptance> {
  const b = await read<RawBriefing>(app, 'flicker_get_briefing', { project })
  const draft = b.plans?.draft, done = b.plans?.effective, asked = b.latestConfirmation
  const plan = draft?.state === 'pending_confirmation' ? 'waiting'
    : done ? 'effective'
    : draft && asked && ['rejected', 'expired'].includes(asked.state) && asked.digest === draft.digest ? 'rejected' : 'none'
  return { version: versionIn(b.version ?? ''), page: b.milestone ? versionPage(project, b.milestone) : '', plan, ask: draft && plan !== 'effective' ? { planId: draft.planId } : done ? { versionId: done.versionId } : undefined, round: b.round?.runId }
}

interface RawRound { runId: string; buildDigest: string; sourceCommit?: string; state: string; total: number; submitted: number; outstanding: number; plan?: { basisChanged?: boolean }; startedAt?: string }
interface RawItem { itemId: string; criterionId?: string; statement: string; redline: boolean; verifyStage: string; status: string; evidenceCount: number }
interface RawDetail extends RawRound {
  verdict?: { verdict: string; redlineBreached: boolean; breachedItems?: string[]; failedItems?: string[]; endReason?: string }
  items: RawItem[]
}
const VERDICT = { passed: 'passed', failed: 'failed', rejected: 'failed', inconclusive: 'unknown' } as const
const statusOf = (x: RawItem): ItemStatus => (x.status === 'passed' || x.status === 'failed' ? x.status : x.status !== 'pending' ? 'unknown' : x.evidenceCount ? 'submitted' : 'missing')
const text = (s: string) => ({ zh: s, en: s })
function roundOf(r: RawRound): Round {
  return { id: r.runId, build: r.buildDigest, commit: r.sourceCommit, planChanged: !!r.plan?.basisChanged, at: r.startedAt, total: r.total, left: r.outstanding, redline: false, bad: [], items: [] }
}
export async function round(app: Caller, project: string, runId: string): Promise<Round> {
  const r = await read<RawDetail>(app, 'flicker_get_round', { project, runId }), v = r.verdict
  return {
    ...roundOf(r),
    planChanged: !!r.plan?.basisChanged || v?.endReason === 'plan_superseded',
    verdict: v && VERDICT[v.verdict as keyof typeof VERDICT], redline: !!v?.redlineBreached,
    bad: [...new Set([...(v?.failedItems ?? []), ...(v?.breachedItems ?? [])])],
    // 发布之后才验的条目，还没有材料时不算在这一轮里
    items: r.items.filter((x) => x.verifyStage !== 'post_release' || x.evidenceCount || x.status !== 'pending').map((x): DeliveryItem => ({
      id: x.itemId, title: text(x.statement), earlier: !x.criterionId || !x.statement || undefined, redline: x.redline, status: statusOf(x), materials: x.evidenceCount, requirement: x.criterionId,
    })),
  }
}
export const rounds = async (app: Caller, project: string) => (await read<{ rounds: RawRound[] }>(app, 'flicker_list_rounds', { project })).rounds.map(roundOf)
/** 还没开轮时，方案里写的条目。 */
export async function planned(app: Caller, project: string, which: NonNullable<Acceptance['ask']>): Promise<DeliveryItem[]> {
  const { entries } = await read<{ entries?: { id: string; statement: string; redline: boolean; verifyStage: string }[] }>(app, 'flicker_get_plan', { project, ...which })
  return (entries ?? []).filter((x) => x.verifyStage !== 'post_release').map((x) => ({ id: x.id, title: text(x.statement), redline: x.redline, status: 'todo', materials: 0, requirement: x.id }))
}
export async function projects(app: Caller): Promise<{ value: string; label: string }[]> {
  return (await read<{ projects: { project: string; projectName: string }[] }>(app, 'flicker_list_projects', {})).projects.map((p) => ({ value: p.project, label: p.projectName }))
}
