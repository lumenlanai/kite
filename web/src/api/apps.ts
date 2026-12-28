// 应用（/v1/apps/*）的 REST 客户端：换界面票、应用发起的工具调用、取回已落定的调用、界面自己的私有状态。
// 路径不带 /v1：config.apiBase 本身就是 relay 的 v1 基址。relay 只回码不回文案：错误按码查文案。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { config } from './config'
import type { AppCallReply, AppCallRequest, AppLinks, AppLinksChange, AppStateView, AppViewTicket } from '../wire/apps'

export class AppApiError extends Error {
  constructor(public code: string, public status = 0, public data?: Record<string, unknown>) {
    super(code)
    this.name = 'AppApiError'
  }
}

const enc = encodeURIComponent

async function request<T>(method: 'GET' | 'POST' | 'PUT', path: string, body?: unknown): Promise<T> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
    })
  } catch {
    throw new AppApiError('network')
  }
  const data = (await resp.json().catch(() => null)) as { error?: unknown; code?: unknown } | null
  if (resp.ok) return data as T
  const code = typeof data?.code === 'string' ? data.code : typeof data?.error === 'string' ? data.error : ''
  throw new AppApiError(code || `http_${resp.status}`, resp.status)
}

/** 票地址在 relay 的 /v1 下；网页经 apiBase 访问同一个服务。 */
export function appViewSrc(ticket: AppViewTicket): string {
  return `${config.apiBase}${ticket.url.replace(/^\/v1(?=\/)/, '')}`
}

export const appsApi = {
  openView(installId: string, view: string): Promise<AppViewTicket> {
    return request('POST', `/apps/${enc(installId)}/views/${enc(view)}:open`, {})
  },
  call(installId: string, input: AppCallRequest): Promise<AppCallReply> {
    return request('POST', `/apps/${enc(installId)}/calls`, input)
  },
  getCall(installId: string, callId: string): Promise<AppCallReply> {
    return request('GET', `/apps/${enc(installId)}/calls/${enc(callId)}`)
  },
  getState(installId: string, view: string): Promise<AppStateView> {
    return request('GET', `/apps/${enc(installId)}/state/${enc(view)}`)
  },
  putState(installId: string, view: string, state: unknown): Promise<{ ok: boolean }> {
    return request('PUT', `/apps/${enc(installId)}/state/${enc(view)}`, { state })
  },
  /** 读关联表的一个键，不改动任何内容。 */
  getLinks(installId: string, key: string): Promise<AppLinks> {
    return request('GET', `/apps/${enc(installId)}/links?key=${enc(key)}`)
  },
  /** 按增删合并关联表的一个键，回合并后的内容。 */
  putLinks(installId: string, change: AppLinksChange): Promise<AppLinks> {
    return request('PUT', `/apps/${enc(installId)}/links`, change)
  },
}
