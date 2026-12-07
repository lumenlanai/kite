// 回看网页接口：判断能否继续聊、打开置顶、检索、定位旧链接及删除记录。
// relay 只回码；界面按码查 i18n/history.ts，认不出的码走兜底句。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { guardedFetch } from './opPassword'
import type { ArchiveLocate, HistoryContinue, HistorySearchPage } from '../wire/events'

export type { ArchiveLocate, HistoryContinue, HistorySearchItem, HistorySearchPage } from '../wire/events'

class HistoryApiError extends Error {
  constructor(
    public code: string,
    public status: number,
  ) {
    super(code)
    this.name = 'HistoryApiError'
  }
}

async function authed(path: string, init: RequestInit = {}): Promise<Response> {
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}${path}`, { cache: 'no-store', ...init, headers: { Authorization: `Bearer ${token}`, ...(init.headers ?? {}) } })
  } catch {
    throw new HistoryApiError('network', 0)
  }
  return resp
}

async function failOf(resp: Response): Promise<HistoryApiError> {
  const data = (await resp.json().catch(() => ({}))) as { error?: unknown }
  return new HistoryApiError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status)
}

/** 这段已结束的对话现在能不能接上（现查，不缓存）。查不到时按「不能」处理，不显示按钮。 */
export async function fetchContinue(sessionId: string): Promise<HistoryContinue> {
  if (import.meta.env.DEV && config.mock) return (await import('./historyMock')).mockContinueCheck(sessionId)
  const resp = await authed(`/sessions/${encodeURIComponent(sessionId)}/continue`)
  if (!resp.ok) throw await failOf(resp)
  return (await resp.json()) as HistoryContinue
}

/** 打开了一条历史会话：服务端把它的「最近打开」记成现在，历史分组里据此排到最前。失败不回滚本地位置。 */
export async function markTaskOpened(taskId: string): Promise<number | null> {
  if (import.meta.env.DEV && config.mock) return Date.now()
  const resp = await authed(`/tasks/${encodeURIComponent(taskId)}/opened`, { method: 'POST' })
  if (!resp.ok) return null
  const data = (await resp.json().catch(() => ({}))) as { historyAt?: number }
  return typeof data.historyAt === 'number' ? data.historyAt : null
}

/** 按标题、结局、对话内容检索历史会话。 */
export async function searchHistory(q: string, opts: { after?: string; limit?: number } = {}): Promise<HistorySearchPage> {
  if (import.meta.env.DEV && config.mock) return (await import('./historyMock')).mockSearch(q)
  const params = new URLSearchParams({ q })
  if (opts.after) params.set('after', opts.after)
  if (opts.limit) params.set('limit', String(opts.limit))
  const resp = await authed(`/history/search?${params}`)
  if (!resp.ok) throw await failOf(resp)
  const page = (await resp.json()) as HistorySearchPage
  return { ...page, items: page.items ?? [] }
}

/** 旧归档链接落到哪：有会话落到会话，没有会话的旧归档落到记录视图；不存在或无权返回 null。 */
export async function locateArchive(archiveId: string): Promise<ArchiveLocate | null> {
  if (import.meta.env.DEV && config.mock) return (await import('./historyMock')).mockLocate(archiveId)
  const resp = await authed(`/archives/${encodeURIComponent(archiveId)}/locate`)
  if (resp.status === 404) return null
  if (!resp.ok) throw await failOf(resp)
  return (await resp.json()) as ArchiveLocate
}

/** 删一段记录（DELETE /v1/archives/:id）。relay 级联删记录对象与检索块；高危不可逆，过操作密码门。 */
export async function deleteHistoryRecord(archiveId: string): Promise<void> {
  if (import.meta.env.DEV && config.mock) return (await import('./historyMock')).mockDeleteRecord(archiveId)
  const resp = await guardedFetch(async () => {
    const token = await accessToken()
    return fetch(`${config.apiBase}/archives/${encodeURIComponent(archiveId)}`, { method: 'DELETE', headers: { Authorization: `Bearer ${token}` } })
  })
  if (!resp.ok) throw await failOf(resp)
}
