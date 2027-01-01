// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, getActivePinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import Topbar from './Topbar.vue'
import AppNavDialog from './AppNavDialog.vue'
import { config } from '../api/config'
import { pluginsApi } from '../api/plugins'
import { KiteSocket } from '../api/ws'
import { announceAppsChanged } from '../apps/flowRuns'
import { useActionAttentionStore } from '../stores/actionAttention'
import { useAppsStore } from '../stores/apps'
import { useAuthStore } from '../stores/auth'
import { useDecisionsStore } from '../stores/decisions'
import { useNotifyStore } from '../stores/notify'
import { useUiModeStore } from '../stores/uiMode'
import { useWebCapsStore } from '../stores/webCaps'
import { installTestAuth } from '../test/auth.fixture'

const app = (name: string) => ({
  installId: `ad_${name}`, name, kind: 'package', state: 'active', displayName: { zh: name, en: name }, source: 'builtin',
  app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${name}` },
}) as never

let wrapper: VueWrapper | undefined
let resize: (() => void)[] = []
const set = (el: Element, key: string, value: number) => Object.defineProperty(el, key, { configurable: true, value })

beforeEach(() => {
  setActivePinia(createPinia())
  resize = []
  vi.stubGlobal('ResizeObserver', class {
    constructor(cb: () => void) { resize.push(cb) }
    observe() {}
    unobserve() {}
    disconnect() {}
  })
  useUiModeStore().appNav = { order: [], hidden: [], home: '' }
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

async function mountTopbar() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/', component: { template: '<div />' } }, { path: '/:pathMatch(.*)*', component: { template: '<div />' } }],
  })
  await router.push('/')
  await router.isReady()
  wrapper = mount(Topbar, { attachTo: document.body, global: { plugins: [router] } })
  await flushPromises()
  await nextTick()
  return { nav: wrapper.find('nav.nav-tabs').element as HTMLElement, router }
}

async function measure(nav: HTMLElement, width: number, linkWidth = 60) {
  set(nav, 'clientWidth', width)
  for (const a of nav.querySelectorAll<HTMLElement>(':scope > a')) set(a, 'offsetWidth', linkWidth)
  for (const cb of resize) cb()
  await flushPromises()
  await nextTick()
  await flushPromises()
}

it('宽屏无溢出：应用区末渲染 nav-apps-adjust，点击打开 AppNavDialog', async () => {
  useAppsStore().setPlugins(['a', 'b', 'c'].map(app))
  const { nav } = await mountTopbar()
  // 3 * (60 + 2) = 186，宽屏 400 留 40 仍放得下。
  await measure(nav, 400)
  const button = document.querySelector<HTMLElement>('[data-testid="nav-apps-adjust"]')
  expect(button).not.toBeNull()
  expect(document.querySelector<HTMLElement>('.nav-more')!.style.display).toBe('none')
  expect(document.querySelector('[data-testid="app-nav-dialog"]')).toBeNull()
  button!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  await flushPromises()
  expect(document.querySelector('[data-testid="app-nav-dialog"]')).not.toBeNull()
})

it('窄屏有溢出：独立按钮撤掉、调整入口收进「更多」的 nav-more-adjust；只有按钮实际渲染时才预留 40px', async () => {
  useAppsStore().setPlugins(['a', 'b', 'c', 'd', 'e'].map(app))
  const { nav } = await mountTopbar()
  const total = 5 * 62 // 310
  // 宽度只多 20：不留 40 就放不下 → 判溢出，至少收一格，独立按钮不渲染、更多菜单有调整入口。
  await measure(nav, total + 20)
  expect(document.querySelector('[data-testid="nav-apps-adjust"]')).toBeNull()
  expect(nav.querySelectorAll('a:not(.nav-hidden)').length).toBeLessThan(5)
  expect(document.querySelector<HTMLElement>('.nav-more')!.style.display).not.toBe('none')
  document.querySelector<HTMLElement>('[data-testid="nav-more"]')!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  await flushPromises()
  const adjust = document.querySelector<HTMLElement>('[data-testid="nav-more-adjust"]')
  expect(adjust).not.toBeNull()
  adjust!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  await flushPromises()
  expect(document.querySelector('[data-testid="app-nav-dialog"]')).not.toBeNull()
  // 关掉弹框；多 38 仍不够放按钮和分隔线，回到宽屏（多 40）：全部显示，独立按钮回来。
  document.querySelector<HTMLElement>('[data-testid="app-nav-dialog"] .and-acts button')!.click()
  await flushPromises()
  expect(document.querySelector('[data-testid="app-nav-dialog"]')).toBeNull()
  await measure(nav, total + 38)
  expect(document.querySelector('[data-testid="nav-apps-adjust"]')).toBeNull()
  await measure(nav, total + 40)
  expect(nav.querySelectorAll('a.nav-hidden').length).toBe(0)
  expect(document.querySelector('[data-testid="nav-apps-adjust"]')).not.toBeNull()
})

it('首屏直接打开调整顶栏：appsStore 未加载时自动拉 kind=app 并在读完后初始化可用应用', async () => {
  const list = vi.spyOn(pluginsApi, 'list').mockResolvedValue([app('a'), app('b')] as never)
  const store = useAppsStore()
  expect(store.loaded).toBe(false)
  wrapper = mount(AppNavDialog, { attachTo: document.body })
  await flushPromises()
  expect(list).toHaveBeenCalledWith({ kind: 'app' })
  await vi.waitFor(() => expect(document.querySelector('[data-testid="app-nav-row-a"]')).not.toBeNull())
  expect(document.querySelector('[data-testid="app-nav-row-b"]')).not.toBeNull()
  expect(store.loaded).toBe(true)
})

const me = { id: 'u1', nickname: '测试', avatarUrl: '', role: 'user', adminLevel: '' }
/** 登录后的顶栏：应用列表由 served 给，其它入口的读取不在这里测。 */
function signIn(served: { now: never[] }) {
  useAuthStore().user = me
  vi.spyOn(useNotifyStore(), 'refreshUnread').mockResolvedValue(undefined as never)
  vi.spyOn(useActionAttentionStore(), 'refresh').mockResolvedValue(undefined as never)
  vi.spyOn(useDecisionsStore(), 'load').mockResolvedValue(undefined as never)
  vi.spyOn(useWebCapsStore(), 'load').mockResolvedValue(undefined as never)
  return vi.spyOn(pluginsApi, 'list').mockImplementation(async () => served.now)
}
const shownApps = (nav: HTMLElement) => [...nav.querySelectorAll('[data-testid^="nav-app-"]')].map((a) => a.getAttribute('data-testid')!.slice('nav-app-'.length))

it('应用装好后顶栏当场出现入口；没登录时不读；离开页面后不再响应', async () => {
  const served = { now: [] as never[] }
  const list = signIn(served)
  const { nav } = await mountTopbar()
  expect(shownApps(nav)).toEqual([])
  expect(list).toHaveBeenCalledTimes(1)

  served.now = ['a', 'b'].map(app)
  announceAppsChanged()
  await flushPromises()
  expect(shownApps(nav)).toEqual(['a', 'b'])
  expect(list).toHaveBeenCalledTimes(2)

  useAuthStore().user = null
  announceAppsChanged()
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(2)

  useAuthStore().user = me
  wrapper!.unmount()
  wrapper = undefined
  announceAppsChanged()
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(2)
})

it('新应用出现时，已有入口的顺序与用户的顶栏设置都不变', async () => {
  const ui = useUiModeStore()
  const nav0 = { order: ['b', 'a'], hidden: ['c'], home: 'b' }
  ui.appNav = structuredClone(nav0)
  const save = vi.spyOn(ui, 'saveAppNav')
  const served = { now: ['a', 'b', 'c'].map(app) }
  signIn(served)
  const { nav } = await mountTopbar()
  expect(shownApps(nav)).toEqual(['b', 'a'])

  // 服务端把最新安装的排在最前。
  served.now = ['fresh', 'a', 'b', 'c'].map(app)
  announceAppsChanged()
  await flushPromises()
  expect(shownApps(nav)).toEqual(['b', 'a', 'fresh'])
  expect(ui.appNav).toEqual(nav0)
  expect(useAppsStore().homeApp?.name).toBe('b')
  expect(save).not.toHaveBeenCalled()
})

it('设置页更早发出的旧列表在重读途中返回，顶栏最终仍出现新应用，顶栏设置不变', async () => {
  const ui = useUiModeStore()
  const nav0 = { order: ['b', 'a'], hidden: ['c'], home: 'b' }
  ui.appNav = structuredClone(nav0)
  const served = { now: ['a', 'b', 'c'].map(app) }
  const list = signIn(served)
  const { nav } = await mountTopbar()
  const store = useAppsStore()

  const old = served.now
  served.now = ['fresh', 'a', 'b', 'c'].map(app)
  let release!: (v: never[]) => void
  list.mockReturnValueOnce(new Promise<never[]>((go) => { release = go }))
  announceAppsChanged()
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(2)
  // 设置页在安装前发出的读取先回来，把旧列表同步进来。
  store.setPlugins(old)
  release(served.now)
  await flushPromises()

  expect(list).toHaveBeenCalledTimes(3)
  expect(store.plugins?.map((p) => p.name)).toEqual(['fresh', 'a', 'b', 'c'])
  expect(shownApps(nav)).toEqual(['b', 'a', 'fresh'])
  expect(ui.appNav).toEqual(nav0)
})

it('切回标签页时补读一次，错过的新应用也会出现', async () => {
  const served = { now: [] as never[] }
  signIn(served)
  const { nav } = await mountTopbar()
  served.now = [app('a')]
  document.dispatchEvent(new Event('visibilitychange'))
  await flushPromises()
  expect(shownApps(nav)).toEqual(['a'])
})

it('通知发出时连接还没建好，连上后顶栏仍会出现新应用，已有顺序与设置不变', async () => {
  const conns: { onopen?: () => void }[] = []
  vi.stubGlobal('WebSocket', class {
    static OPEN = 1
    readyState = 0
    bufferedAmount = 0
    onopen?: () => void
    constructor() { conns.push(this) }
    send() {}
    close() {}
  })
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 404 })))
  installTestAuth()
  const mock = config.mock
  config.mock = false
  const socket = new KiteSocket()
  try {
    const ui = useUiModeStore()
    const nav0 = { order: ['b', 'a'], hidden: ['c'], home: 'b' }
    ui.appNav = structuredClone(nav0)
    const save = vi.spyOn(ui, 'saveAppNav')
    const served = { now: ['a', 'b', 'c'].map(app) }
    const list = signIn(served)
    const { nav } = await mountTopbar()
    socket.init(getActivePinia()!)
    await vi.waitFor(() => expect(conns).toHaveLength(1))

    // 连接还在建立时应用装好了：那一次通知没有连接可送，网页收不到。
    served.now = ['fresh', 'a', 'b', 'c'].map(app)
    await flushPromises()
    expect(shownApps(nav)).toEqual(['b', 'a'])
    expect(list).toHaveBeenCalledTimes(1)

    conns[0]!.onopen!()
    await flushPromises()
    expect(shownApps(nav)).toEqual(['b', 'a', 'fresh'])
    expect(list).toHaveBeenCalledTimes(2)
    expect(ui.appNav).toEqual(nav0)
    expect(save).not.toHaveBeenCalled()
  } finally {
    socket.disconnect()
    config.mock = mock
  }
})
