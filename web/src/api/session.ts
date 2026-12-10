import { deliveryFailureMessage } from '../util/deliveryFailure'
// 会话 REST 客户端，支持改名和删除。
// 鉴权：携 account access JWT（Authorization: Bearer），与 onboard / WS 同一身份。

import { config } from './config'
import { DeliveryAlreadyResentError } from './deliveryErrors'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { PAGE_ID } from './pageIdentity'
import type { MentionRef } from '../components/chat/mention/mentionText'

// renameSession 改会话标题（PATCH /v1/sessions/:id）。owner 守门在 relay；非 owner 返 404。
export async function renameSession(id: string, title: string): Promise<void> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${token}`,
    },
    body: JSON.stringify({ title }),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.session.rename', { status: resp.status })))
  }
}

// deleteSession 删一个已结束会话（DELETE /v1/sessions/:id）。owner 守门在 relay：
// 非 owner 返 404、在跑会话返 409（先 kill）。。
export async function deleteSession(id: string): Promise<void> {
  if (config.mock) return // mock 无 relay：移除由 useSessionActions 的 fleet.removeSession 本地处理（保原型离线可跑）
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(id)}`, {
    method: 'DELETE',
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.session.delete', { status: resp.status })))
  }
}

// reopenSession 恢复一个已终结未删除会话（POST /v1/sessions/:id/reopen）。
// relay 守门：非 owner 404 / 未结束 409 / 不可恢复 422 / 机器离线 409。成功=202 Accepted（daemon 随后
// 重挂并回 session.started 复活会话，web 经既有激活路切回活终端；或回 session.error 诚实报因）。
export async function reopenSession(id: string): Promise<void> {
  if (config.mock) return // mock 无 relay：恢复由调用方本地模拟（fleet 置 running）
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(id)}/reopen`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.session.reopen', { status: resp.status })))
  }
}

/** 随一条消息送出的附件：文件已经传到会话所在那台电脑，path 是那边的绝对路径。 */
/** 谁发起了这次送达：失败提示只给发起它的那个页面（智能体、系统发起的不弹给用户）。 */
export interface DeliveryOrigin {
  kind: 'page' | 'session' | 'system'
  pageId?: string
  requestId?: string
  sessionId?: string
}

export interface DeliveryAttachment {
  kind: 'image' | 'file'
  path: string
  name: string
  mime?: string
  size?: number
}
export interface SessionDelivery {
  /** 账号编号，只用来分账，不是给人看的名字。 */
  sender?: string
  /** 会话发来的：来源会话的标题与角色（relay 补）；界面上说「谁发来的」只认这两项。 */
  fromName?: string
  fromRole?: 'host' | 'member' | 'session'
  attachments?: DeliveryAttachment[]
  sessionId: string
  deliveryId: string
  text: string
  /** 发送时含电脑提及占位的原文；用于刷新后恢复高亮与重试。 */
  mentionText?: string
  source: string
  state: 'pending' | 'inflight' | 'done' | 'failed'
  outcome: '' | 'queued_busy' | 'queued_draft' | 'waiting' | 'written' | 'delivered' | 'not_confirmed' | 'failed'
  reason?: string
  /** relay 收到「已发给智能体」回执的时刻（RFC3339）；只有 DeepSeek 的行才有，有它时 written 不算已送达。 */
  writtenAt?: string
  /** 送达回执的统一说法（relay 给）：queued = 已进智能体自己的排队，这一轮结束后才会处理。缺省（老版本）时按 outcome / reason 兜底。 */
  receipt?: 'pending' | 'waiting' | 'committed' | 'queued' | 'delivered' | 'not_confirmed' | 'failed'
  /** 已进智能体自己的排队时：tool = 下一次工具调用或这一轮结束时送达；turn_end = 这一轮结束后送达。relay 读时现算。 */
  queuedUntil?: 'tool' | 'turn_end'
  returnedToStaged?: boolean
  origin?: DeliveryOrigin
  draftRev?: number
  attempts: number
  createdAt: string
  /** 这条被交给送达入口的时刻（RFC3339）；排队条交出的消息 createdAt 仍是进排队条的时刻，对话里的气泡按它排位。升级前的旧行没有，按 createdAt。 */
  sentAt?: string
  updatedAt: string
}
export interface SessionDraft {
  text: string
  rev: number
  deliveryId: string
  clientId: string
  /** 草稿里的话是从哪条没送到的记录放回来的（送达编号）；没有就是空。 */
  restoredFrom?: string
  /** 正文里每一处「@电脑」（按位置记）；没有就缺省。 */
  mentions?: MentionRef[]
  updatedAt: string
}
/** 发消息被服务端明确拒绝：code 是服务端的拒绝码（界面按码说话，不直接显示）。 */
export class SessionMessageError extends Error {
  constructor(message: string, readonly code: string) {
    super(message)
  }
}
// 同一段话同时只有一次在途发送共用一个编号：点两下发送不会变成两条。请求没成（断网、续凭据失败、被拒）就释放——
// 没离开浏览器的不算「发过」，之后的新消息也不会被它占着名额；重试沿用的是调用方传进来的 deliveryId。
const inflightMessageKeys = new Map<string, string>()
export async function sendSessionMessage(sessionId: string, text: string, deliveryId?: string, draftRev?: number, attachments?: DeliveryAttachment[], replaces?: string): Promise<SessionDelivery> {
  const intent = `${sessionId}\0${text}`
  const id = deliveryId ?? inflightMessageKeys.get(intent) ?? crypto.randomUUID()
  inflightMessageKeys.set(intent, id)
  try {
    if (config.mock) {
      const w = window as unknown as { __kiteTermDeliverLog?: { sessionId: string; deliveryId: string; text: string }[] }
      ;(w.__kiteTermDeliverLog ??= []).push({ sessionId, deliveryId: id, text })
      const now = new Date().toISOString()
      return { sessionId, deliveryId: id, text, source: 'web', state: 'done', outcome: 'delivered', attempts: 1, createdAt: now, updatedAt: now, ...(attachments?.length ? { attachments } : {}) }
    }
    const token = await accessToken()
    const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/messages`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
      body: JSON.stringify({ deliveryId: id, text, draftRev, pageId: PAGE_ID, requestId: id, ...(attachments?.length ? { attachments } : {}), ...(replaces ? { replaces } : {}) }),
    })
    if (!resp.ok) {
      // 同一条失败记录已经被另一次发送接走：交给上层（见 DeliveryAlreadyResentError）；其余拒绝连同服务端的码一起抛，界面按码说话。
      const refused = await resp.json().catch(() => null) as { error?: unknown } | null
      if (resp.status === 409 && replaces && refused?.error === 'delivery_already_resent') throw new DeliveryAlreadyResentError()
      throw new SessionMessageError(t('err.ws.inputNotSent'), String(refused?.error ?? ''))
    }
    const result = await resp.json() as SessionDelivery
    if (result.outcome === 'failed') throw new Error(deliveryFailureMessage(result.reason))
    return result
  } finally {
    inflightMessageKeys.delete(intent)
  }
}
/** 丢弃一条没送到的话：服务端清掉正文，之后列表里不再有它。 */
export async function discardSessionMessage(sessionId: string, deliveryId: string): Promise<void> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/messages/${encodeURIComponent(deliveryId)}/discard`, {
    method: 'POST', headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) throw new Error(t('err.ws.inputNotSent'))
}
export async function getSessionDraft(sessionId: string): Promise<SessionDraft> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/draft`, { headers: { Authorization: `Bearer ${token}` } })
  if (!resp.ok) throw new Error(t('err.ws.inputNotSent'))
  return resp.json() as Promise<SessionDraft>
}
export async function putSessionDraft(sessionId: string, draft: Omit<SessionDraft, 'rev' | 'updatedAt'> & { expectedRev: number }): Promise<SessionDraft> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/draft`, {
    method: 'PUT', headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` }, body: JSON.stringify(draft),
  })
  if (resp.status === 409) {
    const conflict = await resp.json() as { draft: SessionDraft }
    throw Object.assign(new Error('draft_conflict'), { draft: conflict.draft })
  }
  if (!resp.ok) throw new Error(t('err.ws.inputNotSent'))
  return resp.json() as Promise<SessionDraft>
}
