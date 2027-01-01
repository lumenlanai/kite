// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import type { ComponentInternalInstance, VNode } from 'vue'
import PluginAddFlow from '../plugins/PluginAddFlow.vue'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../../api/config'
import { installTestAuth } from '../../test/auth.fixture'
import { setLocale } from '../../i18n'
import { useAppsStore } from '../../stores/apps'
import { announceAppsChanged } from '../../apps/flowRuns'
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
let heldGets: Record<string, (() => void)[]> = {}
/** 设了就把应用列表的响应按请求先后攒着，由用例逐个放行；内容是请求到达那一刻的。 */
let heldLists: (() => void)[] | undefined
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
    if (kind === 'app') {
      const res = reply(200, structuredClone(apps))
      if (heldLists) await new Promise<void>((go) => heldLists!.push(go))
      return res
    }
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
  const set = /^\/plugins\/([^/:]+):set-state$/.exec(path!)
  if (set) {
    apps = apps.map((p) => (p.installId === set[1] ? { ...p, state: JSON.parse(String(init!.body)).state } : p))
    return reply(200, apps.find((p) => p.installId === set[1]))
  }
  const one = /^\/plugins\/([^/:]+)$/.exec(path!)
  if (one) {
    const waiters = heldGets[one[1]!]
    if (waiters) await new Promise<void>((go) => waiters.push(go))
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
  heldGets = {}
  heldLists = undefined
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
  setLocale('zh')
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

it('设置侧栏应用摘要默认不卡「加载中」，英文三路复数分支都生效', async () => {
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  const sum = () => $(tid('settings-tab-apps'))!.querySelector('.sd-nav-sum')!.textContent!.trim()
  expect(sum()).toBe('浏览与安装应用')
  setLocale('en')
  useAppsStore().setPlugins([app('bad', 'ad_bad', '坏应用', { state: 'failed' })] as never)
  await flushPromises()
  expect(sum()).toBe('1 app, needs you')
  useAppsStore().setPlugins([app('ok', 'ad_ok', '正常'), app('bad', 'ad_bad', '坏应用', { state: 'failed' })] as never)
  await flushPromises()
  expect(sum()).toBe('2 apps, 1 needs you')
  useAppsStore().setPlugins([app('ok', 'ad_ok', '正常'), app('two', 'ad_two', '二号')] as never)
  await flushPromises()
  expect(sum()).toBe('2 apps')
})

it('settings=apps&item&open：应用页签消费并清掉 open，隐藏的插件页不响应 open', async () => {
  apps = [app('board', 'ad_app_board', '看板')]
  plugins = [plug('plug1', 'ad_plug1', '插件甲')]
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }, { path: '/apps', component: { template: '<div />' } }] })
  await router.push('/?settings=plugins')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  wrapper = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await vi.waitFor(() => expect($(tid('plugins-row-ad_plug1'))).not.toBeNull())
  await click(tid('plugins-row-ad_plug1'))
  await vi.waitFor(() => expect($(tid('plugin-detail'))).not.toBeNull())
  await click(tid('settings-tab-apps'))
  await vi.waitFor(() => expect($(tid('apps-find-ops'))).not.toBeNull())
  await router.push({ path: '/', query: { settings: 'apps', item: 'ad_app_board', open: 'uninstall' } })
  await vi.waitFor(() => expect(router.currentRoute.value.query).toEqual({ settings: 'apps' }))
  await vi.waitFor(() => expect($(tid('plugin-confirm-go'))).not.toBeNull())
  expect(document.querySelector('[data-testid="settings-apps"] [data-testid="plugin-pane-title"]')!.textContent).toContain('看板')
  expect(document.querySelector('[data-testid="settings-plugins"] [data-testid="plugin-confirm"]')).toBeNull()
})

const appsSum = () => $(tid('settings-tab-apps'))!.querySelector('.sd-nav-sum')!.textContent!.trim()
const openInstalled = async () => { document.querySelectorAll<HTMLElement>(`${tid('apps-tabs')} [role="tab"]`)[1]!.click(); await wait() }
const listReads = () => reqs.filter((r) => r.path === '/plugins' && r.query.get('kind') === 'app').length

it('停在「已下载」时后台装好应用：列表与左侧计数当场更新，搜索词、页签、滚动位置和打开的弹框不变；关掉后不再响应', async () => {
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  await openInstalled()
  await vi.waitFor(() => expect($(tid('apps-row-ad_board'))).not.toBeNull())
  expect(appsSum()).toBe('2 个应用')
  const search = $<HTMLInputElement>(tid('apps-search'))!
  search.value = '看板'
  search.dispatchEvent(new Event('input', { bubbles: true }))
  await wait()
  expect($(tid('apps-row-ad_ops'))).toBeNull()
  const scroller = $(tid('apps-overview'))!
  scroller.scrollTop = 120
  await click(tid('apps-adjust'))
  const dialog = $(tid('app-nav-dialog'))
  expect(dialog).not.toBeNull()

  const before = listReads()
  apps.push(app('board2', 'ad_board2', '看板二号'))
  announceAppsChanged()
  await flushPromises()
  expect($('.sp-skel')).toBeNull()
  await vi.waitFor(() => expect($(tid('apps-row-ad_board2'))).not.toBeNull())
  expect(appsSum()).toBe('3 个应用')
  expect(useAppsStore().apps.map((a) => a.name)).toEqual(['ops', 'board', 'board2'])
  expect(listReads()).toBe(before + 1)
  expect($(tid('apps-search'))).toBe(search)
  expect(search.value).toBe('看板')
  expect($(tid('apps-row-ad_ops'))).toBeNull()
  expect($(tid('apps-overview'))).toBe(scroller)
  expect(scroller.dataset.tab).toBe('installed')
  expect(scroller.scrollTop).toBe(120)
  expect($(tid('app-nav-dialog'))).toBe(dialog)

  wrapper!.unmount()
  wrapper = undefined
  announceAppsChanged()
  await wait()
  expect(listReads()).toBe(before + 1)
})

it('停在「全部」时后台装好应用：那一项当场变成已装，目录不重新取', async () => {
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-find-add-doc'))).not.toBeNull())
  apps.push(app('doc', 'ad_doc', '文档'))
  announceAppsChanged()
  await vi.waitFor(() => expect($(tid('apps-find-open-doc'))).not.toBeNull())
  expect(appsSum()).toBe('3 个应用')
  expect($(tid('apps-overview'))!.dataset.tab).toBe('all')
  expect(reqs.filter((r) => r.path === '/plugins/catalog').length).toBe(1)
})

it('卸载确认开着时应用变了：左侧计数更新，确认视图和它手里的那一项不变', async () => {
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  await openInstalled()
  await vi.waitFor(() => expect($(tid('apps-row-more-ad_board'))).not.toBeNull())
  await click(tid('apps-row-more-ad_board'))
  const item = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((el) => el.textContent!.includes('卸载'))
  expect(item).toBeDefined()
  item!.click()
  await vi.waitFor(() => expect($(tid('plugin-confirm'))).not.toBeNull())
  const pane = $(tid('plugin-confirm'))

  // 卸载请求还没回来，变化的通知先到：列表里已经没有它，确认视图仍要留着等结果。
  apps = [apps[0]!, app('doc', 'ad_doc', '文档'), app('note', 'ad_note', '便签')]
  announceAppsChanged()
  await vi.waitFor(() => expect(appsSum()).toBe('3 个应用'))
  expect($(tid('plugin-confirm'))).toBe(pane)
  expect($(tid('plugin-pane-title'))!.textContent).toContain('看板')
  await click(tid('apps-crumb-root'))
  await vi.waitFor(() => expect($(tid('apps-row-ad_note'))).not.toBeNull())
  expect($(tid('apps-row-ad_board'))).toBeNull()
})

it('读列表途中又装好应用，接着的补读被本地停用作废：再补读一次，新应用照样出现', async () => {
  await mountSettings('apps')
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  await openInstalled()
  await vi.waitFor(() => expect($(tid('apps-row-more-ad_ops'))).not.toBeNull())
  const before = listReads()
  const held: (() => void)[] = heldLists = []
  announceAppsChanged()
  await vi.waitFor(() => expect(held.length).toBe(1))
  apps.push(app('doc', 'ad_doc', '文档'))
  announceAppsChanged()
  held[0]!()
  await vi.waitFor(() => expect(held.length).toBe(2))
  await click(tid('apps-row-more-ad_ops'))
  await click(tid('plugin-disable'))
  await vi.waitFor(() => expect(useAppsStore().byName('ops')?.state).toBe('disabled'))
  heldLists = undefined
  held[1]!()
  await vi.waitFor(() => expect($(tid('apps-row-ad_doc'))).not.toBeNull())
  expect(appsSum()).toBe('3 个应用')
  expect(useAppsStore().byName('ops')?.state).toBe('disabled')
  await wait(20)
  expect(listReads()).toBe(before + 3)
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
function closeFullApp() {
  fullApp?.unmount()
  fullApp = undefined
  document.body.innerHTML = ''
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

it('T-40 深链：离开页面后慢请求不凭空弹窗；add=install 不误打单条 404；redirect 应用时消费 open', async () => {
  apps = [app('board', 'ad_app_board', '看板')]
  plugins = []
  appCatalog = []
  heldGets['ad_app_board'] = []
  const router = await openFullApp('/actions?settings=plugins&plugin=ad_app_board')
  await vi.waitFor(() => expect(heldGets['ad_app_board']!.length).toBe(1), { timeout: 15000 })
  await router.push('/trust')
  await vi.waitFor(() => expect(router.currentRoute.value.path).toBe('/trust'))
  heldGets['ad_app_board']!.splice(0).forEach((go) => go())
  await wait(60)
  expect(useSettingsUiStore().open).toBe(false)
  expect(router.currentRoute.value.fullPath).toBe('/trust')
  closeFullApp()

  reqs = []
  heldGets = {}
  await openFullApp('/actions?settings=plugins&add=install&plugin=plan')
  await vi.waitFor(() => expect(useSettingsUiStore().open).toBe(true), { timeout: 15000 })
  await wait(80)
  expect(reqs.some((r) => r.method === 'GET' && r.path === '/plugins/plan')).toBe(false)
  expect(useSettingsUiStore().activeTab).toBe('plugins')
  closeFullApp()

  apps = [app('board', 'ad_app_board', '看板')]
  plugins = []
  appCatalog = []
  const router2 = await openFullApp('/actions?settings=plugins&plugin=ad_app_board&open=uninstall')
  await vi.waitFor(() => expect(router2.currentRoute.value.query).toEqual({}), { timeout: 15000 })
  await vi.waitFor(() => expect($(tid('plugin-confirm-go'))).not.toBeNull(), { timeout: 15000 })
  expect(document.querySelector('[data-testid="settings-apps"] [data-testid="plugin-pane-title"]')!.textContent).toContain('看板')
  closeFullApp()
}, 40_000)

it('跨页签安装：插件页装到应用即进应用缓存；应用页装到要连接账号的插件进「连接账号」', async () => {
  apps = [app('ops', 'ad_ops', '运维')]
  plugins = []
  const router = await openFullApp('/actions?settings=plugins')
  await vi.waitFor(() => expect($(tid('plugins-ready'))).not.toBeNull(), { timeout: 15000 })
  // 装完这一步由添加流程发出，这里直接接它的 installed 事件。
  const installed = async (pane: 'settings-apps' | 'settings-plugins', id: string) => {
    await click(`${tid(pane)} ${tid(pane === 'settings-apps' ? 'apps-add-url' : 'plugins-add')}`)
    if (pane === 'settings-plugins') await click(tid('plugins-add-url'))
    const root = fullApp!._instance!
    const found = findAll(root.subTree).filter((c) => c.type === PluginAddFlow)
    expect(found.length).toBe(1)
    found[0]!.emit('installed', id, id)
  }

  apps.push(app('fresh', 'ad_fresh', '新应用'))
  await installed('settings-plugins', 'ad_fresh')
  await vi.waitFor(() => expect(useAppsStore().apps.map((a) => a.name)).toContain('fresh'))
  await vi.waitFor(() => expect(document.querySelector('[data-testid="settings-apps"] [data-testid="plugin-detail"]')?.textContent).toContain('新应用'), { timeout: 15000 })
  expect(useSettingsUiStore().activeTab).toBe('apps')

  await vi.waitFor(() => expect(router.currentRoute.value.query).toEqual({}))
  await click(tid('apps-crumb-root'))
  plugins.push(plug('mail', 'ad_mail', '邮箱', {
    permissions: { tools: [], hosts: [], runOptions: [], connectSite: L('邮局'), connect: [{ id: 'oauth', kind: 'oauth', label: L('授权'), recipients: [], scopes: [] }] },
    connection: { status: 'not_connected' },
  }) as never)
  await installed('settings-apps', 'ad_mail')
  await vi.waitFor(() => expect(document.querySelector(`${tid('settings-plugins')}[data-view="signin"]`)).not.toBeNull(), { timeout: 15000 })
  expect(useSettingsUiStore().activeTab).toBe('plugins')
  closeFullApp()
}, 40_000)

/** 渲染树里挂着的全部组件实例。 */
function findAll(node: VNode | undefined, out: ComponentInternalInstance[] = []): ComponentInternalInstance[] {
  if (!node) return out
  if (node.component) { out.push(node.component); findAll(node.component.subTree, out) }
  if (node.suspense) findAll(node.suspense.activeBranch ?? undefined, out)
  if (Array.isArray(node.children)) for (const c of node.children) if (c && typeof c === 'object') findAll(c as VNode, out)
  return out
}
