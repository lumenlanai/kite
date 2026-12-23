// 对话中换权限的网页接口（relay 的 permission_request.go）。
//   POST /sessions/:id/permission-switch               提请：{ mode, when, acknowledge? }
//   POST /sessions/:id/permission-switch/:rid/cancel   撤销还排着的请求
// 状态不在这里存：排队 / 正在换 / 结果都经机群快照里这个会话的 permissionControl 回到界面。
// 被拒时服务端回 4xx { error: 码 }；还有后果没确认时另带 needs。码交给 i18n/chatPermission 查人话。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { SessionPermissionRequest } from '../wire/permission'

/** 换之前要用户确认的一件后果：interrupt 停掉正在做的这一步 / background 停掉后台任务 / queued 丢掉还没处理的消息。 */
export interface PermissionNeed {
  kind: string
  count?: number
}

export interface PermissionWrite {
  mode: string
  when: SessionPermissionRequest['when']
  acknowledge?: string[]
}

export type PermissionSwitchResult =
  | { ok: true; request: SessionPermissionRequest }
  | { ok: false; reason: string; needs?: PermissionNeed[] }

const useMock = () => import.meta.env.DEV && config.mock

async function call(path: string, body: unknown): Promise<PermissionSwitchResult> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
      body: JSON.stringify(body),
    })
  } catch {
    return { ok: false, reason: 'unavailable' }
  }
  const out = (await resp.json().catch(() => ({}))) as { error?: string; needs?: PermissionNeed[]; request?: SessionPermissionRequest }
  if (!resp.ok || !out.request) return { ok: false, reason: out.error || 'unavailable', ...(Array.isArray(out.needs) ? { needs: out.needs } : {}) }
  return { ok: true, request: out.request }
}

export async function requestPermissionSwitch(sessionId: string, body: PermissionWrite): Promise<PermissionSwitchResult> {
  if (useMock()) return (await import('./mockPermission')).mockRequestPermission(sessionId, body)
  return call(`/sessions/${encodeURIComponent(sessionId)}/permission-switch`, body)
}

export async function cancelPermissionSwitch(sessionId: string, requestId: string): Promise<PermissionSwitchResult> {
  if (useMock()) return (await import('./mockPermission')).mockCancelPermission(sessionId, requestId)
  return call(`/sessions/${encodeURIComponent(sessionId)}/permission-switch/${encodeURIComponent(requestId)}/cancel`, {})
}
