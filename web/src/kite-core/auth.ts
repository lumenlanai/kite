export interface KiteUser {
  id: string
  nickname: string
  avatarUrl: string
  role: string
  adminLevel: string
}

export interface Session {
  user: KiteUser
}

/** 账号服务的地址与本站在它那里的应用编号。 */
export interface AuthIssuer {
  baseURL: string
  host: string
  clientId: string
}

/** 账号服务上给用户直接打开的页面。 */
export interface AuthLinks {
  profile: string
  device: string
}

/** 配对码反查到的应用（展示真实应用名与官方标识，防钓鱼）。 */
export interface DeviceInfo {
  clientId: string
  name: string
  official: boolean
}

export interface DeviceFlow {
  info(userCode: string): Promise<DeviceInfo>
  authorize(userCode: string): Promise<{ ok: boolean }>
}

export interface AuthProvider {
  bootstrap(): Promise<Session | null>
  login(returnTo?: string): Promise<void>
  logout(): Promise<void>
  accessToken(): Promise<string>
  /** 先回放当前会话，再订阅后续变化。 */
  subscribe?(fn: (session: Session | null) => void): () => void
  // 以下几项是方法而不是属性：调用时才取值，展开（{ ...provider }）也不会提前求值。
  issuer?(): AuthIssuer
  links?(): AuthLinks
  deviceFlow?(): DeviceFlow
  /** 登录回调页：用 code + state 换会话，并给出登录后该去的路径。 */
  completeLogin?(code: string, state: string): Promise<{ session: Session | null; redirect: string }>
  /** 首屏续登没成功时的原因（会话没了 / 本人已断开 / 配置问题）；登录门据此写明原因。没有就按普通登录。 */
  lastFailure?(): 'session' | 'disconnected' | 'config' | 'transient' | null
  /**
   * 当前访问票是不是受限登录的票（从应用里打开网页就已登录，有几类事要重新登录才能办）。订阅时先回放当前值，
   * 之后每换到一张新票再报一次；只决定界面给哪个按钮，能不能办由服务端判。没有这一项就按普通登录。
   */
  webEntry?(fn: (restricted: boolean) => void): () => void
  /** 忘记操作密码时，用登录密码代替短信验证码设新的（没有短信的部署）；失败抛出带人话的 Error。 */
  resetOpPasswordByLogin?(password: string, pin: string): Promise<void>
}

// 会话失效的通知口：版本自己的账号实现发现会话已失效（续不上 / 被撤销）时调用；处理由启动时注入（清登录态、去登录页）。
export type UnauthorizedReason = 'session' | 'disconnected' | 'config'

let unauthorizedHandler: ((reason: UnauthorizedReason) => void) | null = null

export function setUnauthorizedHandler(fn: ((reason: UnauthorizedReason) => void) | null): void {
  unauthorizedHandler = fn
}

/** 交给启动时注入的处理并返回 true；还没注入（极早期 / 测试）返回 false，由调用方自己兜底。reason 缺省按「会话没了」。 */
export function notifyUnauthorized(reason: UnauthorizedReason = 'session'): boolean {
  if (!unauthorizedHandler) return false
  unauthorizedHandler(reason)
  return true
}

// createKiteApp 装好的那一个身份提供方；页面与接口层经下面几个函数读它，不直接碰版本自己的账号实现。
let installed: AuthProvider | undefined

export function installAuthProvider(provider: AuthProvider): void {
  installed = provider
}

function provider(): AuthProvider {
  if (!installed) throw new Error('Kite auth provider is not configured')
  return installed
}

function missing(name: string): Error {
  return new Error(`Kite auth provider has no ${name}`)
}

export async function accessToken(): Promise<string> {
  return provider().accessToken()
}

/** 只听后续变化（不回放当前会话）；提供方不支持订阅时什么也不做。 */
export function onSessionChange(fn: (session: Session | null) => void): () => void {
  const p = provider()
  if (!p.subscribe) return () => {}
  let live = false
  const off = p.subscribe((session) => {
    if (live) fn(session)
  })
  live = true
  return off
}

export function authIssuer(): AuthIssuer {
  const p = provider()
  if (!p.issuer) throw missing('issuer')
  return p.issuer()
}

/** 有账号服务的版本才有账号服务地址；没有时（个人版）返回 null。 */
export function authIssuerIfAny(): AuthIssuer | null {
  return installed?.issuer?.() ?? null
}

/** 有账号服务的版本才有这些链接；没有时（个人版）返回 null，调用方不出对应的入口。 */
export function authLinksIfAny(): AuthLinks | null {
  return installed?.links?.() ?? null
}

export function authLinks(): AuthLinks {
  const p = provider()
  if (!p.links) throw missing('links')
  return p.links()
}

export function authDeviceFlow(): DeviceFlow {
  const p = provider()
  if (!p.deviceFlow) throw missing('deviceFlow')
  return p.deviceFlow()
}

/** 忘记操作密码是不是验登录密码（不发短信）。没装身份提供方时按否。 */
export function authCanResetByLogin(): boolean {
  return !!installed?.resetOpPasswordByLogin
}

export async function authResetOpPasswordByLogin(password: string, pin: string): Promise<void> {
  const p = provider()
  if (!p.resetOpPasswordByLogin) throw missing('resetOpPasswordByLogin')
  return p.resetOpPasswordByLogin(password, pin)
}
