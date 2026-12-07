// 移除旧电脑 / 合并到新电脑的 REST 客户端。
// 流程都是「先预览 → 本人在确认框里确认（操作密码）→ 带预览指纹执行」：
//   GET    /v1/machines/:id/removal-preview
//   DELETE /v1/machines/:id?previewHash=&idemKey=
//   GET    /v1/machines/:from/merge-preview?into=
//   POST   /v1/machines/:from/merge {into, previewHash, idemKey}
//   POST   /v1/decisions/:id/answer（mr_ / mg_ 卡，同一道门）
// relay 只回码不回文案：这里只往外抛 MachineIdentityError(code)，给人看的话由 machineIdentityErrorText 按码查，
// 认不得的码走兜底，界面上绝不漏出 preview_stale 这类字样。
import { config } from './config'
import { guardedFetch } from './opPassword'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t, type MessageKey } from '../i18n'
import type { DecisionView } from '../wire/events'
import type { MergePreview, RemovalPreview } from '../wire/machineIdentity'

export class MachineIdentityError extends Error {
  constructor(public code: string, public status = 0) {
    super(code)
    this.name = 'MachineIdentityError'
  }
}

const BY_CODE: Record<string, MessageKey> = {
  machine_online: 'mi.err.machine_online',
  merge_invalid_into: 'mi.err.merge_invalid_into',
  merge_foreign_token: 'mi.err.merge_foreign_token',
  preview_stale: 'mi.err.preview_stale',
  target_not_found: 'mi.err.target_not_found',
  request_unavailable: 'mi.err.request_unavailable',
  decision_requires_user: 'mi.err.decision_requires_user',
  invalid_confirmation: 'mi.err.invalid_confirmation',
  network: 'mi.err.network',
}

/** 错误码 → 用户语言的一句话；认不得的码、非本模块的错误一律走兜底。 */
export function machineIdentityErrorText(e: unknown): string {
  const key = e instanceof MachineIdentityError ? BY_CODE[e.code] : undefined
  return t(key ?? 'mi.err.generic')
}

/** 目标已经不在了：重复删除、别处已经处理过。界面按「已移除」处理并刷新。 */
const isGone = (e: unknown) => e instanceof MachineIdentityError && e.code === 'target_not_found'

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

async function errorOf(resp: Response): Promise<MachineIdentityError> {
  const data = (await resp.json().catch(() => ({}))) as { error?: unknown; code?: unknown }
  const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
  return new MachineIdentityError(code || `http_${resp.status}`, resp.status)
}

async function send(doFetch: () => Promise<Response>, guarded: boolean): Promise<Response> {
  let resp: Response
  try {
    resp = await (guarded ? guardedFetch(doFetch) : doFetch())
  } catch (e) {
    // 取消操作密码层不是失败，原样往外抛给调用方静默处理。
    if (e instanceof Error && e.name === 'OpPwCancelledError') throw e
    throw new MachineIdentityError('network')
  }
  if (!resp.ok) throw await errorOf(resp)
  return resp
}

/** 同一次确认的幂等键：重复点、网络重发都只会执行一次。 */
export function newIdemKey(): string {
  const c = globalThis.crypto
  if (c?.randomUUID) return c.randomUUID()
  return `k${Date.now().toString(36)}${Math.random().toString(36).slice(2, 10)}`
}

const mockMode = () => (import.meta.env.DEV && config.mock ? config.mockIdentity : null)

export async function getRemovalPreview(id: string): Promise<RemovalPreview> {
  if (mockMode() !== null) return (await import('./machineIdentityMock')).mockIdentityApi.removalPreview(id)
  const resp = await send(async () => fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/removal-preview`, { headers: await authHeaders(), cache: 'no-store' }), false)
  return (await resp.json()) as RemovalPreview
}

/** 移除一台离线电脑。重复删除回 target_not_found：按「已移除」处理（返回 already=true）。 */
export async function removeOfflineMachine(id: string, previewHash: string, idemKey: string): Promise<{ already: boolean }> {
  if (mockMode() !== null) return (await import('./machineIdentityMock')).mockIdentityApi.remove(id)
  const qs = new URLSearchParams({ previewHash, idemKey }).toString()
  try {
    await send(async () => fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}?${qs}`, { method: 'DELETE', headers: await authHeaders() }), true)
    return { already: false }
  } catch (e) {
    if (isGone(e)) return { already: true }
    throw e
  }
}

export async function getMergePreview(from: string, into: string): Promise<MergePreview> {
  if (mockMode() !== null) return (await import('./machineIdentityMock')).mockIdentityApi.mergePreview(from, into)
  const qs = new URLSearchParams({ into }).toString()
  const resp = await send(async () => fetch(`${config.apiBase}/machines/${encodeURIComponent(from)}/merge-preview?${qs}`, { headers: await authHeaders(), cache: 'no-store' }), false)
  return (await resp.json()) as MergePreview
}

/** 合并到新电脑。already_merged 按成功处理（返回 already=true）。 */
export async function mergeMachine(from: string, into: string, previewHash: string, idemKey: string): Promise<{ already: boolean }> {
  if (mockMode() !== null) return (await import('./machineIdentityMock')).mockIdentityApi.merge(from, into)
  try {
    await send(
      async () => fetch(`${config.apiBase}/machines/${encodeURIComponent(from)}/merge`, { method: 'POST', headers: await authHeaders(), body: JSON.stringify({ into, previewHash, idemKey }) }),
      true,
    )
    return { already: false }
  } catch (e) {
    if (e instanceof MachineIdentityError && e.code === 'already_merged') return { already: true }
    throw e
  }
}

/** mr_ / mg_ 卡上的「确认 / 不同意」：确认走同一道门（本人 + 操作密码）。返回服务端给的现状。 */
export async function answerMachineIdentityDecision(id: string, action: 'confirm' | 'reject'): Promise<DecisionView | null> {
  if (mockMode() !== null) return (await import('./machineIdentityMock')).mockIdentityApi.answer(id, action)
  const resp = await send(
    async () => fetch(`${config.apiBase}/decisions/${encodeURIComponent(id)}/answer`, { method: 'POST', headers: await authHeaders(), body: JSON.stringify({ action }) }),
    action === 'confirm',
  )
  const data = (await resp.json().catch(() => ({}))) as { decision?: DecisionView }
  return data.decision ?? null
}
