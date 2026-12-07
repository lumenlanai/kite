// 会话按页取 / 按编号取（GET /v1/sessions、GET /v1/sessions/:id）。
// 机群快照只带没结束的会话和最近几条已结束的；较早已结束的会话滚动到底时按页取，
// 点开链接 / 通知 / 行动页指向的会话不在已加载里时按编号补取。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { Session } from '../wire/view'

/** 一页会话：next 缺省（空串）= 到底了；total 是该 state 下可见会话的全量准数。 */
export interface SessionPage {
  items: Session[]
  next: string
  total: number
}

export type SessionListState = 'live' | 'ended' | 'all'

/** 每次滚动取的条数。 */
const SESSION_PAGE_SIZE = 30
/** 按编号补取一次最多带几个（与 relay sessionIDsMax 一致）。 */
const SESSION_IDS_MAX = 50

async function getJSON<T>(path: string, failKey: 'err.session.list' | 'err.session.load'): Promise<T> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}${path}`, { headers: { Authorization: `Bearer ${token}` } })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new SessionFetchError(resp.status, humanizeError(text, t(failKey, { status: resp.status })))
  }
  return (await resp.json()) as T
}

class SessionFetchError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

// listSessionsPage 取一页会话。mock 模式没有更多会话（演示数据都在快照里）。
export async function listSessionsPage(opts: { state?: SessionListState; limit?: number; after?: string } = {}): Promise<SessionPage> {
  if (config.mock) {
    if (import.meta.env.DEV && config.mockFleet.startsWith('history')) {
      const m = await import('./mockSessionHistory')
      return m.mockHistoryPage(opts.after ?? '', opts.limit ?? SESSION_PAGE_SIZE)
    }
    return { items: [], next: '', total: 0 }
  }
  const q = new URLSearchParams()
  q.set('state', opts.state ?? 'all')
  q.set('limit', String(opts.limit ?? SESSION_PAGE_SIZE))
  if (opts.after) q.set('after', opts.after)
  const out = await getJSON<{ items?: Session[]; next?: string; total?: number }>(`/sessions?${q.toString()}`, 'err.session.list')
  const items = out.items ?? []
  return { items, next: out.next ?? '', total: out.total ?? items.length }
}

// getSessionsByIds 按编号补取（查不到或无权看的静默略过）。超过上限自动分批。
export async function getSessionsByIds(ids: string[]): Promise<Session[]> {
  if (config.mock || ids.length === 0) return []
  const out: Session[] = []
  for (let i = 0; i < ids.length; i += SESSION_IDS_MAX) {
    const chunk = ids.slice(i, i + SESSION_IDS_MAX)
    const page = await getJSON<{ items?: Session[] }>(`/sessions?ids=${chunk.map(encodeURIComponent).join(',')}`, 'err.session.load')
    out.push(...(page.items ?? []))
  }
  return out
}
