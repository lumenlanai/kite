// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, getActivePinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { installPluginSurfaces, settingsTabVisible } from '@lumenlanai/kite-web/surface'
import type { KitePlugin } from '@lumenlanai/kite-web'
import SettingsDialog from '../components/settings/SettingsDialog.vue'
import { useDefaultTier } from '../composables/useDefaultTier'
import { useDispatchPolicyStore } from '../stores/dispatchPolicy'
import { useSettingsUiStore } from '../stores/settingsUi'
import { settingsIntentLanding } from './notifyTarget'

vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
vi.mock('../api/config', async (orig) => {
  const real = await orig<typeof import('../api/config')>()
  return { ...real, config: { ...real.config, apiBase: '/api', mock: false } }
})
afterEach(() => { installPluginSurfaces([]); vi.unstubAllGlobals() })

const Page = { name: 'Page', template: '<div data-testid="downstream-page" />' }
const downstream = { id: 'team', settingsTabs: [{ id: 'dispatchPolicy', component: Page }, { id: 'rules', component: Page }] } as unknown as KitePlugin

type Listed = { version?: string; state?: string; appState?: string }
/** 服务端的应用列表：给出行动应用、没装（null），或读失败（'down'）。 */
function serve(app: Listed | null | 'down') {
  const item = app && app !== 'down' && { installId: 'ad_1', kind: 'package', name: 'action-insights', displayName: { zh: '行动', en: 'Actions' }, source: 'builtin', state: 'active', version: '1.1.1', app: { entry: 'index.html', navDefault: 'shown' }, ...app }
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (!String(url).includes('/plugins')) return new Response('{}', { status: 404 })
    return app === 'down' ? new Response('{}', { status: 503 }) : Response.json(item ? [item] : [])
  }))
  setActivePinia(createPinia())
}
async function go(url: string) {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:rest(.*)*', component: Page }] })
  router.beforeEach(settingsIntentLanding)
  await router.push(url)
  return router.currentRoute.value.fullPath
}
async function land(app: Listed | null | 'down', url: string) {
  serve(app)
  return go(url)
}
async function settings() {
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 404 })))
  setActivePinia(createPinia())
  const ui = useSettingsUiStore()
  ui.openAt('about')
  const w = mount(SettingsDialog, { shallow: true, global: { stubs: { DialogMotion: { template: '<div><slot /></div>' }, Page: false } } })
  await flushPromises()
  const seen: Record<string, string> = {}
  for (const tab of ['dispatchPolicy', 'rules']) {
    await w.find(`[data-tab="${tab}"]`).trigger('click')
    expect(ui.activeTab).toBe(tab)
    seen[tab] = w.find('[data-testid="downstream-page"]').exists() ? 'downstream' : w.find(tab === 'rules' ? 'settings-rules-stub' : 'settings-dispatch-policy-stub').exists() ? 'core' : 'none'
  }
  w.unmount()
  return seen
}

it('行动应用打得开、也有这一页：旧的分档、守则深链落到行动应用', async () => {
  expect(await land({}, '/?settings=dispatchPolicy&from=mail#x')).toBe('/apps/action-insights/dispatch?from=mail#x')
  expect(await land({}, '/?settings=rules')).toBe('/apps/action-insights/rules')
  expect(await land({}, '/?settings=notify')).toBe('/?settings=notify')
  expect(fetch).not.toHaveBeenCalled() // 别的分页不为这件事去读应用列表
})

it.each<[string, Listed | null | 'down']>([
  ['没装', null], ['停用', { state: 'disabled' }], ['吊销', { state: 'revoked' }], ['打不开', { appState: 'blocked' }], ['版本过旧', { version: '1.0.9' }], ['应用列表读不到', 'down'],
])('行动应用%s：旧深链直接开设置里的这一页', async (_why, app) => {
  expect(await land(app, '/?settings=dispatchPolicy')).toBe('/?settings=dispatchPolicy')
  expect(await land(app, '/?settings=rules')).toBe('/?settings=rules')
})

it('上次没读到应用列表，再开深链时重新读一次', async () => {
  expect(await land('down', '/?settings=rules')).toBe('/?settings=rules')
  const pinia = getActivePinia()!
  serve({})
  setActivePinia(pinia)
  expect(await go('/?settings=rules')).toBe('/apps/action-insights/rules')
})

it('设置里一直有这两页，点得进去', async () => {
  expect(await settings()).toEqual({ dispatchPolicy: 'core', rules: 'core' })
})

it('下游自带这两页时优先显示下游的，深链照旧开设置', async () => {
  installPluginSurfaces([downstream])
  expect(await land({}, '/?settings=rules')).toBe('/?settings=rules')
  expect(await settings()).toEqual({ dispatchPolicy: 'downstream', rules: 'downstream' })
})

it('新会话仍按默认档填一次', async () => {
  const policy = { revision: 2, defaultTier: 'design', tiers: [{ key: 'design', label: '', agent: 'claude', model: 'opus', effort: 'high', machines: [{ machineId: 'm1', available: true }] }] }
  vi.stubGlobal('fetch', vi.fn(async (url: string) => (String(url).endsWith('/dispatch-policy') ? Response.json(policy) : new Response('{}', { status: 404 }))))
  setActivePinia(createPinia())
  expect(settingsTabVisible('dispatchPolicy')).toBe(true) // 新会话表单按它决定要不要填
  const apply = vi.fn()
  const w = mount({ setup: () => { useDefaultTier(() => 'm1', apply); return () => null } })
  await flushPromises()
  await useDispatchPolicyStore().load(true)
  await flushPromises()
  expect(apply.mock.calls).toEqual([[{ agent: 'claude', model: 'opus', effort: 'high' }]])
  w.unmount()
})
