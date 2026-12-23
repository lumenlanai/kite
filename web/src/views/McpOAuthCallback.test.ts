// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../api/config'
import { dismissToast, useToasts } from '../composables/useToast'
import { locale } from '../i18n'
import { installTestAuth } from '../test/auth.fixture'
import McpOAuthCallback from './McpOAuthCallback.vue'

// 授权回来：走真实的 REST 客户端，只换掉 fetch。看发给服务端什么、落到哪、说了什么。
const PATH = '/mcp/oauth/callback/3f9a1c205b7d8e64'
let sent: unknown[]
let atRequest: string[]
let mockWas: boolean
const toasts = () => useToasts().items.value.map((x) => x.message)
beforeEach(() => { mockWas = config.mock; config.mock = false; locale.value = 'zh'; installTestAuth('tok'); sent = []; atRequest = []; })
afterEach(() => { config.mock = mockWas; vi.unstubAllGlobals() })
async function land(url: string, status: number, data: unknown): Promise<string> {
  for (const x of [...useToasts().items.value]) dismissToast(x.id) // 每次回来都是新开的一页
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { render: () => null } }, { path: '/mcp/oauth/callback/:issuerKey?', component: McpOAuthCallback }] })
  vi.stubGlobal('fetch', vi.fn(async (_: string, init: RequestInit) => {
    sent.push(JSON.parse(init.body as string))
    atRequest.push(router.currentRoute.value.fullPath)
    return { ok: status < 400, status, headers: { get: () => 'application/json' }, json: async () => data, text: async () => JSON.stringify(data) } as unknown as Response
  }))
  await router.push(url)
  const w = mount(McpOAuthCallback, { global: { plugins: [router] } })
  await vi.waitFor(() => expect(router.currentRoute.value.path).toBe('/'))
  await flushPromises()
  const at = router.currentRoute.value.fullPath // 卸载会把路由重置回起点，先记下
  w.unmount()
  return at
}

it('成功、拒绝、已结束、对不上号各有去处；参数先从地址栏抹掉；重复参数不提交', async () => {
  expect(await land(`${PATH}?code=c1&state=s1&iss=https%3A%2F%2Fid.example.test`, 200, { serviceId: 'svc_1', installId: 'ad_1', outcome: 'done' })).toBe('/?settings=plugins&plugin=ad_1')
  expect(sent).toEqual([{ state: 's1', code: 'c1', iss: 'https://id.example.test', issuerKey: '3f9a1c205b7d8e64' }])
  expect(atRequest).toEqual([PATH])
  expect(toasts()).toEqual(['已连接，可以用了'])

  expect(await land(`${PATH}?error=access_denied&state=s2`, 200, { serviceId: 'svc_1', installId: 'ad_1', outcome: 'canceled' })).toBe('/?settings=plugins&plugin=ad_1&open=signin')
  expect(sent[1]).toEqual({ state: 's2', error: 'access_denied', issuerKey: '3f9a1c205b7d8e64' })
  expect(toasts()).toEqual(['这次没有授权。想好了随时可以再去。'])

  // 云鸢自己打开的窗口：只有连上了才关；浏览器不让关（这里的 close 什么也不做）就照常跳回设置。
  const close = vi.spyOn(window, 'close').mockImplementation(() => {})
  for (const [outcome, times] of [['canceled', 0], ['done', 1]] as const) {
    sessionStorage.setItem('kite.connectWindow', '1')
    expect(await land(`${PATH}?code=c&state=s`, 200, { serviceId: 'svc_1', installId: 'ad_1', outcome })).toContain('/?settings=plugins&plugin=ad_1')
    expect(close).toHaveBeenCalledTimes(times)
  }
  await land(`${PATH}?code=c&state=s`, 200, { serviceId: 'svc_1', installId: 'ad_1', outcome: 'done' })
  expect(close).toHaveBeenCalledTimes(1) // 不是云鸢打开的，不关
  sent.splice(2)

  // 自建服务仍走原来的地址，没有插件编号。
  expect(await land('/mcp/oauth/callback?code=c3&state=s3', 200, { serviceId: 'svc_own', outcome: 'done' })).toBe('/?settings=plugins&plugin=svc_own')
  expect(sent[2]).toEqual({ state: 's3', code: 'c3' })

  // 请求成功不等于连上了：只认 outcome，没写也不算成功。
  for (const [outcome, say] of [['failed', '没能完成授权，请重新绑定。'], ['scope_short', '这次给的权限不够用，请重新授权，并保留列出的全部权限。'], ['exchanging', '授权正在处理，稍等片刻就好。'], [undefined, '没能完成授权，请重新绑定。']]) {
    expect(await land(`${PATH}?code=c&state=s`, 200, { serviceId: 'svc_1', installId: 'ad_1', outcome })).toBe('/?settings=plugins&plugin=ad_1&open=signin')
    expect(toasts()).toEqual([say])
  }
  await land(`${PATH}?code=c&state=s`, 403, { code: 'mcp_access_revoked' })
  expect(toasts()).toEqual(['管理员已撤销你对这个服务的访问。'])

  sent = []
  await land(`${PATH}?code=c4&state=s4`, 410, { code: 'mcp_oauth_flow_expired' })
  expect(toasts()).toEqual(['这次授权已经结束，请重新连接一次。'])
  await land(`${PATH}?code=c5&state=s5`, 403, { code: 'connect_issuer_mismatch' })
  expect(toasts()).toEqual(['这次授权不是由你发起的，已忽略。'])
  await land(`${PATH}?code=c6&code=c7&state=s6`, 200, {})
  expect(sent).toHaveLength(2)
  expect(toasts()).toEqual(['没能完成授权，请重新绑定。'])
})
