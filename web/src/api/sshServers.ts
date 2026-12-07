// 「服务器」（SSH 连接记录）的 REST 客户端。接口形态见 wire/sshServers.ts；服务端只回码不回文案，
// 码翻成人话在 sshErrorText，认不出的码走通用兜底，界面上不出现码本身。
//   GET    /ssh-servers?cursor=&limit=          本人至少有一项权限的服务器（服务端没开这项能力时 404）
//   POST   /ssh-servers                         添加
//   PATCH  /ssh-servers/:id                     改名称 / 地址 / 端口 / 远端用户（改后端要重新填凭据）
//   PUT    /ssh-servers/:id/credential          填 / 换密码或私钥（请求体不会再被读回）
//   POST   /ssh-servers/:id/host-key            信任服务器身份（提交值须等于待确认的那一份）
//   POST   /ssh-servers/:id/state               停用 / 启用
//   DELETE /ssh-servers/:id                     删除
//   GET    /ssh-servers/:id/usage?cursor=       使用记录（只有元信息）
// 路径不带 /v1：config.apiBase 本身就是 v1 基址（见 apiPaths.test.ts）。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t, type MessageKey } from '../i18n'
import { config } from './config'
import type {
  SSHServerCreateRequest,
  SSHServerCredentialRequest,
  SSHServerCredentialResponse,
  SSHServerHostKeyRequest,
  SSHServerList,
  SSHServerStateRequest,
  SSHServerUpdateRequest,
  SSHServerUsagePage,
  SSHServerView,
} from '../wire/sshServers'

export class SSHServerError extends Error {
  constructor(readonly code: string, readonly status: number) {
    super(code || `http_${status}`)
    this.name = 'SSHServerError'
  }
}

const BY_CODE: Record<string, MessageKey> = {
  ssh_auth_failed: 'sshsrv.err.auth',
  ssh_unreachable: 'sshsrv.err.unreachable',
  ssh_timeout: 'sshsrv.err.unreachable',
  ssh_dial_denied: 'sshsrv.err.dialDenied',
  ssh_dial_rate_limited: 'sshsrv.err.tooMany',
  ssh_session_limit: 'sshsrv.err.limit',
  ssh_password_too_short: 'sshsrv.cred.short',
  ssh_host_key_unverified: 'sshsrv.trust.title',
  ssh_host_key_changed: 'sshsrv.trust.changed',
  ssh_terminal_not_granted: 'shellEntry.sharedNotAllowed',
}

/** 错误码 → 用户语言的一句话；码没有对应说法时用通用兜底。 */
export function sshErrorText(code: string | undefined, fallback?: string): string {
  const key = code ? BY_CODE[code] : undefined
  return key ? t(key) : fallback || t('team.error.fallback')
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}/ssh-servers${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    })
  } catch {
    throw new SSHServerError('', 0)
  }
  if (!resp.ok) {
    let code = ''
    try {
      const v = (await resp.json()) as { code?: unknown }
      if (typeof v.code === 'string') code = v.code
    } catch { /* 没有正文：按状态码判断 */ }
    throw new SSHServerError(code, resp.status)
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json()) as T
}

const q = (cursor?: string, limit?: number) => {
  const p = new URLSearchParams()
  if (limit) p.set('limit', String(limit))
  if (cursor) p.set('cursor', cursor)
  const s = p.toString()
  return s ? `?${s}` : ''
}
const id = (serverId: string) => `/${encodeURIComponent(serverId)}`

export const listSSHServers = (cursor?: string, limit = 50) => call<SSHServerList>('GET', q(cursor, limit))
export const createSSHServer = (req: SSHServerCreateRequest) => call<SSHServerView>('POST', '', req)
export const updateSSHServer = (serverId: string, req: SSHServerUpdateRequest) => call<SSHServerView>('PATCH', id(serverId), req)
export const setSSHCredential = (serverId: string, req: SSHServerCredentialRequest) => call<SSHServerCredentialResponse>('PUT', `${id(serverId)}/credential`, req)
export const trustSSHHostKey = (serverId: string, req: SSHServerHostKeyRequest) => call<SSHServerView>('POST', `${id(serverId)}/host-key`, req)
export const setSSHServerState = (serverId: string, req: SSHServerStateRequest) => call<SSHServerView>('POST', `${id(serverId)}/state`, req)
export const removeSSHServer = (serverId: string, expectedVersion: number) => call<void>('DELETE', `${id(serverId)}?expectedVersion=${expectedVersion}`)
export const listSSHUsage = (serverId: string, cursor?: string) => call<SSHServerUsagePage>('GET', `${id(serverId)}/usage${q(cursor)}`)
