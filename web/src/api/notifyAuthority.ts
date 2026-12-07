import { NotifyFailure, type NotifyFailureOptions } from './notifyFailure'
// active 通知契约文档编号@10；仅用独立 Account 配置，不从 Kite URL 推导。
import { shallowRef } from 'vue'
import { accessToken, authIssuer } from '@lumenlanai/kite-web/auth'
import { SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'

export type NotifyMode = 'legacy' | 'shadow' | 'notify' | 'fence'
export interface NotifyCapabilities {
  protocolVersion: string
  contract: string
  authority: 'kite' | 'notify'
  mode: NotifyMode
  enabled: boolean
  rolloutEligible: boolean
  directEnabled: boolean
  notifyOrigin: string
  notifyBasePath: string
  ttlSeconds: number
}
const notifyCapabilities = shallowRef<NotifyCapabilities | null>(null)
const notifyAuthorityError = shallowRef(false)
let account = ''
let clientContext = ''
let generation = 0
let checkedAt = 0
let seenNotify = false
let token: { value: string; expires: number } | null = null
let capabilityFlight: Promise<NotifyCapabilities> | null = null
let exchangeFlight: Promise<string> | null = null
const readFlights = new Map<string, Promise<unknown>>()
const scopes = ['notifications.read', 'notifications.write', 'notifications.preferences.read', 'notifications.preferences.write']

function subject(raw: string): string {
  // 只用 sub 做内存缓存隔离，权限由 Account/notify 验签判定。
  try { return JSON.parse(atob(raw.split('.')[1]!.replace(/-/g, '+').replace(/_/g, '/'))).sub || '' } catch { return '' }
}
export function clearNotifyAuthority() {
  generation++
  account = ''
  clientContext = ''
  checkedAt = 0
  seenNotify = false
  token = null
  capabilityFlight = null
  exchangeFlight = null
  readFlights.clear()
  notifyCapabilities.value = null
  notifyAuthorityError.value = false
}
function signedClientHint(raw: string): string {
 try { return JSON.parse(atob(raw.split('.')[1]!.replace(/-/g, '+').replace(/_/g, '/'))).client_id || authIssuer().clientId } catch { return authIssuer().clientId }
}
async function notifyFetch(url: string, init: RequestInit = {}): Promise<Response> {
 const controller = new AbortController()
 const timeout = setTimeout(() => controller.abort(), 15_000)
 // 网络层失败（断网、超时、跨域被拒）是「服务端没回应」，在这里明确转成 NotifyFailure；其它异常不在这里吞。
 try { return await fetch(url, {...init, signal: controller.signal}) } catch { return unavailable() } finally {clearTimeout(timeout)}
}
// 服务端回了 200 但正文不是约定的 JSON：同样是服务端的失败。
async function readJson(response: Response): Promise<any> {
 try { return await response.json() } catch { return unavailable() }
}
// 平台返回的能力描述不合约定（含来源地址解析不了）：服务端的失败，不是程序异常。
function capabilitiesInvalid(next: any): boolean {
 try {
  if (!next || next.protocolVersion !== '1' || !['legacy', 'shadow', 'notify', 'fence'].includes(next.mode) || typeof next.enabled !== 'boolean' || typeof next.directEnabled !== 'boolean' || typeof next.rolloutEligible !== 'boolean' || !Number.isFinite(next.ttlSeconds) || next.ttlSeconds <= 0) return true
  // 平台返回的 origin 必须与部署配置同源，避免票被转到响应注入的站点。
  if (new URL(next.notifyOrigin).origin !== new URL(authIssuer().baseURL).origin || next.notifyBasePath !== '/v1/notify') return true
  if (next.mode === 'notify' && next.authority !== 'notify') return true
  if ((next.mode === 'legacy' || next.mode === 'shadow') && next.authority !== 'kite') return true
  return false
 } catch { return true }
}
// 取不到本人登录票（过期、刷新失败）是登录状态的问题，明确转成「未授权」，不当成程序异常。
async function personalToken(): Promise<string> {
 try { return await accessToken() } catch { throw new NotifyFailure('notify.unauthorized') }
}
function syncAccount(raw: string): number {
  const id = subject(raw)
  if (!id) throw new NotifyFailure('notify.unauthorized')
  const client = signedClientHint(raw)
  if (id !== account || client !== clientContext) {
    clearNotifyAuthority()
    account = id
    clientContext = client
    seenNotify = sessionStorage.getItem(`kite.notify.authority:${id}`) === 'notify'
  }
  return generation
}
function unavailable(options: NotifyFailureOptions = {}): never { notifyAuthorityError.value = true; throw new NotifyFailure('notify.unavailable', options) }
// 没有云端账号服务的版本：通知一律由本站自己的接口负责，不去问账号服务（与老平台 404 时同一结果）。
function legacyCapabilities(origin = ''): NotifyCapabilities {
  return { protocolVersion: '1', contract: '', authority: 'kite', mode: 'legacy', enabled: true, rolloutEligible: false, directEnabled: false, notifyOrigin: origin, notifyBasePath: '/v1/notify', ttlSeconds: 60 }
}
export async function refreshNotifyCapabilities(force = false): Promise<NotifyCapabilities> {
  if (!surfaceVisible(SURFACE.notifyAuthority)) return legacyCapabilities()
  const personal = await personalToken()
  const epoch = syncAccount(personal)
  const cached = notifyCapabilities.value
  if (!force && cached && Date.now() - checkedAt < Math.min(60, cached.ttlSeconds) * 1000) return cached
  if (capabilityFlight) return capabilityFlight
  const work = (async () => {
    try {
      const response = await notifyFetch(`${authIssuer().baseURL.replace(/\/+$/, '')}/v1/notify/capabilities`, { headers: { Authorization: `Bearer ${personal}` }, redirect: 'error' })
      let next: NotifyCapabilities
      // 404（老平台）只在本账号既没在本会话见过、也没持久确认过 notify 时，才按现有面板处理。
      if (response.status === 404 && !seenNotify && !notifyConfirmed()) {
        next = legacyCapabilities(authIssuer().baseURL)
      } else {
        if (!response.ok) return unavailable({ status: response.status, retryAfter: response.headers.get('Retry-After') })
        const data = await readJson(response)
        next = data?.data
        if (capabilitiesInvalid(next)) return unavailable()
      }
      if (epoch !== generation) throw new NotifyFailure('notify.unavailable')
      if (next.authority === 'notify') {
        seenNotify = true
        sessionStorage.setItem(`kite.notify.authority:${account}`, 'notify')
      }
      notifyCapabilities.value = next
      checkedAt = Date.now()
      notifyAuthorityError.value = false
      return next
    } catch (e) { if (epoch !== generation) throw new NotifyFailure('notify.unavailable'); throw e }
  })()
  capabilityFlight = work
  try { return await work } finally { if (capabilityFlight === work) capabilityFlight = null }
}
// 主契约@17 / 线级@14 灰度：名单由平台算成 rolloutEligible（空名单 = 无人、* = 全量）。
// mode=notify 但本账号不在名单里：保持现有云鸢面板（其通知接口已是 notify 的薄代理，权威仍是 notify），不报错。
export function keepsKitePanel(c: NotifyCapabilities): boolean {
  return c.mode === 'legacy' || c.mode === 'shadow' || (c.mode === 'notify' && c.enabled && !c.rolloutEligible)
}
export async function notifyTransport(): Promise<'legacy' | 'notify'> {
  const c = await refreshNotifyCapabilities()
  // legacy / shadow 不看 enabled：那时云鸢自己是权威。
  if (keepsKitePanel(c)) return 'legacy'
  if (!c.enabled || c.mode === 'fence') return unavailable()
  if (!c.directEnabled) return unavailable()
  return 'notify'
}
export async function ensureNotifyToken(): Promise<string> {
  if (await notifyTransport() !== 'notify') return unavailable()
  const personal = await personalToken()
  const epoch = syncAccount(personal)
  if (token && token.expires > Date.now() + 30_000) return token.value
  if (exchangeFlight) return exchangeFlight
  const work = (async () => {
    const body = new URLSearchParams({ grant_type: 'urn:ietf:params:oauth:grant-type:token-exchange', subject_token: personal, subject_token_type: 'urn:ietf:params:oauth:token-type:access_token', client_id: clientContext, audience: 'notify-delegated', scope: scopes.join(' ') })
    const response = await notifyFetch(`${authIssuer().baseURL.replace(/\/+$/, '')}/v1/auth/token/delegated-exchange`, { method: 'POST', headers: { 'Content-Type': 'application/x-www-form-urlencoded' }, body, redirect: 'error' })
    if (!response.ok) return unavailable({ status: response.status, retryAfter: response.headers.get('Retry-After') })
    const data = await readJson(response)
    if (epoch !== generation) throw new NotifyFailure('notify.unavailable')
    if (data?.client_class !== 'first_party' || data.audience !== 'notify-delegated' || typeof data.access_token !== 'string' || !data.access_token || !Number.isFinite(data.expires_in) || data.expires_in <= 0 || data.expires_in > 300 || scopes.some(s => !(data.scope || '').split(' ').includes(s))) return unavailable()
    token = { value: data.access_token, expires: Date.now() + data.expires_in * 1000 }
    return token.value
  })()
  exchangeFlight = work
  try { return await work } catch (e) { if (epoch !== generation) throw new NotifyFailure('notify.unavailable'); throw e } finally { if (exchangeFlight === work) exchangeFlight = null }
}
export async function notifyRequest<T>(path: string, init: RequestInit = {}): Promise<T> {
  // Sync the subject before coalescing: an in-flight read belongs to one account.
  syncAccount(await personalToken())
  if (init.method && init.method !== 'GET') return notifyRequestOnce<T>(path, init)
  const key = `${generation}:${path}`
  const pending = readFlights.get(key)
  if (pending) return pending as Promise<T>
  const work = notifyRequestOnce<T>(path, init)
  readFlights.set(key, work)
  try { return await work } finally { if (readFlights.get(key) === work) readFlights.delete(key) }
}
async function notifyRequestOnce<T>(path: string, init: RequestInit): Promise<T> {
  const bearer = await ensureNotifyToken()
  const epoch = generation
  const response = await notifyFetch(`${authIssuer().baseURL.replace(/\/+$/, '')}/v1/notify${path}`, { ...init, redirect: 'error', headers: { 'Content-Type': 'application/json', ...init.headers, Authorization: `Bearer ${bearer}` } })
  if (epoch !== generation) throw new NotifyFailure('notify.unavailable')
  const envelope = await response.json().catch(() => null)
  if (!response.ok || !envelope || !Object.prototype.hasOwnProperty.call(envelope, 'data')) {
    if (response.status === 401 || response.status === 403) token = null
    throw new NotifyFailure(envelope?.error?.code || 'notify.unavailable', { status: response.status, retryAfter: response.headers.get('Retry-After') })
  }
  return envelope.data as T
}
export const notifyAccountEpoch = () => generation
export function invalidateNotifyToken() { token = null }
// 本账号是否曾确认 notify 为权威（主持口径，与手机应用一致：每账号持久化）。
// 能力信号读不到时：确认过的显示可重试错误与上次快照（不降级）；没确认过的照旧用现有云鸢面板。
// 本地存储不可用（隐私模式 / 被禁）时，本会话内仍按内存里记下的判定。
const CONFIRMED_KEY = 'kite.notify.confirmed:'
const confirmedInMemory = new Set<string>()
export function notifyConfirmed(): boolean {
  if (!account) return false
  if (confirmedInMemory.has(account)) return true
  try { return localStorage.getItem(CONFIRMED_KEY + account) === '1' } catch { return false }
}
export function markNotifyConfirmed() {
  if (!account) return
  confirmedInMemory.add(account)
  try { localStorage.setItem(CONFIRMED_KEY + account, '1') } catch { /* 本会话内已记在内存里 */ }
}
export function acceptsKiteNotificationFrames(): boolean {
  if (notifyAuthorityError.value) return !notifyConfirmed()
  return !notifyCapabilities.value || keepsKitePanel(notifyCapabilities.value)
}
