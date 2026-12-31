import { accountOptions } from '@lumenlanai/kite-web/hooks'
// 授权类卡（kind=access，汇流 DC-5c）的取数与答复。
//
// 卡只是入口：答复不经过 /v1/decisions，按钮直接调原端点，门、归属、操作密码、审计全部原样——
//   接入请求（at_）：POST /v1/attach/requests/:sourceId/approve {once}、/reject；
//   跨机单条待授权（az_）：POST /v1/authz/pending/:sourceId/allow | always | reject；
//   电脑请求接入账号（en_）：同意 = relay approve → 账号 inspect → 逐项核对 → 账号 approve → relay outcome，
//   拒绝 = relay reject → 账号 deny。两段请求都用用户自己的登录票，relay 不替用户批准。
// 「允许一次」显式传 {once:true}，不沿用服务端的缺省值。要过操作密码的（接入批准、以后都允许）经 guardedFetch 弹层后重发。
//
// 原端点回 404 / 409（已被别处处理、刚好过期）时不报错，由 store 调 GET /v1/decisions/:id 取权威现态收卡。
// 错误一律只回分类，不把服务端的原话透给界面。
import { config } from './config'
import { guardedFetch, isOpPwCancelled } from './opPassword'
import { accessToken, authIssuer } from '@lumenlanai/kite-web/auth'
import type { DecisionAccess, DecisionAccessEnrollCode, DecisionView } from '../wire/events'
import { AdminRunError, cancelAdminRun } from './adminRuns'

export type AccessAnswer = 'once' | 'always' | 'reject'

/**
 * ok = 原端点受理；gone = 已经处理过了或已经过期（404 / 409）；cancelled = 用户取消了操作密码；
 * network = 网络不通；failed = 其它失败（卡留着，可以再点）；
 * refused = 只出现在接入卡：这次没批成，原因（码）已经报给 relay、记在卡上，卡留着可以重试。
 */
export type AccessActResult = 'ok' | 'gone' | 'cancelled' | 'network' | 'failed' | 'refused' | 'web_entry_restricted'

/** 没办成的回执归成哪一类：已不在、受限登录里办不了（要重新登录）、其它。 */
async function failureOf(resp: Response): Promise<AccessActResult> {
  if (resp.status === 404 || resp.status === 409) return 'gone'
  return rec(await resp.json().catch(() => ({}))).error === 'web_entry_restricted' ? 'web_entry_restricted' : 'failed'
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

/** 这次点击对应的原端点与请求体。 */
function accessEndpoint(acc: Pick<DecisionAccess, 'sub' | 'sourceId'>, how: AccessAnswer): { path: string; body?: unknown } {
  const id = encodeURIComponent(acc.sourceId)
  if (acc.sub === 'attach') {
    if (how === 'reject') return { path: `/attach/requests/${id}/reject` }
    return { path: `/attach/requests/${id}/approve`, body: { once: how === 'once' } }
  }
  if (how === 'reject') return { path: `/authz/pending/${id}/reject` }
  return { path: `/authz/pending/${id}/${how === 'once' ? 'allow' : 'always'}` }
}

// ── 电脑请求接入账号（en_）──
interface EnrollApproveReply {
  userCode?: string
  expect?: { clientId?: string; legalProduct?: string }
  machine?: { hostname?: string; os?: string; platform?: string }
}

async function postJSON(url: string, body?: unknown): Promise<Response> {
  return fetch(url, { method: 'POST', headers: await authHeaders(), body: body === undefined ? undefined : JSON.stringify(body) })
}

const enrollPath = (sourceId: string, leaf: 'approve' | 'reject' | 'outcome') => `${config.apiBase}/machines/enroll-requests/${encodeURIComponent(sourceId)}/${leaf}`
const accountDevice = (leaf: 'inspect' | 'approve' | 'deny') => `${authIssuer().baseURL.replace(/\/+$/, '')}/v1/auth/device/${leaf}`
const rec = (v: unknown): Record<string, unknown> => (v && typeof v === 'object' ? (v as Record<string, unknown>) : {})

/** 账号服务的详情：六项与 relay 给的期望值 / 卡上的电脑信息逐字一致、状态是等待中，才算对得上。 */
function enrollMatches(detail: Record<string, unknown>, reply: EnrollApproveReply): boolean {
  const client = rec(detail.client)
  const m = reply.machine ?? {}
  return (
    !!reply.expect?.clientId && client.clientId === reply.expect.clientId &&
    !!reply.expect.legalProduct && detail.legalProduct === reply.expect.legalProduct &&
    detail.status === 'pending' &&
    detail.hostname === m.hostname && detail.os === m.os && detail.platform === m.platform
  )
}

/** 向 relay 回报这次的结果；失败时重试一次。 */
async function reportEnrollOutcome(sourceId: string, body: { result: 'approved' } | { result: 'failed'; code: DecisionAccessEnrollCode }): Promise<Response | null> {
  for (let i = 0; i < 2; i++) {
    try {
      return await postJSON(enrollPath(sourceId, 'outcome'), body)
    } catch {
      /* 再试一次 */
    }
  }
  return null
}

async function answerEnroll(sourceId: string, how: AccessAnswer): Promise<AccessActResult> {
  try {
    if (how === 'reject') {
      const rj = await postJSON(enrollPath(sourceId, 'reject'))
      if (!rj.ok) return failureOf(rj)
      const code = rec(await rj.json().catch(() => ({}))).userCode
      // 账号那一步失败不影响卡上的「已拒绝」：电脑端的机器码过期时同样接入失败。
      if (typeof code === 'string' && code) await postJSON(accountDevice('deny'), { userCode: code }).catch(() => undefined)
      return 'ok'
    }
    const ap = await postJSON(enrollPath(sourceId, 'approve'))
    if (!ap.ok) return failureOf(ap)
    const reply = (await ap.json().catch(() => ({}))) as EnrollApproveReply
    if (!reply.userCode) return 'failed'
    const fail = async (code: DecisionAccessEnrollCode): Promise<AccessActResult> => ((await reportEnrollOutcome(sourceId, { result: 'failed', code })) ? 'refused' : 'network')

    let inspect: Response
    try {
      inspect = await postJSON(accountDevice('inspect'), { userCode: reply.userCode })
    } catch {
      return fail('unavailable')
    }
    if (!inspect.ok) return fail(inspect.status === 400 || inspect.status === 404 ? 'expired' : 'unavailable')
    const body = rec(await inspect.json().catch(() => ({})))
    // 机器码必须是云鸢电脑端的待批请求、且电脑信息与卡上一致，否则一个字都不批。
    if (!enrollMatches(rec(body.data ?? body), reply)) return fail('machine_mismatch')

    let res: Response
    try {
      res = await postJSON(accountDevice('approve'), { userCode: reply.userCode })
    } catch {
      return fail('unavailable')
    }
    if (!res.ok) {
      if (res.status === 400) return fail('expired')
      if (res.status === 409) return fail('legal_consent_required')
      if (res.status === 402) {
        const b = rec(await res.json().catch(() => ({})))
        const reason = rec(b.upgrade ?? rec(b.data).upgrade).reason
        return fail(reason === 'machine_quota_exceeded' ? 'machine_quota_exceeded' : accountOptions().enrollUnavailable ?? 'unavailable')
      }
      return fail('unavailable')
    }
    const done = await reportEnrollOutcome(sourceId, { result: 'approved' })
    if (!done) return 'network'
    return done.ok || done.status === 409 ? 'ok' : 'failed'
  } catch {
    return 'network'
  }
}

/** 管理员操作卡上的「拒绝」：取消这一项申请（已经结束的回当前状态，也算处理完）。「确认并执行」不走这里，由卡打开授权终端。 */
async function answerAdmin(acc: Pick<DecisionAccess, 'sourceId' | 'admin'>): Promise<AccessActResult> {
  try {
    await cancelAdminRun(acc.admin?.runId ?? acc.sourceId)
    return 'ok'
  } catch (e) {
    if (e instanceof AdminRunError) return e.code === 'not_found' ? 'gone' : 'failed'
    return 'network'
  }
}

export async function answerAccess(acc: Pick<DecisionAccess, 'sub' | 'sourceId' | 'admin'>, how: AccessAnswer): Promise<AccessActResult> {
  if (acc.sub === 'admin') return how === 'reject' ? answerAdmin(acc) : 'failed'
  if (import.meta.env.DEV && config.mock) return (await import('./accessDecisionMock')).mockAccessApi.answer(acc.sourceId, how)
  if (acc.sub === 'enroll') return answerEnroll(acc.sourceId, how)
  const { path, body } = accessEndpoint(acc, how)
  let resp: Response
  try {
    resp = await guardedFetch(async () =>
      fetch(`${config.apiBase}${path}`, {
        method: 'POST',
        headers: await authHeaders(),
        body: body === undefined ? undefined : JSON.stringify(body),
      }),
    )
  } catch (e) {
    if (isOpPwCancelled(e)) return 'cancelled'
    return 'network'
  }
  return resp.ok ? 'ok' : failureOf(resp)
}

/** 按卡号取一张授权卡的权威现态。null = 不存在（已被清理、不是本人的、或编号不对）；网络失败抛出。 */
export async function getAccessDecision(id: string): Promise<DecisionView | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./accessDecisionMock')).mockAccessApi.get(id)
  const resp = await fetch(`${config.apiBase}/decisions/${encodeURIComponent(id)}`, { headers: await authHeaders(), cache: 'no-store' })
  if (resp.status === 404) return null
  if (!resp.ok) throw new Error(`http_${resp.status}`)
  const data = (await resp.json().catch(() => ({}))) as { decision?: DecisionView }
  return data.decision && typeof data.decision.id === 'string' ? data.decision : null
}
