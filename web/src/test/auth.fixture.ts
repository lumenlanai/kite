import { installAuthProvider, type AuthProvider } from '@lumenlanai/kite-web/auth'
import { useAuthStore } from '../stores/auth'

// Tests that exercise authenticated requests can choose their own token and issuer.
export function installTestAuth(token = 'tok', host = 'account.example.test') {
  installAuthProvider({
    bootstrap: async () => null,
    login: async () => {},
    logout: async () => {},
    accessToken: async () => token,
    issuer: () => ({ baseURL: 'https://' + host, host, clientId: 'test' }),
  })
}

/** 已登录的会话：calls 依次记下退出与登录；renew 模拟换到一张新票（true = 受限登录的票）。 */
export function installTestSession(restricted: boolean, over: Partial<AuthProvider> = {}) {
  const calls: string[] = []
  let renew: (restricted: boolean) => void = () => {}
  const provider: AuthProvider = {
    bootstrap: async () => null,
    login: async (returnTo) => { calls.push(`login ${returnTo}`) },
    logout: async () => { calls.push('logout') },
    accessToken: async () => 'tok',
    webEntry: (fn) => { renew = fn; fn(restricted); return () => {} },
    ...over,
  }
  installAuthProvider(provider)
  useAuthStore().useProvider(provider)
  return { calls, renew: (next: boolean) => renew(next) }
}
