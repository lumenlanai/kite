// 个人版管理员登录的演示数据（仅 dev 的 mock 模式；生产构建里 auth.ts 的 DEV 守门把整个模块摇掉）。
// 回应与错误码逐字照 relay 的 /solo-auth/* 原样形态（错误体 {code}，锁定带 Retry-After）。
//   ?mockSolo=fresh           还没设置管理员
//   ?mockSoloFail=<码>        相关的那个请求按这个码失败（setup_code_invalid / setup_closed / password_weak /
//                             login_invalid / login_locked / session_invalid / origin_denied / request_unavailable）
//   ?mockSoloSlow=1           每个请求慢 1.5 秒（看「提交中」）
import { SoloAuthError } from './auth'

const q = () => new URLSearchParams(location.search)
let initialized: boolean | null = null

// 哪个码会出现在哪个请求上（照 relay：设置码只在设置时校验，旧密码只在改密码时校验……）。
const FAILS_ON: Record<string, string[]> = {
  setup_code_invalid: ['/setup'],
  setup_closed: ['/setup'],
  password_weak: ['/setup', '/password'],
  login_invalid: ['/login', '/password'],
  login_locked: ['/login', '/password'],
  rate_limited: ['/setup', '/login', '/password'],
  session_invalid: ['/password', '/token'],
  csrf_invalid: ['/password', '/token'],
  origin_denied: ['/setup', '/login'],
  request_unavailable: ['/setup', '/login', '/password'],
}

const fakeToken = () => `h.${btoa(JSON.stringify({ sub: 'admin' })).replace(/=+$/, '')}.s`

export async function mockSoloAuth<T>(_method: string, path: string, _body: unknown): Promise<T> {
  initialized ??= q().get('mockSolo') !== 'fresh'
  if (q().get('mockSoloSlow') === '1') await new Promise((r) => setTimeout(r, 1500))
  const fail = q().get('mockSoloFail') ?? ''
  if (FAILS_ON[fail]?.includes(path)) throw new SoloAuthError(fail, fail === 'login_locked' || fail === 'rate_limited' ? 540 : 0)
  switch (path) {
    case '/status':
      return { initialized } as T
    case '/setup':
      if (initialized) throw new SoloAuthError('setup_closed')
      initialized = true
      return { accessToken: fakeToken(), expiresIn: 900, csrfToken: 'mock-csrf' } as T
    case '/login':
      return { accessToken: fakeToken(), expiresIn: 900, csrfToken: 'mock-csrf' } as T
    case '/session':
      return { actor: 'admin', csrfToken: 'mock-csrf' } as T
    case '/token':
      return { accessToken: fakeToken(), expiresIn: 900 } as T
    default:
      return undefined as T
  }
}
