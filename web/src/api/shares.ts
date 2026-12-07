// 机器分享 REST 客户端。鉴权：携 account access JWT（Authorization: Bearer），与 machine /
// onboard / WS 同一身份。owner 守门在 relay（sharer 必须 = OwnerOf）；承接键 = phone（首登 /v1/me 匹配）。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { guardedFetch } from './opPassword'
import { accessToken } from '@lumenlanai/kite-web/auth'

export interface MachineScope {
  agents?: string[]
  workspaces?: string[]
}

export interface ShareInviteLink {
  shareId: string
  inviteUrl: string
  phoneMasked: string
  expiresAt: string
}

export interface OutgoingShare {
  id: string
  machineId: string
  machineLabel: string
  phoneMasked: string
  claimed: boolean
  scope: MachineScope
  status: 'pending' | 'active' | 'suspended' | 'revoked' | 'expired'
  activeSession: number
  trafficBytes: number
  expiresAt?: string | null
  createdAt: string
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

async function asError(resp: Response, fallback: string): Promise<Error> {
  const text = await resp.text().catch(() => '')
  // 经 humanizeError 出消息：裸机器码（step_up_required 等）→ 用户语言；中文句子原样透出；空 → fallback。
  // 原始 body 仍挂在 err.body 上供调用方按需检查（不影响展示）。
  const err = new Error(humanizeError(text, fallback)) as Error & { status?: number; body?: string }
  err.status = resp.status
  err.body = text
  return err
}

// 邀请链接补全为绝对 URL（[真机反馈：链接不完整]）：relay 未配 KITE_RELAY_WEB_APP_BASE_URL 时返
// 相对路径 `/invite/<token>`，原样复制到微信 / 短信是没有域名、点不开的残链。这里统一拼当前站点 origin
// 兜底（前端始终知道自己被哪个域名访问、比 relay 静态配置更可靠）；relay 已配绝对 base（http(s) 开头）则原样用。
function absoluteInviteUrl(url: string): string {
  if (!url || /^https?:\/\//i.test(url)) return url
  if (typeof window !== 'undefined' && window.location?.origin) {
    return window.location.origin + (url.startsWith('/') ? url : '/' + url)
  }
  return url
}

// createShare 发起分享（owner 守门 + 付费门控 + 去重 + 限频在 relay）。返回邀请链接（明文只此一次）。
export async function createShare(
  machineId: string,
  phone: string,
  workspaces: string[],
  agents: string[],
  expiresIn: string,
): Promise<ShareInviteLink> {
  // 经 guardedFetch：relay 操作密码门未过（401 op_password_required）→ 弹操作密码层 → 通过后重发（发起分享高危）。
  const resp = await guardedFetch(async () =>
    fetch(`${config.apiBase}/machines/${encodeURIComponent(machineId)}/shares`, {
      method: 'POST',
      headers: await authHeaders(),
      body: JSON.stringify({ phone, workspaces, agents, expiresIn }),
    }),
  )
  if (!resp.ok) throw await asError(resp, t('err.share.create'))
  const link = (await resp.json()) as ShareInviteLink
  return { ...link, inviteUrl: absoluteInviteUrl(link.inviteUrl) }
}

// fetchOutgoingShares 「我分享出去的」列表。
export async function fetchOutgoingShares(): Promise<OutgoingShare[]> {
  const resp = await fetch(`${config.apiBase}/shares/outgoing`, { headers: await authHeaders() })
  if (!resp.ok) throw await asError(resp, t('err.share.list'))
  const body = (await resp.json()) as { shares: OutgoingShare[] }
  return body.shares ?? []
}

// regenInvite 重发邀请链接（撤旧 + 建新）。
export async function regenInvite(shareId: string): Promise<ShareInviteLink> {
  const resp = await fetch(`${config.apiBase}/shares/${encodeURIComponent(shareId)}/invite`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  if (!resp.ok) throw await asError(resp, t('err.share.resend'))
  const link = (await resp.json()) as ShareInviteLink
  return { ...link, inviteUrl: absoluteInviteUrl(link.inviteUrl) }
}

// revokeShare 撤销分享（+ 立即断连 grantee 活跃会话）。
export async function revokeShare(shareId: string): Promise<void> {
  const resp = await fetch(`${config.apiBase}/shares/${encodeURIComponent(shareId)}`, {
    method: 'DELETE',
    headers: await authHeaders(),
  })
  if (!resp.ok) throw await asError(resp, t('err.share.revoke'))
}

// previewInvite 只读预览邀请（[真机反馈 #4]）：承接前先展示「谁把哪台机分享给你 + 有效期」，不消费邀请。
export interface InvitePreview {
  valid: boolean
  reason: string // '' | 'not_found' | 'expired' | 'used' | 'revoked'
  machineLabel: string
  granteePhoneMasked: string
  expiresAt: string
}
export async function previewInvite(token: string): Promise<InvitePreview> {
  const resp = await fetch(`${config.apiBase}/share-invites/preview`, {
    method: 'POST',
    headers: await authHeaders(),
    body: JSON.stringify({ token }),
  })
  if (!resp.ok) throw await asError(resp, t('err.share.preview'))
  return (await resp.json()) as InvitePreview
}

// acceptInvite 承接邀请链接（/v1/me phone 匹配；不匹配 relay 返 409 + phoneMasked）。
export interface AcceptInviteResult {
  machineId: string
  machineLabel: string
}
export async function acceptInvite(token: string): Promise<AcceptInviteResult> {
  const resp = await fetch(`${config.apiBase}/share-invites/accept`, {
    method: 'POST',
    headers: await authHeaders(),
    body: JSON.stringify({ token }),
  })
  if (!resp.ok) throw await asError(resp, t('err.share.accept'))
  return (await resp.json()) as AcceptInviteResult
}
