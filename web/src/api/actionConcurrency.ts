// 行动的「最多同时几路」：这条行动里同时在跑的成员上限，与「审批方式」是两个互不相干的设置。
// 用户本人在这里改，调高调低都立即生效；智能体想调高只能发起一条「等你决定」，不经这里。
// relay 只回码不回文案：错误按码查文案，认不出的落到兜底句。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { locale } from '../i18n'
import { actionGrantMessages } from '../i18n/actionGrant'
import { TaskApiError } from './tasks'
import { mockActionConcurrency } from './actionConcurrencyMock'

/** 一条行动此刻的上限与在跑数（running 是服务端口径；页面上显示的在跑数用实时会话现算，两者同源）。 */
export interface ActionConcurrencyView {
  maxConcurrent: number
  /** 在跑的成员（不含主对话）与正在启动 / 恢复的成员（两者不重叠，占着名额的是两者之和）。 */
  running: number
  starting?: number
  startingSessionIds?: string[]
  remaining: number
  full: boolean
}

async function request(taskId: string, method: 'GET' | 'PUT', body?: { maxConcurrent: number }): Promise<ActionConcurrencyView> {
  if (import.meta.env.DEV && config.mock) return mockActionConcurrency.request(taskId, method, body)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks/${encodeURIComponent(taskId)}/concurrency`, {
      method,
      cache: 'no-store',
      headers: { Authorization: `Bearer ${token}`, ...(body ? { 'Content-Type': 'application/json' } : {}) },
      ...(body ? { body: JSON.stringify(body) } : {}),
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { error?: unknown }
    throw new TaskApiError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status)
  }
  return (await resp.json()) as ActionConcurrencyView
}

/** 这条行动当前的上限与在跑数。 */
export function getActionConcurrency(taskId: string): Promise<ActionConcurrencyView> {
  return request(taskId, 'GET')
}

/** 改上限（1–20），立即生效。 */
export function setActionConcurrency(taskId: string, maxConcurrent: number): Promise<ActionConcurrencyView> {
  return request(taskId, 'PUT', { maxConcurrent })
}

/** 失败码 → 一句人话。 */
export function actionConcurrencyErrorText(error: unknown): string {
  const words = actionGrantMessages[locale.value]
  const code = error instanceof TaskApiError ? error.code : ''
  if (code === 'action_ended') return words.actionEnded
  return words.failed
}
