// 通知渠道 REST 客户端：渠道来自已安装的通知插件，设置页只管理订阅开关、事件与测试。
// 鉴权携 account access JWT（Authorization: Bearer），owner 守门在 relay（越权 404）。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { parseJsonObject } from '../util/jsonObject'
import type { NotifyChannelList, NotifyChannelView, NotifyEvent } from '../wire/plugins'

export type NotifyChannel = NotifyChannelView
export type { NotifyChannelList, NotifyEvent }

export interface NotifyChannelPatch {
  enabled: boolean
  events: NotifyEvent[]
}

export interface NotifyChannelTestResult {
  ok: boolean
  errorCode?: string
}

async function authHeaders(json = false): Promise<Record<string, string>> {
  const token = await accessToken()
  const h: Record<string, string> = { Authorization: `Bearer ${token}` }
  if (json) h['Content-Type'] = 'application/json'
  return h
}

// 这一页自己报的失败：文案已按码查好（或是这一步的兜底文案），可以直接给人看。
class NotifyChannelError extends Error {}

function errorText(body: Record<string, unknown> | null, fallback: string): string {
  for (const field of ['code', 'error'] as const) {
    const raw = body?.[field]
    if (typeof raw !== 'string' || !raw.trim()) continue
    const text = humanizeError(raw, '')
    if (text) return text
  }
  return fallback
}

async function readJson(resp: Response, fallback: string): Promise<Record<string, unknown>> {
  const text = await resp.text().catch(() => '')
  const body = parseJsonObject(text)
  if (!resp.ok) throw new NotifyChannelError(errorText(body, fallback))
  return body ?? {}
}

// 页面上显示的失败文案：本页报的用它查好的话；网络断开等别的异常一律用这一步的兜底文案。
// 也认裸错误码，便于测试接口把 { ok:false, errorCode } 里的码交给同一处查文案。
export function notifyChannelErrorText(e: unknown, fallback: string): string {
  if (e instanceof NotifyChannelError && e.message) return e.message
  if (typeof e === 'string' && e.trim()) return humanizeError(e, fallback)
  if (e && typeof e === 'object') {
    const body = e as { code?: unknown; error?: unknown; message?: unknown }
    for (const raw of [body.code, body.error]) {
      if (typeof raw === 'string' && raw.trim()) {
        const text = humanizeError(raw, '')
        if (text) return text
      }
    }
    if (typeof body.message === 'string' && !/\s/.test(body.message.trim())) {
      const text = humanizeError(body.message, '')
      if (text) return text
    }
  }
  return fallback
}

export async function listNotifyChannels(): Promise<NotifyChannelList> {
  if (config.mock) return { channels: [], skippedDuplicates: 0, catalogHasNotify: false }
  const resp = await fetch(`${config.apiBase}/notify/channels`, { headers: await authHeaders() })
  const data = await readJson(resp, t('notify.channels.err.load'))
  return {
    channels: Array.isArray(data.channels) ? (data.channels as NotifyChannel[]) : [],
    skippedDuplicates: typeof data.skippedDuplicates === 'number' ? data.skippedDuplicates : 0,
    catalogHasNotify: data.catalogHasNotify === true,
  }
}

export async function patchNotifyChannel(installId: string, patch: NotifyChannelPatch): Promise<NotifyChannel> {
  if (config.mock) {
    return {
      installId,
      pluginName: '',
      title: { zh: '', en: '' },
      pluginState: 'active',
      connected: true,
      supportedEvents: [],
      enabled: patch.enabled,
      events: patch.events.slice(),
    }
  }
  const resp = await fetch(`${config.apiBase}/notify/channels/${encodeURIComponent(installId)}`, {
    method: 'PATCH',
    headers: await authHeaders(true),
    body: JSON.stringify(patch),
  })
  return (await readJson(resp, t('notify.channels.err.save'))) as unknown as NotifyChannel
}

export async function testNotifyChannel(installId: string): Promise<NotifyChannelTestResult> {
  if (config.mock) return { ok: true }
  const resp = await fetch(`${config.apiBase}/notify/channels/${encodeURIComponent(installId)}/test`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  const body = await readJson(resp, t('notify.channels.err.test'))
  if (body.ok === true) return { ok: true }
  return { ok: false, ...(typeof body.errorCode === 'string' ? { errorCode: body.errorCode } : {}) }
}

export async function confirmNotifyDuplicates(): Promise<number> {
  if (config.mock) return 0
  const resp = await fetch(`${config.apiBase}/notify/channels/confirm-duplicates`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  const body = await readJson(resp, t('notify.channels.err.save'))
  return typeof body.confirmed === 'number' ? body.confirmed : 0
}
