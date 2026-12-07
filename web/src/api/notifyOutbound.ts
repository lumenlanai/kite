// 通知外发渠道 REST 客户端：控制台「通知设置」页管理群机器人 webhook。
// 鉴权携 account access JWT（Authorization: Bearer），owner 守门在 relay（越权 404）。
// mock 分支（config.mock）：维护本地内存态，保原型离线可跑 / E2E 无需真 relay + token。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { parseJsonObject } from '../util/jsonObject'
import { accessToken } from '@lumenlanai/kite-web/auth'

export type OutboundProvider = 'feishu' | 'wecom' | 'dingtalk'
// 与 relay internal/notify.OutboundEvent 契约对齐（改一处须同步）。
export type OutboundEvent = 'authz_pending' | 'delegation_done' | 'delegation_failed' | 'machine_offline'

// 渠道视图（relay 脱敏后：URL 掩码、secret 只回是否已配）。
export interface OutboundChannel {
  id: string
  provider: OutboundProvider
  webhookUrlMasked: string
  hasSecret: boolean
  events: OutboundEvent[]
  enabled: boolean
  createdAt: string
}

export interface OutboundCreateInput {
  provider: OutboundProvider
  webhookUrl: string
  secret?: string
  events: OutboundEvent[]
  enabled?: boolean
}

export interface OutboundPatch {
  webhookUrl?: string
  secret?: string
  events?: OutboundEvent[]
  enabled?: boolean
}

async function authHeaders(json = false): Promise<Record<string, string>> {
  const token = await accessToken()
  const h: Record<string, string> = { Authorization: `Bearer ${token}` }
  if (json) h['Content-Type'] = 'application/json'
  return h
}

// 这一页自己报的失败：文案已按码查好（或是这一步的兜底文案），可以直接给人看。
export class OutboundError extends Error {}

// 只认 JSON 里的错误码（按码查文案）；纯文本响应（如没有这个接口时回的「404 page not found」）、
// 状态码一律不显示，统一用这一步的兜底文案。
async function okOrThrow(resp: Response, failMsg: string): Promise<void> {
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    const code = parseJsonObject(text)?.error
    throw new OutboundError(humanizeError(typeof code === 'string' ? code : '', failMsg))
  }
}

// 页面上显示的失败文案：本页报的用它查好的话；网络断开等别的异常一律用这一步的兜底文案。
export function outboundErrorText(e: unknown, fallback: string): string {
  return e instanceof OutboundError && e.message ? e.message : fallback
}

// ── mock 内存态（离线原型 / E2E） ──
// i18n-allow-block: 样本数据只在 dev 的 mock 分支存在，生产构建会把它摇掉
let mockRows: OutboundChannel[] = []
let mockSeq = 0
// 掩码与 relay maskWebhookURL 口径对齐（BUG-09）：只露 scheme://host（provider 域名），path/query（token 所在）
// 整体遮蔽——尾部 4 字符对短 token 仍会泄露末段，一律不露。非法 URL 回退只露前段。
function maskURL(u: string): string {
  const s = u.trim()
  if (!s) return ''
  try {
    const parsed = new URL(s)
    if (parsed.host) return `${parsed.protocol}//${parsed.host}/…`
  } catch {
    /* 非法 URL → 回退 */
  }
  return s.slice(0, 12) + '…'
}

// i18n-allow-block-end
export async function listOutboundChannels(): Promise<OutboundChannel[]> {
  if (config.mock) return mockRows.slice()
  const resp = await fetch(`${config.apiBase}/notify/outbound-channels`, { headers: await authHeaders() })
  await okOrThrow(resp, t('err.outbound.list'))
  const data = (await resp.json()) as { channels?: OutboundChannel[] }
  return data.channels ?? []
}

export async function createOutboundChannel(input: OutboundCreateInput): Promise<OutboundChannel> {
  if (config.mock) {
    const ch: OutboundChannel = {
      id: `nob_mock_${++mockSeq}`,
      provider: input.provider,
      webhookUrlMasked: maskURL(input.webhookUrl),
      hasSecret: !!(input.secret && input.secret.trim()),
      events: [...input.events],
      enabled: input.enabled ?? true,
      createdAt: new Date().toISOString(), // 真时间（epoch0 会让「时间栏」空白）
    }
    // 存**深拷贝**进 mockRows、返回独立对象（M4/BUG-05）：真模式 relay 返回的新对象与本地 store 无共享，
    // patch 真 fetch 不改本地对象 → view 的 `ch.enabled=next` 正常触发重渲。mock 若共享同一引用，
    // patchOutboundChannel 直接改 raw `row.enabled` 绕过 Vue proxy、再 `ch.enabled=next` 值已相等 →
    // Vue 判无变更不重渲 → 停用开关翻了却不置灰。深拷贝复刻真模式语义。
    mockRows.push({ ...ch, events: [...ch.events] })
    return ch
  }
  const resp = await fetch(`${config.apiBase}/notify/outbound-channels`, {
    method: 'POST',
    headers: await authHeaders(true),
    body: JSON.stringify(input),
  })
  await okOrThrow(resp, t('err.outbound.create'))
  const data = (await resp.json()) as { channel: OutboundChannel }
  return data.channel
}

export async function patchOutboundChannel(id: string, patch: OutboundPatch): Promise<void> {
  if (config.mock) {
    const row = mockRows.find((r) => r.id === id)
    if (row) {
      if (patch.enabled !== undefined) row.enabled = patch.enabled
      if (patch.events !== undefined) row.events = patch.events
      if (patch.webhookUrl !== undefined) row.webhookUrlMasked = maskURL(patch.webhookUrl)
      if (patch.secret !== undefined) row.hasSecret = !!patch.secret.trim()
    }
    return
  }
  const resp = await fetch(`${config.apiBase}/notify/outbound-channels/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: await authHeaders(true),
    body: JSON.stringify(patch),
  })
  await okOrThrow(resp, t('err.outbound.update'))
}

export async function deleteOutboundChannel(id: string): Promise<void> {
  if (config.mock) {
    mockRows = mockRows.filter((r) => r.id !== id)
    return
  }
  const resp = await fetch(`${config.apiBase}/notify/outbound-channels/${encodeURIComponent(id)}`, {
    method: 'DELETE',
    headers: await authHeaders(),
  })
  await okOrThrow(resp, t('err.outbound.delete'))
}

// testOutboundChannel 发一条测试消息到该渠道；失败抛错（含 relay 回的原因）。
export async function testOutboundChannel(id: string): Promise<void> {
  if (config.mock) return // mock 无真 webhook，视作成功
  const resp = await fetch(`${config.apiBase}/notify/outbound-channels/${encodeURIComponent(id)}/test`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  await okOrThrow(resp, t('err.outbound.test'))
}
