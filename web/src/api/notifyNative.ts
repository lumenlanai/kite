// KW 共用的全产品数据层；notify 唯一权威，不读取云鸢通知代理。
import { notifyRequest } from './notifyAuthority'
export interface NativeNotification {
 id: string; accountId: string; product: string; category: string; type: string
 title: string; body: string; urgent: boolean; severity: string
 version: string; createdAt: string; updatedAt: string
 readAt: string | null; handledAt: string | null; revokedAt: string | null; expiresAt: string | null
 actions?: {id: string; label: string; kind: string; route: string}[]
 deepLink: { productRoute: string; appRoute?: string; webUrl?: string }
 // target：云鸢通知的语义目的地（通知目的地合同）；在顶层，平台存量转来的在 source 上。
 target?: unknown
 // product / ref：其它产品给的来源引用（邮件应用等你确认的发信请求带上，云鸢据此直达同一件事的卡）。
 source?: { product?: string; ref?: string; legacyId?: string; payload?: Record<string, unknown>; target?: unknown; actionState?: string; announcementId?: string }
 legacyId?: string; announcementId?: string
}
export interface NativeCounts {total: number; urgent?: number; byCategory: Record<string, number>; byProduct: Record<string, number>; accountSeq: string; cursor: string}
/** Same predicate as the platform counter and unread query. */
export function isUnreadNotification(n: NativeNotification): boolean {
 return !n.readAt && !n.handledAt && !n.revokedAt && (!n.expiresAt || Date.parse(n.expiresAt) > Date.now())
}
export interface NativeList {items: NativeNotification[]; total: number; nextCursor: string; snapshotCursor: string; snapshotAt: string; counts: NativeCounts}
export interface NativeMutation {notification?: NativeNotification; affected: number; counts: NativeCounts; cursor: string}
export interface NativePreferences {version: string; enabled: boolean; dnd: {enabled: boolean; timezone: string; start: string; end: string}; rules: Record<string, boolean>}
export function notifyList(filter: {category?: string; product?: string; unread?: boolean; cursor?: string; limit?: number} = {}) {
 const q = new URLSearchParams()
 for (const [key,value] of Object.entries(filter)) if (value !== undefined) q.set(key, String(value))
 return notifyRequest<NativeList>(`/notifications?${q}`)
}
export const notifyGet = (id: string) => notifyRequest<NativeNotification>(`/notifications/${encodeURIComponent(id)}`)
export const notifyCounts = () => notifyRequest<NativeCounts>('/notifications/unread-count')
export const notifyRead = (id: string) => notifyRequest<NativeMutation>(`/notifications/${encodeURIComponent(id)}:read`, {method: 'POST', body: '{}'})
export const notifyHandle = (id: string) => notifyRequest<NativeMutation>(`/notifications/${encodeURIComponent(id)}:handle`, {method: 'POST', body: '{}'})
// 调用方先展示受影响范围，确认时传同一快照/截止/幂等键；重试不能重新选集合。
export const notifyReadAll = (snapshot: {category?: string; cutoffAt: string; snapshotCursor: string}, key: string) => notifyRequest<NativeMutation>('/notifications:read-all', {method: 'POST', headers: {'Idempotency-Key': key}, body: JSON.stringify(snapshot)})
