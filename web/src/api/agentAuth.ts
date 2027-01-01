import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { accountOptions } from '@lumenlanai/kite-web/hooks'

function agentScopes(): string[] {
  return ['machines.read', 'sessions.write', 'memory.read', 'memory.write', 'remote.exec', 'review.request', ...(accountOptions().scopes ?? []), 'devices.read', 'devices.write', 'connections.read', 'connections.write', 'secrets.read', 'secrets.write']
}
/** 发布权限：只有接入了发布的账号才能授予（服务端在发布没开放时拒绝这两项），手动授权里也只在那时列出。 */
const releaseScopes = ['release.read', 'release.write'] as const
export function grantableScopes(releases: boolean): string[] {
  return releases ? [...agentScopes(), ...releaseScopes] : agentScopes()
}
export interface AgentRequest { name: string; scopes: string[]; createdAt: string; expiresAt: string }
export interface AgentCredential extends AgentRequest { id: string; source: string; machines: string[] | null; lastUsedAt: string | null; revoked: boolean }
export interface AgentGrant { code?: string; name?: string; scopes: string[]; machines: string[]; days: number; decision?: string }
export class AgentAuthError extends Error { constructor(public state: string) { super(state) } }
export async function agentAPI<T>(path: string, method = 'GET', body?: unknown): Promise<T> {
  const token = await accessToken()
  const response = await fetch(`${config.apiBase}/agent-auth${path}`, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body), cache: 'no-store' })
  if (!response.ok) {
    const data = await response.json().catch(() => ({}))
    throw new AgentAuthError(response.status === 429 ? 'limited' : data.error === 'expired_token' ? 'expired' : data.error === 'not_found' ? 'missing' : data.error === 'web_entry_restricted' ? 'restricted' : 'error')
  }
  return response.status === 204 ? undefined as T : response.json()
}
export function normalizePairingCode(value: string) { const v = value.replace(/[\s-]/g, '').toUpperCase().slice(0, 8); return v.length > 4 ? `${v.slice(0, 4)}-${v.slice(4)}` : v }
