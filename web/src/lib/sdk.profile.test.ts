// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'

afterEach(() => {
  window.__KITE_RUNTIME__ = undefined
  vi.unstubAllGlobals()
  vi.resetModules()
})

it('账号地址取自部署参数：国际版登录与设备授权页都在国际站账号域名下，不再有写死的默认地址', async () => {
  vi.stubGlobal('__KITE_PROFILE__', { accountBaseUrl: 'https://account.lumenlan.net' })
  vi.resetModules()
  const sdk = await import('./sdk')
  expect(sdk.accountBaseURL).toBe('https://account.lumenlan.net')
  expect(sdk.accountDeviceURL).toBe('https://account.lumenlan.net/device')
  expect(sdk.accountConfigMissing).toBe(false)

  vi.stubGlobal('__KITE_PROFILE__', {})
  vi.resetModules()
  const empty = await import('./sdk')
  expect([empty.accountBaseURL, empty.accountConfigMissing]).toEqual(['', true])
})
