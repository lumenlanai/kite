// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'

afterEach(() => {
  window.__KITE_RUNTIME__ = undefined
  vi.unstubAllGlobals()
  vi.resetModules()
})

async function load(runtime: Window['__KITE_RUNTIME__']) {
  window.__KITE_RUNTIME__ = runtime
  vi.resetModules()
  return import('./sdk')
}

it('团队版：没注入账号地址就是配置缺失、绝不回落灵澜公网域名；注入后登录请求只去往这个地址；云端版不变', async () => {
  const missing = await load({ edition: 'team' })
  expect(missing.accountBaseURL).toBe('')
  expect(missing.teamAccountConfigMissing).toBe(true)

  const base = 'https://hpjb.test.test/team-auth'
  const calls: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    calls.push(url)
    const ok = url.endsWith('/password/login')
    return { ok, status: ok ? 200 : 500, headers: { get: () => null }, text: async () => (ok ? JSON.stringify({ access_token: 'tok', expires_in: 900 }) : '{}') }
  }))
  const team = await load({ edition: 'team', accountBaseUrl: base })
  expect(team.accountBaseURL).toBe(base)
  expect(team.teamAccountConfigMissing).toBe(false)
  await team.sdk.passwordLogin('lin.fang', 'pw').catch(() => undefined)
  expect(calls[0]).toBe(`${base}/v1/auth/password/login`)
  expect(calls.every((u) => u.startsWith(base))).toBe(true)

  const cloud = await load(undefined)
  expect(cloud.teamAccountConfigMissing).toBe(false)
  expect(cloud.accountBaseURL).toBe('https://account.lumenlan.com')
})
