// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { locale } from '../../i18n'
import { SURFACE, installPluginSurfaces } from '@lumenlanai/kite-web/surface'
import type { KitePlugin } from '@lumenlanai/kite-web'

vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
import SettingsAbout from './SettingsAbout.vue'
import SettingsDispatchPolicy from './SettingsDispatchPolicy.vue'

afterEach(() => { installPluginSurfaces([]); vi.unstubAllGlobals(); locale.value = 'zh' })
function about(product: string, core: string) {
  vi.stubGlobal('__APP_VERSION__', product)
  vi.stubGlobal('__KITE_CORE_VERSION__', core)
  const w = mount(SettingsAbout, { global: { plugins: [createPinia()] } })
  const lines = w.findAll('.sab-row > span').map((x) => x.text())
  const a = w.find('[data-testid="core-version"] a')
  return { lines, buttons: w.findAll('button').map((b) => b.attributes('data-testid')), link: a.exists() ? [a.attributes('href'), a.attributes('target')] : null }
}

it('写明产品版本与所基于的开源核心版本，核心版本链到它的发布页；两者相同只写一行', () => {
  const fetch = vi.fn()
  vi.stubGlobal('fetch', fetch)
  const buttons = ['about-help', 'about-contact']
  const link = ['https://github.com/lumenlanai/kite/releases/tag/v0.49.18', '_blank']
  expect(about('v0.54.9', 'v0.49.18')).toEqual({ lines: ['云鸢 v0.54.9', '基于开源核心 v0.49.18'], buttons, link })
  locale.value = 'en'
  expect(about('v0.54.9', 'v0.49.18')).toEqual({ lines: ['Kite v0.54.9', 'Built on open-source core v0.49.18'], buttons, link })
  expect(about('v0.49.18-rc2', 'v0.49.18')).toEqual({ lines: ['Kite v0.49.18-rc2'], buttons, link: null })
  // 收起了帮助与联系入口的版本：两个按钮都不出现；打开这一页不发任何请求。
  installPluginSurfaces([{ hidden: { routes: ['help'], userMenu: ['contact'] } } as unknown as KitePlugin])
  expect(about('v0.42.0', 'v0.49.27')).toMatchObject({ lines: ['Kite v0.42.0', 'Built on open-source core v0.49.27'], buttons: [] })
  expect(fetch).not.toHaveBeenCalled()
})

it('版本给了运营开关：只在关于页末尾出现一次，派活分档里没有；没给就不多出任何元素', async () => {
  vi.stubGlobal('__APP_VERSION__', 'v0.56.0')
  vi.stubGlobal('__KITE_CORE_VERSION__', 'v0.56.0')
  const policy = { revision: 1, tiers: [], defaultTier: '', machines: [] }
  vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, status: 200, json: async () => policy }) as Response))
  const children = (w: ReturnType<typeof mount>) => Array.from((w.element as Element).children).map((el) => el.getAttribute('data-testid') ?? el.className)
  const open = async (page: typeof SettingsAbout | typeof SettingsDispatchPolicy) => {
    const w = mount(page, { global: { plugins: [createPinia()] } })
    await flushPromises()
    return w
  }

  expect(children(await open(SettingsAbout))).toEqual(['sab-row', 'sab-acts'])

  installPluginSurfaces([{ surfaces: { [SURFACE.opsSwitch]: { component: { template: '<section data-testid="ops-switch-slot" />' } } } } as unknown as KitePlugin])
  expect(children(await open(SettingsAbout))).toEqual(['sab-row', 'sab-acts', 'ops-switch-slot'])
  const dispatch = await open(SettingsDispatchPolicy)
  expect(dispatch.find('[data-testid="settings-dispatch-policy"]').exists()).toBe(true)
  expect(dispatch.findAll('[data-testid="ops-switch-slot"]')).toHaveLength(0)
})
