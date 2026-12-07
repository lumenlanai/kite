// 想请你看一眼的页面（`kind=view` 的待决项）在网页里的本地记录，与字段级合并规则。
//
// 同一条记录会从三处到达：列表（GET /decisions）、WS 的 decision.updated 帧、本机刚做的操作。它们可能乱序，
// 所以不能「后到的覆盖先到的」，而要逐字段合并：
//   - 内容字段（路径 / 名称 / 说明 / 智能体）取 revision 大的；
//   - surfacedAt 非空者胜，任何后到的帧或列表都不能把它清回空；
//   - status 终态者胜（待决项只会 pending → 终态，不会回头）。
// 是否要提示用户只看合并后的 `pending ∧ surfacedAt 为空`，与这一帧是「新到」还是「内容更新」无关。
import type { DebugAsk } from '../api/debugTunnels'
import type { DecisionStatus, DecisionView, DecisionViewPage } from '../wire/events'

export interface ViewRecord {
  id: string
  status: DecisionStatus
  createdAt: string
  expiresAt?: string
  answeredAt?: string
  withdrawnBy?: 'asker' | 'user' | 'relay'
  surfacedAt?: string
  sessionId?: string
  revision: number
  page: DecisionViewPage
}

const isTerminalStatus = (s: DecisionStatus): boolean => s !== 'pending'

/** 线上的一条待决项 → 本地记录；不是页面类、或缺了要看的那一页，返回 null。 */
export function viewRecordOf(d: DecisionView | null | undefined): ViewRecord | null {
  if (!d || d.kind !== 'view' || typeof d.id !== 'string' || !d.id || !d.view) return null
  const page = d.view
  if (!page.machineId || !Number.isInteger(page.port) || page.port <= 0) return null
  return {
    id: d.id,
    status: d.status,
    createdAt: d.createdAt,
    expiresAt: d.expiresAt,
    answeredAt: d.answeredAt,
    withdrawnBy: d.withdrawnBy,
    surfacedAt: d.surfacedAt || undefined,
    sessionId: d.sessionId,
    revision: Number.isFinite(page.revision) ? page.revision : 0,
    page: { ...page },
  }
}

/** 字段级合并：prev 是已有的，next 是刚到的；两个方向换序结果相同（除两个都是终态且不一致时保留先到的终态）。 */
export function mergeViewRecord(prev: ViewRecord | undefined, next: ViewRecord): ViewRecord {
  if (!prev) return next
  const ended = prev.page.availability === 'ended' ? prev : next.page.availability === 'ended' ? next : null
  const terminal = ended || (isTerminalStatus(prev.status) ? prev : isTerminalStatus(next.status) ? next : null)
  return {
    id: prev.id,
    status: terminal ? terminal.status : 'pending',
    createdAt: prev.createdAt || next.createdAt,
    expiresAt: prev.expiresAt || next.expiresAt,
    answeredAt: terminal ? terminal.answeredAt : prev.answeredAt || next.answeredAt,
    withdrawnBy: terminal ? terminal.withdrawnBy : prev.withdrawnBy || next.withdrawnBy,
    surfacedAt: prev.surfacedAt || next.surfacedAt,
    sessionId: prev.sessionId || next.sessionId,
    revision: Math.max(prev.revision, next.revision),
    page: { ...(next.revision > prev.revision ? next.page : prev.page), ...(ended ? { availability: 'ended' as const } : {}) },
  }
}

/** 本地记录 → 界面用的页面请求（卡片、牌堆、「调试」页共用这一形状）。 */
export function askOfRecord(r: ViewRecord): DebugAsk {
  return {
    id: r.id,
    machineId: r.page.machineId,
    machineLabel: r.page.machineLabel || r.page.machineId,
    agent: r.page.agent || undefined,
    port: r.page.port,
    path: r.page.path || undefined,
    title: r.page.title || undefined,
    note: r.page.note || undefined,
    reviewFocus: r.page.reviewFocus?.items?.length ? r.page.reviewFocus : undefined,
    sessionId: r.sessionId || undefined,
    createdAt: r.createdAt,
    surfacedAt: r.surfacedAt,
  }
}
