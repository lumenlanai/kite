// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../api/config'
import { installTestAuth } from '../test/auth.fixture'
import { useAppsStore } from '../stores/apps'
import AppsHubView from './AppsHubView.vue'

const L = (zh: string, en = zh) => ({ zh, en })
const app = (name: string, installId: string, zh: string) => ({
  installId, kind: 'package', name, displayName: L(zh), description: L(''), category: 'other', version: '1.0.0', source: 'official',
  scope: 'user', state: 'active', runOn: { kind: 'remote' }, credentialState: 'none', permissions: { tools: [], hosts: [], runOptions: [] },
  cards: [], editable: true, app: { views: [{ name: 'main', title: L('主页') }], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${name}` },
}) as never
const listing = (name: string, zh: string) => ({ name, displayName: L(zh), description: L(zh), category: 'other', version: '1.0.0', source: 'official', app: true })
const reply = (status: number, data: unknown = {}) => ({
  ok: status < 400, status, headers: { get: (k: string) => (k.toLowerCase() === 'content-type' ? 'application/json' : null) },
  json: async () => JSON.parse(JSON.stringify(data)), text: async () => JSON.stringify(data), blob: async () => new Blob(['x']),
}) as unknown as Response
let reqs: { method: string; path: string; query: string }[] = []
let wrapper: VueWrapper | undefined

async function fake(url: string, init?: RequestInit): Promise<Response> {
  const raw = url.replace(/^\/api/, '')
  const [path, qs = ''] = raw.split('?')
  reqs.push({ method: init?.method ?? 'GET', path: path!, query: qs })
  if (path === '/plugins' && (init?.method ?? 'GET') === 'GET') return reply(200, [app('ops', 'ad_ops', '运维'), app('board', 'ad_board', '看板')])
  if (path === '/plugins/catalog') return reply(200, { items: [listing('ops', '运维'), listing('doc', '文档')] })
  if (path === '/plugins/ad_ops') return reply(200, app('ops', 'ad_ops', '运维'))
  return reply(200, {})
}
async function openAt(path: string) {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/apps', component: AppsHubView }, { path: '/apps/:name', component: { template: '<div />' } }, { path: '/', component: { template: '<div />' } }] })
  await router.push(path)
  await router.isReady()
  const pinia = createPinia()
  setActivePinia(pinia)
  wrapper = mount(AppsHubView, { global: { plugins: [pinia, router] }, attachTo: document.body })
  return router
}
const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const tid = (id: string) => `[data-testid="${id}"]`
beforeEach(() => {
  config.mock = false
  installTestAuth('tok')
  reqs = []
  vi.stubGlobal('fetch', vi.fn(fake))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('IntersectionObserver', class { observe() {} unobserve() {} disconnect() {} })
  URL.createObjectURL = vi.fn(() => 'blob:icon')
  URL.revokeObjectURL = vi.fn()
  Element.prototype.scrollIntoView = () => {}
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  vi.unstubAllGlobals()
})

it('/apps 全部首屏只拉 catalog?kind=app，显示调整顶栏入口，不拉已下载列表', async () => {
  await openAt('/apps')
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  expect($(tid('apps-hub-page'))).not.toBeNull()
  expect(($(tid('apps-hub-page')) as HTMLElement).style.height).not.toBe('')
  expect($(tid('apps-hub'))).not.toBeNull()
  expect(reqs.filter((r) => r.path === '/plugins/catalog').map((r) => r.query)).toEqual(['kind=app'])
  expect(reqs.filter((r) => r.path === '/plugins')).toEqual([])
  expect($(tid('apps-open-page'))).toBeNull()
  expect($(tid('apps-find-ops'))).not.toBeNull()
  $(tid('apps-adjust'))!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  await flushPromises()
  expect($(tid('app-nav-dialog'))).not.toBeNull()
})

it('/apps?tab=installed 首屏只拉 plugins?kind=app，不并发拉目录，并同步 appsStore', async () => {
  await openAt('/apps?tab=installed')
  await vi.waitFor(() => expect($(tid('apps-row-ad_ops'))).not.toBeNull())
  expect(reqs.filter((r) => r.path === '/plugins').map((r) => r.query)).toEqual(['kind=app'])
  expect(reqs.filter((r) => r.path === '/plugins/catalog')).toEqual([])
  expect(useAppsStore().apps.map((a) => a.name)).toEqual(['ops', 'board'])
})
