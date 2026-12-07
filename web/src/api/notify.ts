// 通知中心 REST 客户端。鉴权：携 account access JWT（Authorization: Bearer），
// 与 machine / traffic / WS 同一身份；owner 守门在 relay（只返回 / 只改自己的，越权 404）。
// 未读计数 DB 权威：本模块的 fetchUnreadCount 是 web 启动 + 每次 WS 重连的纠偏真相源（治 stale）。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'

export type NotifyCategory = string

export interface NotificationItem {
  id: string
  notifType: string
  category: NotifyCategory
  title: string
  body?: string
  // 自有通知的动作上下文（如 session.blocked 的 sessionId/machineId）。REST 本就按 account owner
  // 隔离返回；Web 只消费字符串 sessionId 做存在性守门后的会话导航。
  payload?: Record<string, unknown>
  /** 语义目的地（通知目的地合同，顶层字段；payload 里只有字符串）。 */
  target?: unknown
  actionState?: '' | 'pending' | 'accepted' | 'dismissed'
  urgent?: boolean
  readAt?: string | null
  createdAt: string
}

export interface AnnouncementItem {
  id: string
  title: string
  body?: string
  createdAt: string
  read: boolean
}

export interface UnreadCount {
  total: number
  byCategory: Partial<Record<NotifyCategory, number>>
  urgent: boolean
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

async function jsonOrThrow<T>(resp: Response, fallbackMsg: string): Promise<T> {
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, `${fallbackMsg}（HTTP ${resp.status}）`))
  }
  return (await resp.json()) as T
}

// listNotifications 拉某分类（不传=全部）的通知，游标分页（cursor=上一页末条 id）。
export async function listNotifications(
  category?: NotifyCategory,
  cursor?: string,
): Promise<{ notifications: NotificationItem[]; nextCursor: string }> {
  const q = new URLSearchParams({ notificationCategories: 'session' })
  if (category) q.set('category', category)
  if (cursor) q.set('cursor', cursor)
  if (import.meta.env.DEV && config.mock) return (await import('./mockNotify')).mockNotifications(category)
  const qs = q.toString()
  const resp = await fetch(`${config.apiBase}/notifications${qs ? `?${qs}` : ''}`, { headers: await authHeaders() })
  const data = await jsonOrThrow<{ notifications?: NotificationItem[]; nextCursor?: string }>(resp, t('err.notify.list'))
  return { notifications: data.notifications ?? [], nextCursor: data.nextCursor ?? '' }
}

// fetchUnreadCount 拉权威未读计数（DB 权威；web 启动 + 每次 WS 重连调它纠 stale）。
export async function fetchUnreadCount(): Promise<UnreadCount> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockNotify')).mockUnread()
  const resp = await fetch(`${config.apiBase}/notifications/unread-count?notificationCategories=session`, { headers: await authHeaders() })
  const data = await jsonOrThrow<Partial<UnreadCount>>(resp, t('err.notify.unread'))
  return { total: data.total ?? 0, byCategory: data.byCategory ?? {}, urgent: !!data.urgent }
}

// markRead 标某条已读。
export async function markRead(id: string): Promise<void> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockNotify')).mockMarkRead(id)
  const resp = await fetch(`${config.apiBase}/notifications/${encodeURIComponent(id)}/read`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  await jsonOrThrow<unknown>(resp, t('err.notify.markRead'))
}

// markAllRead 全部 / 本类已读（category 不传=全部）。
export async function markAllRead(category?: NotifyCategory): Promise<number> {
  if (import.meta.env.DEV && config.mock) return (await import('./mockNotify')).mockMarkAllRead(category)
  const q = `?notificationCategories=session${category ? `&category=${encodeURIComponent(category)}` : ''}`
  const resp = await fetch(`${config.apiBase}/notifications/read-all${q}`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  const data = await jsonOrThrow<{ marked?: number }>(resp, t('err.notify.markAll'))
  return data.marked ?? 0
}

// postAction 操作型 CTA（accept / dismiss）。返回新处理态。
export async function postAction(id: string, action: 'accept' | 'dismiss'): Promise<string> {
  if (import.meta.env.DEV && config.mock) return action === 'accept' ? 'accepted' : 'dismissed'
  const resp = await fetch(`${config.apiBase}/notifications/${encodeURIComponent(id)}/action`, {
    method: 'POST',
    headers: { ...(await authHeaders()), 'Content-Type': 'application/json' },
    body: JSON.stringify({ action }),
  })
  const data = await jsonOrThrow<{ actionState?: string }>(resp, t('err.notify.act'))
  return data.actionState ?? ''
}

// listAnnouncements 拉命中受众的活跃公告（含已读态）。
export async function listAnnouncements(): Promise<AnnouncementItem[]> {
  if (import.meta.env.DEV && config.mock) return []
  const resp = await fetch(`${config.apiBase}/announcements`, { headers: await authHeaders() })
  const data = await jsonOrThrow<{ announcements?: AnnouncementItem[] }>(resp, t('err.notify.announcements'))
  return data.announcements ?? []
}

// markAnnouncementRead 标某公告已读。
export async function markAnnouncementRead(id: string): Promise<void> {
  const resp = await fetch(`${config.apiBase}/announcements/${encodeURIComponent(id)}/read`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  await jsonOrThrow<unknown>(resp, t('err.notify.markAnnouncement'))
}
