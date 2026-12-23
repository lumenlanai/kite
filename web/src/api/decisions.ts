// 等你决定的 REST 客户端：智能体问你的事落在 relay 的持久待决项里，不再随一次等待过期。
// 通过账号服务的 access JWT 鉴权，和其它 REST 接口一致。
//
// 错误只往外抛「码」（DecisionApiError.code），给人看的话由 store 按码查文案、带兜底——
// relay 只回码不回文案，界面上绝不能漏出 decision_not_pending 这类字样。
import { config } from './config'
import { mockActionAskDecisions } from './actionCenter'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import { guardedFetch, isOpPwCancelled } from './opPassword'
import type { StorageCleanupApi } from '../kite-core/hooks'
import type { Cleanup } from './storageTypes'
import type { DecisionView } from '../wire/events'
import type { DebugTunnel, EndedDebugAsk } from './debugTunnels'

export class DecisionApiError extends Error {
  constructor(
    public code: string,
    public status: number,
    /** 码之外的原因（410 view.gone 时是 expired / withdrawn / answered）。 */
    public reason = '',
    /** 409 decision_not_pending 时服务端附带的现状：界面直接按它刷新，不弹错误。 */
    public decision: DecisionView | null = null,
    /** 402 media_quote_insufficient 时服务端附带的差额（灵光点）。 */
    public shortfall = 0,
  ) {
    super(code)
    this.name = 'DecisionApiError'
  }
}

async function call<T>(path: string, method: 'GET' | 'POST', body?: unknown, signal?: AbortSignal, extraHeaders?: Record<string, string>): Promise<T> {
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/decisions${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json', ...extraHeaders },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
      signal,
    })
  } catch {
    throw new DecisionApiError('network', 0)
  }
  if (!resp.ok) throw await apiError(resp)
  if (resp.status === 204) return undefined as T
  return (await resp.json().catch(() => ({}))) as T
}

async function apiError(resp: Response): Promise<DecisionApiError> {
  const data = (await resp.json().catch(() => ({}))) as { error?: unknown; code?: unknown; reason?: unknown; decision?: unknown; shortfall?: unknown }
  const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
  const current = data.decision && typeof data.decision === 'object' && typeof (data.decision as DecisionView).id === 'string' ? (data.decision as DecisionView) : null
  return new DecisionApiError(code || `http_${resp.status}`, resp.status, typeof data.reason === 'string' ? data.reason : '', current, Number.isFinite(Number(data.shortfall)) ? Number(data.shortfall) : 0)
}

// listDecisions 取待决项（默认只要还在等的）。
export async function listDecisions(status: 'pending' | 'all' = 'pending', limit?: number): Promise<DecisionView[]> {
  // dev 的 mock 分支：守门必须内联写成 import.meta.env.DEV（prod 构建里是常量 false），
  // Rollup 才会把这段连同 mockFeed 的动态 import 一起摇掉。
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.list(status)
  const q = new URLSearchParams({ status })
  if (limit) q.set('limit', String(limit))
  const data = await call<{ decisions?: DecisionView[] | null }>(`?${q.toString()}`, 'GET')
  return Array.isArray(data?.decisions) ? data.decisions : []
}

export interface InboxList {
  decisions: DecisionView[]
  /**
   * 对端认得的待决项种类。**响应里没有 kinds = 旧 relay**：它只会回提问，网页据此判定页面类请求暂不可用
   * （清掉已缓存的页面卡、禁用页面类动作、给一句降级提示）。
   */
  viewsSupported: boolean
  /** 授权类的待决卡在这一页里一张不截（汇流 SR2-5）。为 false 时（旧版服务端）缺了的卡不能当成已经结束。 */
  accessComplete: boolean
  /** 这一次没能读到的外部来源（目前只会是 `验收应用`：验收应用连不上，验收方案卡稍后再出）。没有就是空数组。 */
  unavailableSources: string[]
}

// listInbox 一次取回提问与想请你看的页面（kind=all，两类各按 limit）。旧 relay 不认识 kind 参数、
// 也不回 kinds：照样返回提问，viewsSupported=false。
export async function listInbox(status: 'pending' | 'all' = 'pending'): Promise<InboxList> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.listInbox(status)
  const q = new URLSearchParams({ status, kind: 'all' })
  const data = await call<{ decisions?: DecisionView[] | null; kinds?: unknown; unavailableSources?: unknown; accessPending?: { total?: unknown; complete?: unknown } }>(`?${q.toString()}`, 'GET')
  const kinds = Array.isArray(data?.kinds) ? data.kinds : null
  const decisions = Array.isArray(data?.decisions) ? data.decisions : []
  // 授权类的待决卡是否一张不截（汇流 SR2-5）：服务端标了完整、且列出来的张数对得上 total 才算。
  const ap = data?.accessPending
  const listedAccess = decisions.filter((d) => d?.kind === 'access' && d.status === 'pending').length
  return {
    decisions,
    viewsSupported: !!kinds && kinds.includes('view'),
    accessComplete: !!ap && ap.complete === true && ap.total === listedAccess,
    unavailableSources: Array.isArray(data?.unavailableSources) ? data.unavailableSources.filter((x): x is string => typeof x === 'string') : [],
  }
}

// listEndedViews 「调试」页「已结束」那一组：已经不在等你的页面请求（打开过 / 不用看了 / 撤回 / 过期），
// 最近 50 条、处理时间倒序。读不到时由调用方当作没有，不影响另外两组。
export async function listEndedViews(): Promise<EndedDebugAsk[]> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.listEnded()
  const q = new URLSearchParams({ status: 'all', kind: 'view' })
  const data = await call<{ decisions?: DecisionView[] | null }>(`?${q.toString()}`, 'GET')
  const out: EndedDebugAsk[] = []
  for (const d of Array.isArray(data?.decisions) ? data.decisions : []) {
    if (d?.kind !== 'view' || !d.view || d.status === 'pending') continue
    const handledAt = d.status === 'answered' ? d.answeredAt : d.resolvedAt
    out.push({
      id: d.id, machineId: d.view.machineId, machineLabel: d.view.machineLabel || d.view.machineId, agent: d.view.agent || undefined,
      port: d.view.port, path: d.view.path || undefined, title: d.view.title || undefined, note: d.view.note || undefined,
      reviewFocus: d.view.reviewFocus?.items?.length ? d.view.reviewFocus : undefined,
      createdAt: d.createdAt, handledAt: handledAt || undefined,
      outcome: d.view.availability === 'ended' ? 'closed' : d.status === 'answered' ? 'opened' : d.status === 'expired' ? 'expired' : d.withdrawnBy === 'asker' ? 'withdrawn' : 'ignored',
    })
  }
  // 没有处理时间的（旧记录）只用来排序、排在有时间的后面，不显示。
  const key = (x: EndedDebugAsk) => x.handledAt || ''
  out.sort((a, b) => (key(a) < key(b) ? 1 : key(a) > key(b) ? -1 : 0))
  return out.slice(0, 50)
}

export interface OpenViewResult {
  decision: DecisionView | null
  tunnel: DebugTunnel | null
  /** 重复进入（之前已经打开过）：照样给新的进入地址。 */
  already: boolean
}

// openDecision 「去看看」：只认页面类（vw_）。成功给出 tunnel.enterUrl，开新标签页用它。
// 错误码：404 not_found / 410 view.gone（带 reason）/ 409 view.busy（别处正在打开，几秒后重试）/ 403 forbidden /
// tunnel.* 与 machine.*（额度、端口、机器离线）。
export async function openDecision(id: string, idempotencyKey?: string, path?: string): Promise<OpenViewResult> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.open(id, path)
  // The authenticated open service probes once and blocks only confirmed closure.
  const data = await call<{ decision?: DecisionView; tunnel?: DebugTunnel; already?: boolean }>(
    `/${encodeURIComponent(id)}/open`,
    'POST',
    { ...(idempotencyKey ? { idempotencyKey } : {}), ...(path ? { path } : {}) },
    AbortSignal.timeout(35000),
  ).catch((e: unknown) => {
    if (e instanceof DecisionApiError && e.code === 'network') throw new DecisionApiError('ports.connecting', 409)
    throw e
  })
  return { decision: data?.decision ?? null, tunnel: data?.tunnel ?? null, already: !!data?.already }
}

// answerDecision 答复一条待决项；非 pending → 409 decision_not_pending。
// snapshot：换权限的申请卡要带回卡上那份内容的编号，内容变过就回 acknowledgement_required。
export async function answerDecision(id: string, answer: string, snapshot?: string): Promise<DecisionView | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.answer(id, answer)
  const data = await call<{ decision?: DecisionView }>(`/${encodeURIComponent(id)}/answer`, 'POST', { answer, ...(snapshot ? { snapshot } : {}) })
  return data?.decision ?? null
}

// retryDecision 重试一张「已同意、但没能执行」的审批（POST /v1/decisions/:id/retry）；只在 outcome.retryable 时受理，
// 其余回 decision_not_retryable 并附现状。服务端用审批行 CAS 保证只生效一次。
export async function retryDecision(id: string): Promise<DecisionView | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.retry(id)
  const data = await call<{ decision?: DecisionView }>(`/${encodeURIComponent(id)}/retry`, 'POST', {})
  return data?.decision ?? null
}

// dismissDecision 用户本人撤下（「不需要了」）→ withdrawn。不是拒绝。
export async function dismissDecision(id: string): Promise<DecisionView | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockFeed')).mockDecisionsApi.dismiss(id)
  const data = await call<{ decision?: DecisionView } | undefined>(`/${encodeURIComponent(id)}/dismiss`, 'POST')
  return data?.decision ?? null
}

// listActionAskDecisions 取行动里还在等你答的提问（汇流 DC-1）。行动的提问不走 decision.updated 帧：
// 提问出现、被答、被作废时 relay 推 action.attention，网页据此拉一次刷新这一类卡。
export const ACTION_ASK_LIST_LIMIT = 200
export async function listActionAskDecisions(): Promise<DecisionView[]> {
  if (import.meta.env.DEV && config.mock) return mockActionAskDecisions()
  const q = new URLSearchParams({ status: 'pending', kind: 'action_ask', limit: String(ACTION_ASK_LIST_LIMIT) })
  const data = await call<{ decisions?: DecisionView[] | null }>(`?${q.toString()}`, 'GET')
  return Array.isArray(data?.decisions) ? data.decisions.filter((d) => d?.kind === 'action_ask') : []
}

// listWorkflowDecisions 取受控工作流行动里停下来等你的那一步（汇流 DC-2）。与行动的提问一样不走 decision.updated 帧：
// 停下来等你、等待结束时 relay 推 action.attention，网页据此拉一次刷新这一类卡。
export const WORKFLOW_LIST_LIMIT = 100
export async function listWorkflowDecisions(): Promise<DecisionView[]> {
  if (import.meta.env.DEV && config.mock) return (await import('./workflowMock')).mockWorkflowApi.decisions()
  const q = new URLSearchParams({ status: 'pending', kind: 'workflow', limit: String(WORKFLOW_LIST_LIMIT) })
  const data = await call<{ decisions?: DecisionView[] | null }>(`?${q.toString()}`, 'GET')
  return Array.isArray(data?.decisions) ? data.decisions.filter((d) => d?.kind === 'workflow') : []
}

// answerWorkflowDecision 对工作流卡的回应：动作 + 说明（针对哪一次等待由卡号定）。那一次已经有了结果 → 409 decision_not_pending 并附现状；
// 少了必须写的说明 → 400 note_required；这一步不能这样回应 → 400 invalid_reply。
export async function answerWorkflowDecision(id: string, action: string, note: string): Promise<DecisionView | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./workflowMock')).mockWorkflowApi.answerDecision(id, action, note)
  const data = await call<{ decision?: DecisionView }>(`/${encodeURIComponent(id)}/answer`, 'POST', { action, note })
  return data?.decision ?? null
}

// 验收方案卡（kind=acceptance_plan，卡号 `apc_`）的答复体：带上卡上看到的那一份（cardVersion + digest），勾选的红线只在确认时带。
// 只有本人在网页上能答；方案刚被改过 → 409 acceptance_plan_changed（附最新的卡）；已在别处答过 / 撤回 → 409 acceptance_plan_not_pending；
// 验收应用连不上 → 503 acceptance_plan_unavailable。
export interface AcceptancePlanAnswer {
  action: 'confirm' | 'reject'
  cardVersion: number
  digest: string
  /** 勾选的红线条目编号（只在 confirm 时有意义）。 */
  redlines: string[]
}

async function shortHash(text: string): Promise<string> {
  try {
    const buf = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text))
    return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('').slice(0, 12)
  } catch {
    let h = 0x811c9dc5
    for (const ch of text) h = Math.imul(h ^ ch.codePointAt(0)!, 0x01000193) >>> 0
    return h.toString(16).padStart(8, '0')
  }
}

// 幂等键 = apc : 方案编号 : 卡版本 : 动作 : 勾选红线排序后 sha256 前 12 位：同一份答复重复点只会生效一次。
export async function acceptancePlanIdempotencyKey(confirmationId: string, a: AcceptancePlanAnswer): Promise<string> {
  const picked = [...a.redlines].sort().join(',')
  return ['apc', confirmationId, String(a.cardVersion), a.action, await shortHash(picked)].join(':')
}

export async function answerAcceptancePlanDecision(id: string, confirmationId: string, a: AcceptancePlanAnswer): Promise<DecisionView | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./gatesMock')).mockGatesApi.answerPlan(id, a)
  const key = await acceptancePlanIdempotencyKey(confirmationId, a)
  const body = { action: a.action, cardVersion: a.cardVersion, digest: a.digest, ...(a.action === 'confirm' ? { redlines: [...a.redlines].sort() } : {}) }
  const data = await call<{ decision?: DecisionView }>(`/${encodeURIComponent(id)}/answer`, 'POST', body, undefined, { 'Idempotency-Key': key })
  return data?.decision ?? null
}

// 创作确认卡（kind=create_confirm，卡号 `cfm_`）：答「确认 / 不用了」，带上卡上看到的那一份（cardVersion + digest）。
// 只有本人在网页上能答；刚改过 → 409 create_confirm_changed；创作服务连不上 → 503 create_confirm_unavailable。
// 幂等键 = 卡号 : 卡版本 : 动作：同一份答复重复点只会生效一次。
export interface CreateConfirmAnswer {
  action: 'confirm' | 'reject'
  cardVersion: number
  digest: string
  /** 「按原话」：不用理过的描述，用原话画 / 改。 */
  use?: 'original'
}

export const createConfirmIdempotencyKey = (id: string, a: CreateConfirmAnswer): string => `${id}:${a.cardVersion}:${a.action}${a.use ? `:${a.use}` : ''}`

export async function answerCreateConfirmDecision(id: string, a: CreateConfirmAnswer): Promise<DecisionView | null> {
  const data = await call<{ decision?: DecisionView }>(`/${encodeURIComponent(id)}/answer`, 'POST', { action: a.action, cardVersion: a.cardVersion, digest: a.digest, ...(a.use ? { use: a.use } : {}) }, undefined, { 'Idempotency-Key': createConfirmIdempotencyKey(id, a) })
  return data?.decision ?? null
}

// 平台出图报价卡（kind=media_quote，卡号 `pmq_`）：「批准并开始生成 / 不批准」，带上卡上看到的那一份（requestDigest）。
// 只有本人在网页上能答；回包只有结果（approved / rejected），其余结局全部走错误码：
// 409 media_quote_started / media_quote_expired / media_quote_changed，402 media_quote_insufficient（附 shortfall），503 media_quote_unavailable。
export interface MediaQuoteAnswer {
  action: 'approve' | 'reject'
  requestDigest: string
}

export async function answerMediaQuoteDecision(id: string, a: MediaQuoteAnswer): Promise<'approved' | 'rejected'> {
  if (import.meta.env.DEV && config.mock) return (await import('./gatesMock')).mockGatesApi.answerMediaQuote(id, a)
  const data = await call<{ result?: string }>(`/${encodeURIComponent(id)}/answer`, 'POST', { action: a.action, requestDigest: a.requestDigest })
  return data?.result === 'rejected' ? 'rejected' : data?.result === 'approved' ? 'approved' : a.action === 'approve' ? 'approved' : 'rejected'
}

// 清除卡（kind=storage_cleanup）在核心网页里的接口：没有云版扩展时确认、拒绝、重读都走这里，与云版同一份 StorageCleanupApi。
// 确认 / 拒绝经 guardedFetch（本人操作密码）POST /v1/decisions/:id/answer，取响应里的 decision.storageCleanup；
// 重读走 GET /v1/decisions/:id（按卡号读，不受列表条数限制）。id 可以是组内任意一张票，卡上用的是组键。
function storageCleanupOf(data: { decision?: { storageCleanup?: Cleanup } } | undefined, status: number): Cleanup {
  const cleanup = data?.decision?.storageCleanup
  if (!cleanup?.id) throw new DecisionApiError('storage_bad_response', status)
  return cleanup
}

async function answerStorageCard(id: string, body: { answer: 'confirm' | 'reject'; idempotencyKey?: string; mode?: string; acknowledgeReferences?: boolean }): Promise<Cleanup> {
  if (import.meta.env.DEV && config.mock) return (await import('./storageCleanupMock')).mockStorageCleanup.answer(id, body.answer)
  let resp: Response
  try {
    resp = await guardedFetch(async () => {
      const token = await accessToken()
      return fetch(`${config.apiBase}/decisions/${encodeURIComponent(id)}/answer`, {
        method: 'POST',
        headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
        cache: 'no-store',
      })
    })
  } catch (e) {
    if (isOpPwCancelled(e)) throw e
    throw new DecisionApiError('network', 0)
  }
  if (!resp.ok) throw await apiError(resp)
  return storageCleanupOf(await resp.json().catch(() => undefined), resp.status)
}

export const coreStorageCleanupApi: StorageCleanupApi = {
  confirm: (id, req) => answerStorageCard(id, { answer: 'confirm', idempotencyKey: req.idempotencyKey, mode: req.mode, acknowledgeReferences: req.acknowledgeReferences }),
  reject: (id) => answerStorageCard(id, { answer: 'reject' }),
  async get(id) {
    if (import.meta.env.DEV && config.mock) return (await import('./storageCleanupMock')).mockStorageCleanup.get(id)
    try {
      return storageCleanupOf(await call<{ decision?: { storageCleanup?: Cleanup } }>(`/${encodeURIComponent(id)}`, 'GET'), 200)
    } catch {
      throw new DecisionApiError('storage_read_failed', 0)
    }
  },
  errorCode: (e) => (e instanceof DecisionApiError ? e.code : 'network'),
  errorText: (code) => t(code === 'storage_archive_unverified' ? 'storageCard.unverified' : code === 'storage_read_failed' ? 'storageCard.recheckError' : 'storageCard.error'),
}
