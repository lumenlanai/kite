// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { locale, t } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import { installTestAuth } from '../../test/auth.fixture'
import { config } from '../../api/config'
import { pluginsLink } from '../plugins/pluginsLink'
import { pluginMenu } from '../plugins/pluginMenu'
import PluginRunPicker from '../plugins/PluginRunPicker.vue'
import { pluginsApi, PluginUpdateChangedError, type PluginView } from '../../api/plugins'

// 判据 C23（界面）+ C26（网页）+ C27（网页）：设置 · 插件。走真实的 REST 客户端与真实的设置弹框，只在 fetch 这一层换成假服务端
// （夹具照 relay 的线上形态）。几何（位置、高度、两列等宽、无横向滚动）在视觉门 mcp-services-geometry 里量，jsdom 下恒为 0。
type Json = Record<string, unknown>
type Req = { method: string; path: string; body: Json; auth: string }
const lt = (zh: string, en = zh) => ({ zh, en })
const base = (over: Json): Json => ({
  installId: 'x', kind: 'package', name: 'x', displayName: lt('x'), description: lt(''), category: 'other', version: '1.0.0', source: 'official', scope: 'user', state: 'active',
  runOn: { kind: 'remote' }, credentialState: 'none', permissions: { tools: [], hosts: [], runOptions: [] }, cards: [], editable: true, ...over,
})
const listing = (name: string, zh: string, over: Json = {}): Json => ({ name, displayName: lt(zh), description: lt(`${zh}的说明`), category: 'ops', version: '1.0.0', source: 'official', ...over })

let store: Json[]
let reqs: Req[]
let iconN: number
/** 第三方地址上现在的新版本；确认哈希按版本给。 */
let nextVersion = ''
/** 别处正在更新的那一项：再提交一次会被退回，检查更新照样列出那个新版本。 */
let underWay = ''
/** 按路径挂起的响应：取详情时先回的旧请求不覆盖后选中的项。 */
const held: Record<string, (() => void)[]> = {}
let holdPath = ''
/** 接下来几次目录请求读不到。 */
let downs = 0
/** 让一个元素进入视口。 */
let watching: { el: Element; cb: (es: { isIntersecting: boolean }[]) => void }[] = []
const see = async (el: Element) => { for (const x of watching.filter((o) => o.el === el)) x.cb([{ isIntersecting: true }]); await wait() }

const reply = (status: number, data: unknown = {}, type = 'application/json') => ({
  ok: status < 400, status, headers: { get: (k: string) => (k.toLowerCase() === 'content-type' ? type : null) }, json: async () => JSON.parse(JSON.stringify(data)) as unknown, text: async () => JSON.stringify(data), blob: async () => new Blob(['<svg/>']),
}) as unknown as Response

const catalogPage = (kind: string, cursor: string, q: string): Json => {
  if (q) return { items: [listing('alpha', '甲云', { installId: 'ad_a', iconSha256: 'sha-a' })] }
  if (kind === 'app') return { items: [listing('ops', '运维', { installId: 'ad_ops', app: true, category: 'ops' })] }
  if (!cursor) return { items: [listing('alpha', '甲云', { installId: 'ad_a', iconSha256: 'sha-a' }), listing('beta', '乙发信'), listing('delta', '丁产品', { category: 'product' }), listing('eps', '戊办公', { category: 'other' })], nextCursor: 'c-2' }
  return { items: [listing('gamma', '丙云', { iconSha256: 'sha-404' })] }
}
const preview = (name: string): Json => ({
  inspectId: `in-${name}`, listing: listing(name, '乙发信'), signed: true, sha256: 'x', previewHash: `h-${name}`,
  permissions: { tools: [], hosts: ['api.example.test'], runOptions: [] },
})

async function fake(url: string, init?: RequestInit): Promise<Response> {
  const path = url.replace(/^\/api/, '')
  const method = init?.method ?? 'GET'
  const body = init?.body ? (JSON.parse(init.body as string) as Json) : {}
  const auth = (init?.headers as Record<string, string> | undefined)?.Authorization ?? ''
  reqs.push({ method, path, body, auth })
  const [p, qs = ''] = path.split('?')
  const q = new URLSearchParams(qs)
  if (method === 'GET' && p === '/plugins') {
    const all = store.map((x) => (x.kind === 'custom_guide' ? { ...x, custom: { ...(x.custom as Json), body: '' } } : x))
    const kind = q.get('kind')
    const out = !kind ? all
      : kind === 'app' ? all.filter((x) => x.kind === 'package' && x.app)
      : kind === 'plugin' ? all.filter((x) => x.kind !== 'package' || !x.app)
      : kind === 'package' ? all.filter((x) => x.kind === 'package')
      : all.filter((x) => x.kind === kind)
    return reply(200, out)
  }
  if (p === '/plugins/catalog' && downs && downs--) return reply(503, { code: 'plugin_unavailable' })
  if (method === 'GET' && p === '/plugins/catalog') return reply(200, catalogPage(q.get('kind') ?? '', q.get('cursor') ?? '', q.get('q') ?? ''))
  if (method === 'GET' && p.startsWith('/plugins/icons/')) return p.endsWith('sha-404') ? reply(404, {}) : reply(200, {}, 'image/svg+xml')
  if (method === 'GET' && /^\/plugins\/[^/:]+$/.test(p)) {
    if (p === holdPath) await new Promise<void>((go) => (held[p] ??= []).push(go))
    const hit = store.find((x) => `/plugins/${x.installId}` === p)
    return hit ? reply(200, hit) : reply(404, { code: 'not_found' })
  }
  if (method === 'POST' && p === '/plugins/inspect') {
    const u = String(body.url ?? '')
    if (u.includes('10.0.0.5')) return reply(500, { code: 'mcp_upstream_denied', field: 'url', reason: 'private' })
    if (u.includes('plain')) return reply(500, { code: 'mcp_upstream_denied', field: 'url', reason: 'plaintext' })
    return reply(200, preview(String(body.name ?? 'beta')))
  }
  const pol = /^\/ops\/connections\/([^/]+)\/policy$/.exec(p)
  if (method === 'PATCH' && pol) {
    if (p === holdPath) await new Promise<void>((go) => (held[p] ??= []).push(go))
    const asked = body.policy as Json
    if (asked.unrated === 'off') return reply(503, { code: 'internal' })
    store.find((x) => x.serviceId === pol[1])!.policy = asked
    return reply(200, {})
  }
  const st = /^\/plugins\/([^/:]+):set-state$/.exec(p)
  if (method === 'POST' && st) {
    const hit = store.find((x) => x.installId === st[1])!
    hit.state = body.state
    return reply(200, hit)
  }
  const cu = /^\/plugins\/([^/:]+):check-update$/.exec(p)
  if (method === 'POST' && cu) return reply(200, { ...store.find((x) => x.installId === cu[1]), availableVersion: nextVersion, availablePreviewHash: `h-${nextVersion}` })
  const up = /^\/plugins\/([^/:]+):upgrade$/.exec(p)
  if (method === 'POST' && up) {
    if (up[1] === underWay) {
      Object.assign(store.find((x) => x.installId === up[1])!, { upgrading: true })
      return reply(409, { code: 'plugin_preview_stale', retryable: false })
    }
    if (body.previewHash !== `h-${nextVersion}`) return reply(409, { code: 'plugin_preview_stale' })
    // 提交后先交回原来的版本，新版本准备好才换过去。
    const hit = store.find((x) => x.installId === up[1])!
    if (hit.installId === 'ad_w') return reply(200, { status: 'upgraded', plugin: { ...hit, code: undefined, upgrading: true } })
    const before = { ...hit }
    Object.assign(hit, { version: nextVersion, availableVersion: undefined })
    return reply(200, { status: 'upgraded', plugin: { ...before, upgrading: true } })
  }
  if (method === 'POST' && p === '/plugins') {
    const added = base({ installId: 'ad_beta', name: 'beta', displayName: lt('乙发信') })
    store.push(added)
    return reply(200, { status: 'installed', plugin: added })
  }
  const del = /^\/plugins\/([^/:]+)$/.exec(p)
  if (method === 'DELETE' && del) { store = store.filter((x) => x.installId !== del[1]); return reply(200, {}) }
  return reply(200, {})
}

const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const $$ = (sel: string) => [...document.querySelectorAll<HTMLElement>(sel)]
const tid = (id: string) => `[data-testid="${id}"]`
const wait = async (ms = 0) => { await new Promise((r) => setTimeout(r, ms)); await flushPromises() }
const click = async (sel: string) => { const el = $(sel); expect(el, sel).not.toBeNull(); el!.dispatchEvent(new MouseEvent('click', { bubbles: true })); await wait() }
async function type(sel: string, text: string) {
  const el = $<HTMLInputElement | HTMLTextAreaElement>(sel)!
  el.value = text
  el.dispatchEvent(new Event('input', { bubbles: true }))
  await wait(300)
}
const pane = () => $('[data-testid="settings-plugins"]')!
const modals = () => document.querySelectorAll('[aria-modal="true"]').length
const catalogReqs = () => reqs.filter((r) => r.path.startsWith('/plugins/catalog')).map((r) => r.path.replace('/plugins/catalog', ''))
const tabs = () => $$(`${tid('plugins-tabs')} [role="tab"]`)
const clickTab = async (i: number) => { tabs()[i]!.dispatchEvent(new MouseEvent('click', { bubbles: true })); await wait() }
const selectedTab = () => tabs().find((x) => x.getAttribute('aria-selected') === 'true')?.textContent?.trim() ?? ''
const groupIds = () => $$('[data-testid^="plugins-group-"]').map((x) => x.getAttribute('data-testid'))
const rows = (group: string) => $$(`${tid(`plugins-group-${group}`)} [data-testid^="plugins-row-"]`).filter((x) => !/^plugins-row-(more|open)-/.test(x.getAttribute('data-testid')!)).map((x) => x.getAttribute('data-testid')!.replace('plugins-row-', ''))
const INTERNAL = /__|MCP|Skill|mcp_|ad_|skill_|svc_/
const toasts = () => useToasts().items.value.map((x) => x.message)

let w: VueWrapper
let mockWas: boolean
beforeEach(() => {
  mockWas = config.mock
  config.mock = false // 走真实的 REST 客户端，不用开发示例数据
  locale.value = 'zh'
  installTestAuth('tok')
  setActivePinia(createPinia())
  reqs = []
  iconN = 0
  holdPath = ''
  downs = 0
  watching = []
  underWay = ''
  for (const k of Object.keys(held)) delete held[k]
  for (const x of useToasts().items.value) dismissToast(x.id)
  store = [
    base({ installId: 'ad_a', name: 'alpha', displayName: lt('甲云', 'Cloud A'), category: 'ops', serviceId: 'svc_a', iconSha256: 'sha-a', permissions: { tools: [], hosts: [], runOptions: [] } }),
    base({ installId: 'ad_ops', name: 'ops', displayName: lt('运维', 'Ops'), category: 'ops', source: 'builtin', app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/ops' } }),
    base({ installId: 'ad_nb', name: 'nb', displayName: lt('丁登录', 'Login D'), category: 'product', credentialState: 'expired' }),
    base({
      installId: 'svc_mine', kind: 'custom_tools', name: 'mine', displayName: lt('我的服务', 'My service'), source: 'custom', serviceId: 'svc_mine', category: 'other',
      custom: { endpointHost: 'api.example.test', authKind: 'token', audience: { scope: 'user' }, when: '', body: '', toolRefs: [] }, credentialState: 'ready',
    }),
    base({ installId: 'sk_g', kind: 'custom_guide', name: 'g1', displayName: lt('发版说明'), source: 'custom', custom: { endpointHost: '', authKind: 'none', audience: { scope: 'user' }, when: '发版前', body: '先跑检查', toolRefs: [] } }),
    base({ installId: 'sk_h', kind: 'custom_guide', name: 'g2', displayName: lt('值班说明'), source: 'custom', custom: { endpointHost: '', authKind: 'none', audience: { scope: 'user' }, when: '值班时', body: '先看告警', toolRefs: [] } }),
    base({ installId: 'sk_ro', kind: 'custom_guide', name: 'g3', displayName: lt('别人写的说明'), source: 'custom', editable: false, custom: { endpointHost: '', authKind: 'none', audience: { scope: 'team', name: '平台组' }, when: '任何时候', body: '只读', toolRefs: [] } }),
  ]
  vi.stubGlobal('fetch', vi.fn(fake))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('IntersectionObserver', class {
    constructor(private cb: (es: { isIntersecting: boolean }[]) => void) {}
    observe(el: Element) { watching.push({ el, cb: this.cb }) }
    unobserve(el: Element) { watching = watching.filter((x) => x.el !== el || x.cb !== this.cb) }
    disconnect() { watching = watching.filter((x) => x.cb !== this.cb) }
  })
  URL.createObjectURL = vi.fn(() => `blob:icon-${++iconN}`)
  URL.revokeObjectURL = vi.fn()
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  Element.prototype.scrollIntoView = () => {}
  HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) { this.setAttribute('open', '') } // jsdom 没有
})
afterEach(() => {
  config.mock = mockWas
  w?.unmount()
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

it('设置 · 插件：入口、两个页签、目录请求、图标、从地址安装、已下载分节、流程不叠弹框、卸载、自建说明与只读项', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  const router = createRouter({ history: createMemoryHistory(), routes: ['/', '/apps/ops', '/trust'].map((path) => ({ path, component: { template: '<div />' } })) })
  await router.push('/')
  const pinia = createPinia()
  setActivePinia(pinia)
  const ui = useSettingsUiStore()
  ui.openAt('plugins')
  store.push(base({ installId: 'ad_soon', name: 'soon', displayName: lt('日程助手', 'Calendar helper'), credentialState: 'ready', permissions: { tools: [], hosts: [], runOptions: [], connectSite: lt('云帆', 'Sailboard'), connect: [{ id: 'login', kind: 'oauth', label: lt('授权', 'Sign in'), recipients: [], scopes: [] }] }, connection: { status: 'expiring', methodId: 'login', account: 'lin' } }))
  w = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await wait(50)
  await vi.waitFor(() => expect($(tid('plugins-ready'))).not.toBeNull())

  // ── 入口：设置导航「应用」在「插件」前；链接一律是「当前页 + ?settings=plugins + 参数」 ──
  expect($$('.sd-nav [data-testid^="settings-tab-"]').slice(0, 2).map((x) => x.getAttribute('data-tab'))).toEqual(['apps', 'plugins'])
  expect(pluginsLink({ plugin: 'x' })).toEqual({ path: '/', query: { settings: 'plugins', plugin: 'x' } })
  const baseline = modals() // 设置弹框自己那一层
  expect(baseline).toBeGreaterThan(0)

  // ── 两个页签：插件默认「已下载」，首屏只拉 /plugins?kind=plugin；切到「全部」才拉目录（带 kind） ──
  expect(tabs().map((x) => x.textContent!.replace(/\s/g, ''))).toEqual(['全部', '已下载2'])
  expect(selectedTab().replace(/\s|\d/g, '')).toBe('已下载')
  expect(reqs.filter((r) => r.method === 'GET' && r.path.startsWith('/plugins?')).map((r) => r.path)).toEqual(['/plugins?kind=plugin'])
  expect(catalogReqs()).toEqual([])
  await clickTab(0)
  await vi.waitFor(() => expect(catalogReqs()).toEqual(['?kind=plugin']))
  expect(['ops', 'product', 'other'].map((k) => !!$(tid(`plugins-cat-${k}`)))).toEqual([true, true, true])
  const FIND_STATE = /^plugins-find-(url|results|failed|loading|more)$/
const findItems = (root: string) => $$(`${root} [data-testid^="plugins-find-"]`).map((x) => x.getAttribute('data-testid')!).filter((x) => !FIND_STATE.test(x) && !x.startsWith('plugins-find-add-')).map((x) => x.replace('plugins-find-', ''))
const opsItems = () => findItems(tid('plugins-column'))
  expect(opsItems()).toEqual(['alpha', 'beta', 'delta', 'eps'])

  // ── C26 图标：A 带 iconSha256 → img（blob: 地址，取图带 Authorization）；B 不带 → 首字；对 A 的 img 派发 error → 首字 ──
  const tileOf = (name: string) => $(`${tid(`plugins-find-${name}`)} .ptl`)!
  const iconReq = (sha: string) => reqs.filter((r) => r.path === `/plugins/icons/${sha}?catalog=1`)
  const box = () => [tileOf('alpha').className, tileOf('alpha').getAttribute('style')]
  const unseen = box()
  expect(reqs.filter((r) => r.path.startsWith('/plugins/icons/'))).toEqual([]) // 没滚到看得见就不取
  await see(tileOf('alpha'))
  expect(reqs.filter((r) => r.path.startsWith('/plugins/icons/')).map((r) => r.path)).toEqual(['/plugins/icons/sha-a?catalog=1'])
  await vi.waitFor(() => expect(tileOf('alpha').querySelector('img.ptl-i')).not.toBeNull())
  expect(tileOf('alpha').querySelector('img.ptl-i')!.getAttribute('src')).toMatch(/^blob:icon-\d+$/)
  expect(box()).toEqual(unseen)
  expect(iconReq('sha-a').map((r) => r.auth)).toEqual(['Bearer tok'])
  expect(tileOf('beta').querySelector('img')).toBeNull()
  expect(tileOf('beta').textContent!.trim()).toBe('乙')

  // ── CR-24：滚到底带上一页的 nextCursor，已显示的项不变；第二页里取图回 404 的显示首字 ──
  await see($('.pvo-sentinel')!)
  expect(catalogReqs()).toContain('?cursor=c-2&kind=plugin')
  expect(opsItems()).toEqual(['alpha', 'beta', 'delta', 'eps', 'gamma'])
  await see(tileOf('gamma'))
  await vi.waitFor(() => expect(iconReq('sha-404').length).toBe(1))
  await wait()
  expect(tileOf('gamma').querySelector('img')).toBeNull()
  expect(tileOf('gamma').textContent!.trim()).toBe('丙')
  const imgA = tileOf('alpha').querySelector('img.ptl-i')!
  imgA.dispatchEvent(new Event('error'))
  await wait()
  expect(tileOf('alpha').querySelector('img')).toBeNull()
  expect(tileOf('alpha').textContent!.trim()).toBe('甲')

  // 第一页没读到：点「重试」恰好再发一次，只有这一次带 refresh
  const beforeFail = catalogReqs().length
  downs = 1
  await click(tid('plugins-cat-ops'))
  await click(`${tid('plugins-find-failed')} button`)
  expect(catalogReqs().slice(beforeFail)).toEqual(['?category=ops&kind=plugin', '?category=ops&kind=plugin&refresh=true'])
  await click(tid('plugins-cat-all'))

  // 目录条目带 installId 的显示「已下载」，点它进该项详情；面包屑「插件」回到进来前的页签
  expect($(`${tid('plugins-find-alpha')} .pvo-mark`)!.textContent).toContain('已下载')
  await click(tid('plugins-find-alpha'))
  expect($(tid('plugin-detail'))!.getAttribute('data-kind')).toBe('package')
  expect(modals()).toBe(baseline)
  await click(tid('plugins-crumb-root'))
  expect(selectedTab()).toBe('全部')

  // 点第二页之外一项的「安装」：inspect 带它的 name / version；进安装确认，设置之外不叠弹框；「‹ 返回」回列表页
  expect($(tid('plugins-find-add-beta'))!.textContent).toBe('安装')
  await click(tid('plugins-find-add-beta'))
  expect(reqs.filter((r) => r.path === '/plugins/inspect').map((r) => r.body)).toEqual([{ name: 'beta', version: '1.0.0' }])
  expect($(tid('plugin-add-confirm'))).not.toBeNull()
  expect($(tid('plugin-confirm-hosts'))!.textContent).toContain('api.example.test')
  expect(modals()).toBe(baseline)
  await click(tid('plugin-back'))
  expect($(tid('plugins-overview'))).not.toBeNull()

  // ── 搜索：输入后只发一次带同一个 q 的请求、结果不分节；切到「已下载」搜索词还在、只剩本地命中的项、不发目录请求 ──
  const before = catalogReqs().length
  await type(tid('plugins-search'), '甲云')
  expect(catalogReqs().slice(before)).toEqual([`?${new URLSearchParams({ q: '甲云', kind: 'plugin' })}`])
  expect([!!$(tid('plugins-find-results')), findItems(tid('plugins-column'))]).toEqual([true, ['alpha']])
  const afterSearch = catalogReqs().length
  await clickTab(1)
  expect([selectedTab().replace(/\s|\d/g, ''), $<HTMLInputElement>(tid('plugins-search'))!.value]).toEqual(['已下载', '甲云'])
  expect(groupIds()).toEqual(['plugins-group-package'])
  expect(rows('package')).toEqual(['ad_a'])
  expect(catalogReqs().length).toBe(afterSearch)
  await see($(`${tid('plugins-row-ad_a')} .ptl`)!)
  expect(reqs.filter((r) => r.path.includes('sha-a')).length).toBe(1) // 同一个摘要在「全部」与「已下载」各出现一次，取图只发 1 次

  // ── C27：搜索框填 http:// 的内网地址：不发目录请求，只出「从这个地址安装」；读取被挡按原因说话，版面子节点数不变 ──
  await type(tid('plugins-search'), '')
  await clickTab(0)
  const beforeUrl = catalogReqs().length
  await type(tid('plugins-search'), 'http://10.0.0.5/plugin/release.json')
  expect(catalogReqs().length).toBe(beforeUrl)
  expect([!!$(tid('plugins-find-url')), findItems(tid('plugins-column')).length]).toEqual([true, 0])
  await click(`${tid('plugins-find-url')} button`)
  expect(reqs.filter((r) => r.path === '/plugins/inspect').at(-1)!.body).toEqual({ url: 'http://10.0.0.5/plugin/release.json' })
  expect($(tid('plugin-add-url'))).not.toBeNull()
  const nodes = () => $$(`${tid('plugin-add')} *`).length
  const shape = nodes()
  expect(document.body.textContent).toContain(t('plugins.add.url.private'))
  expect(nodes()).toBe(shape)
  // 回 reason:"plaintext"：显示 plugins.add.url.plain 的原文
  await click(tid('plugin-back'))
  await type(tid('plugins-search'), '')
  await type(tid('plugins-search'), 'http://plain.example.test/release.json')
  await click(`${tid('plugins-find-url')} button`)
  expect(document.body.textContent).toContain(t('plugins.add.url.plain'))
  expect(document.body.textContent).not.toContain(t('plugins.add.url.private'))
  await click(tid('plugin-back'))
  await type(tid('plugins-search'), '')

  // ── 「已下载」：需要你处理的单列最上一节且不再出现在形态节里；插件页只列插件与自建项，不含应用 ──
  await clickTab(1)
  expect(groupIds()).toEqual(['plugins-group-need', 'plugins-group-package', 'plugins-group-custom_tools', 'plugins-group-custom_guide'])
  expect([rows('need'), rows('package'), rows('custom_tools'), rows('custom_guide')]).toEqual([['ad_nb', 'ad_soon'], ['ad_a'], ['svc_mine'], ['sk_g', 'sk_h', 'sk_ro']])
  expect(tabs()[1]!.textContent!.replace(/\s/g, '')).toBe('已下载2')
  expect(pane().textContent).not.toMatch(INTERNAL)
  await click(tid('plugins-row-ad_soon'))
  expect($(tid('plugin-primary'))!.textContent).toBe('重新连接')
  await click(tid('plugins-crumb-root'))
  expect(selectedTab().replace(/\s|\d/g, '')).toBe('已下载')

  // 「⋮」停用一项：它仍在原节、原位置（节在读取时定下）；提示渲染在浮层容器里，各节子节点数与顺序不变
  const shapeOf = () => $$('[data-testid^="plugins-group-"]').map((g) => `${g.getAttribute('data-testid')}:${[...g.querySelectorAll('[data-testid^="plugins-row-"]')].map((x) => x.getAttribute('data-testid')).join(',')}:${g.children.length}`)
  const listBefore = shapeOf()
  await click(tid('plugins-row-more-ad_a'))
  await click(tid('plugin-disable'))
  expect(reqs.filter((r) => r.path === '/plugins/ad_a:set-state').map((r) => r.body)).toEqual([{ state: 'disabled' }])
  expect(shapeOf()).toEqual(listBefore)
  expect(toasts()).toEqual(['已停用「甲云」'])
  expect($(tid('plugins-row-ad_a'))!.textContent).toContain('已停用')

  // 自建服务 / 说明的图形不走取图：自建服务仍是 plug-own.svg 图形
  expect([!!$(`${tid('plugins-row-svc_mine')} .ptl-g`), !!$(`${tid('plugins-row-svc_mine')} .ptl img`), !!$(`${tid('plugins-row-svc_mine')} .ptl-l`)]).toEqual([true, false, false])
  expect(reqs.filter((r) => r.path.startsWith('/plugins/icons/')).map((r) => r.path).sort()).toEqual(['/plugins/icons/sha-404?catalog=1', '/plugins/icons/sha-a?catalog=1'])

  // ── CR-19：editable=false 的项，列表项「⋮」与详情「⋮」里都没有启停、编辑与删除 ──
  expect($(tid('plugins-row-more-sk_ro'))).toBeNull()
  await click(tid('plugins-row-sk_ro'))
  expect($(tid('plugin-more'))).toBeNull()
  expect($(tid('guide-edit'))).toBeNull()
  await click(tid('plugins-crumb-root'))

  // ── 流程在设置内容区换视图：「添加插件 ▾ → 接入我自己的服务」，可见 aria-modal 等于基准；主操作在设置弹框底栏；「‹ 返回」回到进来前的页签 ──
  await click(tid('plugins-add'))
  await click(tid('plugins-add-service'))
  expect($(tid('plugin-service-form'))!.getAttribute('data-mode')).toBe('add')
  expect(modals()).toBe(baseline)
  expect($('.sd-dialog')!.contains($(tid('plugin-check')))).toBe(true)
  expect($$('.sd-dialog button').some((b) => b.textContent!.trim() === '关闭')).toBe(true)
  expect(pane().textContent).not.toMatch(INTERNAL)
  await click(tid('plugin-back'))
  expect(selectedTab().replace(/\s|\d/g, '')).toBe('已下载')

  // ── 深链：?plugin=<serviceId> 先按 installId 再按 serviceId 找；&focus=egress 打开自建服务的编辑；读一次就从地址栏抹掉 ──
  await router.push('/?settings=plugins&plugin=svc_a')
  await wait()
  expect($(tid('plugin-detail'))!.getAttribute('data-kind')).toBe('package')
  expect(router.currentRoute.value.query).toEqual({ settings: 'plugins' })
  // 运维类插件详情有「去运维页」，导航到 /ops?service=<serviceId>；非运维类没有这一行
  expect($(tid('plugin-ops-row'))).not.toBeNull()
  await click(tid('plugin-go-ops'))
  expect(router.currentRoute.value.fullPath).toBe('/apps/ops?service=svc_a')
  await router.push('/?settings=plugins&plugin=svc_mine&focus=egress')
  ui.openAt('plugins')
  await wait()
  expect($(tid('plugin-service-form'))!.getAttribute('data-mode')).toBe('edit')
  expect(router.currentRoute.value.query).toEqual({ settings: 'plugins' })
  await click(tid('plugin-back')) // 从详情进的编辑，返回回到这一项的详情
  expect($(tid('plugin-detail'))!.getAttribute('data-kind')).toBe('custom_tools')
  expect($(tid('plugin-ops-row'))).toBeNull()
  await click(tid('plugins-crumb-root'))

  // ── CR-26 自建说明：选中时按 id 取详情，先回的旧请求不覆盖后选中的项；取到正文前「保存」不可点；25 000 字节英文可保存，超过 64 KiB 字节提示过长 ──
  holdPath = '/plugins/sk_g'
  await click(tid('plugins-row-sk_g'))
  await click(tid('plugins-crumb-root'))
  await click(tid('plugins-row-sk_h'))
  expect($(tid('guide-body'))!.textContent).toContain('先看告警')
  held['/plugins/sk_g']!.splice(0).forEach((go) => go()) // 旧请求现在才回
  await wait()
  expect($(tid('guide-body'))!.textContent).toContain('先看告警')
  expect($(tid('guide-body'))!.textContent).not.toContain('先跑检查')
  await click(tid('plugins-crumb-root'))
  await click(tid('plugins-row-sk_g'))
  await click(tid('guide-edit'))
  expect($<HTMLButtonElement>(tid('guide-save'))!.disabled).toBe(true)
  held['/plugins/sk_g']!.splice(0).forEach((go) => go())
  holdPath = ''
  await wait()
  expect($<HTMLButtonElement>(tid('guide-save'))!.disabled).toBe(false)
  expect($<HTMLTextAreaElement>(tid('guide-field-body'))!.value).toBe('先跑检查')
  await type(tid('guide-field-body'), '汉'.repeat(21846)) // 65 538 字节
  await click(tid('guide-save'))
  expect(reqs.filter((r) => r.method === 'PATCH')).toEqual([])
  expect(pane().textContent).toContain(t('plugins.guideForm.err.tooLong'))
  await type(tid('guide-field-body'), 'a'.repeat(25000))
  await click(tid('guide-save'))
  const patch = reqs.filter((r) => r.method === 'PATCH')
  expect(patch.length).toBe(1)
  expect(String(patch[0]!.body.body).length).toBe(25000)
  expect(toasts()).toEqual(['已保存'])

  // ── 详情「⋮ → 卸载」：设置内容区换确认视图，设置弹框底栏唯一主按钮为危险样式；确认后回到列表页「已下载」、少一项 ──
  await click(tid('plugins-crumb-root')) // 保存后停在这份说明的详情，先回列表
  await click(tid('plugins-row-ad_nb'))
  await click(tid('plugin-more'))
  await click(tid('plugin-uninstall'))
  expect($(tid('plugin-confirm'))).not.toBeNull()
  expect(modals()).toBe(baseline)
  const go = $(tid('plugin-confirm-go'))!
  expect(go.classList.contains('danger')).toBe(true)
  expect($$(`${tid('settings-foot-actions')} .primary, ${tid('settings-foot-actions')} .danger`).length).toBe(1)
  await click(tid('plugin-confirm-go'))
  expect(reqs.filter((r) => r.method === 'DELETE').map((r) => r.path)).toEqual(['/plugins/ad_nb'])
  expect(selectedTab().replace(/\s|\d/g, '')).toBe('已下载')
  expect(rows('need')).toEqual(['ad_soon'])
  expect(rows('package')).toEqual(['ad_a'])

  // 英文文案：插件页里不留中文（专名除外）
  locale.value = 'en'
  await wait()
  expect(pane().textContent!.replace(/甲云|我的服务|发版说明|值班说明|别人写的说明|平台组|发版前|值班时|任何时候/g, '')).not.toMatch(/[一-鿿]/)

  // ── 装好提示：写清新开的对话就能用（上面已切到英文，这里看英文那句） ──
  for (const x of useToasts().items.value) dismissToast(x.id) // 上一步卸载的提示还在，先收掉
  await clickTab(0)
  await click(tid('plugins-find-add-beta'))
  await click(tid('plugin-install'))
  await vi.waitFor(() => expect(toasts()).toEqual(['Installed 乙发信. New conversations can use it.']))
  for (const x of useToasts().items.value) dismissToast(x.id)
  await click(tid('plugins-crumb-root'))
  // 装上后「全部」立刻是「已下载」，目录不用重取；在别处卸载、又在别处装上，回到页面也对得上。
  const betaMark = () => [$(`${tid('plugins-find-beta')} .pvo-mark`)?.textContent, !!$(tid('plugins-find-add-beta'))]
  expect(betaMark()).toEqual(['Installed', false])
  const beta = store.find((x) => x.installId === 'ad_beta')!
  for (const [elsewhere, want] of [[store.filter((x) => x !== beta), [undefined, true]], [[...store], ['Installed', false]]] as const) {
    store = elsewhere as Json[]
    window.dispatchEvent(new Event('focus'))
    await wait()
    expect(betaMark()).toEqual(want)
  }
  await clickTab(1)

  // 更新：官方与第三方都先检查一次更新拿确认哈希，再带着它提交；新版本在这之间又换了，就不提交，带回最新内容。
  for (const [id, source] of [['ad_t', 'third_party'], ['ad_o', 'official']] as const) {
    const old = base({ installId: id, name: id, source, availableVersion: '1.1.0' })
    store.push({ ...old })
    nextVersion = '1.1.0'
    reqs = []
    const upgraded = await pluginsApi.upgrade({ ...old } as unknown as PluginView)
    expect(reqs.map((r) => `${r.method} ${r.path}`)).toEqual([`POST /plugins/${id}:check-update`, `POST /plugins/${id}:upgrade`, `GET /plugins/${id}`])
    expect(reqs[1]!.body).toEqual({ version: '1.1.0', previewHash: 'h-1.1.0' })
    expect(upgraded.version).toBe('1.1.0')
    nextVersion = '1.2.0'
    reqs = []
    const changed = await pluginsApi.upgrade(old as unknown as PluginView).catch((e: unknown) => e)
    expect(changed).toBeInstanceOf(PluginUpdateChangedError)
    expect((changed as PluginUpdateChangedError).plugin.availableVersion).toBe('1.2.0')
    expect((await pluginsApi.checkUpdate(old as unknown as PluginView)).availableVersion).toBe('1.2.0')
    expect(reqs.map((r) => `${r.method} ${r.path}`)).toEqual([`POST /plugins/${id}:check-update`, `POST /plugins/${id}:check-update`])
  }

  // 等着连接时更新没办成：更新期间没有码，码一回来就说没成，不一直等。
  const waiting = base({ installId: 'ad_w', name: 'w', state: 'installing', code: 'mcp_binding_required', availableVersion: '1.2.0' })
  store.push(waiting)
  await expect(pluginsApi.upgrade({ ...waiting } as unknown as PluginView)).rejects.toMatchObject({ code: 'mcp_binding_required' })

  // 「更多」菜单：等着连接账号又有新版本，能更新、不能停用；连好在用的能停用，更新已在提示条上，不重复。
  const menu = (over: Json) => pluginMenu(base({ availableVersion: '1.1.0', ...over }) as unknown as PluginView, () => {}).map((x) => x.testid)
  expect(menu({ state: 'installing', credentialState: 'needs_binding', connection: { status: 'not_connected' } })).toEqual(['plugin-upgrade', 'plugin-records', 'plugin-uninstall'])
  expect(menu({})).toEqual(['plugin-records', 'plugin-disable', 'plugin-uninstall'])
  // 停用的也能更新：详情里启用在提示条上，菜单给更新；没有新版本时照旧是检查更新。
  expect(menu({ state: 'disabled' })).toEqual(['plugin-upgrade', 'plugin-records', 'plugin-uninstall'])
  expect(menu({ state: 'disabled', availableVersion: undefined })).toEqual(['plugin-checkUpdate', 'plugin-records', 'plugin-uninstall'])
}, 20_000) // 一整条走完入口、安装、卸载、升级的长流程，默认 5 秒在负载下不够

it('安装并连接账号：点下去当场开窗，装好才换成授权页；装失败关窗；取消带这一次的编号；登记应用换掉在用的要再点一次', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  const site = { connectSite: lt('云帆账号', 'Sailboard account') }
  const oauth = { id: 'login', kind: 'oauth', label: lt('授权'), recipients: [{ kind: 'kite_signs', hosts: ['api.example.test'] }], scopes: [] }
  const perms = (m: Json) => ({ tools: [], hosts: [], runOptions: [], ...site, connect: [m] })
  const view = (m: Json, connection: Json) => base({ installId: 'ad_beta', name: 'beta', displayName: lt('乙看板'), credentialState: 'needs_binding', permissions: perms(m), connection })
  const URL_AUTH = 'https://auth.example.test/authorize?state=s1'
  let installOk = false
  let handed = true
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const p = url.replace(/^\/api/, '')
    const put = (x: Json) => { store = [...store.filter((y) => y.installId !== 'ad_beta'), x]; return x }
    if (p === '/plugins/inspect') {
      const pv = preview('beta')
      const m = handed ? { ...oauth, recipients: [{ kind: 'plugin_per_call', hosts: ['api.example.test'] }] } : oauth
      return reply(200, { ...pv, listing: { ...(pv.listing as Json), source: 'third_party' }, permissions: { ...perms(m), runOptions: handed ? ['machine'] : [] } })
    }
    const real = await fake(url, init)
    if (p === '/plugins' && init?.method === 'POST') { if (!installOk) return reply(500, { code: 'x' }); return reply(200, { status: 'installed', plugin: put(view(oauth, { status: 'not_connected' })) }) }
    if (p.endsWith('/connection/start')) return reply(200, { authorizeUrl: URL_AUTH, plugin: put(view(oauth, { status: 'authorizing', methodId: 'login', flowId: 'fl_7' })) })
    if (p.endsWith('/connection/cancel')) return reply(200, put(view({ ...oauth, app: { ready: false, canManage: true } }, { status: 'not_connected', lastOutcome: 'canceled' })))
    if (p.endsWith('/connection/app')) return (JSON.parse(init!.body as string) as Json).confirm ? reply(200, put(view(oauth, { status: 'not_connected' }))) : reply(409, { code: 'connect_app_in_use', affected: 3 })
    return real
  }))
  const windows: { closed: boolean; at: string; postsBefore: number }[] = []
  vi.stubGlobal('open', vi.fn(() => {
    const rec = { closed: false, at: '', postsBefore: reqs.filter((r) => r.method === 'POST' && r.path === '/plugins').length }
    windows.push(rec)
    return { document: { title: '', body: {} }, opener: window, close: () => { rec.closed = true }, location: { replace: (u: string) => { rec.at = u } } }
  }))
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  w = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await vi.waitFor(() => expect($(tid('plugins-ready'))).not.toBeNull())
  await clickTab(0)
  await vi.waitFor(() => expect($(tid('plugins-find-add-beta'))).not.toBeNull())
  // 第三方插件拿不拿得到你填的内容、在哪里运行，照它自己的声明说。
  await click(tid('plugins-find-add-beta'))
  expect($(tid('plugin-add-confirm'))!.textContent).toContain('它会在你选的电脑上运行，能读到你给它的凭据。')
  await click(tid('plugin-back'))
  handed = false
  await click(tid('plugins-find-add-beta'))
  expect($(tid('plugin-add-confirm'))!.textContent).toContain('它会在云端运行，接触不到你的密钥。')
  // 清单里没写能做什么、会访问哪里的，不留空的两行
  expect([$(tid('plugin-confirm-abilities')), $(tid('plugin-confirm-hosts'))]).toEqual([null, null])
  // 对方名称自己就以「账号」结尾：标题里不重复。
  const connectTitle = () => $$(`${tid('plugin-add-confirm')} .wb-sec`).map((x) => x.textContent).filter((x) => /^(连接你的|Connect your)/.test(x!))
  expect(connectTitle()).toEqual(['连接你的云帆账号'])
  locale.value = 'en'
  await wait()
  expect(connectTitle()).toEqual(['Connect your Sailboard account'])
  locale.value = 'zh'
  await click(tid('plugin-install'))
  expect(windows).toEqual([{ closed: true, at: '', postsBefore: 0 }])
  installOk = true
  await click(tid('plugin-install'))
  await vi.waitFor(() => expect(windows[1]).toEqual({ closed: false, at: URL_AUTH, postsBefore: 1 }))
  await vi.waitFor(() => expect($(tid('plugin-connect-cancel'))).not.toBeNull())
  expect(document.body.innerHTML).not.toContain('state=s1')
  await click(tid('plugin-connect-cancel'))
  expect(reqs.find((r) => r.path === '/plugins/ad_beta/connection/cancel')!.body).toEqual({ flowId: 'fl_7' })
  // 要填几格因应用而异，步骤里不写数目。
  expect($(`${tid('plugin-connect-app')} .pcn-steps > li:last-child`)!.textContent).toBe('把它给你的信息填到下面：')
  await type(tid('vault-field-id'), 'cid')
  await type(tid('vault-field-secret'), 'shh')
  await click(tid('plugin-connect-go'))
  expect($(tid('plugin-connect-status'))!.textContent).toBe('有 3 个人正用原来的应用连着，换掉后他们要重新连接。')
  await click(tid('plugin-connect-go'))
  expect(reqs.filter((r) => r.path.endsWith('/connection/app')).map((r) => [r.method, r.body])).toEqual([
    ['PUT', { methodId: 'login', clientId: 'cid', clientSecret: 'shh' }], ['PUT', { methodId: 'login', clientId: 'cid', clientSecret: 'shh', confirm: true }],
  ])
  expect($(tid('plugin-connect-app'))).toBeNull()
  // 授权完成回到这一页：那一项当场离开「需要你处理」，不用刷新。
  await click(tid('plugin-connect-go'))
  store = store.map((x) => (x.installId === 'ad_beta' ? { ...view(oauth, { status: 'connected', methodId: 'login' }), credentialState: 'ready' } : x))
  window.dispatchEvent(new Event('focus'))
  await vi.waitFor(() => expect($(tid('plugin-detail'))).not.toBeNull())
  await click(tid('plugins-crumb-root'))
  await clickTab(1)
  expect([rows('need').includes('ad_beta'), rows('package').includes('ad_beta')]).toEqual([false, true])
})

it('更换密钥：旧密钥按插件在后面几页里找到，在插件页上弹出更换框，找不到就说明；保管应用里的先换值，要重新允许时打开它的框并预选那一把', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { default: KeyEditDialog } = await import('../keytail/KeyEditDialog.vue')
  const { default: KeytailFrame } = await import('../keytail/KeytailFrame.vue')
  const { default: VaultKeyDialog } = await import('./VaultKeyDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  const { useWebCapsStore } = await import('../../stores/webCaps')
  const field = { key: 'token', label: lt('访问令牌', 'Access token'), secret: true }
  const m = { id: 'token', kind: 'secret', label: lt('填访问令牌'), recipients: [{ kind: 'kite_signs', hosts: ['api.example.test'] }], checked: true, vaultType: 'sailboard/token', fields: [field] }
  store = [base({ installId: 'ad_key', serviceId: 'svc_key', name: 'key', displayName: lt('看板助手'), credentialState: 'expired', permissions: { tools: [], hosts: [], runOptions: [], connectSite: lt('云帆'), connect: [m] }, connection: { status: 'expired', methodId: 'token', account: 'lin' } }),
    base({ installId: 'ad_moved', name: 'moved', displayName: lt('搬家插件'), state: 'installing', source: 'third_party', runOn: { kind: 'machine', machineId: 'm1', machineName: '台式机' }, credentialState: 'needs_binding', permissions: { tools: [], hosts: [], runOptions: [], connectSite: lt('云帆'), connect: [{ ...m, recipients: [{ kind: 'service', hosts: ['new.example.test'] }] }] }, connection: { status: 'expired', methodId: 'token', account: 'lin' } }),
    base({ installId: 'ad_slow', name: 'slow', displayName: lt('慢插件'), state: 'installing', source: 'third_party', credentialState: 'ready', permissions: { tools: [], hosts: [], runOptions: [], connectSite: lt('云帆'), connect: [{ ...m, recipients: [{ kind: 'service', hosts: ['slow.example.test'] }] }] }, connection: { status: 'connected', methodId: 'token', account: 'lin' } }),
    base({ installId: 'ad_old', name: 'old', displayName: lt('旧电脑插件'), credentialState: 'needs_binding', permissions: { tools: [], hosts: [], runOptions: [], connectSite: lt('云帆'), connect: [{ ...m, unavailable: 'connect_host_update_required' }] }, connection: { status: 'not_connected' } }),
    base({ installId: 'ad_up', name: 'up', displayName: lt('慢更新'), availableVersion: '1.1.0' }),
    base({ installId: 'svc_new', kind: 'custom_tools', name: 'new', displayName: lt('新服务'), source: 'custom', serviceId: 'svc_new', code: 'catalog_unread', credentialState: 'needs_binding', custom: { endpointHost: 'api.example.test', authKind: 'oauth', audience: { scope: 'user' }, when: '', body: '', toolRefs: [] } })]
  const item = (id: string, usedBy: Json[]) => ({ id, name: `令牌 ${id}`, kind: 'plugin_secret', site: lt('云帆'), type: lt('访问令牌'), fields: [field], status: 'ok', usedBy, actions: ['replace', 'delete'], generation: 1 })
  nextVersion = '1.1.0'
  let used = 'ad_key'
  let allow = false
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const p = url.replace(/^\/api/, '')
    if (p === '/vault/items') return reply(200, { items: [item('v_1', [])], total: 2, needCount: 0, types: [], next: 'n2' })
    if (p === '/vault/items?cursor=n2') return reply(200, { items: [item('v_2', [{ installId: used, name: '看板助手' }])], total: 2, needCount: 0, types: [] })
    if (p === '/plugins/ad_up:upgrade') return reply(200, { status: 'upgraded', plugin: Object.assign(store.find((x) => x.installId === 'ad_up')!, { upgrading: true }) })
    if (p === '/vault/items/v_2/value') return reply(422, { code: 'webhook_invalid_host' })
    if (p === '/plugins/ad_moved/connection/secret') return reply(422, { code: 'webhook_invalid_host' })
    if (p === '/plugins/ad_key/connection/credential') { return reply(200, { credentialId: 'c_9', name: '团队令牌', needsAllow: allow }) }
    return fake(url, init)
  }))
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/?plugin=ad_key')
  const pinia = createPinia()
  setActivePinia(pinia)
  const caps = useWebCapsStore()
  Object.assign(caps, { answered: true, mcpCredentialVault: false })
  const ui = useSettingsUiStore()
  ui.openAt('plugins')
  w = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await vi.waitFor(() => expect($(tid('plugin-primary'))?.textContent).toBe('更换密钥'))
  expect($(tid('plugin-note'))!.textContent).toContain('云帆不再接受这份密钥，更换后智能体才能继续用「看板助手」。')
  await click(tid('plugin-primary'))
  // 在后面一页里找到，原地弹框：没换页，地址没变。
  await vi.waitFor(() => expect($(tid('vault-key-dialog'))?.textContent).toContain('令牌 v_2'))
  expect([ui.activeTab, router.currentRoute.value.fullPath, $(tid('settings-vault'))]).toEqual(['plugins', '/', null])
  await type(tid('vault-field-token'), 'https://elsewhere.example.test/hook')
  await click(tid('vault-save'))
  await vi.waitFor(() => expect(toasts()).toContain('Webhook 地址不在该插件允许的域名范围内，请核对后重试。'))
  useToasts().items.value.splice(0) // 后面连接页要断言同一句话
  await click(`${tid('vault-key-dialog')} footer button`)
  await vi.waitFor(() => expect($(tid('vault-key-dialog'))).toBeNull())
  used = 'ad_other'
  await click(tid('plugin-primary'))
  await vi.waitFor(() => expect(toasts()).toContain('没找到这份密钥，可能已经删除'))
  expect($(tid('vault-key-dialog'))).toBeNull()

  Object.assign(caps, { mcpCredentialVault: true })
  await click(tid('plugin-conn-replace'))
  await vi.waitFor(() => expect(w.findComponent(KeyEditDialog).exists()).toBe(true))
  expect(w.findComponent(KeyEditDialog).props()).toMatchObject({ mode: 'rotate', credentialId: 'c_9', name: '团队令牌' })
  expect($(tid('plugin-conn-key'))!.textContent).toBe('密钥：团队令牌 · 密钥保管应用')
  allow = true
  w.findComponent(KeyEditDialog).vm.$emit('done', 'updated')
  await vi.waitFor(() => expect($(tid('plugin-connect'))).not.toBeNull())
  expect(w.findComponent(KeyEditDialog).exists()).toBe(false)
  expect(w.findComponent(KeytailFrame).props('path')).toMatch(/^\/embed\/mcp\/bind\?[^#]*#cap=[^&]+&cred=c_9$/)
  expect(toasts()).toContain('密钥已更换，再点一次「允许」，插件就能用新的')

  Object.assign(caps, { mcpCredentialVault: false }); used = 'ad_key' // 自带保险箱：换好后账号行当场写明是哪一把
  await router.push('/?settings=plugins&plugin=ad_key')
  await vi.waitFor(() => expect($(tid('plugin-primary'))?.textContent).toBe('更换密钥'))
  await click(tid('plugin-primary'))
  await vi.waitFor(() => expect(w.findComponent(VaultKeyDialog).exists()).toBe(true))
  Object.assign(store.find((x) => x.installId === 'ad_key')!, { credentialState: 'ready', connection: { status: 'connected', methodId: 'token', account: 'lin', vaultItem: { id: 'v_2', name: '令牌 v_2' } } })
  w.findComponent(VaultKeyDialog).vm.$emit('saved')
  await vi.waitFor(() => expect([$(tid('plugin-conn-key'))?.textContent, $(tid('plugin-note'))]).toEqual(['密钥：令牌 v_2 · 保险箱', null]))
  await router.push('/?settings=plugins&plugin=ad_old') // 那台电脑上的云鸢太旧：详情和连接页都说要先更新
  await vi.waitFor(() => expect($(tid('plugin-primary'))?.textContent).toBe('去更新'))
  expect($(tid('plugin-note'))!.textContent).toContain('这台电脑上的云鸢更新后才能用「旧电脑插件」。')
  await router.push('/?settings=plugins&plugin=ad_old&open=signin')
  await vi.waitFor(() => expect([$(tid('plugin-connect-status'))?.textContent, $(tid('plugin-connect-go'))?.textContent?.trim()]).toEqual(['这台电脑上的云鸢更新后才能用「旧电脑插件」。', '去更新']))

  // 自建服务还没登录时读不到能力：要做的是登录，不是重新读取。
  await router.push('/?settings=plugins&plugin=svc_new')
  await vi.waitFor(() => expect($(tid('plugin-detail'))!.getAttribute('data-kind')).toBe('custom_tools'))
  expect($(tid('plugin-primary'))!.textContent).toBe('登录')
  await click(tid('plugin-primary'))
  expect($(tid('plugin-signin'))!.getAttribute('data-auth')).toBe('oauth')

  // 更新后密钥要交给新的地方：密钥没坏，要的是重新连接，不是更换。
  await router.push('/?settings=plugins&plugin=ad_moved')
  await vi.waitFor(() => expect($(tid('plugin-primary'))?.textContent).toBe('重新连接'))
  expect($(tid('plugin-state'))!.textContent).toBe('需要你处理')
  expect($(tid('plugin-detail'))!.textContent).toContain('它只在你的电脑上运行')
  // 还没同意交给新的地方，就不说已经交给了它。
  expect($(tid('plugin-connection'))!.textContent).toContain('lin')
  expect($(tid('plugin-connection'))!.textContent).not.toContain('new.example.test')
  Object.assign(caps, { mcpCredentialVault: false }) // 群机器人地址不在允许范围：直接说明，不叫人稍后再试
  await click(tid('plugin-primary'))
  await type(tid('vault-field-token'), 'https://elsewhere.example.test/hook')
  await click(tid('plugin-connect-go'))
  await vi.waitFor(() => expect(toasts()).toContain('Webhook 地址不在该插件允许的域名范围内，请核对后重试。'))

  // 装好时没有推送：详情开着，状态自己从「正在安装」换过来。
  await router.push('/?settings=plugins&plugin=ad_slow')
  await vi.waitFor(() => expect($(tid('plugin-state'))!.textContent).toContain('正在安装'))
  expect($(tid('plugin-connection'))!.textContent).toContain('授权已交给 slow.example.test')
  expect($(tid('plugin-detail'))!.textContent).toContain('它在云端运行')
  store.find((x) => x.installId === 'ad_slow')!.state = 'active'
  await vi.waitFor(() => expect($(tid('plugin-state'))!.textContent).toContain('已下载'), 4000)

  // 更新等了很久还没结果：不说成了也不说没办成，留在旧版本上接着看，好了就地换过来。
  await router.push('/?settings=plugins&plugin=ad_up')
  await vi.waitFor(() => expect($(tid('plugin-primary'))?.textContent).toContain('1.1.0'))
  await click(tid('plugin-primary'))
  expect([$(tid('plugin-diff')), $(tid('plugin-confirm'))!.textContent!.includes('确认后更新到新版本。')]).toEqual([null, true])
  for (const x of useToasts().items.value) dismissToast(x.id)
  vi.useFakeTimers()
  try {
    $(tid('plugin-confirm-go'))!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await vi.advanceTimersByTimeAsync(86_000)
    expect(toasts()).toEqual(['「慢更新」还在更新，好了这里会换成新版本'])
    expect($(tid('plugin-primary'))!.textContent).toContain('1.1.0')
    Object.assign(store.find((x) => x.installId === 'ad_up')!, { version: '1.1.0', availableVersion: undefined, upgrading: undefined })
    await vi.advanceTimersByTimeAsync(2100)
    expect($(tid('plugin-primary'))).toBeNull()
  } finally {
    vi.useRealTimers()
  }
}, 15_000) // 末尾要等一次每隔几秒的刷新

it('别处正在更新时再点更新：说明正在更新并接着看，好了就地换成新版本；新版本又换了的照旧请人再看一遍', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  store = [base({ installId: 'ad_busy', name: 'busy', displayName: lt('看板助手'), state: 'disabled', availableVersion: '1.1.0' })]
  nextVersion = '1.1.0'
  underWay = 'ad_busy'
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/?tab=installed')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  w = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await vi.waitFor(() => expect($(tid('plugins-row-more-ad_busy'))).not.toBeNull())
  const underWayToast = ['「看板助手」还在更新，好了这里会换成新版本']
  await click(tid('plugins-row-more-ad_busy'))
  await click(tid('plugin-upgrade'))
  await click(tid('plugin-confirm-go'))
  await vi.waitFor(() => expect(toasts()).toEqual(underWayToast))
  // 回到列表；再点更新也只说正在更新，不再提交。
  expect($(tid('plugin-confirm'))).toBeNull()
  await click(tid('plugins-row-more-ad_busy'))
  await click(tid('plugin-upgrade'))
  expect([reqs.filter((r) => r.path.endsWith(':upgrade')).length, $(tid('plugin-confirm')), toasts()]).toEqual([1, null, underWayToast])
  // 那边更新好了：列表里这一项自己换过来，仍是停用，不再给这次更新。
  Object.assign(store[0]!, { version: '1.1.0', availableVersion: undefined, upgrading: undefined })
  reqs = []
  await vi.waitFor(() => expect(reqs.map((r) => r.path)).toContain('/plugins/ad_busy'), { timeout: 5000 })
  await wait()
  await click(tid('plugins-row-more-ad_busy'))
  expect([$(tid('plugin-enable')) !== null, $(tid('plugin-checkUpdate')) !== null, $(tid('plugin-upgrade'))]).toEqual([true, true, null])

  // 被退回是因为新版本又换了：带回最新内容，不说成正在更新。
  const old = base({ installId: 'ad_busy', name: 'busy', availableVersion: '1.1.0' })
  store = [old]
  underWay = ''
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    // 提交到的时候来源那边已经换了。
    if (url.endsWith(':upgrade')) nextVersion = '1.2.0'
    return fake(url, init)
  }))
  await expect(pluginsApi.upgrade({ ...old } as unknown as PluginView)).rejects.toBeInstanceOf(PluginUpdateChangedError)
}, 15_000)

it('读不到插件、要更新云鸢、版本号没变内容变了：各说清是什么事', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  const gone = (id: string, machineId: string, over: Json = {}) => base({ installId: id, name: id, state: 'broken', code: 'machine_offline', retryable: true, runOn: { kind: 'machine', machineId }, ...over })
  const folder = { source: 'third_party', fromMachineId: 'm1', permissions: { tools: [], hosts: [], runOptions: ['machine'] } }
  store = [base({ installId: 'ad_f', name: 'folder', displayName: lt('本机插件'), source: 'third_party' }),
    gone('ad_home', 'm1', folder), gone('ad_away', 'm2', folder), gone('ad_off', 'm1')]
  // 读取与检查更新按这里给的回；null 是照常。更新提交后版本号不变，要到下一次读详情才换过来。
  let refuse: Json | null = null
  let submitted = false
  let noCatalog = false
  let reading: Promise<void> | undefined
  // 检查到的确认哈希、提交的回法、提交之后读详情看到的样子。
  let hash = 'h-1'
  let rejected = false
  let after: Json = { availableVersion: undefined }
  let posts = 0
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    if (noCatalog && url.includes('/plugins/catalog')) return reply(200, { items: [], unconfigured: true })
    if (url.endsWith('/inspect')) await reading
    if (refuse && /(inspect|check-update)$/.test(url)) return reply(refuse.code === 'plugin_unavailable' ? 503 : 422, refuse)
    if (url.endsWith('/mcp/egress-machines')) return reply(200, { machines: [{ id: 'm1', name: '台式机', state: 'online' }, { id: 'm2', name: '笔记本', state: 'online' }] })
    if (url.endsWith(':check-update') && !hash) return reply(200, store[0])
    if (url.endsWith(':check-update')) return reply(200, { ...store[0], availableVersion: '1.0.0', availablePreviewHash: hash })
    if (url.endsWith(':upgrade')) {
      posts++
      // 被退回：文件夹在这一刻改回了原内容，再检查就没有可更新的。
      if (rejected) { hash = ''; delete store[0]!.availableVersion; return reply(409, { code: 'plugin_preview_stale' }) }
      submitted = true
      return reply(200, { status: 'upgraded', plugin: { ...store[0], availableVersion: '1.0.0', upgrading: true } })
    }
    if (submitted && url.endsWith('/plugins/ad_f')) Object.assign(store[0]!, { upgrading: undefined }, after)
    return fake(url, init)
  }))
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/?tab=installed')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  w = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await vi.waitFor(() => expect($(tid('plugins-row-more-ad_f'))).not.toBeNull())
  const says = async (act: () => Promise<void>, ...want: string[]) => {
    for (const x of useToasts().items.value) dismissToast(x.id)
    await act()
    await vi.waitFor(() => expect(toasts()).toEqual(want))
  }
  // 从文件夹装的只在原来那台电脑上运行：不给换位置；以前换走的只能换回去；官方插件照旧。
  for (const [id, menu, detail] of [['ad_home', false, false], ['ad_away', true, true], ['ad_off', true, true]] as const) {
    await click(tid(`plugins-row-more-${id}`))
    expect([id, !!$(tid('plugin-moveRun')), !!$(tid('plugin-retry'))]).toEqual([id, menu, !menu])
    await click(tid(`plugins-row-more-${id}`))
    await click(tid(`plugins-row-${id}`))
    expect([id, !!$(tid('plugin-change-run'))]).toEqual([id, detail])
    await click(tid('plugins-crumb-root'))
  }
  await click(tid('plugins-row-more-ad_away'))
  await click(tid('plugin-moveRun'))
  await vi.waitFor(() => expect(w.findComponent(PluginRunPicker).props()).toMatchObject({ options: ['machine'], machines: [{ id: 'm1' }], machine: 'm1' }))
  await click(tid('plugin-confirm-go'))
  expect(reqs.find((r) => r.path === '/plugins/ad_away:set-state')!.body.runOn).toMatchObject({ kind: 'machine', machineId: 'm1' })

  const check = async () => { await click(tid('plugins-row-more-ad_f')); await click(tid('plugin-checkUpdate')) }

  refuse = { code: 'plugin_protocol_unsupported', needCore: 'v0.53.0' }
  await says(check, '需要把云鸢更新到 0.53.0 或更高，才能使用这个插件版本。')
  refuse = { code: 'plugin_protocol_unsupported' }
  await says(check, '这个插件需要更新版本的云鸢，请把云鸢更新到最新版本后再试。')

  // 版本号没变：不说「有新版本 1.0.0」，确认后要等内容换过来才说更新好了。
  refuse = null
  await says(check, '本机插件：版本号没变，内容有变化')
  await click(tid('plugins-row-more-ad_f'))
  expect($(tid('plugin-upgrade'))!.textContent!.trim()).toBe('更新')
  await click(tid('plugin-upgrade'))
  expect($(tid('plugin-confirm'))!.textContent).toContain('版本号没变，内容有变化')
  await says(() => click(tid('plugin-confirm-go')), '已更新「本机插件」')

  const offered = '本机插件：版本号没变，内容有变化'
  const open = async () => { await says(check, offered); await click(tid('plugins-row-more-ad_f')); await click(tid('plugin-upgrade')) }
  const go = () => click(tid('plugin-confirm-go'))
  // 确认页开着时内容又变了：不提交，请人再看一遍。手里这一份带着上次没办成留下的错误码。
  Object.assign(store[0]!, { code: 'plugin_start_failed' })
  await open()
  hash = 'h-2'
  await says(go, '「本机插件」的内容刚刚又有了变化，请再看一遍再更新')
  expect(posts).toBe(1)
  // 和上次一样的错误码又没办成：照样说没办成，不当作还在更新。
  Object.assign(store[0]!, { availableVersion: '1.0.0' })
  after = {}
  for (const x of useToasts().items.value) dismissToast(x.id)
  await go()
  await vi.waitFor(() => expect(document.body.textContent).toContain('没办成，稍后再试'))
  expect(toasts()).toEqual([])
  await click(tid('plugin-back'))
  // 提交时已经改回原内容：不说已更新，这次更新也不再给出。
  submitted = false
  delete store[0]!.code
  await click(tid('plugins-row-more-ad_f'))
  await click(tid('plugin-upgrade'))
  rejected = true
  await says(go, '「本机插件」已经是最新版本')
  await click(tid('plugins-row-more-ad_f'))
  expect($(tid('plugin-upgrade'))).toBeNull()
  await click(tid('plugins-row-more-ad_f'))
  // 更新换好了、只等重连账号：接着看到结果也不说没办成。
  Object.assign(store[0]!, { availableVersion: '1.0.0', upgrading: true })
  rejected = false
  submitted = false
  hash = 'h-2'
  await says(check, offered)
  after = { availableVersion: undefined, state: 'installing', code: 'mcp_binding_required' }
  await click(tid('plugins-row-more-ad_f'))
  await says(() => click(tid('plugin-upgrade')), '「本机插件」还在更新，好了这里会换成新版本')
  submitted = true
  await vi.waitFor(() => expect(store[0]!.upgrading).toBeUndefined(), { timeout: 5000 })
  await wait()
  expect(toasts()).toEqual(['「本机插件」还在更新，好了这里会换成新版本'])

  for (const [answer, want] of [
    [{ code: 'mcp_upstream_cert_untrusted', field: 'url' }, '这个地址的证书不受信任。请核对地址是否正确，或请插件提供方换用受信任的证书。'],
    [{ code: 'mcp_upstream_unreachable', field: 'url' }, '打不开这个地址。请核对地址是否正确、对方的服务是否在运行。'],
    [{ code: 'mcp_upstream_bad_status', field: 'url', reason: '404' }, '对方返回了 404，没有给出插件内容。请核对地址是否完整，或向插件提供方确认。'],
    [{ code: 'plugin_protocol_unsupported', needCore: '0.54.0' }, '需要把云鸢更新到 0.54.0 或更高，才能使用这个插件版本。'],
  ] as const) {
    refuse = answer
    await clickTab(0)
    await type(tid('plugins-search'), 'https://files.example.test/release.json')
    await says(() => click(`${tid('plugins-find-url')} button`), want)
    await click(tid('plugin-back'))
    await type(tid('plugins-search'), '')
  }
  // 点开目录里的一项：标题先出、不露地址输入框；读不到能重试，说得出原因的不给重试。
  let arrive = () => {}
  reading = new Promise((go) => { arrive = go })
  refuse = { code: 'plugin_unavailable' }
  await click(tid('plugins-find-add-beta'))
  const shown = () => [$(tid('plugin-pane-title'))!.textContent, !!$(tid('plugin-add-url')), !!$(tid('plugin-add-reading')), $<HTMLButtonElement>(tid('plugin-install'))?.disabled]
  expect(shown()).toEqual(['安装 乙发信', false, true, true])
  arrive()
  await vi.waitFor(() => expect($(tid('plugin-add-unread'))?.querySelector('p')!.textContent).toBe('没读到这个插件的信息，稍后再试。'))
  refuse = { code: 'plugin_revoked' }
  await click(tid('plugin-add-retry'))
  expect([$(tid('plugin-add-unread'))!.textContent, $(tid('plugin-add-retry'))]).toEqual(['发布方收回了这个版本，暂时不能安装。', null])
  await click(tid('plugin-back'))
  refuse = { code: 'plugin_unavailable' }
  await click(tid('plugins-find-add-beta'))
  refuse = null
  await click(tid('plugin-add-retry'))
  expect(reqs.filter((r) => r.path === '/plugins/inspect').map((r) => r.body)).toEqual([{ name: 'beta', version: '1.0.0', refresh: true }])
  expect($(tid('plugin-add-confirm'))).not.toBeNull()
  await click(tid('plugin-back'))
  // 没有设置插件目录：整页说明原因与下一步，不说成哪一类没有插件。
  noCatalog = true
  await click(tid('plugins-cat-ops'))
  expect([$(tid('plugins-find-unconfigured'))!.querySelector('p')!.textContent, pane().textContent!.includes(t('plugins.find.catEmpty'))]).toEqual(['这个云鸢还没有设置插件目录，所以这里没有可以安装的插件。请联系管理员设置，或从地址安装。', false])
  await click(`${tid('plugins-find-unconfigured')} button`)
  expect($(tid('plugin-add-url'))).not.toBeNull()
}, 15_000)

it('安装应用：权限逐项选完才能装；停在半路从断点接着装；停用、更新、卸载前后说清影响到谁', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  const dep = (name: string, zh: string, state: string, more: Json = {}) => ({ plugin: name, name: lt(zh), minVersion: '1.0.0', optional: false, purpose: lt(`${zh}的用途`), state, ...more })
  const app = [{ id: 'conversations', name: lt('查看关联的对话'), detail: lt('只看你或你的智能体关联给它的对话'), state: 'pending' }, { id: 'action_files', name: lt('查看关联会话的文件清单'), detail: lt('只看文件的名称、大小和时间，看不到内容'), state: 'pending' }]
  const permissions = { tools: [], hosts: [], runOptions: [], app, reach: [{ kind: 'host', host: 'api.example.test' }, { kind: 'program' }, { kind: 'plugin', name: lt('笔记') }] }
  const usedBy = [{ installId: 'ad_plan', name: lt('周计划'), effect: 'blocked' }]
  const diff = {
    added: [], removed: [], changed: [{ tool: 'x_get', field: 'subject', from: '', to: 'a: b' }, { tool: 'x_get', field: 'argumentNames', from: '', to: 'c=d' }], credentialsChanged: false, hostsChanged: [], serversChanged: false, widens: true,
    permissionsAdded: [lt('查看关联会话的文件清单')], permissionsRemoved: [lt('旧内容')], dependenciesAdded: [dep('cal', '日历', 'missing')], dependenciesRemoved: [lt('邮件')], affectedApps: [{ installId: 'ad_r', name: lt('复盘'), effect: 'limited', lostTools: [lt('移动卡片')] }],
  }
  let first = true
  let failing = true
  let looks = 0
  const [installs, gates] = [[] as Json[], [] as (() => void)[]]
  // 安装期间发出的那次列表读取，等安装有了结果才回来；停下后的重取更晚。
  let [racing, polled] = ['' as '' | 'stop' | 'ahead', () => {}]
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const p = url.replace(/^\/api/, '')
    if (racing && (p === '/plugins/inspect' || (p === '/plugins' && init?.method !== 'POST'))) { polled(); await new Promise<void>((go) => gates.push(go)) }
    if (p === '/plugins/inspect') return reply(200, {
      ...preview('plan'), planHash: `plan-${++looks}`, listing: listing('plan', '周计划'), permissions, dependencies: [dep('board', '看板', 'outdated', { installId: 'ad_board' }), dep('notes', '笔记', 'missing')],
      plan: [{ plugin: 'board', action: first ? 'update_first' : 'upgrade', optional: false }, { plugin: 'notes', action: 'install', optional: false }], affectedApps: [{ installId: 'ad_r', name: lt('复盘'), effect: 'limited' }],
    })
    if (p === '/plugins' && init?.method === 'POST') {
      if (racing) await new Promise<void>((go) => { polled = go })
      if (racing === 'ahead') { first = true; return reply(409, { code: 'plugin_dependency_update_first', field: 'dependencies.board' }) }
      installs.push(JSON.parse(init.body as string) as Json)
      if (failing) return reply(200, { status: 'incomplete', steps: [{ plugin: 'board', status: 'done' }, { plugin: 'notes', status: 'failed', code: 'plugin_unavailable' }, { plugin: 'plan', status: 'pending' }] })
      const plugin = base({ installId: 'ad_plan', name: 'plan', displayName: lt('周计划'), permissions, availableVersion: '1.1.0', availableDiff: diff, dependencies: [dep('board', '看板', 'disabled', { installId: 'ad_board' })] })
      store.push(plugin, base({ installId: 'ad_board', name: 'board', displayName: lt('看板'), usedBy }))
      return reply(200, { status: 'installed', plugin })
    }
    if (init?.method === 'DELETE') { store = store.filter((x) => p !== `/plugins/${x.installId}`); return reply(200, { removed: true, keptPlugins: [lt('看板'), lt('笔记')] }) }
    return fake(url, init)
  }))
  const tiers = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
  Object.assign(store[0]!, { policy: tiers, permissions: { tools: ['write', 'cost', 'delete'].map((risk) => ({ name: risk, risk, label: lt(risk) })), hosts: [], runOptions: [] } })
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/?settings=plugins&add=install&plugin=plan')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  w = mount(SettingsDialog, { attachTo: document.body, global: { plugins: [pinia, router] } })
  const go = () => $<HTMLButtonElement>(tid('plugin-install'))!
  const hint = () => $(tid('plugin-install-hint'))?.textContent ?? ''
  const runs = () => $$('.pdr-row').map((x) => x.dataset.run ?? '')
  const choose = (id: string, v: string) => click(`${tid(`app-permission-${id}`)} [data-v="${v}"]`)
  const race = async (how: 'stop' | 'ahead') => {
    racing = how
    await click(tid('plugin-install'))
    await vi.waitFor(() => expect(gates).toHaveLength(2), { timeout: 4000 })
    racing = ''
    for (const go of gates.splice(0)) { go(); await wait(20) }
  }
  await vi.waitFor(() => expect($(tid('plugin-confirm-uses'))).not.toBeNull())
  // 要先单独更新的插件：给出入口，装不了。
  expect([go().disabled, hint(), $(tid('plugin-dep-go-board'))!.textContent]).toEqual([true, '先更新「看板」再安装', '去更新'])
  const reopen = async () => {
    first = false
    await click(tid('plugins-crumb-root'))
    await router.push('/?settings=plugins&add=install&plugin=plan')
    await vi.waitFor(() => expect(hint()).toBe('还有 2 项没选'))
  }
  // 点了安装才知道要先更新它：那一行照样给出入口。
  await reopen()
  for (const id of ['conversations', 'action_files']) await choose(id, 'allow')
  await race('ahead')
  expect([runs(), $(tid('plugin-dep-go-board'))?.textContent, hint()]).toEqual([['', ''], '去更新', '先更新「看板」再安装'])
  useToasts().items.value.splice(0)
  await reopen()
  expect([go().disabled, go().textContent, $$('[data-v][aria-checked="true"]').length, $(tid('plugin-confirm-affected'))!.textContent]).toEqual([true, '安装 2 项', 0, '顺带更新后，这些应用会受影响：复盘'])
  expect([$(tid('app-reach-sent'))!.textContent, $(tid('app-reach-written'))!.textContent]).toEqual(['看到的内容可能发到：api.example.test、它自己的程序', '看到的内容可能写进：笔记'])
  await choose('conversations', 'allow')
  expect([go().disabled, hint()]).toEqual([true, '还有 1 项没选'])
  await choose('action_files', 'deny')
  expect([go().disabled, hint()]).toEqual([false, ''])
  await race('stop')
  expect([runs(), go().textContent, toasts()]).toEqual([['done', 'failed'], '继续安装', ['暂时连不上，请稍后再试。已安装 1 项，「笔记」没装上。继续安装会从这里开始']])
  failing = false
  await vi.waitFor(() => expect(go().disabled).toBe(false))
  await click(tid('plugin-install'))
  await vi.waitFor(() => expect($(tid('plugin-detail-uses'))).not.toBeNull())
  expect(installs.map((x) => x.choices)).toEqual([{ conversations: 'allow', action_files: 'deny' }, { conversations: 'allow', action_files: 'deny' }])
  expect(installs.map((x) => x.planHash)).toEqual(['plan-4', 'plan-5']) // 停下后重取了一次，带的是新的
  expect(installs[0]!.idempotencyKey).toBe(installs[1]!.idempotencyKey)
  // 更新前：每一处要你确认的变化都写得出原因。
  await router.push('/?settings=plugins&plugin=ad_plan&open=upgrade')
  await vi.waitFor(() => expect($(tid('plugin-diff'))).not.toBeNull())
  const said = $(tid('plugin-diff'))!.textContent!
  for (const x of ['确认卡从哪里取说明有变化', '确认卡上各项内容的叫法有变化', '查看关联会话的文件清单', '旧内容', '日历', '邮件']) expect(said).toContain(x)
  expect($(tid('plugin-affected'))!.textContent).toContain('复盘用不了：移动卡片')
  // 停用被应用用着的插件：先列名单，确认了才停。
  await router.push('/?settings=plugins&plugin=ad_board')
  await vi.waitFor(() => expect($(tid('plugin-used-by'))?.textContent).toContain('周计划'))
  await click(tid('plugin-more'))
  await click(tid('plugin-disable'))
  expect([$(tid('plugin-affected'))!.textContent!.includes('周计划'), store.find((x) => x.installId === 'ad_board')!.state]).toEqual([true, 'active'])
  await click(tid('plugin-confirm-go'))
  await vi.waitFor(() => expect(store.find((x) => x.installId === 'ad_board')!.state).toBe('disabled'))
  await router.push('/?settings=plugins&plugin=ad_plan&open=uninstall')
  await vi.waitFor(() => expect($(tid('plugin-confirm'))?.dataset.kind).toBe('uninstall'))
  await click(tid('plugin-confirm-go'))
  await vi.waitFor(() => expect(toasts()).toEqual(['已卸载「周计划」。仍保留：看板、笔记，可单独卸载']))
  // 档位连点几项：前一项的回应在两次点击之间才到，也不丢；没存上的那一项退回原状并说清是哪一项，其余照存，期间都能点。
  await router.push('/?settings=plugins&plugin=ad_a')
  await vi.waitFor(() => expect($(tid('plugin-tabs'))).not.toBeNull())
  $$(`${tid('plugin-tabs')} [role="tab"]`)[1]!.click()
  await wait()
  const off = (risk: string) => click(`${tid(`ops-tier-${risk}`)} [data-m="off"]`)
  const chosen = () => $$(`${tid('ops-tiers')} [aria-checked="true"]`).map((x) => x.dataset.m)
  const saved = () => store.find((x) => x.installId === 'ad_a')!.policy
  holdPath = '/ops/connections/svc_a/policy'
  const letGo = async () => { await vi.waitFor(() => expect(held[holdPath]?.length).toBeTruthy()); held[holdPath]!.shift()!(); await wait() }
  await off('cost')
  await off('delete')
  await letGo()
  await vi.waitFor(() => expect(saved()).toEqual({ ...tiers, cost: 'off' }))
  await off('write')
  await off('unrated')
  expect([chosen(), $$(`${tid('ops-tiers')} button:disabled`).length]).toEqual([['direct', 'off', 'off', 'off', 'off'], 0])
  for (let i = 0; i < 3; i++) await letGo()
  await vi.waitFor(() => expect(saved()).toEqual({ ...tiers, write: 'off', cost: 'off', delete: 'off' }))
  await vi.waitFor(() => expect([chosen(), toasts()]).toEqual([['direct', 'off', 'off', 'off', 'ask'], ['「没标级别」没改成，稍后再试']]))
}, 15_000)

it('安装失败的插件在目录列表、详情和依赖里都写安装失败，不写成已下载或已停用（中英双语）', async () => {
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  const { useSettingsUiStore } = await import('../../stores/settingsUi')
  const router = createRouter({ history: createMemoryHistory(), routes: ['/', '/apps/ops', '/trust'].map((path) => ({ path, component: { template: '<div />' } })) })
  await router.push('/')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  store = store.map((x) => (x.installId === 'ad_a' ? { ...x, state: 'failed', retryable: true } : x))
  store.push(base({
    installId: 'ad_app', name: 'app', displayName: lt('产品交付', 'Product Delivery'), category: 'product', source: 'builtin',
    dependencies: [{ plugin: 'alpha', name: lt('甲云', 'Cloud A'), minVersion: '1.0.0', optional: false, state: 'disabled', installId: 'ad_a', version: '1.0.0', purpose: lt('用到它', 'Uses it') }],
  }))
  w = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await wait(50)
  await vi.waitFor(() => expect($(tid('plugins-ready'))).not.toBeNull())

  // 「全部」里已下载但安装失败：写安装失败，不写已下载；「已下载」列表的说明行也明确写安装失败；点进去仍是这一项的详情。
  await clickTab(1)
  expect($(tid('plugins-row-ad_a'))!.textContent).toContain('安装失败')
  expect($(tid('plugins-row-ad_a'))!.textContent).not.toContain('已下载')
  await clickTab(0)
  const alpha = $(tid('plugins-find-alpha'))!
  expect(alpha.querySelector('.pvo-mark')!.textContent).toContain('安装失败')
  expect(alpha.textContent).not.toContain('已下载')
  await click(tid('plugins-find-alpha'))
  expect($(tid('plugin-state'))!.textContent).toBe('安装失败')
  expect($(tid('plugin-note'))!.textContent).toContain('上次没装上，可以重试或移除。')
  await click(tid('plugins-crumb-root'))

  // 应用的依赖列表：服务端按「先停用」给的 disabled 遇到 failed 改说安装失败，并带到这一项的详情处理。
  await router.push('/?settings=plugins&plugin=ad_app')
  await wait(10)
  const dep = () => $(tid('plugin-dep-alpha'))!
  expect(dep().textContent).toContain('安装失败')
  expect(dep().textContent).not.toContain('已停用')
  expect($(tid('plugin-dep-go-alpha'))!.textContent).toBe('去处理')
  await click(tid('plugin-dep-go-alpha'))
  await wait(10)
  expect($(tid('plugin-detail'))).not.toBeNull()
  expect($(tid('plugin-state'))!.textContent).toBe('安装失败')

  // 英文也一致，且不混中文。
  await router.push('/?settings=plugins&plugin=ad_app')
  await wait(10)
  locale.value = 'en'
  await wait(10)
  expect(dep().textContent).toContain('Install failed')
  expect(dep().textContent).not.toContain('Turned off')
  expect(dep().textContent).not.toMatch(/[一-鿿]/)
  expect($(tid('plugin-dep-go-alpha'))!.textContent).toBe('Review')
})
