import { afterEach, expect, it, vi } from 'vitest'

// 网页各处的默认值只来自部署参数（构建期注入）：没有就是空串，对应入口整块不渲染。
afterEach(() => {
  window.__KITE_RUNTIME__ = undefined
  vi.unstubAllGlobals()
  vi.resetModules()
})

async function loadConfig(profile: unknown) {
  vi.stubGlobal('__KITE_PROFILE__', profile)
  vi.resetModules()
  return import('./config')
}

const PRODUCTS = ['robin', 'deerlight', 'beemail', 'flicker', 'keytail'] as const

it('国际版部署参数：生态产品入口、生态 MCP、手机应用下载全是空串，站点地址是国际站', async () => {
  const { config, ecoProductUrl } = await loadConfig({ siteUrl: 'https://kite.lumenlan.net', accountBaseUrl: 'https://account.lumenlan.net', speechEnabled: false })
  expect(config.siteUrl).toBe('https://kite.lumenlan.net')
  expect([config.ecosystemMcpUrl, config.ecosystemMcpGuideUrl]).toEqual(['', ''])
  expect([config.zhaoyeDownloadUrl, config.zhaoyeIosUrl, config.zhaoyeAndroidUrl, config.zhaoyeApkUrl]).toEqual(['', '', '', ''])
  expect(PRODUCTS.map((p) => ecoProductUrl(p))).toEqual(['', '', '', '', ''])
  expect(config.speechEnabled).toBe(false)
})

it('国内部署参数：各值等于改动前写死的值；没有部署参数时各值都为空', async () => {
  const cn = {
    siteUrl: 'https://kite.lumenlan.com',
    ecosystemMcpUrl: 'https://mcp.lumenlan.com/mcp',
    ecosystemMcpGuideUrl: 'https://www.lumenlan.com/mcp',
    ecoUrls: { robin: 'https://robinapp.lumenlan.com', deerlight: 'https://deerlightapp.lumenlan.com', beemail: 'https://beemailapp.lumenlan.com', flicker: 'https://flickerapp.lumenlan.com', keytail: 'https://keytailapp.lumenlan.com' },
    zhaoyeDownloadUrl: 'https://www.lumenlan.com/app/download',
    zhaoyeIosUrl: 'https://apps.apple.com/cn/app/id6789828193',
    zhaoyeApkUrl: 'https://download.lumenlan.com/lumenlan-app/android/latest/lumenlan-app-latest.apk',
  }
  const withCn = await loadConfig(cn)
  expect([withCn.config.siteUrl, withCn.config.ecosystemMcpUrl, withCn.config.ecosystemMcpGuideUrl]).toEqual(['https://kite.lumenlan.com', 'https://mcp.lumenlan.com/mcp', 'https://www.lumenlan.com/mcp'])
  expect([withCn.config.zhaoyeDownloadUrl, withCn.config.zhaoyeIosUrl, withCn.config.zhaoyeAndroidUrl, withCn.config.zhaoyeApkUrl]).toEqual(['https://www.lumenlan.com/app/download', 'https://apps.apple.com/cn/app/id6789828193', 'https://www.lumenlan.com/app/download', 'https://download.lumenlan.com/lumenlan-app/android/latest/lumenlan-app-latest.apk'])
  expect(PRODUCTS.map((p) => withCn.ecoProductUrl(p))).toEqual(['https://robinapp.lumenlan.com', 'https://deerlightapp.lumenlan.com', 'https://beemailapp.lumenlan.com', 'https://flickerapp.lumenlan.com', 'https://keytailapp.lumenlan.com'])

  const none = await loadConfig(undefined)
  expect([none.config.siteUrl, none.config.ecosystemMcpUrl, none.config.zhaoyeDownloadUrl, none.ecoProductUrl('robin')]).toEqual(['', '', '', ''])
})
