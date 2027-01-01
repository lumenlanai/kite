// Kite 网页使用的精简账号 SDK。
//
// 首次认证使用 PKCE，access token 留在内存，通过会话 cookie 静默续期。
// 浏览器认证流程遵循 IETF OAuth 2.0 for Browser-Based Apps BCP。
//
// 形态：
//   - access token **仅存内存**（页面刷新即丢，绝不落 localStorage）——XSS 拿不到可长期复用的凭据。
//   - **不持久化 refresh token**。长期凭据的唯一载体是 account 域种的父域会话 cookie
//     `__lumenlan_sess`（HttpOnly，浏览器读不到）。bootstrap() / 刷新都走
//     POST /v1/auth/session/token：凭 cookie 换一枚新的短时 access token（credentials:'include'）。
//   - 续期失败分类：只有账号服务明确回 401（会话没了 / 本人断开了本应用）才算掉线；断网、超时、
//     408 / 429 / 5xx 都是暂时性失败，后台按退避重试，不清用户、不打回登录门。
//   - PKCE 仅用于「首次登录无会话」：startPKCE() → 跳 ${baseURL}/v1/auth/authorize →
//     account portal 渲染统一登录页 → /callback?code+state → exchangePKCE() 换 token。
//
// 与邮件应用版的差异：kite 控制台仅需「是否登录 + 取一枚 access token 给 WS/REST 鉴权」，
// 故砍掉手机号登录 / 微信补绑 / 资料更新等业务端点，只留 PKCE + bootstrap + logout + fetch。
//
// 跨子域生效前提：kiteapp 应用域须在 account oauth-clients 注册表里（有 allowed_redirect_uris 的
// web client），其 origin 才被 session/token 端点的 Origin 白名单放行（见本 WS PR 的跨仓依赖说明）。

import type { KiteUser } from '@lumenlanai/kite-web'
import { t } from '../i18n'

export interface AccountSDKOptions {
  baseURL: string // 账号服务的 HTTPS 基址。
  product: string // kite
  clientID?: string // 不传回落到 product
  deviceId?: string // 持久化在 localStorage（device id 不是 secret）
  scopes?: string[] // 申请 scope，默认 ['identity']
  onUnauthorized?: (reason: Exclude<RenewFailure, 'transient'>) => void // 会话失效时触发，应用层导航到登录页
  onRenewTrouble?: (state: 'degraded' | 'recovered') => void // 续期连续失败 / 恢复，应用层用浮层提示
  /**
   * 配置由移动应用桥提供的 token 源后，SDK 绕过网页
   * cookie 会话（silentRenew / logout 的 session 端点都不再打）——登录态由壳原生持有，
   * 取 token 一律问 provider（provider 内部有缓存与刷新，代价低）。返回 null = 壳无登录态。
   */
  tokenProvider?: () => Promise<string | null>
  /** 内网团队版：登录与当前用户走 relay 自带的团队账号（路径与 account 子集同名，字段小写下划线）。 */
  mode?: 'team'
}

export type User = KiteUser

// 续期失败的四类：transient 暂时性（网络 / 超时 / 5xx，会自己恢复）；session 会话没了；
// disconnected 本人在账号中心断开了本应用；config 来源未登记（配置问题）。
export type RenewFailure = 'transient' | 'session' | 'disconnected' | 'config'

export class RenewError extends Error {
  readonly kind: RenewFailure
  constructor(kind: RenewFailure, message: string) {
    super(message)
    this.name = 'RenewError'
    this.kind = kind
  }
}

const RENEW_TIMEOUT_MS = 10_000
const RENEW_RETRY_MS = [5_000, 15_000, 30_000, 60_000]
const RENEW_DEGRADED_AFTER = 3
const WAKE_WINDOW_MS = 5 * 60 * 1000
// 「这个浏览器登录过」只记一个布尔，不含任何凭据；自动回登录的时间戳放 sessionStorage，防循环。
const SIGNED_IN_KEY = 'kite.auth.signedIn'
const AUTO_RESUME_KEY = 'kite.auth.autoResumeAt'

function markSignedIn(on: boolean) {
  try {
    if (on) localStorage.setItem(SIGNED_IN_KEY, '1')
    else localStorage.removeItem(SIGNED_IN_KEY)
  } catch {
    /* 存储不可用：退回按钮，最坏等同旧行为 */
  }
}

interface TokenSet {
  accessToken: string
  expiresIn: number
}

// 设备授权（OAuth Device flow）就地确认用：
//   - deviceInfo：凭 user_code 反查这枚码绑定的应用（防钓鱼——展示真实应用名 + 官方徽标）。
//   - authorizeDevice：以当前登录身份确认授权这台机器。
export interface DeviceInfo {
  clientId: string
  name: string // 应用在人机界面展示的名称。
  official: boolean // 是否官方应用（决定是否打官方徽标）
}

type Listener = (u: User | null) => void

/** 团队登录 / 激活失败：relay 只回码，界面按码查文案；锁定时带剩余秒数。 */
export class TeamAuthError extends Error {
  code: string
  status: number
  retryAfterSeconds: number
  constructor(code: string, status: number, retryAfterSeconds = 0) {
    super(code)
    this.name = 'TeamAuthError'
    this.code = code
    this.status = status
    this.retryAfterSeconds = retryAfterSeconds
  }
}

interface TeamTokenReply {
  access_token?: string
  expires_in?: number
  accessToken?: string
  expiresIn?: number
}

export class AccountSDK {
  private opts: AccountSDKOptions
  private accessToken: string | null = null
  private expiresAt = 0
  private refreshTimer: ReturnType<typeof setTimeout> | null = null
  private listeners = new Set<Listener>()
  private tokenListeners = new Set<(accessToken: string) => void>()
  private user: User | null = null
  private renewFailures = 0
  private degraded = false
  private lastFail: Exclude<RenewFailure, 'transient'> | null = null
  private backgroundRenew: Promise<void> | null = null

  constructor(opts: AccountSDKOptions) {
    this.opts = opts
  }

  // bootstrap 在 app mount 前调用：凭父域会话 cookie 静默换 access + 拉 user。
  // 有会话 → true（零 redirect 进入）；会话没了 / 已断开 → false 并记 lastFailure，由调用方决定跳登录页；
  // 暂时连不上（网络 / 超时 / 5xx）→ 抛 RenewError(transient)，不当成未登录。
  async bootstrap(): Promise<boolean> {
    this.lastFail = null
    try {
      await this.silentRenew()
      let resp: Response
      try {
        resp = await this.fetch(this.opts.baseURL + (this.opts.mode === 'team' ? '/v1/auth/me' : '/v1/me'))
      } catch {
        throw new RenewError('transient', t('err.account.noSession'))
      }
      if (resp.status >= 500 || resp.status === 408 || resp.status === 429) {
        throw new RenewError('transient', t('err.account.request', { status: resp.status }))
      }
      const user = await parseEnvelope<User>(resp)
      this.lastFail = null
      this.setUser(user)
      markSignedIn(true)
      return true
    } catch (e) {
      if (e instanceof RenewError && e.kind === 'transient') throw e
      this.clearTokens()
      this.setUser(null)
      // fetch() 里已按原因记过的（如已断开）不覆盖。
      this.lastFail ??= e instanceof RenewError && e.kind !== 'transient' ? e.kind : 'session'
      return false
    }
  }

  // 最近一次非暂时性失败的原因（登录门据此区分「已断开」）。
  lastFailure(): RenewFailure | null {
    return this.lastFail
  }

  // 此浏览器登录过云鸢、且不是本人主动退出：掉线后登录门可以自动回去。
  hadSignedIn(): boolean {
    try {
      return localStorage.getItem(SIGNED_IN_KEY) === '1'
    } catch {
      return false
    }
  }

  // 网络恢复 / 页面回到前台时调：已登录且没票或剩余不足 5 分钟就立即续期（失败走同一套处理）。
  wake(): void {
    if (!this.user) return
    if (this.accessToken && this.expiresAt - Date.now() > WAKE_WINDOW_MS) return
    void this.renewInBackground()
  }

  // startPKCE：生成 verifier/state 存 sessionStorage，返回 account authorize URL（调用方 location 跳转）。
  async startPKCE(): Promise<{ url: string; state: string }> {
    const codeVerifier = randomString(64)
    const codeChallenge = await sha256Base64URL(codeVerifier)
    const state = randomString(16)
    sessionStorage.setItem('kite.pkce.verifier', codeVerifier)
    sessionStorage.setItem('kite.pkce.state', state)
    const u = new URL(this.opts.baseURL + '/v1/auth/authorize')
    u.searchParams.set('response_type', 'code')
    u.searchParams.set('client_id', this.clientID())
    u.searchParams.set('redirect_uri', this.redirectURI())
    u.searchParams.set('scope', this.scopes().join(' '))
    u.searchParams.set('state', state)
    u.searchParams.set('code_challenge', codeChallenge)
    u.searchParams.set('code_challenge_method', 'S256')
    return { url: u.toString(), state }
  }

  // exchangePKCE：回调页拿 code+state 后调，PKCE 校验 + 换 token + 拉 user。
  async exchangePKCE(code: string, state: string): Promise<User> {
    if (state !== sessionStorage.getItem('kite.pkce.state')) {
      throw new Error(t('err.account.stateMismatch'))
    }
    const verifier = sessionStorage.getItem('kite.pkce.verifier') ?? ''
    const tokens = await this.post<{ accessToken?: string; token?: string; expiresIn?: number }>(
      '/v1/auth/token/exchange',
      {
        grant_type: 'authorization_code',
        code,
        redirect_uri: this.redirectURI(),
        client_id: this.clientID(),
        code_verifier: verifier,
      },
      { credentials: 'include' }, // 让 account 种 host-only 会话 cookie，后续 reload 静默续登
    )
    sessionStorage.removeItem('kite.pkce.verifier')
    sessionStorage.removeItem('kite.pkce.state')
    const accessToken = tokens.accessToken || tokens.token
    if (!accessToken) throw new Error(t('err.account.noAccessToken'))
    this.applyAccess({ accessToken, expiresIn: tokens.expiresIn && tokens.expiresIn > 0 ? tokens.expiresIn : 15 * 60 })
    const user = await this.fetchCurrentUser()
    this.lastFail = null
    this.setUser(user)
    markSignedIn(true)
    try {
      sessionStorage.removeItem(AUTO_RESUME_KEY)
    } catch {
      /* 同上 */
    }
    return user
  }

  // 团队版登录：账号 + 密码换票，relay 同时种 host-only 会话 cookie，之后刷新页面靠它静默续登。
  async passwordLogin(loginName: string, password: string): Promise<User> {
    return this.teamSignIn('/v1/auth/password/login', { loginName, password })
  }

  // 团队版激活：管理员发的链接里带激活码，设好密码即登录。
  async activate(code: string, password: string): Promise<User> {
    return this.teamSignIn('/v1/auth/activate', { code, password })
  }

  private async teamSignIn(path: string, body: Record<string, string>): Promise<User> {
    const resp = await fetch(this.opts.baseURL + path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Lumenlan-Product': this.opts.product },
      body: JSON.stringify(body),
      credentials: 'include',
    })
    const raw = await resp.text()
    let parsed: (TeamTokenReply & { code?: unknown; error?: unknown; retryAfterSeconds?: unknown }) | null = null
    try {
      parsed = raw ? JSON.parse(raw) : null
    } catch {
      parsed = null
    }
    if (!resp.ok) {
      const code = typeof parsed?.code === 'string' ? parsed.code : typeof parsed?.error === 'string' ? parsed.error : ''
      const header = Number(resp.headers.get('Retry-After') ?? 0)
      const body429 = typeof parsed?.retryAfterSeconds === 'number' ? parsed.retryAfterSeconds : 0
      throw new TeamAuthError(code, resp.status, body429 || (Number.isFinite(header) ? header : 0))
    }
    const accessToken = parsed?.access_token || parsed?.accessToken
    if (!accessToken) throw new TeamAuthError('', resp.status)
    this.applyAccess({ accessToken, expiresIn: parsed?.expires_in ?? parsed?.expiresIn ?? 15 * 60 })
    const user = await this.fetchCurrentUser()
    this.setUser(user)
    return user
  }

  // logout：吊销 host-only 会话（CSRF 双提交）+ 清内存 access。
  // 壳内（tokenProvider）：登录态归壳管（壳设置页登出/注销），H5 只清本地内存态、不碰会话端点。
  async logout(): Promise<void> {
    markSignedIn(false) // 本人退出：不再自动回登录
    if (this.opts.tokenProvider) {
      this.clearTokens()
      this.setUser(null)
      return
    }
    try {
      const csrf = await this.fetchCSRF()
      await fetch(this.opts.baseURL + '/v1/auth/session/logout', {
        method: 'POST',
        headers: { 'X-CSRF-Token': csrf, 'X-Lumenlan-Product': this.opts.product },
        credentials: 'include',
      })
    } catch {
      // 会话可能已失效；忽略，照常清本地。
    }
    this.clearTokens()
    this.setUser(null)
  }

  // currentAccessToken：给 WS / REST 取当前内存 access token（可能为 null）。
  currentAccessToken(): string | null {
    return this.accessToken
  }

  // ensureAccessToken：取一枚未过期的 access token；将过期则先静默续。失败抛错。
  async ensureAccessToken(): Promise<string> {
    await this.ensureFresh()
    if (!this.accessToken) throw new Error(t('err.account.noSession'))
    return this.accessToken
  }

  // deviceInfo：凭 user_code 反查设备授权请求归属（公开端点、不需 Bearer）。
  // 控制台「就地确认」失焦时调，拿到应用名 + official 渲染防钓鱼提示。
  async deviceInfo(userCode: string): Promise<DeviceInfo> {
    const u = new URL(this.opts.baseURL + '/v1/auth/device/info')
    u.searchParams.set('user_code', userCode)
    const resp = await fetch(u.toString(), {
      headers: { 'X-Lumenlan-Product': this.opts.product },
    })
    return parseEnvelope<DeviceInfo>(resp)
  }

  // authorizeDevice：以当前登录身份确认授权这台机器（authed 端点）。
  // 走内部 fetch()：自带 Authorization + 401 静默续登重试一次。
  //
  // G1（诚实，不静默放行）：后端须**显式**回 ok=true 才算授权成功。ok 字段缺失默认 false——
  // 后端用 {ok:false}+code:0 表达「码有效但授权被拒」时不会被乐观默认掩盖成功。
  async authorizeDevice(userCode: string): Promise<{ ok: boolean }> {
    const resp = await this.fetch(this.opts.baseURL + '/v1/auth/device/authorize', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ userCode }),
    })
    const data = await parseEnvelope<{ ok?: boolean }>(resp)
    return { ok: data?.ok === true }
  }

  currentUser(): User | null {
    return this.user
  }

  onAuthChange(fn: Listener): () => void {
    this.listeners.add(fn)
    return () => this.listeners.delete(fn)
  }

  // onAccessToken：手里有票先回放一次，之后每换到一张新票（续期 / 重新登录）回调一次；登出清票不回调。
  onAccessToken(fn: (accessToken: string) => void): () => void {
    this.tokenListeners.add(fn)
    if (this.accessToken) fn(this.accessToken)
    return () => this.tokenListeners.delete(fn)
  }

  // ---- 内部 ----

  private clientID(): string {
    return this.opts.clientID ?? this.opts.product
  }

  private scopes(): string[] {
    return this.opts.scopes && this.opts.scopes.length > 0 ? this.opts.scopes : ['identity']
  }

  // redirect_uri 一律 origin + '/callback'，禁硬编码（红线）。
  private redirectURI(): string {
    return window.location.origin + '/callback'
  }

  private async fetchCurrentUser(): Promise<User> {
    const resp = await this.fetch(this.opts.baseURL + (this.opts.mode === 'team' ? '/v1/auth/me' : '/v1/me'))
    return parseEnvelope<User>(resp)
  }

  // fetch 包装：自动带 Authorization + 401 时静默续会话再重试一次。
  private async fetch(input: string, init: RequestInit = {}): Promise<Response> {
    await this.ensureFresh()
    const headers = new Headers(init.headers)
    if (this.accessToken) headers.set('Authorization', 'Bearer ' + this.accessToken)
    headers.set('X-Lumenlan-Product', this.opts.product)
    if (this.opts.deviceId) headers.set('X-Lumenlan-Device-Id', this.opts.deviceId)
    const resp = await fetch(input, { ...init, headers, credentials: init.credentials ?? 'include' })
    if (resp.status === 401) {
      try {
        await this.silentRenew()
        headers.set('Authorization', 'Bearer ' + this.accessToken)
        return fetch(input, { ...init, headers, credentials: init.credentials ?? 'include' })
      } catch (e) {
        // 暂时性失败：原样返回 401 响应，不登出；会话没了 / 已断开 / 配置问题才掉线。
        if (e instanceof RenewError && e.kind !== 'transient') this.failSession(e.kind)
      }
    }
    return resp
  }

  // silentRenew：凭 host-only 会话 cookie 换一枚新的短时 access token。会话不存在 / 失效 → 抛错。
  // 壳内（tokenProvider 注入）：改问壳取 token，不打 session 端点、不依赖 cookie（原型 ②）。
  //
  // 单飞（single-flight）：并发调用共享同一次续期，不各自打一遍 session/token。
  // access token 只活 15 分钟，而一个页面（如设置页）会同时发十几个需要鉴权的请求——过期那一刻
  // 它们会**同时**发现票过期、同时各续一次。除了把续期端点打成一片，更糟的是竞态下部分请求带着
  // 旧票出门，会在 relay 侧连续收到 401，可能触发失败锁定。
  private renewInflight: Promise<void> | null = null

  private silentRenew(): Promise<void> {
    if (this.renewInflight) return this.renewInflight
    const flight = this.doSilentRenew().finally(() => {
      if (this.renewInflight === flight) this.renewInflight = null
    })
    this.renewInflight = flight
    return flight
  }

  private async doSilentRenew(): Promise<void> {
    if (this.opts.tokenProvider) {
      let tk: string | null
      try {
        tk = await this.opts.tokenProvider()
      } catch {
        throw new RenewError('transient', t('err.account.noSession'))
      }
      if (!tk) throw new RenewError('session', t('err.account.noSession'))
      // 名义有效期取短值：到点再问 provider（壳 tokenMachine 自管真实刷新，重复取只是一次 postMessage）。
      this.applyAccess({ accessToken: tk, expiresIn: 120 })
      return
    }
    const ctl = new AbortController()
    const timer = setTimeout(() => ctl.abort(), RENEW_TIMEOUT_MS)
    let data: TeamTokenReply
    try {
      const resp = await fetch(this.opts.baseURL + '/v1/auth/session/token', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-Lumenlan-Product': this.opts.product },
        body: JSON.stringify({ clientId: this.clientID(), scopes: this.scopes() }),
        credentials: 'include',
        signal: ctl.signal,
      })
      data = await classifyRenewResponse(resp)
    } catch (e) {
      if (e instanceof RenewError) throw e
      throw new RenewError('transient', t('err.account.noSession')) // 断网 / 超时 / 读体失败
    } finally {
      clearTimeout(timer)
    }
    const accessToken = data?.accessToken || data?.access_token
    if (!accessToken) throw new RenewError('transient', t('err.account.noAccessToken'))
    this.applyAccess({ accessToken, expiresIn: data.expiresIn ?? data.expires_in ?? 15 * 60 })
  }

  private async fetchCSRF(): Promise<string> {
    const resp = await fetch(this.opts.baseURL + '/v1/auth/session/csrf', { credentials: 'include' })
    const data = await parseEnvelope<{ csrfToken: string }>(resp)
    return data?.csrfToken ?? ''
  }

  private applyAccess(t: TokenSet) {
    this.accessToken = t.accessToken
    this.expiresAt = Date.now() + (t.expiresIn - 60) * 1000 // 提前 60s 视为过期
    this.renewFailures = 0
    if (this.degraded) {
      this.degraded = false
      this.opts.onRenewTrouble?.('recovered')
    }
    this.scheduleRefresh()
    for (const fn of this.tokenListeners) fn(t.accessToken)
  }

  // 会话掉线：清令牌与用户，按原因通知应用层（收起「网络不稳」提示，免得和登录门叠在一起）。
  private failSession(kind: Exclude<RenewFailure, 'transient'>) {
    this.clearTokens()
    this.setUser(null)
    this.lastFail = kind
    this.renewFailures = 0
    if (this.degraded) {
      this.degraded = false
      this.opts.onRenewTrouble?.('recovered')
    }
    this.opts.onUnauthorized?.(kind)
  }

  private clearTokens() {
    this.accessToken = null
    this.expiresAt = 0
    if (this.refreshTimer) clearTimeout(this.refreshTimer)
    this.refreshTimer = null
  }

  private scheduleRefresh() {
    if (this.refreshTimer) clearTimeout(this.refreshTimer)
    const delay = Math.max(0, this.expiresAt - Date.now())
    this.refreshTimer = setTimeout(() => void this.renewInBackground(), delay)
  }

  // 后台续期（定时器 / wake 共用，单飞）：暂时性失败按 5s、15s、30s、60s、此后每 60s 重试，
  // 连续 3 次起提示一次；其余失败才掉线。
  private renewInBackground(): Promise<void> {
    if (this.backgroundRenew) return this.backgroundRenew
    const flight = this.silentRenew()
      .catch((e) => {
        if (e instanceof RenewError && e.kind !== 'transient') {
          this.failSession(e.kind)
          return
        }
        this.renewFailures++
        if (this.renewFailures >= RENEW_DEGRADED_AFTER && !this.degraded) {
          this.degraded = true
          this.opts.onRenewTrouble?.('degraded')
        }
        if (this.refreshTimer) clearTimeout(this.refreshTimer)
        const wait = RENEW_RETRY_MS[Math.min(this.renewFailures - 1, RENEW_RETRY_MS.length - 1)]
        this.refreshTimer = setTimeout(() => void this.renewInBackground(), wait)
      })
      .finally(() => {
        if (this.backgroundRenew === flight) this.backgroundRenew = null
      })
    this.backgroundRenew = flight
    return flight
  }

  private async ensureFresh(): Promise<void> {
    if (!this.accessToken) {
      // 壳内（tokenProvider）：无票先向壳取票——否则首个请求必吃一记 401 才补。
      // cookie 模式维持原语义：无票直接发（公共端点可用；authed 端点靠 401-重试补票）。
      if (this.opts.tokenProvider) await this.silentRenew()
      return
    }
    if (Date.now() >= this.expiresAt) {
      await this.silentRenew()
    }
  }

  private async post<T>(path: string, body: unknown, extra: RequestInit = {}): Promise<T> {
    const resp = await fetch(this.opts.baseURL + path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Lumenlan-Product': this.opts.product },
      body: JSON.stringify(body),
      ...extra,
    })
    return parseEnvelope<T>(resp)
  }

  private setUser(u: User | null) {
    this.user = u
    this.listeners.forEach((fn) => fn(u))
  }
}

// 续期回执分类：成功取 token；失败按状态码与 error.code 归类，不再把任何失败都当成会话失效。
async function classifyRenewResponse(resp: Response): Promise<TeamTokenReply> {
  const raw = await resp.text()
  let body: unknown = null
  try {
    body = raw ? JSON.parse(raw) : null
  } catch {
    body = null
  }
  const env = (body && typeof body === 'object' ? body : {}) as TeamTokenReply & { data?: TeamTokenReply; error?: unknown }
  if (resp.ok) return env.data ?? env
  const detail = env.error && typeof env.error === 'object' ? (env.error as { code?: unknown }).code : undefined
  throw new RenewError(classifyRenewStatus(resp.status, typeof detail === 'string' ? detail : undefined), t('err.account.request', { status: resp.status }))
}

function classifyRenewStatus(status: number, code?: string): RenewFailure {
  if (status === 408 || status === 429 || status >= 500) return 'transient'
  if (status === 401 && code === 'product_disconnected') return 'disconnected'
  if (status === 403) return 'config'
  return 'session' // 401（含缺码，兼容旧服务端）与其它 4xx
}

// ---- error helpers ----
// account 成功响应走 envelope {code,msg,data}；token/exchange 失败走裸 {error,message} + 4xx。

async function parseEnvelope<T>(resp: Response): Promise<T> {
  const raw = await resp.text()
  let env: { code?: number; msg?: string; error?: string; message?: string; data?: T } | T | null = null
  if (raw) {
    try {
      env = JSON.parse(raw)
    } catch {
      /* 非 JSON 走原文兜底 */
    }
  }
  if (!resp.ok) {
    const e = env as { msg?: string; error?: string; message?: string } | null
    const msg = (e && (e.msg || e.message || e.error)) || raw || t('err.account.request', { status: resp.status })
    throw new Error(msg)
  }
  const e = env as { code?: number; msg?: string; error?: string; data?: T } | null
  if (e && typeof e === 'object' && 'code' in e && e.code !== 0) {
    throw new Error(e.msg || e.error || t('err.account.operation', { code: e.code ?? '' }))
  }
  return (e && typeof e === 'object' && 'data' in e ? e.data : env) as T
}

// ---- crypto helpers (PKCE) ----

function randomString(len: number): string {
  const arr = new Uint8Array(len)
  crypto.getRandomValues(arr)
  return Array.from(arr)
    .map((b) => b.toString(16).padStart(2, '0'))
    .join('')
    .slice(0, len)
}

async function sha256Base64URL(s: string): Promise<string> {
  const enc = new TextEncoder()
  const buf = await crypto.subtle.digest('SHA-256', enc.encode(s))
  return base64UrlEncode(buf)
}

function base64UrlEncode(buf: ArrayBuffer): string {
  const bytes = new Uint8Array(buf)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin)
    .replace(/\+/g, '-')
    .replace(/\//g, '_')
    .replace(/=+$/, '')
}
