import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { TaskApiError } from './tasks'
import type { ModelStopView } from '../wire/view'
import type { ModelStopClass, ModelStopCode } from '../wire/events'

export const memberKinds = ['session.idle', 'session.waiting', 'session.stalled', 'session.ended', 'session.resumed', 'session.status', 'session.notice', 'session.stalled_by_model'] as const
/** 只出现在动态里、不可订阅推送的类型（一轮结束但后台还在跑）。 */
/** 另有「成员在等主持」（action.member_waiting，主持看过的满 1 小时、其余满 10 分钟）：兜底提醒，同样不可订阅。 */
export type MemberEventKind = MemberKind | 'session.background' | 'action.member_waiting' | 'session.timer_exhausted'
export type MemberKind = typeof memberKinds[number]
export interface MemberPrefs { taskId: string; events: MemberKind[]; intervalSeconds: number; stalledSeconds: number; version?: number }
export interface MemberEvent { cursor: string; kind: MemberEventKind; sessionId: string; at: string; class?: string; severity?: string; detail?: { title?: string; goal?: string; prompt?: string; text?: string; reason?: string; menuId?: string; sourceEventId?: string; options?: { index: number; label: string }[]; state?: string; code?: string; noticeKind?: string; summary?: string; background?: { type?: string; status?: string; description?: string }[]; class?: string; autoContinue?: ModelStopView['autoContinue']; breaker?: ModelStopView['breaker']; vendor?: string; limit?: ModelStopView['limit']; resumeAt?: string; recoveredAt?: string; subject?: 'submission' | 'needs_input'; laneKey?: string; submissionId?: string; waitedMinutes?: number; waitingSince?: string } }
export interface MemberPage { prefs: MemberPrefs; events: MemberEvent[]; cursor: string; hasMore: boolean; hasOlder?: boolean; final?: boolean; trimmed?: boolean; mayHaveExpired?: boolean; cursorReset?: boolean; pending: { sessionId: string; status: string }[] }
/** limit：最新的一页（首屏）；before + limit：比它更早的一页；cursor：这个游标之后新增的。 */
export interface MemberQuery { cursor?: string; before?: string; limit?: number }
async function request<T>(taskId: string, method: 'GET' | 'PUT', query: MemberQuery = {}, prefs?: MemberPrefs): Promise<T> {
 if (import.meta.env.DEV && config.mock) return (await import('./mockMemberEvents')).memberEventsPreview<T>(taskId, method, query, prefs)
 const token = await accessToken()
 const response = await fetch(`${config.apiBase}/tasks/${encodeURIComponent(taskId)}/member-events${memberQueryString(query)}`, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, cache: 'no-store', ...(prefs ? { body: JSON.stringify(prefs) } : {}) })
 if (!response.ok) { const body = await response.json().catch(() => ({})); throw new TaskApiError(typeof body.error === 'string' ? body.error : 'request_unavailable', response.status) }
 return response.json() as Promise<T>
}
const memberQueryString = (q: MemberQuery) => { const p = new URLSearchParams(); if (q.cursor) p.set('cursor', q.cursor); if (q.before) p.set('before', q.before); if (q.limit) p.set('limit', String(q.limit)); const text = p.toString(); return text ? `?${text}` : '' }
export const getMemberEvents = (taskId: string, query: MemberQuery = {}) => request<MemberPage>(taskId, 'GET', query)
export const setMemberEvents = (prefs: MemberPrefs) => request<MemberPrefs>(prefs.taskId, 'PUT', {}, prefs)
/** 「模型报错停下」那一条的读回：detail 只有码；缺 class / code 的当作未识别（文案兜底），原文摘要不在界面上用。 */
export function modelStopOfEvent(event: MemberEvent): ModelStopView {
 const d = event.detail ?? {}
 return { at: event.at, vendor: d.vendor ?? '', class: (d.class ?? 'unknown') as ModelStopClass, code: (d.code ?? 'unknown') as ModelStopCode, autoContinue: d.autoContinue, breaker: d.breaker, ...(d.limit ? { limit: d.limit } : {}), ...(d.resumeAt ? { resumeAt: d.resumeAt } : {}), ...(d.recoveredAt ? { recoveredAt: d.recoveredAt } : {}) }
}
