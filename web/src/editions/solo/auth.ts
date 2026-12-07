import type { AuthProvider, Session } from '@lumenlanai/kite-web'
import { accessToken, notifyUnauthorized } from '@lumenlanai/kite-web/auth'
import { config } from '../../api/config'
import { t } from '../../i18n'

// 个人版的身份提供方：只连自建 relay 的管理员登录（/solo-auth/*），不用任何外部账号服务。
// 这组接口按页面同源的根路径请求，不拼 apiBase：登录 cookie 的作用路径是 /solo-auth，前面多一段，浏览器就不带它。
// bearer 与 CSRF 令牌只放在内存里；口令由各页面自己持有、用完即清，这里只把它原样发出去，不留存。
const BASE = '/solo-auth'
// bearer 剩余不足这么久就先换一张新的。
const RENEW_BEFORE_MS = 60_000

export class SoloAuthError extends Error {
  constructor(
    readonly code: string,
    /** 锁定 / 限流时服务端给的等待秒数。 */
    readonly retryAfter = 0,
    readonly status?: number,
  ) {
    super(code)
  }
}

let bearer: { token: string; until: number } | null = null
let csrf = ''
let current: Session | null = null
let needsSetup = false
let renewing: Promise<string> | null = null
const listeners = new Set<(s: Session | null) => void>()

function emit(session: Session | null) {
  current = session
  for (const fn of listeners) fn(session)
}
function sessionFor(actor: string): Session {
  return { user: { id: actor, nickname: t('solo.admin'), avatarUrl: '', role: 'admin', adminLevel: '' } }
}
function clearLocal() {
  bearer = null
  csrf = ''
  renewing = null
}

async function call<T>(method: 'GET' | 'POST', path: string, body?: unknown, withCsrf = false): Promise<T> {
  if (import.meta.env.DEV && config.mock) return (await import('./authMock')).mockSoloAuth<T>(method, path, body)
  let res: Response
  try {
    res = await fetch(BASE + path, {
      method,
      cache: 'no-store',
      credentials: 'same-origin',
      headers: { ...(body === undefined ? {} : { 'Content-Type': 'application/json' }), ...(withCsrf ? { 'X-CSRF-Token': csrf } : {}) },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch {
    throw new SoloAuthError('request_unavailable')
  }
  if (res.status === 204) return undefined as T
  const data = (await res.json().catch(() => null)) as (T & { code?: string }) | null
  if (res.ok && data) return data
  throw new SoloAuthError(data?.code || 'request_unavailable', Number(res.headers.get('Retry-After')) || 0, res.status)
}

function keep(token: { accessToken: string; expiresIn: number }) {
  bearer = { token: token.accessToken, until: Date.now() + token.expiresIn * 1000 }
}
// 登录的回应里没有管理员编号：从 bearer 的 sub 取，与刷新页面后从会话读到的是同一个。
function actorOf(token: string): string {
  try {
    const part = token.split('.')[1]!.replace(/-/g, '+').replace(/_/g, '/')
    return String((JSON.parse(atob(part)) as { sub?: unknown }).sub ?? '')
  } catch {
    return ''
  }
}

/** 还没设置管理员：守卫据此把所有地址送到初始化页。 */
export function soloNeedsSetup(): boolean {
  return needsSetup
}

type SignedIn = { accessToken: string; expiresIn: number; csrfToken: string }

// 设置与登录成功的回应是同一种：直接拿到 bearer 与 CSRF 令牌，不再另读会话。
function signedIn(r: SignedIn): Session {
  keep(r)
  csrf = r.csrfToken
  const session = sessionFor(actorOf(r.accessToken))
  emit(session)
  return session
}

/** 初始化页：用服务器上的设置码设管理员密码，成功即登录；返回的会话由初始化页交给登录态。 */
export async function soloSetup(code: string, password: string): Promise<Session> {
  try {
    const r = await call<SignedIn>('POST', '/setup', { code, password })
    needsSetup = false
    return signedIn(r)
  } catch (e) {
    if (e instanceof SoloAuthError && e.code === 'setup_closed') needsSetup = false
    throw e
  }
}

/** 登录页：返回的会话由登录页交给登录态。 */
export async function soloLogin(password: string): Promise<Session> {
  return signedIn(await call<SignedIn>('POST', '/login', { password }))
}

/** 修改登录密码：成功后服务端已撤销全部网页会话，这里随即清掉登录态。 */
export async function soloChangePassword(oldPassword: string, newPassword: string): Promise<void> {
  try {
    await call('POST', '/password', { oldPassword, newPassword }, true)
  } catch (e) {
    if (e instanceof SoloAuthError && (e.code === 'session_invalid' || e.code === 'csrf_invalid')) expire()
    throw e
  }
  clearLocal()
  emit(null)
}

// 会话在别处被换掉 / 已过期：清登录态，交给核心转到 /login?reason=expired。
function expire() {
  clearLocal()
  emit(null)
  notifyUnauthorized()
}

async function renew(): Promise<string> {
  try {
    keep(await call<{ accessToken: string; expiresIn: number }>('POST', '/token', undefined, true))
    return bearer!.token
  } catch (e) {
    if (e instanceof SoloAuthError && (e.code === 'session_invalid' || e.code === 'csrf_invalid')) expire()
    throw e
  }
}

/** 一条错误码对用户说的话；认不出的一律兜底。 */
export function soloErrorText(code: string, retryAfter = 0): string {
  switch (code) {
    case 'setup_code_invalid':
      return t('solo.err.setupCode')
    case 'setup_closed':
      return t('solo.err.setupClosed')
    case 'password_weak':
      return t('solo.err.weak')
    case 'login_invalid':
      return t('solo.err.wrong')
    case 'login_locked':
    case 'rate_limited':
      return t('solo.err.locked', { n: Math.max(1, Math.ceil(retryAfter / 60)) })
    case 'session_invalid':
    case 'csrf_invalid':
      return t('solo.err.expired')
    case 'origin_denied':
      return t('solo.err.origin')
    default:
      return t('solo.err.unavailable')
  }
}

// /session 通过同源 Cookie 返回当前 CSRF；/token 本身需要有效的 CSRF。
async function readSession() {
  const session = await call<{ actor: string; csrfToken: string }>('GET', '/session')
  if (!session?.csrfToken || typeof session.csrfToken !== 'string') throw new SoloAuthError('request_unavailable')
  csrf = session.csrfToken
  return session
}

async function revokeSession(): Promise<void> {
  try {
    await call('POST', '/logout', undefined, true)
  } catch (e) {
    if (!(e instanceof SoloAuthError && e.status === 403 && e.code === 'csrf_invalid')) throw e
    await readSession()
    await call('POST', '/logout', undefined, true)
  }
}

export const soloAuthProvider: AuthProvider = {
  async bootstrap() {
    clearLocal()
    const status = await call<{ initialized: boolean }>('GET', '/status')
    needsSetup = !status.initialized
    if (needsSetup) return null
    try {
      const s = await readSession()
      await renew()
      emit(sessionFor(s.actor))
      return current
    } catch {
      clearLocal()
      return null
    }
  },
  async login(returnTo) {
    window.location.assign('/login' + (returnTo ? '?' + new URLSearchParams({ redirect: returnTo }) : ''))
  },
  async logout() {
    try {
      await revokeSession()
    } catch (e) {
      if (!(e instanceof SoloAuthError && e.status === 401 && e.code === 'session_invalid')) throw e
    }
    clearLocal()
    emit(null)
  },
  async accessToken() {
    if (bearer && bearer.until - Date.now() > RENEW_BEFORE_MS) return bearer.token
    // 同一时刻只换一次，并发的调用共用这一次。
    renewing ??= renew().finally(() => (renewing = null))
    return renewing
  },
  subscribe(fn) {
    listeners.add(fn)
    fn(current)
    return () => listeners.delete(fn)
  },
  // 忘记操作密码：验登录密码后设新的操作密码（个人版没有短信）。
  async resetOpPasswordByLogin(password, pin) {
    const token = await accessToken()
    const res = await fetch(`${config.apiBase}/auth/op-password/reset/password`, {
      method: 'POST',
      cache: 'no-store',
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ password, pin }),
    }).catch(() => null)
    if (res?.ok) return
    const body = (await res?.json().catch(() => null)) as { code?: string; error?: string } | null
    throw new Error(soloErrorText(body?.code ?? body?.error ?? '', Number(res?.headers.get('Retry-After')) || 0))
  },
}
