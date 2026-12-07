import type { AuthProvider, KiteUser, Session } from '@lumenlanai/kite-web'
import { accountBaseURL, accountDeviceURL, accountHost, accountProfileURL, oauthClientID, sdk } from './sdk'

function sessionOf(user: KiteUser | null): Session | null {
  return user ? { user } : null
}

/** 账号 SDK 上的会话：两版共用。公网在它上面接埋点，团队换成本站的登录表单。 */
export const sdkAuthProvider: AuthProvider = {
  async bootstrap() {
    await sdk.bootstrap()
    return sessionOf(sdk.currentUser())
  },

  // 整页 bounce 会丢路由 query，用 sessionStorage 携带 redirect，回调页消费。
  async login(returnTo) {
    if (returnTo && returnTo !== '/' && !returnTo.startsWith('/login')) {
      sessionStorage.setItem('kite.postLoginRedirect', returnTo)
    } else {
      sessionStorage.removeItem('kite.postLoginRedirect')
    }
    const { url } = await sdk.startPKCE()
    window.location.assign(url)
  },

  logout: () => sdk.logout(),

  accessToken: () => sdk.ensureAccessToken(),

  subscribe(fn) {
    fn(sessionOf(sdk.currentUser()))
    return sdk.onAuthChange((user) => fn(sessionOf(user)))
  },

  issuer: () => ({ baseURL: accountBaseURL, host: accountHost, clientId: oauthClientID }),

  links: () => ({ profile: accountProfileURL, device: accountDeviceURL }),

  deviceFlow: () => ({
    info: (userCode) => sdk.deviceInfo(userCode),
    authorize: (userCode) => sdk.authorizeDevice(userCode),
  }),

  async completeLogin(code, state) {
    await sdk.exchangePKCE(code, state)
    const session = sessionOf(sdk.currentUser())
    const redirect = sessionStorage.getItem('kite.postLoginRedirect') || '/'
    sessionStorage.removeItem('kite.postLoginRedirect')
    return { session, redirect }
  },
}
