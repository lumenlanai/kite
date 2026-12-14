// 轻松模式用到的几个会话接口的统一入口：发消息 / 草稿 / 排队项 / 取消。
// 真连接走既有的会话接口；本地调试（mock）时转给演示用的假实现，页面不必知道差别。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import type { MentionRef } from '../components/chat/mention/mentionText'
import { discardSessionMessage, getSessionDraft, putSessionDraft, sendSessionMessage, type DeliveryAttachment, type SessionDelivery, type SessionDraft } from './session'

export type { DeliveryAttachment, SessionDelivery, SessionDraft }

export interface SessionMessages {
  items: SessionDelivery[]
  pendingDeliveryCount: number
}

export interface DraftPut {
  text: string
  expectedRev: number
  deliveryId?: string
  clientId?: string
  /** 草稿里的话是从哪条没送到的记录放回来的（送达编号）。 */
  restoredFrom?: string
  /** 正文里每一处「@电脑」（按位置记）。 */
  mentions?: MentionRef[]
}

/** 草稿被别处改过（409）：附带服务端现在的那一份。 */
export class DraftConflictError extends Error {
  constructor(public readonly draft: SessionDraft) {
    super('draft_conflict')
  }
}

const useMock = () => import.meta.env.DEV && (config.mock || config.mockDelivery)

async function authedFetch(path: string, init: RequestInit = {}): Promise<Response> {
  const token = await accessToken()
  return fetch(`${config.apiBase}${path}`, {
    ...init,
    headers: { 'Content-Type': 'application/json', ...(init.headers ?? {}), Authorization: `Bearer ${token}` },
  })
}

/** replaces：这次发送重发的是哪条没送到的记录（送达编号）。服务端在受理的同一事务里让那条旧记录让位。 */
export async function sendMessage(sessionId: string, text: string, deliveryId: string, draftRev?: number, attachments?: DeliveryAttachment[], replaces?: string): Promise<SessionDelivery> {
  if (useMock()) return (await import('./mockChat')).mockSend(sessionId, text, deliveryId, draftRev, attachments, replaces)
  return sendSessionMessage(sessionId, text, deliveryId, draftRev, attachments, replaces)
}

/** 丢弃一条没送到的话（只对「没送到」的记录有效）。 */
export async function discardMessage(sessionId: string, deliveryId: string): Promise<void> {
  if (useMock()) return (await import('./mockChat')).mockDiscard(sessionId, deliveryId)
  return discardSessionMessage(sessionId, deliveryId)
}

export async function getDraft(sessionId: string): Promise<SessionDraft> {
  if (useMock()) return (await import('./mockChat')).mockGetDraft(sessionId)
  return getSessionDraft(sessionId)
}

export async function putDraft(sessionId: string, draft: DraftPut): Promise<SessionDraft> {
  if (useMock()) return (await import('./mockChat')).mockPutDraft(sessionId, draft)
  try {
    return await putSessionDraft(sessionId, {
      text: draft.text,
      expectedRev: draft.expectedRev,
      deliveryId: draft.deliveryId ?? '',
      clientId: draft.clientId ?? '',
      restoredFrom: draft.restoredFrom ?? '',
      ...(draft.mentions?.length ? { mentions: draft.mentions } : {}),
    })
  } catch (e) {
    const conflict = (e as { draft?: SessionDraft }).draft
    if (conflict && (e as Error).message === 'draft_conflict') throw new DraftConflictError(conflict)
    throw e
  }
}

export async function listMessages(sessionId: string): Promise<SessionMessages> {
  if (useMock()) return (await import('./mockChat')).mockList(sessionId)
  const resp = await authedFetch(`/sessions/${encodeURIComponent(sessionId)}/messages`)
  if (!resp.ok) throw new Error(t('err.ws.inputNotSent'))
  const out = (await resp.json()) as Partial<SessionMessages>
  return { items: out.items ?? [], pendingDeliveryCount: out.pendingDeliveryCount ?? 0 }
}

/** 强制送达的结局：ok = 已触发终端强制送达（Claude 使用立即发送键，智能体收下后马上处理）；否则是服务端的拒绝码（界面按码说话，不直接显示）。 */
export type ForceQueueResult = { ok: true } | { ok: false; code: string }

/**
 * 强制送达（只出现在已进终端排队的消息上）：服务端确认终端排队里确有消息后触发终端强制送达（Claude 使用立即发送键），不撤回排队、不等这一轮结束再重发。
 * 幂等键由调用方按点击生成，网络失败重试沿用原键；没有排队中的消息回 409 nothing_queued。
 * 服务端明确拒绝（409 / 503 / 504…）不抛，回 ok:false 加码；请求没到服务端（断网）才抛。
 */
export async function forceQueue(sessionId: string, idempotencyKey: string): Promise<ForceQueueResult> {
  if (useMock()) return (await import('./mockChat')).mockForceQueue(sessionId, idempotencyKey)
  const resp = await authedFetch(`/sessions/${encodeURIComponent(sessionId)}/queue/force`, { method: 'POST', body: JSON.stringify({ idempotencyKey }) })
  const body = (await resp.json().catch(() => ({}))) as { error?: string }
  if (resp.ok) return { ok: true }
  return { ok: false, code: body.error || `http_${resp.status}` }
}

/** 这个账号里有草稿的对话（正文去掉空白后非空），最多 500 个。 */
export async function listDrafts(): Promise<string[]> {
  if (useMock()) return (await import('./mockChat')).mockListDrafts()
  const resp = await authedFetch('/sessions/drafts')
  if (!resp.ok) throw new Error('drafts_unavailable')
  const out = (await resp.json()) as { drafts?: { sessionId: string }[] }
  return (out.drafts ?? []).map((d) => d.sessionId)
}

/** 撤回被告知来不及了（409 withdraw_too_late）：消息已经交到智能体手里。 */
export class WithdrawTooLateError extends Error {
  constructor() {
    super('withdraw_too_late')
  }
}

/** 撤回 Claude 排队里的话没成（排队仍在原处）：code 是 withdraw_input_busy / withdraw_asking / withdraw_unconfirmed / machine_offline 等。 */
export class QueueWithdrawRefusedError extends Error {
  constructor(readonly code: string) {
    super(code)
  }
}

/**
 * 请求取消一条排队的消息。返回「已提交取消」不等于已取消，最终状态以 listMessages / 送达回执为准。
 * 停在 Claude 自己排队里的消息例外：服务端当场把排队里的全部退回待发送，回 returnedToStaged（退回了几条）。
 */
export async function cancelMessage(sessionId: string, deliveryId: string): Promise<{ returnedToStaged?: number }> {
  if (useMock()) return (await import('./mockChat')).mockCancel(sessionId, deliveryId)
  const resp = await authedFetch(`/sessions/${encodeURIComponent(sessionId)}/messages/${encodeURIComponent(deliveryId)}`, { method: 'DELETE' })
  const body = (await resp.json().catch(() => ({}))) as { error?: string; status?: string; returnedToStaged?: number }
  if (resp.status === 409 && body.error === 'withdraw_too_late') throw new WithdrawTooLateError()
  if (!resp.ok && body.error?.startsWith('withdraw_')) throw new QueueWithdrawRefusedError(body.error)
  if (!resp.ok && body.error === 'machine_offline') throw new QueueWithdrawRefusedError('machine_offline')
  if (!resp.ok) throw new Error(t('err.ws.inputNotSent'))
  return typeof body.returnedToStaged === 'number' ? { returnedToStaged: body.returnedToStaged } : {}
}
