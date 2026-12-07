import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { TaskApiError } from './tasks'
import type { SessionDispatcherNotice } from '../wire/view'

// 任务对话有动静时是否提醒派它的主对话（与智能体的 set_dispatch_notify 同一处落库）。
export async function setDispatchNotify(sessionId: string, enabled: boolean): Promise<SessionDispatcherNotice> {
  if (import.meta.env.DEV && config.mock) return { enabled, state: enabled ? undefined : 'off' }
  const token = await accessToken()
  const response = await fetch(`${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/dispatch-notify`, {
    method: 'PUT',
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
    cache: 'no-store',
    body: JSON.stringify({ enabled }),
  })
  if (!response.ok) {
    const body = await response.json().catch(() => ({}))
    throw new TaskApiError(typeof body.error === 'string' ? body.error : 'request_unavailable', response.status)
  }
  const body = (await response.json()) as { notifyDispatcher?: SessionDispatcherNotice }
  return body.notifyDispatcher ?? { enabled }
}
