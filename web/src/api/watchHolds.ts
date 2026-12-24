// 停止观察 / 取消定时的网页入口（POST /v1/watches/:id/cancel、/v1/timers/:id/cancel）。
// 与 MCP 工具共用同一个服务端函数、同一套权限；relay 只回码不回文案，这里只往外抛 WatchHoldError(code)，界面一律用「没能停止」那一句。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { config } from './config'

class WatchHoldError extends Error {
  constructor(public code: string, public status = 0) {
    super(code)
    this.name = 'WatchHoldError'
  }
}

async function post(path: string): Promise<void> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, { method: 'POST', headers: { Authorization: `Bearer ${token}` }, cache: 'no-store' })
  } catch {
    throw new WatchHoldError('network')
  }
  if (resp.ok) return
  const data = (await resp.json().catch(() => ({}))) as { error?: unknown }
  throw new WatchHoldError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status)
}

export const stopWatch = (watchId: string) => post(`/watches/${encodeURIComponent(watchId)}/cancel`)
export const cancelTimer = (timerId: string) => post(`/timers/${encodeURIComponent(timerId)}/cancel`)
