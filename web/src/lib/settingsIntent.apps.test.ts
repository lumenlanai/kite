// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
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

const Page = { template: '<div data-testid="downstream-page" />' }
const downstream = { id: 'team', settingsTabs: [{ id: 'dispatchPolicy', component: Page }, { id: 'rules', component: Page }] } as unknown as KitePlugin

async function land(url: string) {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:rest(.*)*', component: Page }] })
  router.beforeEach(settingsIntentLanding)
  await router.push(url)
  return router.currentRoute.value.fullPath
}
async function settings() {
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 404 })))
  setActivePinia(createPinia())
  const ui = useSettingsUiStore()
  ui.openAt('about')
  ui.openAt('rules')
  const w = mount(SettingsDialog, { shallow: true, global: { stubs: { DialogMotion: { template: '<div><slot /></div>' }, Page: false } } })
  await flushPromises()
  const seen = { active: ui.activeTab, tabs: w.findAll('[data-tab]').map((x) => x.attributes('data-tab')).filter((x) => x === 'dispatchPolicy' || x === 'rules') }
  w.unmount()
  return seen
}

it('旧的分档、守则深链落到行动应用，设置里不再有这两页', async () => {
  expect(await land('/?settings=dispatchPolicy&from=mail#x')).toBe('/apps/action-insights/dispatch?from=mail#x')
  expect(await land('/?settings=rules')).toBe('/apps/action-insights/rules')
  expect(await land('/?settings=notify')).toBe('/?settings=notify')
  expect(await settings()).toEqual({ active: 'about', tabs: [] })
})

it('下游自带这两页时照旧开设置，注册不抛错', async () => {
  installPluginSurfaces([downstream])
  expect(await land('/?settings=rules')).toBe('/?settings=rules')
  expect(await settings()).toEqual({ active: 'rules', tabs: ['dispatchPolicy', 'rules'] })
})

it('设置里没有分档页了，新会话仍按默认档填一次', async () => {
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
