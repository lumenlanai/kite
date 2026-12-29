// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../../api/config'
import { installTestAuth } from '../../test/auth.fixture'
import { useAppsStore } from '../../stores/apps'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { bootKiteApp, createKiteApp, kiteRouterOf } from '../../kite-core/createKiteApp'
import type { AuthProvider } from '@lumenlanai/kite-web'

const L = (zh: string, en = zh) => ({ zh, en })
const app = (name: string, installId: string, zh: string, over: Record<string, unknown> = {}) => ({
  installId, kind: 'package', name, displayName: L(zh), description: L(''), category: 'other', version: '1.0.0', source: 'official',
  scope: 'user', state: 'active', runOn: { kind: 'remote' }, credentialState: 'none', permissions: { tools: [], hosts: [], runOptions: [] },
  cards: [], editable: true, app: { views: [{ name: 'main', title: L('主页') }], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${name}` }, ...over,
})
const plug = (name: string, installId: string, zh: string, over: Record<string, unknown> = {}) => ({
  installId, kind: 'package', name, displayName: L(zh), description: L(''), category: 'other', version: '1.0.0', source: 'official',
  scope: 'user', state: 'active', runOn: { kind: 'remote' }, credentialState: 'none', permissions: { tools: [], hosts: [], runOptions: [] },
  cards: [], editable: true, ...over,
})
const listing = (name: string, zh: string, over: Record<string, unknown> = {}) => ({ name, displayName: L(zh), description: L(zh), category: 'other', version: '1.0.0', source: 'official', ...over })
const reply = (status: number, data: unknown = {}) => ({
  ok: status < 400, status, headers: { get: (k: string) => (k.toLowerCase() === 'content-type' ? 'application/json' : null) },
  json: async () => JSON.parse(JSON.stringify(data)), text: async () => JSON.stringify(data), blob: async () => new Blob(['x']),
}) as unknown as Response

type Req = { method: string; path: string; query: URLSearchParams }
let reqs: Req[] = []
let apps: ReturnType<typeof app>[] = []
let plugins: ReturnType<typeof plug>[] = []
let appCatalog: Record<string, unknown>[] = []
let emptyPages: string[] = []
let wrapper: VueWrapper | undefined

async function fake(url: string, init?: RequestInit): Promise<Response> {
  const raw = url.replace(/^\/api/, '')
  const [path, qs = ''] = raw.split('?')
  reqs.push({ method: init?.method ?? 'GET', path: path!, query: new URLSearchParams(qs) })
  if (path === '/features') return reply(200, {})
  if (path === '/me/ui-prefs') return reply(200, { uiMode: 'easy', focus: 'developer', revision: 1, setBy: 'user' })
  if (path === '/notifications/unread-count') return reply(200, { total: 0, byCategory: {} })
  if (path === '/decisions') return reply(200, { decisions: [], kinds: [], accessPending: { total: 0, complete: true } })
  if (path === '/plugins' && (!init?.method || init.method === 'GET')) {
    const kind = new URLSearchParams(qs).get('kind')
    if (kind === 'app') return reply(200, apps)
    if (kind === 'plugin') return reply(200, plugins)
    return reply(200, [...apps, ...plugins])
  }
  if (path === '/plugins/catalog') {
    const q = new URLSearchParams(qs)
    if (emptyPages.length) {
      const next = emptyPages.shift()
      return reply(200, next ? { items: [], nextCursor: next } : { items: appCatalog })
    }
    const kind = q.get('kind')
    return reply(200, { items: kind === 'plugin' ? [listing('plug1', '插件甲', { installId: 'ad_plug1' })] : appCatalog })
  }
  const one = /^\/plugins\/([^/:]+)$/.exec(path!)
  if (one) {
    const hit = [...apps, ...plugins].find((p) => p.installId === one[1])
    return hit ? reply(200, hit) : reply(404, { code: 'not_found' })
  }
  return reply(200, {})
}

async function mountSettings(tab: 'apps' | 'plugins') {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }, { path: '/apps', component: { template: '<div />' } }, { path: '/apps/ops', component: { template: '<div />' } }] })
  await router.push('/')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt(tab)
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  wrapper = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  return router
}
const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const tid = (id: string) => `[data-testid="${id}"]`
const wait = async (ms = 0) => { await new Promise((r) => setTimeout(r, ms)); await flushPromises() }
const click = async (sel: string) => { const el = $(sel); expect(el, sel).not.toBeNull(); el!.dispatchEvent(new MouseEvent('click', { bubbles: true })); await wait() }

beforeEach(() => {
  config.mock = false
  installTestAuth('tok')
  reqs = []
  emptyPages = []
  apps = [app('ops', 'ad_ops', '运维'), app('board', 'ad_board', '看板')]
  plugins = [plug('plug1', 'ad_plug1', '插件甲'), plug('alt', 'ad_alt', '插件乙')]
  appCatalog = [listing('ops', '运维', { installId: 'ad_ops', app: true, category: 'ops' }), listing('doc', '文档', { installId: undefined, app: true, category: 'other' })]
  vi.stubGlobal('fetch', vi.fn(fake))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('IntersectionObserver', class { observe() {} unobserve() {} disconnect() {} })
  URL.createObjectURL = vi.fn(() => 'blob:icon')
  URL.revokeObjectURL = vi.fn()
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  Element.prototype.scrollIntoView = () => {}
  HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) { this.setAttribute('open', '') }
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  vi.unstubAllGlobals()
})

it('应用页首屏只拉一次 catalog?kind=app 并用目录项自带 installId 判已装；已下载拉 kind=app；切到插件页不清空 appsStore、不拉目录', async () => {
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  expect(reqs.filter((r) => r.path === '/plugins/catalog').map((r) => r.query.toString())).toEqual(['kind=app'])
  expect(reqs.filter((r) => r.path === '/plugins')).toEqual([])
  expect($(tid('settings-tab-apps'))!.getAttribute('aria-current')).toBe('true')
  expect($(tid('apps-find-ops'))).not.toBeNull()
  expect($(`[data-testid="apps-find-open-ops"]`)).not.toBeNull()
  expect($(tid('apps-find-add-doc'))).not.toBeNull()
  expect($(tid('apps-adjust'))).not.toBeNull()
  expect($(tid('apps-open-page'))).not.toBeNull()

  // 切到已下载：拉 /plugins?kind=app，并把应用同步进 appsStore。
  const tabs = () => [...document.querySelectorAll<HTMLElement>(`${tid('apps-tabs')} [role="tab"]`)]
  tabs()[1]!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  await vi.waitFor(() => expect($('[data-testid^="apps-row-"]')).not.toBeNull())
  expect(reqs.filter((r) => r.path === '/plugins').map((r) => `${r.method} ${r.query.toString()}`)).toEqual(['GET kind=app'])
  expect(useAppsStore().apps.map((a) => a.name)).toEqual(['ops', 'board'])
  expect([...document.querySelectorAll('[data-testid^="apps-row-"]')].length).toBeGreaterThanOrEqual(2)

  // 切到插件页签：首次只拉 /plugins?kind=plugin（默认已下载），不拉插件目录，也不覆盖应用缓存。
  await click(tid('settings-tab-plugins'))
  await vi.waitFor(() => expect($(tid('plugins-ready'))).not.toBeNull())
  expect(reqs.filter((r) => r.path === '/plugins').map((r) => `${r.method} ${r.query.toString()}`)).toEqual(['GET kind=app', 'GET kind=plugin'])
  expect(reqs.filter((r) => r.path === '/plugins/catalog').length).toBe(1)
  expect(useAppsStore().apps.map((a) => a.name)).toEqual(['ops', 'board'])
  expect($(tid('plugins-row-ad_plug1'))).not.toBeNull()
  expect($(tid('plugins-row-ad_ops'))).toBeNull()
})

it('目录空页带 nextCursor 自动续取最多 3 轮后转手动继续态', async () => {
  emptyPages = ['c1', 'c2', 'c3', 'c4']
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-find-continue'))).not.toBeNull())
  const calls = () => reqs.filter((r) => r.path === '/plugins/catalog').map((r) => r.query.get('cursor') ?? '')
  expect(calls()).toEqual(['', 'c1', 'c2', 'c3'])
  expect($(tid('apps-find-continue'))!.textContent).toBe('继续查找')
  await click(tid('apps-find-continue'))
  await vi.waitFor(() => expect($(tid('apps-find-ops'))).not.toBeNull())
  expect(calls()).toEqual(['', 'c1', 'c2', 'c3', 'c4'])
})

const user = { id: 'u1', nickname: 'Lin', avatarUrl: '', role: 'user', adminLevel: '' }
let fullApp: ReturnType<typeof createKiteApp> | undefined
async function openFullApp(address: string) {
  fullApp?.unmount()
  history.replaceState({}, '', address)
  document.body.innerHTML = '<div id="app"></div>'
  const auth: AuthProvider = {
    bootstrap: async () => ({ user }),
    login: async () => {}, logout: async () => {}, accessToken: async () => 'tok',
    issuer: () => ({ baseURL: 'https://account.test', host: 'account.test', clientId: 'test' }),
  }
  vi.stubGlobal('WebSocket', class { static OPEN = 1; readyState = 0; send() {} close() {} addEventListener() {} removeEventListener() {} })
  fullApp = createKiteApp({ auth, plugins: [] })
  const router = kiteRouterOf(fullApp)
  await bootKiteApp(fullApp)
  return router
}

it('crossNavigateAndLegacyDeepLink：usedBy 跳应用详情；旧 settings=plugins&plugin=<appId> 单条确认后 replace 到 settings=apps', async () => {
  apps = [app('board', 'ad_app_board', '看板')]
  plugins = [plug('plugone', 'ad_plug_one', '插件一', { usedBy: [{ installId: 'ad_app_board', name: L('看板'), effect: 'blocked' }] })]
  appCatalog = [listing('board', '看板', { installId: 'ad_app_board', app: true })]
  const router = await openFullApp('/actions?settings=plugins&plugin=ad_plug_one')
  // 插件详情的 usedBy 可点击跳应用页签。
  await vi.waitFor(() => expect($(tid('plugin-used-by-ad_app_board'))).not.toBeNull(), { timeout: 15000 })
  await click(tid('plugin-used-by-ad_app_board'))
  await vi.waitFor(() => expect(router.currentRoute.value.query).toEqual({}), { timeout: 2000 })
  await vi.waitFor(() => expect($(tid('settings-apps'))).not.toBeNull(), { timeout: 15000 })
  await vi.waitFor(() => expect(document.querySelector('[data-testid="settings-apps"] [data-testid="plugin-detail"]')?.textContent).toContain('看板'), { timeout: 15000 })
  expect($(tid('settings-tab-apps'))!.getAttribute('aria-current')).toBe('true')

  // 旧深链指向应用：即使插件页只列插件，也单条查 GET /plugins/:id 确认并转到应用页签命中同一应用。
  const replace = vi.spyOn(router, 'replace')
  reqs = []
  await router.push('/actions?settings=plugins&plugin=ad_app_board')
  await vi.waitFor(() => expect(reqs.some((r) => r.method === 'GET' && r.path === '/plugins/ad_app_board')).toBe(true), { timeout: 15000 })
  await vi.waitFor(() => expect(router.currentRoute.value.query).toEqual({}), { timeout: 15000 })
  expect($(tid('settings-tab-apps'))!.getAttribute('aria-current')).toBe('true')
  expect(replace.mock.calls.some(([to]) => {
    const dest = to as { query?: Record<string, unknown> }
    return dest.query?.settings === 'apps' && dest.query?.item === 'ad_app_board'
  })).toBe(true)
  await vi.waitFor(() => expect(document.querySelector('[data-testid="settings-apps"] [data-testid="plugin-detail"]')?.textContent).toContain('看板'), { timeout: 15000 })
  fullApp?.unmount()
  fullApp = undefined
  document.body.innerHTML = ''
}, 30_000)
