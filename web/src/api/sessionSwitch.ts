// 对话中途换模型 / 思考深度的网页接口（relay 的 session_switch_tools.go）。
//   POST /sessions/:id/switch               提请：{model?, effort?, acknowledgeQualityImpact?}
//   POST /sessions/:id/switch/:rid/cancel   撤销排队中的请求
// 状态本身不在这里存：提请 / 生效 / 结果都经 fleet 快照里这个会话的 switchModel / pendingSwitch / lastSwitch 回到界面，
// 与 MCP 工具读到的是同一个切换槽。被拒时服务端回 4xx {error: 码}，码交给 i18n/chatSwitch 查人话（查不到有兜底）。
// 真连接走 relay；本地调试（mock）时转给演示用的假实现，页面不必知道差别。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { SwitchRequest } from '../wire/view'

export type SwitchResult =
  | { ok: true; request: SwitchRequest; merged: boolean }
  | { ok: false; reason: string; request?: SwitchRequest }

export interface SwitchWrite {
  model?: string
  effort?: string
  /** 换模型必须带：用户已看过「可能影响回答质量」那句并点了「仍要切换」。只换深度不需要。 */
  acknowledgeQualityImpact?: boolean
}

const useMock = () => import.meta.env.DEV && config.mock

async function call(path: string, body: unknown): Promise<SwitchResult> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
      body: JSON.stringify(body ?? {}),
    })
  } catch {
    return { ok: false, reason: 'unavailable' }
  }
  const out = (await resp.json().catch(() => ({}))) as { error?: string; request?: SwitchRequest; merged?: boolean }
  if (!resp.ok || !out.request) return { ok: false, reason: out.error || 'unavailable', ...(out.request ? { request: out.request } : {}) }
  return { ok: true, request: out.request, merged: out.merged === true }
}

/** 提请换模型 / 深度：忙时排队、不忙立刻开始；已有排队的请求会合并。 */
export async function requestSwitch(sessionId: string, body: SwitchWrite): Promise<SwitchResult> {
  if (useMock()) return (await import('./mockSwitch')).mockRequestSwitch(sessionId, body)
  return call(`/sessions/${encodeURIComponent(sessionId)}/switch`, body)
}

/** 撤销还在排队的请求（已经开始换就撤不了，服务端回 not_cancelable）。 */
export async function cancelSwitch(sessionId: string, requestId: string): Promise<SwitchResult> {
  if (useMock()) return (await import('./mockSwitch')).mockCancelSwitch(sessionId, requestId)
  return call(`/sessions/${encodeURIComponent(sessionId)}/switch/${encodeURIComponent(requestId)}/cancel`, {})
}
