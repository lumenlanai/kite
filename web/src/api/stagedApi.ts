// 忙时暂存的网页接口（relay 的 session_staged_api.go）。每个改动都带列表版本 rev，对不上就被拒（stale）；
// 被拒时服务端回 409 {error: 原因码, list: 最新列表}，这里原样交给 store 去刷新。
// 真连接走 relay；本地调试（mock）时转给演示用的假实现，页面不必知道差别。
import { config } from './config'
import { PAGE_ID } from './pageIdentity'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { SessionDelivery } from './session'
import type { StagedAttachment, StagedItem, StagedList, StagedRejectReason } from '../wire/events'

export type StagedFailure = StagedRejectReason | 'unavailable' | 'invalid'

export type StagedResult =
  | { ok: true; list: StagedList; result: 'staged' | 'ok' }
  /** 不忙，没有进列表，直接送了出去。 */
  | { ok: true; result: 'sent'; delivery: SessionDelivery }
  | { ok: true; result: 'preview'; preview: StagedItem; list: StagedList }
  | { ok: false; reason: StagedFailure; list?: StagedList }

export interface StagedWrite {
  /** 暂存一条：id 同时是送达的幂等键。 */
  id?: string
  text?: string
  attachments?: StagedAttachment[]
  ids?: string[]
  newId?: string
  preview?: boolean
}

const useMock = () => import.meta.env.DEV && (config.mock || config.mockDelivery)

const REJECTS: readonly string[] = ['stale', 'full', 'sent', 'void', 'missing', 'editing', 'too_few', 'empty', 'not_held', 'ended']

function newRequestId(): string {
  return globalThis.crypto?.randomUUID?.() ?? `rq_${Date.now()}_${Math.round(Math.random() * 1e9)}`
}

/** suffix 是 /staged 之后的那一段（如 `/m1/edit`、`/merge`），会话号与条目号都在这里编码。 */
async function call(method: string, sid: string, suffix: string, rev: number | undefined, body: StagedWrite = {}): Promise<StagedResult> {
  const url = `/sessions/${encodeURIComponent(sid)}/staged${suffix}`
  let resp: Response
  try {
    const token = await accessToken()
    const query = method === 'DELETE' && rev !== undefined ? `?rev=${rev}` : ''
    resp = await fetch(`${config.apiBase}${url}${query}`, {
      method,
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
      ...(method === 'GET' || method === 'DELETE' ? {} : { body: JSON.stringify({ ...body, rev, pageId: PAGE_ID, requestId: newRequestId() }) }),
    })
  } catch {
    return { ok: false, reason: 'unavailable' }
  }
  const out = (await resp.json().catch(() => ({}))) as { error?: string; result?: string; list?: StagedList; delivery?: SessionDelivery; preview?: StagedItem; sent?: string } & Partial<StagedList>
  if (resp.status === 409) return { ok: false, reason: REJECTS.includes(out.error ?? '') ? (out.error as StagedRejectReason) : 'unavailable', list: out.list }
  if (resp.status === 400) return { ok: false, reason: 'invalid' }
  if (!resp.ok) return { ok: false, reason: 'unavailable' }
  if (method === 'GET') return { ok: true, result: 'ok', list: out as StagedList }
  if (out.result === 'sent' && out.delivery) return { ok: true, result: 'sent', delivery: out.delivery }
  if (out.result === 'preview' && out.preview && out.list) return { ok: true, result: 'preview', preview: out.preview, list: out.list }
  if (!out.list) return { ok: false, reason: 'unavailable' }
  return { ok: true, result: out.result === 'staged' ? 'staged' : 'ok', list: out.list }
}

async function mocked(): Promise<typeof import('./mockStaged')> {
  return import('./mockStaged')
}

export async function getStaged(sid: string): Promise<StagedResult> {
  if (useMock()) return (await mocked()).mockStagedGet(sid)
  return call('GET', sid, '', undefined)
}

/** 网页发一条的唯一入口：服务端按会话阶段决定——忙就进列表，不忙就直接送。 */
export async function postStaged(sid: string, body: { id: string; text: string; attachments?: StagedAttachment[] }, rev?: number): Promise<StagedResult> {
  if (useMock()) return (await mocked()).mockStagedPost(sid, body, rev)
  return call('POST', sid, '', rev, body)
}

export type StagedOp = 'edit' | 'lease' | 'cancel' | 'send' | 'remove' | 'removeAll' | 'save' | 'merge' | 'undoMerge' | 'resume'

export async function stagedOp(sid: string, op: StagedOp, rev: number, arg: { id?: string; text?: string; ids?: string[]; newId?: string; preview?: boolean } = {}): Promise<StagedResult> {
  if (useMock()) return (await mocked()).mockStagedOp(sid, op, rev, arg)
  const mid = `/${encodeURIComponent(arg.id ?? '')}`
  switch (op) {
    case 'edit':
      return call('POST', sid, `${mid}/edit`, rev)
    case 'lease':
      return call('POST', sid, `${mid}/lease`, undefined)
    case 'cancel':
      return call('POST', sid, `${mid}/cancel`, rev)
    case 'send':
      return call('POST', sid, `${mid}/send`, rev)
    case 'remove':
      return call('DELETE', sid, mid, rev)
    case 'removeAll':
      return call('DELETE', sid, '', rev)
    case 'save':
      return call('PUT', sid, mid, rev, { text: arg.text ?? '' })
    case 'merge':
      return call('POST', sid, '/merge', rev, { ids: arg.ids, newId: arg.newId, preview: arg.preview })
    case 'undoMerge':
      return call('POST', sid, '/undo-merge', rev)
    case 'resume':
      return call('POST', sid, '/resume', rev)
  }
}
