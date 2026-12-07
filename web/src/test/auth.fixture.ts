import { installAuthProvider } from '@lumenlanai/kite-web/auth'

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
